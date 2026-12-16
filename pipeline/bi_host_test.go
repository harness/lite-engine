// Copyright 2026 Harness Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package pipeline

import (
	"net"
	"os/exec"
	"runtime"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAllocatePortAndApplyEnvs(t *testing.T) {
	var bi BIHostState
	port, err := bi.AllocatePort()
	require.NoError(t, err)
	assert.Greater(t, port, 0)

	port2, err := bi.AllocatePort()
	require.NoError(t, err)
	assert.Equal(t, port, port2)

	env := ApplyBIHostEnvs(nil, port)
	assert.Equal(t, "http://localhost:"+strconv.Itoa(port), env["HARNESS_CACHE_PROXY_ENDPOINT"])
	assert.Equal(t, ":"+strconv.Itoa(port), env["CACHE_SERVICE_HTTPS_BIND"])
	assert.Equal(t, strconv.Itoa(port), env["HARNESS_BUILD_CACHE_PORT"])

	// Port should be free again after allocate (listener closed).
	ln, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port))
	require.NoError(t, err)
	_ = ln.Close()
}

func TestIsBIHostMode(t *testing.T) {
	assert.False(t, IsBIHostMode(nil))
	assert.False(t, IsBIHostMode(map[string]string{}))
	assert.True(t, IsBIHostMode(map[string]string{HARNESS_BI_HOST_MODE: "true"}))
}

func TestBIHostCleanupKillsProcessAndResetsPort(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("sleep detach test is unix-oriented")
	}
	var bi BIHostState
	port, err := bi.AllocatePort()
	require.NoError(t, err)
	require.Greater(t, port, 0)

	cmd := exec.Command("sleep", "30") //nolint:gosec
	require.NoError(t, cmd.Start())
	bi.TrackProcess(cmd.Process)

	bi.Cleanup()
	assert.Equal(t, 0, bi.Port())

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("tracked process was not killed by Cleanup")
	}

	// Idempotent: second Cleanup must keep port cleared and not panic.
	bi.Cleanup()
	assert.Equal(t, 0, bi.Port())
}

func TestBIHostTrackProcessNilAndApplyEnvsEdges(t *testing.T) {
	var bi BIHostState
	bi.TrackProcess(nil)
	assert.Equal(t, 0, bi.Port())

	env := ApplyBIHostEnvs(nil, 0)
	assert.Empty(t, env[envCacheProxyEndpoint])

	existing := map[string]string{"KEEP": "1"}
	out := ApplyBIHostEnvs(existing, 12345)
	assert.Equal(t, "1", out["KEEP"])
	assert.Equal(t, "http://localhost:12345", out[envCacheProxyEndpoint])
	assert.Equal(t, "http://localhost:12345", out[envCacheServiceEndpoint])
	assert.Equal(t, ":12345", out[envCacheServiceHTTPSBind])
	assert.Equal(t, "12345", out[envBuildCachePort])
}

func TestStateBIHostSingleton(t *testing.T) {
	st := GetState()
	a := st.BIHost()
	b := st.BIHost()
	require.NotNil(t, a)
	assert.Same(t, a, b)
	a.Cleanup()
	assert.Equal(t, 0, a.Port())
}

func TestApplyStageBIHostEnvs(t *testing.T) {
	var bi BIHostState
	env, err := ApplyStageBIHostEnvs(nil, &bi)
	require.NoError(t, err)
	assert.Nil(t, env)

	env, err = ApplyStageBIHostEnvs(map[string]string{HARNESS_BI_HOST_MODE: "true"}, &bi)
	require.NoError(t, err)
	require.Greater(t, bi.Port(), 0)
	assert.Equal(t, "http://localhost:"+strconv.Itoa(bi.Port()), env[envCacheProxyEndpoint])

	// Existing port is reused and applied even without host mode on this call.
	env2, err := ApplyStageBIHostEnvs(map[string]string{}, &bi)
	require.NoError(t, err)
	assert.Equal(t, env[envCacheProxyEndpoint], env2[envCacheProxyEndpoint])
}

