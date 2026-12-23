// Copyright 2026 Harness Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package runtime

import (
	"context"
	"errors"
	"io"
	"net/netip"
	"os"
	"sync/atomic"
	"testing"

	drone "github.com/drone/runner-go/pipeline/runtime"
	"github.com/harness/lite-engine/api"
	"github.com/harness/lite-engine/engine/docker"
	"github.com/harness/lite-engine/engine/spec"
	"github.com/harness/lite-engine/pipeline"
	"github.com/moby/moby/api/types/network"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	detachedStartupTestCacheID              = "cache"
	detachedStartupTestImage                = "example/cache"
	detachedStartupTestContainerPort        = "8082/tcp"
	detachedStartupTestPortDeclaration      = "docker-port:8082/tcp"
	detachedStartupTestPortKey              = "PORT"
	detachedStartupTestSource               = "SOURCE"
	detachedStartupTestInvalidHostPortError = "invalid published host port"
)

type detachedTestWriter struct {
	closed atomic.Int64
}

func (*detachedTestWriter) Write(p []byte) (int, error) { return len(p), nil }
func (*detachedTestWriter) Open() error                 { return nil }
func (*detachedTestWriter) Start()                      {}
func (w *detachedTestWriter) Close() error {
	w.closed.Add(1)
	return nil
}
func (*detachedTestWriter) Error() error { return nil }

func TestPrepareDetachedStartupOutputsPartitionsWithoutMutatingRequest(t *testing.T) {
	ordinary := &api.OutputV2{Key: "ORDINARY", Value: detachedStartupTestSource, Type: api.OutputTypeString}
	startup := &api.OutputV2{Key: "HARNESS_BUILD_CACHE_PORT", Value: "docker-port:8082", Type: api.OutputTypeString}
	request := &api.StartStepRequest{
		Detach:       true,
		Image:        detachedStartupTestImage,
		PortBindings: map[string]string{"0": detachedStartupTestContainerPort},
		Outputs:      []*api.OutputV2{ordinary, startup},
	}

	ctx, prepared, resolve, err := prepareDetachedStartupOutputs(context.Background(), request)

	require.NoError(t, err)
	require.NotNil(t, resolve)
	assert.NotSame(t, request, prepared)
	assert.Equal(t, []*api.OutputV2{ordinary}, prepared.Outputs)
	assert.Equal(t, []*api.OutputV2{ordinary, startup}, request.Outputs, "the original request and declarations stay unchanged")
	assert.Equal(t, "docker-port:8082", startup.Value)
	assert.Empty(t, resolve(), "no output is available before Docker inspection")
	onInspect := docker.DetachedStartupInspect(ctx)
	require.NotNil(t, onInspect)
	port := network.MustParsePort(detachedStartupTestContainerPort)
	require.NoError(t, onInspect(network.PortMap{
		port: {{HostIP: netip.MustParseAddr("0.0.0.0"), HostPort: "32768"}, {HostIP: netip.MustParseAddr("::"), HostPort: "32768"}},
	}))

	outputs := resolve()
	require.Len(t, outputs, 1)
	assert.Equal(t, "HARNESS_BUILD_CACHE_PORT", outputs[0].Key)
	assert.Equal(t, "32768", outputs[0].Value)
	assert.Equal(t, api.OutputTypeString, outputs[0].Type)
	assert.NotSame(t, startup, outputs[0])
	assert.Equal(t, "docker-port:8082", startup.Value)
	outputs[0] = nil
	assert.NotNil(t, resolve()[0], "callers cannot mutate the stored result slice")
}

func TestPrepareDetachedStartupOutputsOptsOut(t *testing.T) {
	startupOutput := func() *api.OutputV2 {
		return &api.OutputV2{Key: detachedStartupTestPortKey, Value: detachedStartupTestPortDeclaration, Type: api.OutputTypeString}
	}
	for _, tc := range []struct {
		name       string
		mutate     func(*api.StartStepRequest)
		wantOutput string
	}{
		{name: "non detached", mutate: func(r *api.StartStepRequest) { r.Detach = false }},
		{name: "host process", mutate: func(r *api.StartStepRequest) { r.Image = "" }},
		{name: "drone logging", mutate: func(r *api.StartStepRequest) { r.LogDrone = true }},
		{name: "no outputs", mutate: func(r *api.StartStepRequest) { r.Outputs = nil }},
		{name: "ordinary output", mutate: func(r *api.StartStepRequest) {
			r.Outputs[0].Value = "SOURCE_ENV"
		}, wantOutput: "SOURCE_ENV"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := &api.StartStepRequest{
				Detach:       true,
				Image:        detachedStartupTestImage,
				PortBindings: map[string]string{"0": detachedStartupTestContainerPort},
				Outputs:      []*api.OutputV2{startupOutput()},
			}
			tc.mutate(request)
			originalValue := detachedStartupTestPortDeclaration
			if tc.wantOutput != "" {
				originalValue = tc.wantOutput
			}
			if len(request.Outputs) > 0 {
				originalValue = request.Outputs[0].Value
			}

			ctx, prepared, resolve, err := prepareDetachedStartupOutputs(context.Background(), request)

			require.NoError(t, err)
			assert.Nil(t, resolve)
			assert.Same(t, request, prepared)
			assert.Nil(t, docker.DetachedStartupInspect(ctx))
			if len(request.Outputs) > 0 {
				assert.Equal(t, originalValue, request.Outputs[0].Value)
			}
		})
	}
}

