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

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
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
	creates  atomic.Int64
	starts   atomic.Int64
	kills    atomic.Int64
	logs     atomic.Int64
	waits    atomic.Int64
	inspects atomic.Int64
	running  atomic.Bool

	createErr          error
	startErr           error
	killErr            error
	killContextErr     error
	ports              network.PortMap
	nilNetworkSettings bool

	// A dropped Docker connection: the first waitDrops waits fail at once and
	// the first inspectDrops inspects fail, as when the daemon socket blips.
	waitDrops    atomic.Int64
	inspectDrops atomic.Int64
	inspectErr   error // when set, every inspect fails with it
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

func (f *fakeContainerAPI) ContainerCreate(context.Context, client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
	f.creates.Add(1)
	if f.createErr != nil {
		return client.ContainerCreateResult{}, f.createErr
	}
	return client.ContainerCreateResult{ID: "step"}, nil
}

func (f *fakeContainerAPI) ContainerStart(context.Context, string, client.ContainerStartOptions) (client.ContainerStartResult, error) {
	f.starts.Add(1)
	return client.ContainerStartResult{}, f.startErr
}

func (f *fakeContainerAPI) ContainerKill(ctx context.Context, _ string, _ client.ContainerKillOptions) (client.ContainerKillResult, error) {
	f.kills.Add(1)
	f.killContextErr = ctx.Err()
	return client.ContainerKillResult{}, f.killErr
}

func (f *fakeContainerAPI) ContainerLogs(context.Context, string, client.ContainerLogsOptions) (client.ContainerLogsResult, error) {
	f.logs.Add(1)
	if f.logsErr != nil {
		return nil, f.logsErr
	}
	return io.NopCloser(strings.NewReader("")), nil
}

func (f *fakeContainerAPI) ContainerWait(ctx context.Context, _ string, _ client.ContainerWaitOptions) client.ContainerWaitResult {
	f.waits.Add(1)
	if f.waitDrops.Add(-1) >= 0 {
		failed := make(chan error, 1)
		failed <- errors.New("connection to the Docker daemon dropped")
		return client.ContainerWaitResult{Result: make(chan container.WaitResponse), Error: failed}
	}
	result := make(chan container.WaitResponse, 1)
	failed := make(chan error, 1)
	go func() { // like the real client, give up when the request's context ends
		select {
		case <-f.stopped:
			result <- container.WaitResponse{}
		case <-ctx.Done():
			failed <- ctx.Err()
		}
	}()
	return client.ContainerWaitResult{Result: result, Error: failed}
}

func (f *fakeContainerAPI) ContainerInspect(context.Context, string, client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	f.inspects.Add(1)
	if f.inspectErr != nil {
		return client.ContainerInspectResult{}, f.inspectErr
	}
	if f.inspectDrops.Add(-1) >= 0 {
		return client.ContainerInspectResult{}, errors.New("connection to the Docker daemon dropped")
	}
	var res client.ContainerInspectResult
	res.Container.State = &container.State{Running: f.running.Load()}
	if !f.nilNetworkSettings {
		res.Container.NetworkSettings = &container.NetworkSettings{Ports: f.ports}
	}
	return res, nil
}

func runDetachedContainer(t *testing.T, api *fakeContainerAPI) (exited <-chan struct{}) {
	t.Helper()
	return runDetachedContainerCtx(context.Background(), t, api)
}

func runDetachedContainerCtx(ctx context.Context, t *testing.T, api *fakeContainerAPI) (exited <-chan struct{}) {
	t.Helper()
	fastBackoff(t)
	done := make(chan struct{})
	d := &Docker{client: api}
	go func() {
		defer close(done)
		d.runDetachedContainer(ctx, "step", false, io.Discard)
	}()
	return done
}

func fastBackoff(t *testing.T) {
	t.Helper()
	min1, max1, min2, max2 := detachedWaitMinBackoff, detachedWaitMaxBackoff, waitRetryMinBackoff, waitRetryMaxBackoff
	detachedWaitMinBackoff, detachedWaitMaxBackoff = time.Millisecond, 5*time.Millisecond
	waitRetryMinBackoff, waitRetryMaxBackoff = time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() {
		detachedWaitMinBackoff, detachedWaitMaxBackoff, waitRetryMinBackoff, waitRetryMaxBackoff = min1, max1, min2, max2
	})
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