func TestApplyStatelessBIHostEnvs(t *testing.T) {
	env, err := ApplyStatelessBIHostEnvs(map[string]string{"X": "1"}, nil)
	require.NoError(t, err)
	assert.Equal(t, "1", env["X"])

	preset := map[string]string{
		HARNESS_BI_HOST_MODE:     "true",
		envCacheServiceHTTPSBind: ":9999",
	}
	env, err = ApplyStatelessBIHostEnvs(preset, nil)
	require.NoError(t, err)
	assert.Equal(t, ":9999", env[envCacheServiceHTTPSBind])
	assert.Equal(t, ":9999", preset[envCacheServiceHTTPSBind], "preset map must not be mutated when bind already set")

	orig := map[string]string{HARNESS_BI_HOST_MODE: "true"}
	env, err = ApplyStatelessBIHostEnvs(orig, nil)
	require.NoError(t, err)
	assert.NotEmpty(t, env[envCacheServiceHTTPSBind])
	assert.Empty(t, orig[envCacheServiceHTTPSBind], "caller env must not be mutated in place")

	env2, err := ApplyStatelessBIHostEnvs(map[string]string{HARNESS_BI_HOST_MODE: "true"}, nil)
	require.NoError(t, err)
	assert.NotEqual(t, env[envCacheServiceHTTPSBind], env2[envCacheServiceHTTPSBind], "each Stateless call allocates its own port")

	env, err = ApplyStatelessBIHostEnvs(nil, nil)
	require.NoError(t, err)
	assert.Nil(t, env)
}

func TestShouldDetachReturnEarlyForBI(t *testing.T) {
	assert.False(t, ShouldDetachReturnEarlyForBI(true, nil))
	assert.False(t, ShouldDetachReturnEarlyForBI(false, map[string]string{HARNESS_BI_HOST_MODE: "true"}))
	assert.True(t, ShouldDetachReturnEarlyForBI(true, map[string]string{HARNESS_BI_HOST_MODE: "true"}))
}

func TestBIStageKey(t *testing.T) {
	assert.Equal(t, "", BIStageKey(nil))
	assert.Equal(t, "", BIStageKey(map[string]string{}))
	assert.Equal(t, "stage-a", BIStageKey(map[string]string{HARNESS_BI_STAGE_KEY: "stage-a"}))
}

func TestBIHostCleanupKeyIsolatesStages(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("sleep detach test is unix-oriented")
	}
	var bi BIHostState
	cmdA := exec.Command("sleep", "30") //nolint:gosec
	cmdB := exec.Command("sleep", "30") //nolint:gosec
	require.NoError(t, cmdA.Start())
	require.NoError(t, cmdB.Start())
	bi.TrackProcessForKey("stage-a", cmdA.Process)
	bi.TrackProcessForKey("stage-b", cmdB.Process)

	bi.CleanupKey("stage-a")

	doneA := make(chan error, 1)
	go func() { doneA <- cmdA.Wait() }()
	select {
	case <-doneA:
	case <-time.After(2 * time.Second):
		t.Fatal("stage-a process was not killed by CleanupKey")
	}

	// ProcessState is nil until Wait; probe liveness so a cross-stage Kill would fail.
	require.NoError(t, cmdB.Process.Signal(syscall.Signal(0)), "stage-b must still be running")
	bi.CleanupKey("stage-b")
	doneB := make(chan error, 1)
	go func() { doneB <- cmdB.Wait() }()
	select {
	case <-doneB:
	case <-time.After(2 * time.Second):
		t.Fatal("stage-b process was not killed by CleanupKey")
	}
}

func TestBIHostCleanupClearsKeyedAndUnkeyed(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("sleep detach test is unix-oriented")
	}
	var bi BIHostState
	_, err := bi.AllocatePort()
	require.NoError(t, err)

	cmdKeyed := exec.Command("sleep", "30")   //nolint:gosec
	cmdUnkeyed := exec.Command("sleep", "30") //nolint:gosec
	require.NoError(t, cmdKeyed.Start())
	require.NoError(t, cmdUnkeyed.Start())
	bi.TrackProcessForKey("stage-a", cmdKeyed.Process)
	bi.TrackProcess(cmdUnkeyed.Process)

	bi.Cleanup()
	assert.Equal(t, 0, bi.Port())

	waitDone := func(cmd *exec.Cmd) {
		t.Helper()
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("process was not killed by Cleanup")
		}
	}
	waitDone(cmdKeyed)
	waitDone(cmdUnkeyed)
}

func TestBIHostCleanupKeyEmptyNoop(t *testing.T) {
	var bi BIHostState
	bi.CleanupKey("") // must not panic or touch state
	assert.Equal(t, 0, bi.Port())
}

