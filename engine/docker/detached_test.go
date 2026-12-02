// Copyright 2026 Harness Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package docker

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// orderedWriter is a logstream.Writer that records when it is closed.
type orderedWriter struct {
	events *eventLog
}

func (w *orderedWriter) Write(p []byte) (int, error) { return len(p), nil }
func (w *orderedWriter) Close() error                { w.events.add("closed"); return nil }
func (*orderedWriter) Open() error                   { return nil }
func (*orderedWriter) Start()                        {}
func (*orderedWriter) Error() error                  { return nil }

type eventLog struct {
	mu     sync.Mutex
	events []string
}

func (l *eventLog) add(e string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, e)
}

func (l *eventLog) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.events...)
}

func TestDetachedExit_RoundTripsThroughTheContext(t *testing.T) {
	var called atomic.Bool
	ctx := WithDetachedExit(context.Background(), func() { called.Store(true) })

	fn := DetachedExit(ctx)

	require.NotNil(t, fn)
	fn()
	assert.True(t, called.Load())
}

func TestDetachedExit_IsNilWhenNobodyAsked(t *testing.T) {
	assert.Nil(t, DetachedExit(context.Background()))
}

func TestRunDetached_ReturnsImmediatelyAndReportsExitOnlyAfterTheContainerEnds(t *testing.T) {
	events := &eventLog{}
	release := make(chan struct{})
	exited := make(chan struct{})

	runDetached(context.Background(), &orderedWriter{events: events},
		func() { events.add("exit-reported"); close(exited) },
		func(context.Context) { <-release; events.add("container-ended") })

	// runDetached has returned while the container is still running.
	assert.Empty(t, events.snapshot(), "nothing has happened yet")
	close(release)
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Fatal("exit was never reported")
	}
	assert.Equal(t, []string{"container-ended", "closed", "exit-reported"}, events.snapshot(),
		"the log stream is closed before the exit is reported")
}

func TestRunDetached_ReportsExitEvenIfTheContainerPanics(t *testing.T) {
	exited := make(chan struct{})

	runDetached(context.Background(), nil, func() { close(exited) }, func(context.Context) { panic("docker exploded") })

	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Fatal("a panic must not leave the step looking alive forever")
	}
}

func TestRunDetached_WorksWithoutAnExitCallbackOrAWriter(t *testing.T) {
	done := make(chan struct{})

	runDetached(context.Background(), nil, nil, func(context.Context) { close(done) })

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the container never ran")
	}
}

// The detached container outlives the request that started it, so its context
// must not be canceled with the caller's, but the caller's deadline still
// bounds it.
func TestRunDetached_OutlivesTheCallersCancellationButKeepsItsDeadline(t *testing.T) {
	parent, cancel := context.WithTimeout(context.Background(), time.Hour)
	type observed struct {
		err      error
		deadline time.Time
		hasDL    bool
	}
	got := make(chan observed, 1)
	proceed := make(chan struct{})

	runDetached(parent, nil, nil, func(ctx context.Context) {
		<-proceed
		d, ok := ctx.Deadline()
		got <- observed{err: ctx.Err(), deadline: d, hasDL: ok}
	})
	cancel()
	close(proceed)

	o := <-got
	assert.NoError(t, o.err, "canceling the caller does not stop the container")
	require.True(t, o.hasDL, "the caller's deadline is preserved")
	assert.WithinDuration(t, time.Now().Add(time.Hour), o.deadline, time.Minute)
}
