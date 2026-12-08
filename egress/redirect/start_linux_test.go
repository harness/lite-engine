// Copyright 2026 Harness Inc. All rights reserved.
// Use of this source code is governed by the PolyForm Free Trial 1.0.0 license
// that can be found in the licenses directory at the root of this repository, also available at
// https://polyformproject.org/wp-content/uploads/2020/05/PolyForm-Free-Trial-1.0.0.txt.

//go:build linux

//nolint:noctx // test sockets and processes are local and the test owns their lifetime
package redirect

import (
	"context"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// Right after exec the kernel can show the sidecar with an empty command line.
// Readiness has to follow the pid it started, so a process that never shows the
// sidecar command stands in for that window.
func TestSidecarAliveFollowsThePidNotTheCommandLine(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })

	if isSidecarProcess(pid) {
		t.Fatal("sleep passed the stop check")
	}
	if !sidecarAlive(pid) {
		t.Fatal("a running process the install started is not alive")
	}
	if sidecarListening(pid) {
		t.Fatal("a process without the sidecar port counts as listening")
	}

	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	if sidecarAlive(pid) {
		t.Fatal("an exited process is alive")
	}
}

func TestWaitListeningFailsAtOnceWhenTheSidecarExits(t *testing.T) {
	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	err := waitListening(context.Background(), cmd.Process.Pid)
	if err == nil || !strings.Contains(err.Error(), "exited") {
		t.Fatalf("waitListening = %v, want the sidecar exited error", err)
	}
	if elapsed := time.Since(start); elapsed >= readyTimeout {
		t.Fatalf("waitListening took %s, want an immediate failure", elapsed)
	}
}

// The sidecar reads the credential to the end, so the pipe must already hold it
// with the write end closed. A read that returned only on a writer would hang.
func TestCredentialPipeHoldsTheCredentialWithTheWriterClosed(t *testing.T) {
	r, err := credentialPipe("acct:secret")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })

	done := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()
	select {
	case got := <-done:
		if got != "acct:secret\n" {
			t.Fatalf("pipe held %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("reading the credential pipe did not end: the write end is still open")
	}
}

// The child sees the pipe as descriptor 3, which is the number the launcher
// puts in PROXY_AUTH_FD, and the credential is not in its environment.
func TestCredentialPipeReachesAChildAsDescriptor3(t *testing.T) {
	r, err := credentialPipe("acct:secret")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	cmd := exec.Command("sh", "-c", "cat <&3") //nolint:gosec // fixed test command
	cmd.ExtraFiles = []*os.File{r}
	cmd.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "PROXY_AUTH_FD=3"}
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != "acct:secret\n" {
		t.Fatalf("child read %q from descriptor 3", out)
	}
	for _, e := range cmd.Env {
		if strings.Contains(e, "secret") {
			t.Fatalf("the credential is in the child's environment: %s", e)
		}
	}
}
