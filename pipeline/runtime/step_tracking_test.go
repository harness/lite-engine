package runtime

import (
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	drone "github.com/drone/runner-go/pipeline/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/harness/lite-engine/engine/docker"
	"github.com/harness/lite-engine/engine/spec"
	"github.com/harness/lite-engine/telemetry"
)

type stepSpy struct {
	started  atomic.Int64
	finished atomic.Int64
}

func (*stepSpy) ObserveCall(telemetry.Subsystem, telemetry.Operation, time.Duration, error) {}
func (s *stepSpy) StepStarted()                                                             { s.started.Add(1) }
func (s *stepSpy) StepFinished()                                                            { s.finished.Add(1) }

func runWith(f RunFunc) error {
	_, err := f(context.Background(), &spec.Step{}, io.Discard, false, false)
	return err
}

func TestTrackedRunFunc_StepIsRunningWhileItExecutesAndFinishedAfter(t *testing.T) {
	spy := &stepSpy{}
	var startedDuring, finishedDuring int64

	err := runWith(trackedRunFunc(func(context.Context, *spec.Step, io.Writer, bool, bool) (*drone.State, error) {
		startedDuring, finishedDuring = spy.started.Load(), spy.finished.Load()
		return &drone.State{}, nil
	}, spy))

	require.NoError(t, err)
	assert.Equal(t, int64(1), startedDuring)
	assert.Equal(t, int64(0), finishedDuring)
	assert.Equal(t, int64(1), spy.finished.Load())
}

func TestTrackedRunFunc_ResultAndErrorPassThroughUnchanged(t *testing.T) {
	want := errors.New("step failed")
	state := &drone.State{ExitCode: 7}
	spy := &stepSpy{}

	gotState, gotErr := trackedRunFunc(func(context.Context, *spec.Step, io.Writer, bool, bool) (*drone.State, error) {
		return state, want
	}, spy)(context.Background(), &spec.Step{}, io.Discard, false, false)

	assert.Same(t, state, gotState)
	assert.Same(t, want, gotErr)
	assert.Equal(t, int64(1), spy.finished.Load(), "a failed step still finishes")
}

func TestTrackedRunFunc_APanickingStepIsStillMarkedFinishedAndThePanicPropagates(t *testing.T) {
	spy := &stepSpy{}
	run := trackedRunFunc(func(context.Context, *spec.Step, io.Writer, bool, bool) (*drone.State, error) {
		panic("step exploded")
	}, spy)

	assert.PanicsWithValue(t, "step exploded", func() { _ = runWith(run) }, "tracking must not swallow the step's own panic")

	assert.Equal(t, int64(1), spy.finished.Load(), "otherwise the running count would leak upward forever")
}

func TestTrackedRunFunc_NilRecorderLeavesTheStepAlone(t *testing.T) {
	ran := false

	require.NoError(t, runWith(trackedRunFunc(func(context.Context, *spec.Step, io.Writer, bool, bool) (*drone.State, error) {
		ran = true
		return &drone.State{}, nil
	}, nil)))

	assert.True(t, ran)
}

// Race: a stage runs many steps in parallel through one decorated RunFunc.
func TestTrackedRunFunc_ParallelStepsBalanceOut(t *testing.T) {
	spy := &stepSpy{}
	run := trackedRunFunc(func(context.Context, *spec.Step, io.Writer, bool, bool) (*drone.State, error) {
		return &drone.State{}, nil
	}, spy)

	const steps = 200
	var wg sync.WaitGroup
	for range steps {
		wg.Add(1)
		go func() { defer wg.Done(); _ = runWith(run) }()
	}
	wg.Wait()

	assert.Equal(t, int64(steps), spy.started.Load())
	assert.Equal(t, int64(steps), spy.finished.Load())
}

// ---- detached container steps -----------------------------------------------
//
// Docker.Run returns as soon as a detached container is launched; the container
// keeps running and reports its exit through the callback in the context.

func detachedContainerStep() *spec.Step { return &spec.Step{Image: "alpine", Detach: true} }

// launchingDocker is a RunFunc that behaves like Docker.Run for a detached
// container: it returns at once and exits later, when the test says so.
func launchingDocker(exit chan struct{}) RunFunc {
	return func(ctx context.Context, _ *spec.Step, _ io.Writer, _, _ bool) (*drone.State, error) {
		onExit := docker.DetachedExit(ctx)
		go func() {
			<-exit
			if onExit != nil {
				onExit()
			}
		}()
		return &drone.State{Exited: false}, nil
	}
}

