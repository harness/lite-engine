// Copyright 2026 Drone.IO Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

//go:build !windows

package handler

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// writeFakeBinary drops an executable shell script named name into dir, standing in for a
// real tool (chronyc, systemctl, sntp) so tests can exercise the real exec.CommandContext
// success/failure branches without depending on what's actually installed on the test host, and
// returns the script's full path. Extensionless shell scripts can't be launched by Windows's
// os/exec, which is why this file (and the tests that use it) are restricted to !windows.
func writeFakeBinary(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	script := "#!/bin/sh\n" + body + "\n"
	require.NoError(t, os.WriteFile(path, []byte(script), 0o755)) //nolint:gosec
	return path
}

// ---- darwin clock sync --------------------------------------------------------

func TestDarwinClockSyncCommand_CancelKillsTheWholeProcessGroup(t *testing.T) {
	dir := t.TempDir()
	// Forks a grandchild (via `sh -c`) that outlives a plain SIGTERM/kill of the direct child,
	// so this only passes if Cancel reaches the whole process group rather than just cmd.Process.
	path := writeFakeBinary(t, dir, "sleeper", "sh -c 'sleep 30' & wait")

	cmd := darwinClockSyncCommand(context.Background(), 0, path)
	require.NoError(t, cmd.Start())

	require.NoError(t, cmd.Cancel())

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		require.Error(t, err, "the process group should have been killed, not exited cleanly")
	case <-time.After(5 * time.Second):
		t.Fatal("process was not killed within the timeout")
	}
}

func TestSyncSystemClockDarwin_LogsSuccessWhenSntpStepsTheClock(t *testing.T) {
	dir := t.TempDir()
	path := writeFakeBinary(t, dir, "sntp", "exit 0")
	orig := sntpBinary
	sntpBinary = path
	t.Cleanup(func() { sntpBinary = orig })

	output := captureLogrusOutput(t, func() { syncSystemClockDarwin(0) })

	require.Contains(t, output, "forced sntp clock sync on darwin ARM64")
}

func TestSyncSystemClockDarwin_WarnsWhenSntpFails(t *testing.T) {
	dir := t.TempDir()
	path := writeFakeBinary(t, dir, "sntp", "echo 'no route to host' >&2; exit 1")
	orig := sntpBinary
	sntpBinary = path
	t.Cleanup(func() { sntpBinary = orig })

	output := captureLogrusOutput(t, func() { syncSystemClockDarwin(0) })

	require.Contains(t, output, "failed to force sntp clock step")
}

// ---- linux clock sync --------------------------------------------------------

func TestSyncSystemClockLinux_LogsSuccessWhenChronyRestartsAndSteps(t *testing.T) {
	dir := t.TempDir()
	writeFakeBinary(t, dir, "systemctl", "exit 0")
	writeFakeBinary(t, dir, "chronyc", "exit 0")
	t.Setenv("PATH", dir)

	output := captureLogrusOutput(t, func() { syncSystemClockLinux() })

	require.Contains(t, output, "forced chrony clock sync on ARM64")
}

func TestSyncSystemClockLinux_ReturnsEarlyWhenChronyRestartFails(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "chronyc.invoked")
	writeFakeBinary(t, dir, "systemctl", "echo 'unit not found' >&2; exit 1")
	// ": > marker" uses only shell builtins (no-op ":" plus redirection), so the marker gets
	// created even under a PATH that contains nothing but these fake binaries - unlike `touch`,
	// which would silently fail to resolve on that restricted PATH and make this test pass
	// whether or not chronyc actually ran.
	chronyc := writeFakeBinary(t, dir, "chronyc", ": > "+marker+"; exit 0")

	// Sanity-check the fixture itself: the stub must actually be able to create the marker when
	// it runs, otherwise the assertion below would pass even if syncSystemClockLinux stopped
	// skipping makestep after a failed chrony restart.
	require.NoError(t, exec.CommandContext(context.Background(), chronyc).Run())
	require.FileExists(t, marker)
	require.NoError(t, os.Remove(marker))

	t.Setenv("PATH", dir)

	output := captureLogrusOutput(t, func() { syncSystemClockLinux() })

	require.Contains(t, output, "failed to restart chrony")
	require.NoFileExists(t, marker, "makestep must not run once the chrony restart has already failed")
}

func TestSyncSystemClockLinux_WarnsWhenMakestepFails(t *testing.T) {
	dir := t.TempDir()
	writeFakeBinary(t, dir, "systemctl", "exit 0")
	writeFakeBinary(t, dir, "chronyc", "echo 'source too variable' >&2; exit 1")
	t.Setenv("PATH", dir)

	output := captureLogrusOutput(t, func() { syncSystemClockLinux() })

	require.Contains(t, output, "failed to force chrony clock step")
}