func TestPrepareDetachedStartupOutputsRejectsInvalidReservedDeclarations(t *testing.T) {
	for _, tc := range []struct {
		name         string
		value        string
		portBindings map[string]string
		wantError    string
	}{
		{name: "malformed declaration", value: "docker-port:not-a-port",
			portBindings: map[string]string{"0": detachedStartupTestContainerPort}, wantError: "invalid reserved Docker port output"},
		{name: "port without dynamic binding", value: "docker-port:9090/tcp",
			portBindings: map[string]string{"0": detachedStartupTestContainerPort}, wantError: "does not match a dynamically published container port"},
		{name: "static host binding", value: detachedStartupTestPortDeclaration,
			portBindings: map[string]string{"18082": detachedStartupTestContainerPort}, wantError: "does not match a dynamically published container port"},
		{name: "malformed binding", value: detachedStartupTestPortDeclaration,
			portBindings: map[string]string{"0": "not-a-port"}, wantError: "does not match a dynamically published container port"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := &api.StartStepRequest{
				Detach: true, Image: detachedStartupTestImage, PortBindings: tc.portBindings,
				Outputs: []*api.OutputV2{{Key: detachedStartupTestPortKey, Value: tc.value}},
			}

			ctx, prepared, resolve, err := prepareDetachedStartupOutputs(context.Background(), request)

			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantError)
			assert.Same(t, request, prepared)
			assert.Nil(t, resolve)
			assert.Nil(t, docker.DetachedStartupInspect(ctx))
			assert.Equal(t, tc.value, request.Outputs[0].Value)
		})
	}
}

func TestPrepareDetachedStartupOutputsAcceptsEmptyDynamicHostPort(t *testing.T) {
	request := &api.StartStepRequest{
		Detach: true, Image: detachedStartupTestImage, PortBindings: map[string]string{"": detachedStartupTestContainerPort},
		Outputs: []*api.OutputV2{{Key: detachedStartupTestPortKey, Value: detachedStartupTestPortDeclaration}},
	}
	_, prepared, resolve, err := prepareDetachedStartupOutputs(context.Background(), request)
	require.NoError(t, err)
	assert.NotNil(t, resolve)
	assert.Empty(t, prepared.Outputs)
}

