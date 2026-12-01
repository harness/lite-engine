// Copyright 2026 Drone.IO Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"

	"github.com/harness/lite-engine/api"
	"github.com/harness/lite-engine/engine/spec"
	"github.com/harness/lite-engine/pc"
)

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
//
// The exec-based success/failure-path tests for syncSystemClockDarwin/syncSystemClockLinux live
// in setup_unix_test.go: they depend on launching extensionless shell-script stand-ins, which
// Windows's os/exec cannot do.

func TestDarwinClockSyncCommand_RunsDirectlyAsRoot(t *testing.T) {
	cmd := darwinClockSyncCommand(context.Background(), 0, "/usr/bin/sntp", "-sS", "time.apple.com")

	require.Equal(t, []string{"/usr/bin/env", "/usr/bin/sntp", "-sS", "time.apple.com"}, cmd.Args,
		"the exec'd binary is always the literal /usr/bin/env, with the dynamic path passed only as its argument")
	require.Equal(t, clockSyncWaitDelay, cmd.WaitDelay)
	require.NotNil(t, cmd.Cancel, "cancellation must reach a sudo-forked grandchild, not just the direct child")
}

func TestDarwinClockSyncCommand_CancelIsNoOpBeforeStart(t *testing.T) {
	cmd := darwinClockSyncCommand(context.Background(), 0, "/usr/bin/sntp", "-sS", "time.apple.com")

	require.NoError(t, cmd.Cancel(), "canceling a command that was never started has no process group to kill")
}

func TestDarwinClockSyncCommand_WrapsInNonInteractiveSudoWhenNotRoot(t *testing.T) {
	cmd := darwinClockSyncCommand(context.Background(), 501, "/usr/bin/sntp", "-sS", "time.apple.com")

	require.Equal(t, []string{"/usr/bin/sudo", "-n", "/usr/bin/env", "/usr/bin/sntp", "-sS", "time.apple.com"}, cmd.Args,
		"-n prevents sudo from blocking setup on a password prompt it cannot answer")
	require.Equal(t, clockSyncWaitDelay, cmd.WaitDelay)
}

func withMissingSntpBinary(t *testing.T) {
	t.Helper()
	orig := sntpBinary
	sntpBinary = filepath.Join(t.TempDir(), "missing-sntp")
	t.Cleanup(func() { sntpBinary = orig })
}

func TestSyncSystemClockDarwin_NoOpsWhenSntpIsMissing(t *testing.T) {
	withMissingSntpBinary(t)

	require.NotPanics(t, func() { syncSystemClockDarwin(0) })
}

// ---- linux clock sync --------------------------------------------------------

func TestSyncSystemClockLinux_NoOpsWhenChronycIsMissing(t *testing.T) {
	t.Setenv("PATH", t.TempDir())

	require.NotPanics(t, func() { syncSystemClockLinux() })
}

// ---- dispatch -----------------------------------------------------------------

func TestSyncSystemClock_NoOpsOnUnrecognizedOrMissingToolingWithoutPanicking(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	withMissingSntpBinary(t)

	require.NotPanics(t, func() { syncSystemClock(nil) })
}

func TestSyncSystemClock_SkipsEntirelyWhenDisabledViaEnvVar(t *testing.T) {
	// If the dispatcher ran at all past the opt-out check, it would need real tooling on PATH
	// (or sntpBinary) to no-op quietly; deliberately leave both pointing at nothing so any
	// unexpected fallthrough would panic instead of silently passing.
	t.Setenv("PATH", t.TempDir())
	withMissingSntpBinary(t)

	output := captureLogrusOutput(t, func() {
		syncSystemClock(map[string]string{clockSyncDisableEnvVar: "1"})
	})

	require.Contains(t, output, "clock sync disabled")
}

const (
	// redirectOS is the only OS the egress redirect runs on.
	redirectOS = "linux"

	testFleetProxy       = "http://acct:secret@172.16.0.11:3128"
	testBareFleetProxy   = "http://172.16.0.11:3128"
	testCustomerProxyURL = "http://proxy.corp:8080"
)

// holdProxyEnvs restores the process proxy variables after a test.
func holdProxyEnvs(t *testing.T, values map[string]string) {
	t.Helper()
	for _, name := range []string{"http_proxy", "https_proxy", "no_proxy", "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY"} {
		t.Setenv(name, values[name])
	}
}

