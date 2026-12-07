// Copyright 2026 Drone.IO Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package handler

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"

	"github.com/harness/lite-engine/api"
	"github.com/harness/lite-engine/pc"
)

// writeFakeBinary drops an executable shell script named name into dir, standing in for a
// real tool (chronyc, systemctl, sntp) so tests can exercise the real exec.CommandContext
// success/failure branches without depending on what's actually installed on the test host.
func writeFakeBinary(t *testing.T, dir, name, body string) {
	t.Helper()
	script := "#!/bin/sh\n" + body + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755)) //nolint:gosec
}

// captureLogrusOutput runs fn with the standard logrus logger redirected to a buffer, so
// tests can assert on the warn/info messages the clock-sync code logs instead of only on
// whether it panics.
func captureLogrusOutput(t *testing.T, fn func()) string {
	t.Helper()
	var buf bytes.Buffer
	orig := logrus.StandardLogger().Out
	logrus.SetOutput(&buf)
	t.Cleanup(func() { logrus.SetOutput(orig) })
	fn()
	return buf.String()
}

func TestSetHarnessEnvs_IncludesTmpPathForGoSavings(t *testing.T) {
	keys := []string{
		"HARNESS_EXECUTION_ID",
		"HARNESS_DELEGATE_TASK_ID",
		"HARNESS_TMP_PATH",
		"HARNESS_STAGE_ID",
		"HARNESS_BUILD_ID",
	}
	prev := make(map[string]string, len(keys))
	for _, key := range keys {
		prev[key] = os.Getenv(key)
		t.Setenv(key, "")
	}
	t.Cleanup(func() {
		for key, value := range prev {
			if value == "" {
				_ = os.Unsetenv(key)
			} else {
				_ = os.Setenv(key, value)
			}
		}
	})

	setHarnessEnvs(map[string]string{
		"HARNESS_EXECUTION_ID":     "exec-1",
		"HARNESS_DELEGATE_TASK_ID": "task-1",
		"HARNESS_TMP_PATH":         "/tmp/",
		"HARNESS_STAGE_ID":         "stage-1",
		"HARNESS_BUILD_ID":         "42",
		"UNRELATED":                "ignore-me",
	})

	require.Equal(t, "exec-1", os.Getenv("HARNESS_EXECUTION_ID"))
	require.Equal(t, "task-1", os.Getenv("HARNESS_DELEGATE_TASK_ID"))
	require.Equal(t, "/tmp/", os.Getenv("HARNESS_TMP_PATH"))
	require.Equal(t, "stage-1", os.Getenv("HARNESS_STAGE_ID"))
	require.Equal(t, "42", os.Getenv("HARNESS_BUILD_ID"))
	require.Empty(t, os.Getenv("UNRELATED"))
}

func TestSetLogScopeFromTI(t *testing.T) {
	t.Run("fills missing scope", func(t *testing.T) {
		logConfig := api.LogConfig{}
		tiConfig := api.TIConfig{OrgID: "ti-org", ProjectID: "ti-project"}

		setLogScopeFromTI(&logConfig, &tiConfig)

		require.Equal(t, "ti-org", logConfig.OrgID)
		require.Equal(t, "ti-project", logConfig.ProjectID)
	})

	t.Run("fills fields independently", func(t *testing.T) {
		logConfig := api.LogConfig{OrgID: "log-org"}
		tiConfig := api.TIConfig{OrgID: "ti-org", ProjectID: "ti-project"}

		setLogScopeFromTI(&logConfig, &tiConfig)

		require.Equal(t, "log-org", logConfig.OrgID)
		require.Equal(t, "ti-project", logConfig.ProjectID)
	})

	t.Run("preserves explicit scope", func(t *testing.T) {
		logConfig := api.LogConfig{OrgID: "log-org", ProjectID: "log-project"}
		tiConfig := api.TIConfig{OrgID: "ti-org", ProjectID: "ti-project"}

		setLogScopeFromTI(&logConfig, &tiConfig)

		require.Equal(t, "log-org", logConfig.OrgID)
		require.Equal(t, "log-project", logConfig.ProjectID)
	})
}

func TestGetNetrcFile_UsesOwnerReadWriteMode(t *testing.T) {
	file, err := GetNetrcFile(map[string]string{
		"DRONE_NETRC_MACHINE":  "github.com",
		"DRONE_NETRC_USERNAME": "user",
		"DRONE_NETRC_PASSWORD": "token",
	})
	require.NoError(t, err)
	require.Equal(t, uint32(0o600), file.Mode)
}