func TestIsBIHostModeTrueUpper(t *testing.T) {
	assert.True(t, IsBIHostMode(map[string]string{HARNESS_BI_HOST_MODE: "TRUE"}))
}

func TestApplyStageBIHostEnvsNilState(t *testing.T) {
	env, err := ApplyStageBIHostEnvs(map[string]string{HARNESS_BI_HOST_MODE: "true"}, nil)
	require.NoError(t, err)
	assert.NotEmpty(t, env[envCacheServiceHTTPSBind])
}

func TestBIHostUntrackProcessForKey(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("sleep detach test is unix-oriented")
	}
	var bi BIHostState

	// nil process is a no-op
	bi.UntrackProcessForKey("stage-a", nil)
	bi.UntrackProcessForKey("", nil)

	cmdKeep := exec.Command("sleep", "30") //nolint:gosec
	cmdDrop := exec.Command("sleep", "30") //nolint:gosec
	cmdUnkeyedKeep := exec.Command("sleep", "30") //nolint:gosec
	cmdUnkeyedDrop := exec.Command("sleep", "30") //nolint:gosec
	require.NoError(t, cmdKeep.Start())
	require.NoError(t, cmdDrop.Start())
	require.NoError(t, cmdUnkeyedKeep.Start())
	require.NoError(t, cmdUnkeyedDrop.Start())
	t.Cleanup(func() {
		_ = cmdKeep.Process.Kill()
		_ = cmdDrop.Process.Kill()
		_ = cmdUnkeyedKeep.Process.Kill()
		_ = cmdUnkeyedDrop.Process.Kill()
		_, _ = cmdKeep.Process.Wait()
		_, _ = cmdDrop.Process.Wait()
		_, _ = cmdUnkeyedKeep.Process.Wait()
		_, _ = cmdUnkeyedDrop.Process.Wait()
	})

	bi.TrackProcessForKey("stage-a", cmdKeep.Process)
	bi.TrackProcessForKey("stage-a", cmdDrop.Process)
	bi.TrackProcess(cmdUnkeyedKeep.Process)
	bi.TrackProcess(cmdUnkeyedDrop.Process)

	// Empty key group is a no-op
	bi.UntrackProcessForKey("missing", cmdDrop.Process)

	bi.UntrackProcessForKey("stage-a", cmdDrop.Process)
	bi.UntrackProcessForKey("", cmdUnkeyedDrop.Process)

	// Wait-based liveness: Signal(0) succeeds on zombies, so unreaped killed
	// PIDs would make a Signal probe pass vacuously.
	dropDone := make(chan error, 1)
	go func() { dropDone <- cmdDrop.Wait() }()
	keepDone := make(chan error, 1)
	go func() { keepDone <- cmdKeep.Wait() }()

	bi.CleanupKey("stage-a")
	select {
	case <-dropDone:
		t.Fatal("untracked keyed PID was killed by CleanupKey")
	case <-time.After(150 * time.Millisecond):
	}
	select {
	case <-keepDone:
	case <-time.After(2 * time.Second):
		t.Fatal("remaining keyed PID was not killed")
	}

	unkeyedDropDone := make(chan error, 1)
	go func() { unkeyedDropDone <- cmdUnkeyedDrop.Wait() }()
	unkeyedKeepDone := make(chan error, 1)
	go func() { unkeyedKeepDone <- cmdUnkeyedKeep.Wait() }()

	bi.Cleanup()
	select {
	case <-unkeyedDropDone:
		t.Fatal("untracked unkeyed PID was killed by Cleanup")
	case <-time.After(150 * time.Millisecond):
	}
	select {
	case <-unkeyedKeepDone:
	case <-time.After(2 * time.Second):
		t.Fatal("remaining unkeyed PID was not killed")
	}
}

func TestBIHostUntrackProcessForKeyDeletesEmptyGroup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("sleep detach test is unix-oriented")
	}
	var bi BIHostState
	cmd := exec.Command("sleep", "30") //nolint:gosec
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})
	bi.TrackProcessForKey("solo", cmd.Process)
	bi.UntrackProcessForKey("solo", cmd.Process)

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	// Group removed — CleanupKey must be a no-op (process stays alive).
	bi.CleanupKey("solo")
	select {
	case <-done:
		t.Fatal("untracked solo PID was killed by CleanupKey")
	case <-time.After(150 * time.Millisecond):
	}
}
