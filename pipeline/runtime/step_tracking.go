// Copyright 2026 Harness Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package runtime

import (
	"context"
	"io"
	"sync"

	drone "github.com/drone/runner-go/pipeline/runtime"

	"github.com/harness/lite-engine/engine/docker"
	"github.com/harness/lite-engine/engine/spec"
	"github.com/harness/lite-engine/telemetry"
)

// trackedRunFunc decorates f so rec learns when a step starts and when it
// stops, however it stops (including a panic, which is not swallowed).
//
// A step's lifetime is the call to f, with one exception. Docker.Run returns as
// soon as a detached container is launched, so for those the step is finished
// when the container exits, which Docker reports through the context. (A
// detached host command has no such split: it runs inside f for its whole
// life.) The finish is delivered exactly once, and immediately if f fails
// before anything was launched.
func trackedRunFunc(f RunFunc, rec telemetry.Recorder) RunFunc {
	return func(ctx context.Context, step *spec.Step, output io.Writer, isDrone, isHosted bool) (*drone.State, error) {
		done := telemetry.TrackStep(rec)
		var once sync.Once
		finish := func() { once.Do(done) }

		handedOff := false
		defer func() {
			if !handedOff {
				finish()
			}
		}()

		if outlivesRun(step, isDrone) {
			ctx = docker.WithDetachedExit(ctx, finish)
		}
		state, err := f(ctx, step, output, isDrone, isHosted)
		// Only a successful launch leaves a container that will report its exit.
		handedOff = err == nil && outlivesRun(step, isDrone)
		return state, err
	}
}

// outlivesRun reports whether step runs on after Run returns: Docker detaches
// containers of detached steps unless the runner is Drone's.
func outlivesRun(step *spec.Step, isDrone bool) bool {
	return step.Detach && step.Image != "" && !isDrone
}