func TestTrackedRunFunc_ADetachedContainerIsRunningUntilItExits(t *testing.T) {
	spy := &stepSpy{}
	exit := make(chan struct{})
	run := trackedRunFunc(launchingDocker(exit), spy)

	_, err := run(context.Background(), detachedContainerStep(), io.Discard, false, true)

	require.NoError(t, err)
	assert.Equal(t, int64(1), spy.started.Load())
	assert.Equal(t, int64(0), spy.finished.Load(), "Run returned, but the container is still running")

	close(exit)
	require.Eventually(t, func() bool { return spy.finished.Load() == 1 }, 2*time.Second, time.Millisecond,
		"finished once the container exits")
}

func TestTrackedRunFunc_ADetachedContainerFinishesExactlyOnce(t *testing.T) {
	spy := &stepSpy{}
	run := trackedRunFunc(func(ctx context.Context, _ *spec.Step, _ io.Writer, _, _ bool) (*drone.State, error) {
		onExit := docker.DetachedExit(ctx)
		onExit()
		onExit() // a misbehaving engine reporting twice must not skew the count
		return &drone.State{}, nil
	}, spy)

	_, _ = run(context.Background(), detachedContainerStep(), io.Discard, false, true)

	assert.Equal(t, int64(1), spy.finished.Load())
}

func TestTrackedRunFunc_ADetachedContainerThatFailsToLaunchFinishesImmediately(t *testing.T) {
	spy := &stepSpy{}
	run := trackedRunFunc(func(context.Context, *spec.Step, io.Writer, bool, bool) (*drone.State, error) {
		return nil, errors.New("image pull failed") // Docker.Run returns before launching anything
	}, spy)

	_, err := run(context.Background(), detachedContainerStep(), io.Discard, false, true)

	require.Error(t, err)
	assert.Equal(t, int64(1), spy.finished.Load(), "nothing is running, so nothing may stay counted")
}

func TestTrackedRunFunc_APanicWhileLaunchingADetachedContainerStillFinishes(t *testing.T) {
	spy := &stepSpy{}
	run := trackedRunFunc(func(context.Context, *spec.Step, io.Writer, bool, bool) (*drone.State, error) {
		panic("boom")
	}, spy)

	assert.Panics(t, func() { _, _ = run(context.Background(), detachedContainerStep(), io.Discard, false, true) })

	assert.Equal(t, int64(1), spy.finished.Load())
}

// Docker.Run only detaches when the runner is not Drone's; for Drone it blocks
// like any other step, so the lifetime is simply the call.
func TestTrackedRunFunc_DroneRunsOfDetachStepsAreTrackedForTheCall(t *testing.T) {
	spy := &stepSpy{}
	run := trackedRunFunc(func(context.Context, *spec.Step, io.Writer, bool, bool) (*drone.State, error) {
		return &drone.State{}, nil
	}, spy)

	_, _ = run(context.Background(), detachedContainerStep(), io.Discard, true, true)

	assert.Equal(t, int64(1), spy.finished.Load())
}

// A detached host command (no image) runs inside the caller's goroutine for its
// whole life, so the call is its lifetime.
func TestTrackedRunFunc_ADetachedHostCommandIsTrackedForTheCall(t *testing.T) {
	spy := &stepSpy{}
	var finishedDuring int64
	run := trackedRunFunc(func(context.Context, *spec.Step, io.Writer, bool, bool) (*drone.State, error) {
		finishedDuring = spy.finished.Load()
		return &drone.State{}, nil
	}, spy)

	_, _ = run(context.Background(), &spec.Step{Detach: true}, io.Discard, false, false)

	assert.Equal(t, int64(0), finishedDuring)
	assert.Equal(t, int64(1), spy.finished.Load())
}

func TestTrackedRunFunc_ManyDetachedContainersBalanceOutRaceFree(t *testing.T) {
	spy := &stepSpy{}
	exit := make(chan struct{})
	run := trackedRunFunc(launchingDocker(exit), spy)

	const steps = 200
	var wg sync.WaitGroup
	for range steps {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = run(context.Background(), detachedContainerStep(), io.Discard, false, true)
		}()
	}
	wg.Wait()
	assert.Equal(t, int64(0), spy.finished.Load())
	close(exit)

	require.Eventually(t, func() bool { return spy.finished.Load() == steps }, 5*time.Second, time.Millisecond)
	assert.Equal(t, int64(steps), spy.started.Load())
}
