// Copyright 2026 Harness Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package runtime

import (
	"context"
	"io"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/harness/lite-engine/api"
	"github.com/harness/lite-engine/engine"
	"github.com/harness/lite-engine/engine/docker"
	"github.com/harness/lite-engine/engine/spec"
	"github.com/harness/lite-engine/pipeline"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	dockerclient "github.com/moby/moby/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type integrationDockerClient struct {
	dockerclient.APIClient
	stopped chan struct{}
	running atomic.Bool
	starts  atomic.Int64

	createOptions dockerclient.ContainerCreateOptions
}

func newIntegrationDockerClient() *integrationDockerClient {
	client := &integrationDockerClient{stopped: make(chan struct{})}
	client.running.Store(true)
	return client
}

func (c *integrationDockerClient) ContainerCreate(
	_ context.Context, options dockerclient.ContainerCreateOptions,
) (dockerclient.ContainerCreateResult, error) {
	c.createOptions = options
	return dockerclient.ContainerCreateResult{ID: detachedStartupTestCacheID}, nil
}

func (c *integrationDockerClient) ContainerStart(
	context.Context, string, dockerclient.ContainerStartOptions,
) (dockerclient.ContainerStartResult, error) {
	c.starts.Add(1)
	return dockerclient.ContainerStartResult{}, nil
}

func (c *integrationDockerClient) ContainerInspect(
	context.Context, string, dockerclient.ContainerInspectOptions,
) (dockerclient.ContainerInspectResult, error) {
	var result dockerclient.ContainerInspectResult
	result.Container.State = &container.State{Running: c.running.Load()}
	result.Container.NetworkSettings = &container.NetworkSettings{Ports: network.PortMap{
		network.MustParsePort(detachedStartupTestContainerPort): {{HostPort: "32768"}},
	}}
	return result, nil
}

func (c *integrationDockerClient) ContainerLogs(
	context.Context, string, dockerclient.ContainerLogsOptions,
) (dockerclient.ContainerLogsResult, error) {
	return io.NopCloser(strings.NewReader("")), nil
}

func (c *integrationDockerClient) ContainerWait(
	ctx context.Context, _ string, _ dockerclient.ContainerWaitOptions,
) dockerclient.ContainerWaitResult {
	result := make(chan container.WaitResponse, 1)
	failed := make(chan error, 1)
	go func() {
		select {
		case <-c.stopped:
			result <- container.WaitResponse{}
		case <-ctx.Done():
			failed <- ctx.Err()
		}
	}()
	return dockerclient.ContainerWaitResult{Result: result, Error: failed}
}

func TestDetachedDockerPortOutputEndToEnd(t *testing.T) {
	workDir := t.TempDir()
	t.Setenv("HARNESS_WORKDIR", workDir)
	require.NoError(t, os.MkdirAll(pipeline.GetSharedVolPath(), 0o700))
	client := newIntegrationDockerClient()
	eng, err := engine.NewEnv(docker.Opts{DockerClient: client})
	require.NoError(t, err)
	request := &api.StartStepRequest{
		ID: detachedStartupTestCacheID, Kind: api.Run, Detach: true, Image: detachedStartupTestImage, Envs: map[string]string{},
		Pull: spec.PullNever, PortBindings: map[string]string{"0": detachedStartupTestContainerPort},
		Outputs: []*api.OutputV2{{Key: "HARNESS_BUILD_CACHE_PORT", Value: detachedStartupTestPortDeclaration, Type: api.OutputTypeString}},
	}
	writer := &detachedTestWriter{}

	// Only state and startup outputs are relevant to this assertion path.
	//nolint:dogsled
	state, _, _, _, outputs, _, _, err := executeStepHelper(
		context.Background(), request, eng.Run, writer, newTestTiConfig(), false, false,
	)

	require.NoError(t, err)
	require.NotNil(t, state)
	assert.False(t, state.Exited)
	assert.Equal(t, int64(1), client.starts.Load())
	port := network.MustParsePort(detachedStartupTestContainerPort)
	require.Len(t, client.createOptions.HostConfig.PortBindings[port], 1)
	assert.Equal(t, "0", client.createOptions.HostConfig.PortBindings[port][0].HostPort)
	assert.Contains(t, client.createOptions.Config.ExposedPorts, port)
	require.Len(t, outputs, 1)
	assert.Equal(t, "HARNESS_BUILD_CACHE_PORT", outputs[0].Key)
	assert.Equal(t, "32768", outputs[0].Value)
	assert.Zero(t, writer.closed.Load(), "the follower remains responsible for logs while the proxy runs")

	response := convertPollResponse(convertStatus(StepStatus{Status: Complete, State: state, OutputV2: outputs}), nil)
	assert.Equal(t, api.Success, response.CommandExecutionStatus)
	require.Len(t, response.Outputs, 1)
	assert.Equal(t, "HARNESS_BUILD_CACHE_PORT", response.Outputs[0].Key)
	assert.Equal(t, "32768", response.Outputs[0].Value)

	client.running.Store(false)
	close(client.stopped)
	require.Eventually(t, func() bool { return writer.closed.Load() == 1 }, 5*time.Second, time.Millisecond)
}