func TestPrivateConnectivitySetupGuardRecognizesOnlyTheCompletedSetup(t *testing.T) {
	guard := &privateConnectivitySetupGuard{}
	cfg := pc.Config{Enabled: true, ClientID: "client", Hostname: "stage-1", Tag: "tag:ci-runner"}

	replayed, err := guard.isCompletedReplay(cfg, false)
	require.NoError(t, err)
	require.False(t, replayed)

	guard.markCompleted(cfg)
	replayed, err = guard.isCompletedReplay(cfg, true)
	require.NoError(t, err)
	require.True(t, replayed)

	different := cfg
	different.Hostname = "stage-2"
	replayed, err = guard.isCompletedReplay(different, true)
	require.ErrorContains(t, err, "different setup")
	require.False(t, replayed)
}

func TestPrivateConnectivitySetupGuardResetsAfterCleanup(t *testing.T) {
	guard := &privateConnectivitySetupGuard{}
	cfg := pc.Config{Enabled: true, ClientID: "client", Hostname: "stage-1", Tag: "tag:ci-runner"}
	guard.markCompleted(cfg)

	replayed, err := guard.isCompletedReplay(cfg, false)
	require.NoError(t, err)
	require.False(t, replayed)

	_, err = guard.isCompletedReplay(cfg, true)
	require.ErrorContains(t, err, "without a completed setup")
}

// ---- darwin clock sync ------------------------------------------------------

func TestDarwinClockSyncCommand_RunsDirectlyAsRoot(t *testing.T) {
	cmd := darwinClockSyncCommand(context.Background(), 0, "/usr/bin/sntp", "-sS", "time.apple.com")

	require.Equal(t, []string{"/usr/bin/env", "/usr/bin/sntp", "-sS", "time.apple.com"}, cmd.Args,
		"the exec'd binary is always the literal /usr/bin/env, with the dynamic path passed only as its argument")
}

func TestDarwinClockSyncCommand_WrapsInNonInteractiveSudoWhenNotRoot(t *testing.T) {
	cmd := darwinClockSyncCommand(context.Background(), 501, "/usr/bin/sntp", "-sS", "time.apple.com")

	require.Equal(t, []string{"/usr/bin/sudo", "-n", "/usr/bin/env", "/usr/bin/sntp", "-sS", "time.apple.com"}, cmd.Args,
		"-n prevents sudo from blocking setup on a password prompt it cannot answer")
}

func TestSyncSystemClockDarwin_NoOpsWhenSntpIsMissing(t *testing.T) {
	t.Setenv("PATH", t.TempDir())

	require.NotPanics(t, func() { syncSystemClockDarwin(0) })
}

func TestSyncSystemClockDarwin_LogsSuccessWhenSntpStepsTheClock(t *testing.T) {
	dir := t.TempDir()
	writeFakeBinary(t, dir, "sntp", "exit 0")
	t.Setenv("PATH", dir)

	output := captureLogrusOutput(t, func() { syncSystemClockDarwin(0) })

	require.Contains(t, output, "forced sntp clock sync on darwin ARM64")
}

func TestSyncSystemClockDarwin_WarnsWhenSntpFails(t *testing.T) {
	dir := t.TempDir()
	writeFakeBinary(t, dir, "sntp", "echo 'no route to host' >&2; exit 1")
	t.Setenv("PATH", dir)

	output := captureLogrusOutput(t, func() { syncSystemClockDarwin(0) })

	require.Contains(t, output, "failed to force sntp clock step")
}

// ---- linux clock sync --------------------------------------------------------

func TestSyncSystemClockLinux_NoOpsWhenChronycIsMissing(t *testing.T) {
	t.Setenv("PATH", t.TempDir())

	require.NotPanics(t, func() { syncSystemClockLinux() })
}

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
	writeFakeBinary(t, dir, "systemctl", "echo 'unit not found' >&2; exit 1")
	writeFakeBinary(t, dir, "chronyc", "touch "+filepath.Join(dir, "chronyc.invoked")+"; exit 0")
	t.Setenv("PATH", dir)

	output := captureLogrusOutput(t, func() { syncSystemClockLinux() })

	require.Contains(t, output, "failed to restart chrony")
	require.NoFileExists(t, filepath.Join(dir, "chronyc.invoked"),
		"makestep must not run once the chrony restart has already failed")
}

func TestSyncSystemClockLinux_WarnsWhenMakestepFails(t *testing.T) {
	dir := t.TempDir()
	writeFakeBinary(t, dir, "systemctl", "exit 0")
	writeFakeBinary(t, dir, "chronyc", "echo 'source too variable' >&2; exit 1")
	t.Setenv("PATH", dir)

	output := captureLogrusOutput(t, func() { syncSystemClockLinux() })

	require.Contains(t, output, "failed to force chrony clock step")
}

// ---- dispatch -----------------------------------------------------------------

func TestSyncSystemClock_NoOpsOnUnrecognizedOrMissingToolingWithoutPanicking(t *testing.T) {
	t.Setenv("PATH", t.TempDir())

	require.NotPanics(t, func() { syncSystemClock() })
}
