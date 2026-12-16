// Copyright 2022 Drone.IO Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package exec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"time"

	pruntime "github.com/drone/runner-go/pipeline/runtime"
	"github.com/harness/lite-engine/engine/logutil"
	"github.com/harness/lite-engine/engine/spec"
	"github.com/harness/lite-engine/internal/safego"
	"github.com/harness/lite-engine/pipeline"
	"github.com/sirupsen/logrus"
)

type cmdResult struct {
	state *pruntime.State
	err   error
}

func Run(ctx context.Context, step *spec.Step, output io.Writer) (*pruntime.State, error) {
	if len(step.Entrypoint) == 0 {
		return nil, errors.New("step entrypoint cannot be empty")
	}

	cmdArgs := step.Entrypoint[1:]
	cmdArgs = append(cmdArgs, step.Command...)

	cmd := exec.Command(step.Entrypoint[0], cmdArgs...) //nolint:gosec,noctx // nosemgrep

	SetSysProcAttr(cmd, step.User, step.ProcessConfig.KillProcessOnContextCancel)

	cmd.Dir = step.WorkingDir
	cmd.Env = spec.ToEnv(step.Envs)

	// Custom Error Categorization: Create log files when CI_CUSTOM_ERROR_CATEGORIZATION is enabled
	var logHandles *logutil.LogFileHandles
	if step.Detach {
		// Skip log file creation for detach/background steps
		cmd.Stdout = output
		cmd.Stderr = output
	} else {
		logHandles = logutil.CreateLogFiles(step.ID, step.Envs)
		defer logHandles.Close()
		// Use MultiWriter to write to both original output and log files
		cmd.Stdout = logHandles.GetStdoutWriter(output)
		cmd.Stderr = logHandles.GetStderrWriter(output)
	}

	startTime := time.Now()
	logrus.WithContext(ctx).Infoln(fmt.Sprintf("Starting command on host for step %s %s", step.ID, step.Name))
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	logrus.WithContext(ctx).Infoln(fmt.Sprintf("Started command on host for step %s %s [PID: %d]", step.ID, step.Name, cmd.Process.Pid))

	// Host-only BI cache-proxy is a long-lived detached daemon. Track + return
	// once launched so Stateless executors (Unified local runner) do not block.
	// Only the detached daemon is tracked (not every BI-mode step) so Cleanup
	// never Kill()s a reused PID from an already-exited process. A background
	// Wait reaps the child to avoid zombies; destroy still Kill()s if needed.
	// Other detach host steps keep the wait/abort path so logs stay open and
	// cancel/timeout still reap the child.
	if pipeline.ShouldDetachReturnEarlyForBI(step.Detach, step.Envs) {
		// Keyed when Unified local runner sets HARNESS_BI_STAGE_KEY so EndTransaction
		// can kill this stage's proxy without affecting concurrent stages. Unkeyed
		// keeps hosted VM HandleDestroy behavior unchanged.
		biKey := pipeline.BIStageKey(step.Envs)
		pipeline.GetState().BIHost().TrackProcessForKey(biKey, cmd.Process)
		safego.WithContext(ctx, "wait_bi_detach", func(ctx context.Context) {
			_ = cmd.Wait()
			// Drop the PID after reap so a later CleanupKey cannot Kill a reused PID.
			pipeline.GetState().BIHost().UntrackProcessForKey(biKey, cmd.Process)
		})
		return &pruntime.State{Exited: false}, nil
	}

	cmdSignal := make(chan cmdResult, 1)
	safego.WithContext(ctx, "wait_process", func(ctx context.Context) {
		WaitForProcess(ctx, cmd, cmdSignal, step.ProcessConfig.WaitOnProcessGroup)
	})
	select {
	case <-ctx.Done():
		if step.ProcessConfig.KillProcessOnContextCancel {
			AbortProcess(ctx, cmd, cmdSignal, step.ProcessConfig.KillProcessRetryIntervalSecs,
				step.ProcessConfig.KillProcessMaxSigtermAttempts, step.ProcessConfig.KillProcessUseExplicitTreeStrategy)
		}
		if errors.Is(ctx.Err(), context.Canceled) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			logrus.WithContext(ctx).Infoln(fmt.Sprintf("Execution canceled for step %s with error %v, took %.2f seconds", step.ID, ctx.Err(), time.Since(startTime).Seconds()))
			return nil, ctx.Err()
		}
		logrus.WithContext(ctx).Infoln(fmt.Sprintf("Context of command completed for step %s with error %v, took %.2f seconds", step.ID, ctx.Err(), time.Since(startTime).Seconds()))
		return nil, fmt.Errorf("command context completed with error %v", ctx.Err())
	case result := <-cmdSignal:
		logrus.WithContext(ctx).Infoln(fmt.Sprintf("Completed command on host for step %s, took %.2f seconds", step.ID, time.Since(startTime).Seconds()))
		// Cleanup log files on success
		if logHandles != nil && result.err == nil && result.state != nil && result.state.ExitCode == 0 {
			logHandles.Cleanup()
		}
		return result.state, result.err
	}
}