// With the redirect in use, the steps get the bare proxy address, and
// lite-engine's own process neither takes the proxy from the stage nor loses
// what it already had. It still takes NO_PROXY.
func TestApplyProxyEnvsKeepsTheFleetProxyOutOfTheProcess(t *testing.T) {
	if runtime.GOOS != redirectOS {
		t.Skip("the redirect is only used on Linux")
	}
	t.Setenv("CI_EGRESS_SIDECAR", "true")
	holdProxyEnvs(t, map[string]string{"HTTPS_PROXY": testFleetProxy})

	s := &api.SetupRequest{}
	s.Envs = map[string]string{
		"HTTPS_PROXY": testFleetProxy,
		"http_proxy":  testFleetProxy,
		"NO_PROXY":    "localhost",
	}
	s.EgressPolicy = &api.EgressPolicy{ProxyURL: testFleetProxy, SidecarEnabled: true}

	applyProxyEnvs(s, false)

	require.Equal(t, testBareFleetProxy, s.Envs["HTTPS_PROXY"], "steps get the bare address")
	require.Equal(t, testBareFleetProxy, s.Envs["http_proxy"], "steps get the bare address")
	require.Equal(t, testFleetProxy, os.Getenv("HTTPS_PROXY"), "the process kept what it had")
	require.Empty(t, os.Getenv("http_proxy"), "the process did not take the proxy from the stage")
	require.Equal(t, "localhost", os.Getenv("NO_PROXY"))
}

// Without the sidecar, or for a customer proxy, the process takes the stage's
// proxy variables as it always did.
func TestApplyProxyEnvsExportsTheProxyWhenTheRedirectIsNotUsed(t *testing.T) {
	if runtime.GOOS == redirectOS {
		t.Setenv("CI_EGRESS_SIDECAR", "true")
	}
	cases := map[string]struct {
		policy   *api.EgressPolicy
		httpsEnv string
	}{
		"stage did not ask for the sidecar": {
			policy:   &api.EgressPolicy{ProxyURL: testFleetProxy},
			httpsEnv: testFleetProxy,
		},
		"no egress policy": {httpsEnv: testFleetProxy},
		"customer proxy": {
			policy:   &api.EgressPolicy{ProxyURL: testFleetProxy, SidecarEnabled: true},
			httpsEnv: testCustomerProxyURL,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			holdProxyEnvs(t, nil)
			s := &api.SetupRequest{}
			s.EgressPolicy = tc.policy
			s.Envs = map[string]string{"HTTPS_PROXY": tc.httpsEnv, "NO_PROXY": "localhost"}

			applyProxyEnvs(s, false)

			require.Equal(t, tc.httpsEnv, os.Getenv("HTTPS_PROXY"))
			require.Equal(t, "localhost", os.Getenv("NO_PROXY"))
		})
	}
}

func TestLoggableConfigRemovesTheProxyCredential(t *testing.T) {
	cfg := &spec.PipelineConfig{
		Envs: map[string]string{
			"HTTPS_PROXY": testFleetProxy,
			"http_proxy":  "acct:secret@172.16.0.11:3128",
			"all_proxy":   testCustomerProxyURL,
			"FOO":         "bar",
		},
		EgressProxy: &spec.EgressProxyConfig{
			ProxyURL: testFleetProxy,
			Username: "acct",
			Password: "secret",
			NoProxy:  "localhost",
		},
	}

	out, err := json.Marshal(loggableConfig(cfg))
	require.NoError(t, err)
	require.NotContains(t, string(out), "secret")
	require.Contains(t, string(out), "172.16.0.11:3128")
	require.Contains(t, string(out), testCustomerProxyURL)
	require.Contains(t, string(out), "localhost")

	// The config the engine uses is not changed.
	require.Equal(t, testFleetProxy, cfg.Envs["HTTPS_PROXY"])
	require.Equal(t, "secret", cfg.EgressProxy.Password)
}

func TestRedactedURL(t *testing.T) {
	cases := map[string]string{
		"http://acct:secret@172.16.0.11:3128": "http://REDACTED@172.16.0.11:3128",
		"acct:secret@172.16.0.11:3128":        "REDACTED@172.16.0.11:3128",
		"http://acct:pa/ss@host:3128":         "http://REDACTED@host:3128",
		"http://acct:p@ss@host:3128":          "http://REDACTED@host:3128",
		"http://token@host:3128":              "http://REDACTED@host:3128",
		"http://host:3128":                    "http://host:3128",
		"host:3128":                           "host:3128",
		"":                                    "",
	}
	for in, want := range cases {
		require.Equal(t, want, redactedURL(in), in)
	}
}

func TestLoggableConfigWithoutAnEgressProxy(t *testing.T) {
	cfg := &spec.PipelineConfig{Envs: map[string]string{"FOO": "bar"}}
	require.Equal(t, cfg, loggableConfig(cfg))
	require.NotNil(t, loggableConfig(&spec.PipelineConfig{}))
	require.Nil(t, loggableConfig(&spec.PipelineConfig{}).Envs)
}
