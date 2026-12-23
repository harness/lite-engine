// Copyright 2026 Harness Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package docker

import (
	"context"
	"errors"
	"io"
	"net/netip"
	"testing"
	"time"

	"github.com/harness/lite-engine/engine/spec"
	"github.com/moby/moby/api/types/network"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func detachedDockerStep() *spec.Step {
	return &spec.Step{ID: "step", Name: "cache", Image: "example/cache", Detach: true, Pull: spec.PullNever}
}

func TestDockerRunDetachedStartupInspectStartsAndInspectsBeforeReturning(t *testing.T) {
	api := newFakeContainerAPI(nil)
	port := network.MustParsePort("8082/tcp")
	api.ports = network.PortMap{
		port: {{HostIP: netip.MustParseAddr("0.0.0.0"), HostPort: "32768"}, {HostIP: netip.MustParseAddr("::"), HostPort: "32768"}},
	}
	d := New(api, Opts{})
	exited := make(chan struct{})
	var inspected network.PortMap
	ctx := WithDetachedExit(context.Background(), func() { close(exited) })
	ctx = WithDetachedStartupInspect(ctx, func(ports network.PortMap) error {
		inspected = ports
		return nil
	})

	state, err := d.Run(ctx, &spec.PipelineConfig{}, detachedDockerStep(), io.Discard, false, false)

	require.NoError(t, err)
	require.NotNil(t, state)
	assert.False(t, state.Exited)
	assert.Equal(t, int64(1), api.creates.Load())
	assert.Equal(t, int64(1), api.starts.Load(), "the follower must not start the container a second time")
	assert.Equal(t, int64(1), api.inspects.Load(), "startup inspection is synchronous")
	assert.Equal(t, api.ports, inspected)
	assert.Zero(t, api.kills.Load())

	require.Eventually(t, func() bool { return api.logs.Load() == 1 && api.waits.Load() == 1 },
		5*time.Second, time.Millisecond, "exactly one asynchronous follower should stream logs and wait")
	assert.Equal(t, int64(1), api.starts.Load())
	select {
	case <-exited:
		t.Fatal("detached exit was reported while the container was running")
	default:
	}

	api.stop()
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Fatal("asynchronous follower did not report container exit")
	}
	assert.Equal(t, int64(1), api.starts.Load())
	assert.Equal(t, int64(1), api.logs.Load())
}

func TestDockerRunDetachedStartupRetriesTransientInspection(t *testing.T) {
	api := newFakeContainerAPI(nil)
	api.inspectDrops.Store(2)
	port := network.MustParsePort("8082/tcp")
	api.ports = network.PortMap{port: {{HostPort: "32768"}}}
	d := New(api, Opts{})
	exited := make(chan struct{})
	ctx := WithDetachedExit(context.Background(), func() { close(exited) })
	ctx = WithDetachedStartupInspect(ctx, func(ports network.PortMap) error {
		assert.Equal(t, api.ports, ports)
		return nil
	})

	state, err := d.Run(ctx, &spec.PipelineConfig{}, detachedDockerStep(), io.Discard, false, false)

	require.NoError(t, err)
	assert.False(t, state.Exited)
	assert.Equal(t, int64(3), api.inspects.Load())
	assert.Zero(t, api.kills.Load())
	assert.Equal(t, int64(1), api.starts.Load())
	api.stop()
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Fatal("asynchronous follower did not report container exit")
	}
}

func TestInspectDetachedStartupRetriesTransientPortResolution(t *testing.T) {
	api := newFakeContainerAPI(nil)
	d := New(api, Opts{})
	attempts := 0

	err := d.inspectDetachedStartup(context.Background(), "step", func(network.PortMap) error {
		attempts++
		if attempts < 2 {
			return errors.New("published port is not visible yet")
		}
		return nil
	})

	require.NoError(t, err)
	assert.Equal(t, 2, attempts)
	assert.Equal(t, int64(2), api.inspects.Load())
}

func TestDockerRunDetachedStartupFailureUsesIndependentCleanupContext(t *testing.T) {
	api := newFakeContainerAPI(nil)
	d := New(api, Opts{})
	ctx, cancel := context.WithCancel(context.Background())
	ctx = WithDetachedExit(ctx, func() {})
	ctx = WithDetachedStartupInspect(ctx, func(network.PortMap) error {
		cancel()
		return errors.New("startup context expired")
	})

	state, err := d.Run(ctx, &spec.PipelineConfig{}, detachedDockerStep(), io.Discard, false, false)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "startup context expired")
	assert.Nil(t, state)
	assert.Equal(t, int64(1), api.inspects.Load(), "a canceled startup must not be retried")
	assert.Equal(t, int64(1), api.kills.Load())
	assert.NoError(t, api.killContextErr, "Docker cleanup must not inherit startup cancellation")
}

func TestDockerRunDetachedWithoutStartupInspectKeepsLegacyHandoff(t *testing.T) {
	api := newFakeContainerAPI(nil)
	d := New(api, Opts{})
	exited := make(chan struct{})
	ctx := WithDetachedExit(context.Background(), func() { close(exited) })

	state, err := d.Run(ctx, &spec.PipelineConfig{}, detachedDockerStep(), io.Discard, false, false)

	require.NoError(t, err)
	assert.False(t, state.Exited)
	assert.Zero(t, api.inspects.Load(), "legacy detached startup does not synchronously inspect")
	require.Eventually(t, func() bool { return api.starts.Load() == 1 && api.logs.Load() == 1 && api.waits.Load() == 1 },
		5*time.Second, time.Millisecond)
	assert.Zero(t, api.inspects.Load(), "inspection happens only after the container stops")
	api.stop()
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Fatal("legacy detached follower did not finish")
	}
}

func TestDockerRunDetachedStartupInspectFailureKillsWithoutFollower(t *testing.T) {
	callbackErr := errors.New("published port missing")
	for _, tc := range []struct {
		name               string
		inspectErr         error
		killErr            error
		nilNetworkSettings bool
		wantError          string
	}{
		{name: "inspect error", inspectErr: errors.New("daemon inspect failed"), wantError: "daemon inspect failed"},
		{name: "callback error", wantError: "published port missing"},
		{name: "nil network settings", nilNetworkSettings: true, wantError: "has no network settings"},
		{name: "kill failure does not mask inspection failure", inspectErr: errors.New("inspect unavailable"),
			killErr: errors.New("kill unavailable"), wantError: "inspect unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := newFakeContainerAPI(nil)
			api.inspectErr = tc.inspectErr
			api.killErr = tc.killErr
			api.nilNetworkSettings = tc.nilNetworkSettings
			d := New(api, Opts{})
			exited := make(chan struct{})
			ctx := WithDetachedExit(context.Background(), func() { close(exited) })
			ctx = WithDetachedStartupInspect(ctx, func(network.PortMap) error { return callbackErr })

			state, err := d.Run(ctx, &spec.PipelineConfig{}, detachedDockerStep(), io.Discard, false, false)

			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantError)
			assert.Nil(t, state)
			assert.Equal(t, int64(1), api.starts.Load())
			assert.Equal(t, int64(1), api.kills.Load(), "the started container must release its dynamic port")
			assert.Zero(t, api.logs.Load(), "a failed startup must not hand off to a follower")
			assert.Zero(t, api.waits.Load())
			select {
			case <-exited:
				t.Fatal("a container that was not handed off must not report a detached exit")
			default:
			}
		})
	}
}