func TestResolvePublishedHostPortValidation(t *testing.T) {
	port := network.MustParsePort(detachedStartupTestContainerPort)
	for _, tc := range []struct {
		name     string
		bindings []network.PortBinding
		want     string
		wantErr  string
	}{
		{name: "missing", wantErr: "no published host port"},
		{name: "empty", bindings: []network.PortBinding{{HostPort: ""}}, wantErr: detachedStartupTestInvalidHostPortError},
		{name: "zero", bindings: []network.PortBinding{{HostPort: "0"}}, wantErr: detachedStartupTestInvalidHostPortError},
		{name: "negative", bindings: []network.PortBinding{{HostPort: "-1"}}, wantErr: detachedStartupTestInvalidHostPortError},
		{name: "too large", bindings: []network.PortBinding{{HostPort: "65536"}}, wantErr: detachedStartupTestInvalidHostPortError},
		{name: "not numeric", bindings: []network.PortBinding{{HostPort: "abc"}}, wantErr: detachedStartupTestInvalidHostPortError},
		{name: "ambiguous", bindings: []network.PortBinding{{HostPort: "32768"}, {HostPort: "32769"}},
			wantErr: "ambiguous published host ports"},
		{name: "ipv4 and ipv6 agree", bindings: []network.PortBinding{
			{HostIP: netip.MustParseAddr("0.0.0.0"), HostPort: "32768"}, {HostIP: netip.MustParseAddr("::"), HostPort: "32768"}}, want: "32768"},
		{name: "maximum", bindings: []network.PortBinding{{HostPort: "65535"}}, want: "65535"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolvePublishedHostPort(port, tc.bindings)
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				assert.Empty(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestExecuteStepHelperDetachedStartupOutputReachesVMResponse(t *testing.T) {
	workDir := t.TempDir()
	t.Setenv("HARNESS_WORKDIR", workDir)
	require.NoError(t, os.MkdirAll(pipeline.GetSharedVolPath(), 0o700))
	request := &api.StartStepRequest{
		ID: detachedStartupTestCacheID, Kind: api.Run, Detach: true, Image: detachedStartupTestImage, Envs: map[string]string{},
		PortBindings: map[string]string{"0": detachedStartupTestContainerPort},
		Outputs:      []*api.OutputV2{{Key: "HARNESS_BUILD_CACHE_PORT", Value: detachedStartupTestPortDeclaration, Type: api.OutputTypeString}},
	}
	writer := &detachedTestWriter{}
	run := func(ctx context.Context, _ *spec.Step, _ io.Writer, _, _ bool) (*drone.State, error) {
		onInspect := docker.DetachedStartupInspect(ctx)
		require.NotNil(t, onInspect)
		port := network.MustParsePort(detachedStartupTestContainerPort)
		require.NoError(t, onInspect(network.PortMap{port: {{HostPort: "32768"}}}))
		return &drone.State{Exited: false}, nil
	}

	// Only state and startup outputs are relevant to this assertion path.
	//nolint:dogsled
	state, _, _, _, outputs, _, _, err := executeStepHelper(
		context.Background(), request, run, writer, newTestTiConfig(), false, false,
	)

	require.NoError(t, err, "the reserved startup output must bypass shell output-command validation")
	require.NotNil(t, state)
	assert.False(t, state.Exited)
	require.Len(t, outputs, 1)
	assert.Equal(t, "HARNESS_BUILD_CACHE_PORT", outputs[0].Key)
	assert.Equal(t, "32768", outputs[0].Value)
	assert.Len(t, request.Outputs, 1)
	assert.Equal(t, detachedStartupTestPortDeclaration, request.Outputs[0].Value)
	assert.Zero(t, writer.closed.Load(), "the detached follower owns log closure after a successful handoff")

	poll := convertStatus(StepStatus{Status: Complete, State: state, OutputV2: outputs})
	response := convertPollResponse(poll, nil)
	assert.Equal(t, api.Success, response.CommandExecutionStatus)
	require.Len(t, response.Outputs, 1)
	assert.Equal(t, "HARNESS_BUILD_CACHE_PORT", response.Outputs[0].Key)
	assert.Equal(t, "32768", response.Outputs[0].Value)
}

func TestExecuteStepHelperRejectsMalformedDetachedStartupDeclaration(t *testing.T) {
	workDir := t.TempDir()
	t.Setenv("HARNESS_WORKDIR", workDir)
	require.NoError(t, os.MkdirAll(pipeline.GetSharedVolPath(), 0o700))
	request := &api.StartStepRequest{
		ID: detachedStartupTestCacheID, Kind: api.Run, Detach: true, Image: detachedStartupTestImage, Envs: map[string]string{},
		PortBindings: map[string]string{"0": detachedStartupTestContainerPort},
		Outputs:      []*api.OutputV2{{Key: detachedStartupTestPortKey, Value: "docker-port:not-a-port"}},
	}
	writer := &detachedTestWriter{}
	run := func(context.Context, *spec.Step, io.Writer, bool, bool) (*drone.State, error) {
		t.Fatal("Docker must not run for an invalid startup declaration")
		return nil, nil
	}

	// Only state and startup outputs are relevant to this assertion path.
	//nolint:dogsled
	state, _, _, _, outputs, _, _, err := executeStepHelper(
		context.Background(), request, run, writer, newTestTiConfig(), false, false,
	)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid reserved Docker port output")
	assert.Nil(t, state)
	assert.Empty(t, outputs)
	assert.Equal(t, int64(1), writer.closed.Load())
}

func TestExecuteStepHelperDetachedStartupFailureClosesLogsAndFinishesTracking(t *testing.T) {
	workDir := t.TempDir()
	t.Setenv("HARNESS_WORKDIR", workDir)
	require.NoError(t, os.MkdirAll(pipeline.GetSharedVolPath(), 0o700))
	request := &api.StartStepRequest{
		ID: detachedStartupTestCacheID, Kind: api.Run, Detach: true, Image: detachedStartupTestImage, Envs: map[string]string{},
		PortBindings: map[string]string{"0": detachedStartupTestContainerPort},
		Outputs:      []*api.OutputV2{{Key: detachedStartupTestPortKey, Value: detachedStartupTestPortDeclaration}},
	}
	writer := &detachedTestWriter{}
	spy := &stepSpy{}
	run := trackedRunFunc(func(ctx context.Context, _ *spec.Step, _ io.Writer, _, _ bool) (*drone.State, error) {
		onInspect := docker.DetachedStartupInspect(ctx)
		require.NotNil(t, onInspect)
		if err := onInspect(network.PortMap{}); err != nil {
			return nil, err
		}
		return nil, errors.New("inspection unexpectedly succeeded")
	}, spy)

	// Only state and startup outputs are relevant to this assertion path.
	//nolint:dogsled
	state, _, _, _, outputs, _, _, err := executeStepHelper(
		context.Background(), request, run, writer, newTestTiConfig(), false, false,
	)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "no published host port")
	assert.Nil(t, state)
	assert.Empty(t, outputs)
	assert.Equal(t, int64(1), writer.closed.Load(), "failure has no follower, so the executor must close logs")
	assert.Equal(t, int64(1), spy.started.Load())
	assert.Equal(t, int64(1), spy.finished.Load(), "failed startup must not leak detached telemetry")
}
