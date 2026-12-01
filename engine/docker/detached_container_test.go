// Copyright 2026 Harness Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package docker

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeContainerAPI is the slice of the Docker API a detached container uses.
// The embedded interface is nil: any other call fails the test loudly.
type fakeContainerAPI struct {
	client.APIClient

	logsErr  error
	stopped  chan struct{} // closed when the "container" stops
	waits    atomic.Int64
	inspects atomic.Int64
	running  atomic.Bool
}

func newFakeContainerAPI(logsErr error) *fakeContainerAPI {
	f := &fakeContainerAPI{logsErr: logsErr, stopped: make(chan struct{})}
	f.running.Store(true)
	return f
}

func (f *fakeContainerAPI) stop() {
	f.running.Store(false)
	close(f.stopped)
}

func (f *fakeContainerAPI) ContainerStart(context.Context, string, client.ContainerStartOptions) (client.ContainerStartResult, error) {
	return client.ContainerStartResult{}, nil
}

func (f *fakeContainerAPI) ContainerLogs(context.Context, string, client.ContainerLogsOptions) (client.ContainerLogsResult, error) {
	if f.logsErr != nil {
		return nil, f.logsErr
	}
	return io.NopCloser(strings.NewReader("")), nil
}

func (f *fakeContainerAPI) ContainerWait(_ context.Context, _ string, _ client.ContainerWaitOptions) client.ContainerWaitResult {
	f.waits.Add(1)
	result := make(chan container.WaitResponse, 1)
	go func() { <-f.stopped; result <- container.WaitResponse{} }()
	return client.ContainerWaitResult{Result: result, Error: make(chan error)}
}

func (f *fakeContainerAPI) ContainerInspect(context.Context, string, client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	f.inspects.Add(1)
	var res client.ContainerInspectResult
	res.Container.State = &container.State{Running: f.running.Load()}
	return res, nil
}

func runDetachedContainer(t *testing.T, api *fakeContainerAPI) (exited <-chan struct{}) {
	t.Helper()
	done := make(chan struct{})
	d := &Docker{client: api}
	go func() {
		defer close(done)
		d.runDetachedContainer(context.Background(), "step", false, io.Discard)
	}()
	return done
}

func TestRunDetachedContainer_HealthyContainerEndsWhenDockerSaysItStopped(t *testing.T) {
	api := newFakeContainerAPI(nil)
	done := runDetachedContainer(t, api)

	select {
	case <-done:
		t.Fatal("returned while the container was still running")
	case <-time.After(50 * time.Millisecond):
	}
	api.stop()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("never noticed the container stopped")
	}
}

// If the log stream cannot be attached the container is still running, so the
// step must still be considered alive until Docker confirms it stopped.
func TestRunDetachedContainer_FailureToAttachLogsDoesNotEndTheStepEarly(t *testing.T) {
	api := newFakeContainerAPI(errors.New("logs: connection reset"))
	done := runDetachedContainer(t, api)

	select {
	case <-done:
		t.Fatal("reported the end while the container was still running")
	case <-time.After(100 * time.Millisecond):
	}
	require.Eventually(t, func() bool { return api.waits.Load() >= 1 }, 5*time.Second, time.Millisecond,
		"must wait on the container even though logs failed")
	api.stop()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("never noticed the container stopped")
	}
	assert.GreaterOrEqual(t, api.inspects.Load(), int64(1))
}