// A blip in the connection to the Docker daemon says nothing about the
// container, which is still running: keep waiting rather than report an exit.
func TestRunDetachedContainer_ADroppedDockerConnectionDoesNotEndTheStepEarly(t *testing.T) {
	api := newFakeContainerAPI(nil)
	api.waitDrops.Store(3)
	api.inspectDrops.Store(3)
	done := runDetachedContainer(t, api)

	select {
	case <-done:
		t.Fatal("reported the end after a transient Docker error while the container was still running")
	case <-time.After(150 * time.Millisecond):
	}
	require.GreaterOrEqual(t, api.inspects.Load(), int64(3), "it kept retrying through the outage")
	api.stop()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("never noticed the container stopped once Docker recovered")
	}
}

func TestRunDetachedContainer_StopsRetryingWhenTheContextEnds(t *testing.T) {
	api := newFakeContainerAPI(nil)
	api.inspectErr = errors.New("daemon unreachable")
	ctx, cancel := context.WithCancel(context.Background())
	done := runDetachedContainerCtx(ctx, t, api)
	time.Sleep(30 * time.Millisecond)

	cancel()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("kept retrying after the pipeline was canceled")
	}
}

func TestRunDetachedContainer_AContainerDockerNoLongerKnowsHasStopped(t *testing.T) {
	api := newFakeContainerAPI(nil)
	api.waitDrops.Store(1 << 20)          // Docker rejects waits on a removed container at once...
	api.inspectErr = cerrdefs.ErrNotFound // ...and has no record of it either (e.g. destroy removed it)

	select {
	case <-runDetachedContainer(t, api):
	case <-time.After(5 * time.Second):
		t.Fatal("kept waiting for a container that no longer exists")
	}
}

func TestNextDetachedWaitBackoff_DoublesUpToTheCap(t *testing.T) {
	assert.Equal(t, 2*time.Second, nextWaitBackoff(time.Second, 30*time.Second))
	assert.Equal(t, 30*time.Second, nextWaitBackoff(20*time.Second, 30*time.Second))
	assert.Equal(t, 30*time.Second, nextWaitBackoff(30*time.Second, 30*time.Second))
}

// If only the wait fails while Docker still says the container is running,
// retrying immediately would hammer the daemon with wait and inspect calls.
func TestRunDetachedContainer_AFailingWaitOnARunningContainerIsRetriedWithBackoff(t *testing.T) {
	api := newFakeContainerAPI(nil)
	api.waitDrops.Store(1 << 20) // every wait fails at once; inspect keeps succeeding and says "running"
	done := runDetachedContainer(t, api)

	time.Sleep(200 * time.Millisecond)

	// With waits spaced by backoff (1ms doubling to a 5ms cap) a 200ms window
	// holds at most a few dozen; the unthrottled loop makes hundreds or more.
	assert.Less(t, api.waits.Load(), int64(100), "wait calls must be spaced by backoff")
	select {
	case <-done:
		t.Fatal("reported the end while the container was still running")
	default:
	}
	api.waitDrops.Store(0)
	api.stop()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("never noticed the container stopped once waiting worked again")
	}
}

func TestWaitRetry_StopsWaitingBetweenAttemptsWhenTheContextEnds(t *testing.T) {
	fastBackoff(t)
	waitRetryMinBackoff, waitRetryMaxBackoff = time.Hour, time.Hour // would block for an hour if not context-aware
	api := newFakeContainerAPI(nil)
	api.waitDrops.Store(1 << 20)
	ctx, cancel := context.WithCancel(context.Background())
	d := &Docker{client: api}
	done := make(chan struct{})
	go func() { defer close(done); _, _ = d.waitRetry(ctx, "step") }()
	require.Eventually(t, func() bool { return api.waits.Load() >= 1 }, 5*time.Second, time.Millisecond)

	cancel()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("waitRetry kept sleeping after the context ended")
	}
}
