// Copyright 2026 Harness Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package docker

import (
	"context"
	"io"
	"time"

	"github.com/harness/lite-engine/internal/safego"
	"github.com/harness/lite-engine/logstream"
	"github.com/moby/moby/api/types/network"
)

// Backoff between attempts to learn a detached container's state while Docker
// is unreachable. They are variables so tests need not wait in real time.
var (
	detachedWaitMinBackoff = time.Second
	detachedWaitMaxBackoff = 30 * time.Second
)

// Backoff between rounds of waitRetry when Docker's wait returned but the
// container is still running (the wait itself failed), so a daemon that keeps
// failing waits is not hammered with wait and inspect calls.
var (
	waitRetryMinBackoff = 100 * time.Millisecond
	waitRetryMaxBackoff = 5 * time.Second
)

// nextWaitBackoff doubles current, up to limit.
func nextWaitBackoff(current, limit time.Duration) time.Duration {
	if next := current * 2; next < limit { //nolint:mnd
		return next
	}
	return limit
}

type detachedExitKey struct{}

// WithDetachedExit returns a context that asks Docker.Run to call onExit once
// a detached container it launched has exited. Run itself returns as soon as
// the container is launched, so this is the only way for a caller to learn
// when it stopped. onExit is not called if Run fails before launching, and it
// may run on another goroutine.
func WithDetachedExit(ctx context.Context, onExit func()) context.Context {
	return context.WithValue(ctx, detachedExitKey{}, onExit)
}

// DetachedExit returns the callback registered with WithDetachedExit, or nil.
func DetachedExit(ctx context.Context) func() {
	onExit, _ := ctx.Value(detachedExitKey{}).(func())
	return onExit
}

type detachedStartupInspectKey struct{}

// WithDetachedStartupInspect requests synchronous startup inspection for an
// opted-in detached container. Docker.Run invokes onInspect after a successful
// container start and before returning. Logs and waiting still run in the
// background. A nil callback preserves the existing detached startup behavior.
func WithDetachedStartupInspect(ctx context.Context, onInspect func(network.PortMap) error) context.Context {
	return context.WithValue(ctx, detachedStartupInspectKey{}, onInspect)
}

// DetachedStartupInspect returns the startup inspection callback, or nil when
// the detached step did not opt in.
func DetachedStartupInspect(ctx context.Context) func(network.PortMap) error {
	onInspect, _ := ctx.Value(detachedStartupInspectKey{}).(func(network.PortMap) error)
	return onInspect
}

// runDetached runs the container in the background and returns at once.
//
// The container outlives the request that started it, so it runs on a context
// that is not canceled with ctx but keeps ctx's deadline. When it ends the log
// stream is closed and then, even if the run panicked, onExit is called.
func runDetached(ctx context.Context, output io.Writer, onExit func(), run func(ctx context.Context)) {
	safego.WithContext(ctx, "detached_container", func(ctx context.Context) {
		if onExit != nil {
			defer onExit()
		}
		runCtx := context.Background()
		if deadline, ok := ctx.Deadline(); ok {
			var cancel context.CancelFunc
			runCtx, cancel = context.WithTimeout(runCtx, time.Until(deadline))
			defer cancel()
		}
		run(runCtx)
		if wr, ok := output.(logstream.Writer); ok {
			wr.Close() //nolint:errcheck
		}
	})
}
