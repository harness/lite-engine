// Copyright 2026 Harness Inc. All rights reserved.
// Use of this source code is governed by the PolyForm Free Trial 1.0.0 license
// that can be found in the licenses directory at the root of this repository, also available at
// https://polyformproject.org/wp-content/uploads/2020/05/PolyForm-Free-Trial-1.0.0.txt.

//go:build linux

//nolint:goconst,gosec,noctx // test fixtures repeat literals and use raw sockets on purpose
package redirect

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/harness/lite-engine/egress/sidecar"
)

// standIn starts a process whose command line carries the sidecar name, so the
// identity check accepts it. The shell keeps running after sleep, so the
// command line stays as set and is not replaced by exec.
func standIn(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("sh", "-c", "sleep 30; :", sidecar.ProcessName)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	pid := cmd.Process.Pid
	// Start returns once exec has begun, but the kernel fills in the new command
	// line a moment later. Until then /proc/<pid>/cmdline is empty, so wait for it.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline"); err == nil && isSidecarArgs(raw) {
			return pid
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the stand-in never showed the sidecar command line")
	return pid
}

func TestSyscallCredentialRejectsOutOfRangeIDs(t *testing.T) {
	if _, err := syscallCredential(-1, 20); err == nil {
		t.Fatal("a negative uid was accepted")
	}
	if _, err := syscallCredential(10, -1); err == nil {
		t.Fatal("a negative gid was accepted")
	}
	cred, err := syscallCredential(10, 20)
	if err != nil || cred.Uid != 10 || cred.Gid != 20 {
		t.Fatalf("credential = %+v, %v", cred, err)
	}
}

func TestDialControlMarksTheSocketWhileTheRedirectIsOn(t *testing.T) {
	enable(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	raw, err := conn.(*net.TCPConn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	if err := DialControl("tcp", conn.RemoteAddr().String(), raw); err != nil {
		if errors.Is(err, syscall.EPERM) {
			t.Skip("SO_MARK needs CAP_NET_ADMIN on this host")
		}
		t.Fatal(err)
	}
	var mark int
	if err := raw.Control(func(fd uintptr) {
		mark, err = unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_MARK)
	}); err != nil {
		t.Fatal(err)
	}
	if mark != socketMark {
		t.Fatalf("socket mark = %#x, want %#x", mark, socketMark)
	}
}

// failingRawConn is a socket whose control call fails, as a closed one does.
type failingRawConn struct{}

func (failingRawConn) Control(func(uintptr)) error    { return errTest }
func (failingRawConn) Read(func(uintptr) bool) error  { return nil }
func (failingRawConn) Write(func(uintptr) bool) error { return nil }

func TestDialControlReportsASocketThatCannotBeControlled(t *testing.T) {
	enable(t)
	if err := DialControl("tcp", "127.0.0.1:1", failingRawConn{}); !errors.Is(err, errTest) {
		t.Fatalf("DialControl error = %v, want the control failure", err)
	}
}

// A sidecar that is alive but never takes the port fails after the ready
// timeout, instead of waiting forever.
func TestWaitListeningGivesUpWhenThePortNeverOpens(t *testing.T) {
	pid := standIn(t)
	if err := waitListening(context.Background(), pid); err == nil {
		t.Fatal("waitListening returned success for a process that never listens")
	}
}

func TestDialControlDoesNothingWhileTheRedirectIsOff(t *testing.T) {
	t.Setenv(envEnabled, "")
	if err := DialControl("tcp", "127.0.0.1:1", nil); err != nil {
		t.Fatalf("DialControl while off = %v", err)
	}
}

func TestIsSidecarProcessRecognizesOnlyTheSidecarCommand(t *testing.T) {
	if !isSidecarProcess(standIn(t)) {
		t.Fatal("a process started with the sidecar command was not recognized")
	}
	if isSidecarProcess(0) {
		t.Fatal("pid 0 passed the sidecar check")
	}
}

func TestProcessGoneReportsAMissingProcess(t *testing.T) {
	if !processGone(999999999) {
		t.Fatal("a pid that does not exist is reported as running")
	}
	if processGone(standIn(t)) {
		t.Fatal("a running stand-in is reported as gone")
	}
}

func TestWaitListeningStopsWhenTheContextIsCancelled(t *testing.T) {
	pid := standIn(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := waitListening(ctx, pid); !errors.Is(err, context.Canceled) {
		t.Fatalf("waitListening error = %v, want context canceled", err)
	}
}

func TestSidecarListeningIsFalseForAStandInWithoutThePort(t *testing.T) {
	if sidecarListening(standIn(t)) {
		t.Fatal("a stand-in with no listener counts as listening")
	}
}

func TestDefaultInterfaceReadsTheRouteTable(t *testing.T) {
	iface, err := defaultInterface()
	if err == nil && iface == "" {
		t.Fatal("a default route with no interface name")
	}
}
