// Copyright 2026 Harness Inc. All rights reserved.
// Use of this source code is governed by the PolyForm Free Trial 1.0.0 license
// that can be found in the licenses directory at the root of this repository, also available at
// https://polyformproject.org/wp-content/uploads/2020/05/PolyForm-Free-Trial-1.0.0.txt.

//go:build linux

package redirect

import (
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/harness/lite-engine/egress/sidecar"
)

func syscallCredential(uid, gid int) (*syscall.Credential, error) {
	if uid < 0 || gid < 0 || uid > math.MaxUint32 || gid > math.MaxUint32 {
		return nil, fmt.Errorf("sidecar user id is out of range")
	}
	return &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid)}, nil
}

// DialControl sets SO_MARK so the nat rules return this socket instead of
// redirecting it. It is a no-op while the redirect is off.
func DialControl(_, _ string, raw syscall.RawConn) error {
	if !Enabled() {
		return nil
	}
	var sockErr error
	if err := raw.Control(func(fd uintptr) {
		sockErr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_MARK, socketMark)
	}); err != nil {
		return err
	}
	return sockErr
}

// credentialPipe returns the read end of a pipe that already holds credential
// and whose write end is closed. The sidecar reads it to the end, so nothing
// waits on a writer, and the credential is in no file and no environment
// variable. The pipe buffer holds far more than a credential, so the write does
// not block.
func credentialPipe(credential string) (*os.File, error) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	_, writeErr := w.WriteString(credential + "\n")
	closeErr := w.Close()
	if writeErr != nil || closeErr != nil {
		_ = r.Close()
		return nil, errors.Join(writeErr, closeErr)
	}
	return r, nil
}

func startSidecar(host string, port, uid, gid int, credential string) (int, error) {
	binary, err := os.Executable()
	if err != nil {
		return 0, err
	}
	// The pid file lives here. Only root needs the directory: the sidecar gets
	// everything it needs from its arguments, its environment and the pipe.
	if err := os.MkdirAll(stateDir, dirMode); err != nil {
		return 0, err
	}
	credentialFile, err := credentialPipe(credential)
	if err != nil {
		return 0, err
	}
	// This process's copy of the read end is not needed once the sidecar has its
	// own.
	defer credentialFile.Close()
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, logMode)
	if err != nil {
		return 0, err
	}
	// The sidecar is this binary's subcommand, so the VM has one file to download.
	// nosemgrep: go.lang.security.audit.dangerous-exec-command.dangerous-exec-command -- this executable, not user input
	cmd := exec.Command(binary, sidecar.ProcessName) //nolint:gosec,noctx // this executable, not user input; the sidecar outlives this request, so it must not take its context
	// ExtraFiles start at descriptor 3, so the pipe is the sidecar's descriptor 3.
	cmd.ExtraFiles = []*os.File{credentialFile}
	cmd.Env = []string{
		"PROXY_AUTH_FD=3",
		"UPSTREAM_PROXY_HOST=" + host,
		"UPSTREAM_PROXY_PORT=" + strconv.Itoa(port),
		"PATH=/usr/sbin:/usr/bin:/sbin:/bin",
	}
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cred, err := syscallCredential(uid, gid)
	if err != nil {
		_ = logFile.Close()
		return 0, err
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Credential: cred,
		Setpgid:    true,
	}
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		return 0, err
	}
	_ = logFile.Close()
	// Reap the sidecar when it exits, so it does not stay a zombie. It outlives a
	// restart of lite-engine on purpose: the next Install stops it by pid.
	go func() { _ = cmd.Wait() }()
	pid := cmd.Process.Pid
	if err := os.WriteFile(pidPath, []byte(strconv.Itoa(pid)+"\n"), pidMode); err != nil { //nolint:gosec // pid file, not a credential
		// Without the pid file nothing could stop this sidecar later.
		_ = cmd.Process.Kill()
		return 0, err
	}
	return pid, nil
}

const (
	stopWait = 3 * time.Second
	stopPoll = 50 * time.Millisecond
)

// stopSidecar stops the sidecar a previous Install started and waits for it to
// go, so the next one can bind the port. The pid is trusted only when that
// process is the egress-sidecar command: a pid file can outlive its process.
func stopSidecar() {
	raw, err := os.ReadFile(pidPath)
	if err != nil {
		return
	}
	_ = os.Remove(pidPath)
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 1 {
		return
	}
	if !isSidecarProcess(pid) {
		return
	}
	_ = syscall.Kill(pid, syscall.SIGTERM)
	deadline := time.Now().Add(stopWait)
	for time.Now().Before(deadline) {
		if processGone(pid) {
			return
		}
		time.Sleep(stopPoll)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
}

// processGone reports whether pid has exited. A zombie has exited: it holds no
// port and waits only for its parent to reap it.
func processGone(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return true
	}
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return true
	}
	// The state is the first field after the command name, which is in
	// parentheses and may itself contain spaces.
	end := strings.LastIndexByte(string(stat), ')')
	fields := strings.Fields(string(stat)[end+1:])
	return end >= 0 && len(fields) > 0 && fields[0] == "Z"
}

// isSidecarProcess reports whether pid is a running egress sidecar. The command
// line is the check: both this process and the sidecar are named lite-engine
// until the sidecar renames itself.
func isSidecarProcess(pid int) bool {
	if pid <= 1 || processGone(pid) {
		return false
	}
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline")
	return err == nil && isSidecarArgs(raw)
}

// sidecarAlive reports whether the sidecar this Install started, pid, is running.
func sidecarAlive(pid int) bool { return pid > 1 && !processGone(pid) }

// sidecarListening reports whether the sidecar itself, pid, holds the listening
// socket on the sidecar port. A listener alone is not enough: a sidecar left by
// an earlier run, or any other program, would answer while the one just started
// failed to bind.
func sidecarListening(pid int) bool {
	if !sidecarAlive(pid) {
		return false
	}
	want := map[string]bool{}
	for _, table := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		raw, err := os.ReadFile(table)
		if err != nil {
			continue
		}
		for _, inode := range listenerInodes(string(raw), sidecarPort) {
			want["socket:["+inode+"]"] = true
		}
	}
	if len(want) == 0 {
		return false
	}
	fds, err := os.ReadDir("/proc/" + strconv.Itoa(pid) + "/fd")
	if err != nil {
		return false
	}
	for _, fd := range fds {
		if target, err := os.Readlink("/proc/" + strconv.Itoa(pid) + "/fd/" + fd.Name()); err == nil && want[target] {
			return true
		}
	}
	return false
}

// defaultInterface is the interface of the IPv4 default route.
func defaultInterface() (string, error) {
	table, err := os.ReadFile("/proc/net/route")
	if err != nil {
		return "", err
	}
	if iface := parseDefaultRoute(string(table)); iface != "" {
		return iface, nil
	}
	return "", fmt.Errorf("no default route")
}
