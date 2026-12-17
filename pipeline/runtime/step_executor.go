// Copyright 2022 Drone.IO Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package runtime

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/drone/runner-go/pipeline/runtime"
	"github.com/harness/lite-engine/api"
	"github.com/harness/lite-engine/duallog"
	"github.com/harness/lite-engine/egress/redirect"
	"github.com/harness/lite-engine/engine"
	errorcat "github.com/harness/lite-engine/engine/errors"
	"github.com/harness/lite-engine/engine/logutil"
	"github.com/harness/lite-engine/engine/spec"
	"github.com/harness/lite-engine/errors"
	"github.com/harness/lite-engine/internal/safego"
	"github.com/harness/lite-engine/livelog"
	"github.com/harness/lite-engine/logstream"
	"github.com/harness/lite-engine/logstream/remote"
	"github.com/harness/lite-engine/pipeline"
	"github.com/harness/lite-engine/telemetry"
	tiCfg "github.com/harness/lite-engine/ti/config"
	"github.com/harness/lite-engine/ti/report"
	"github.com/harness/ti-client/types"
	"github.com/hashicorp/go-multierror"
	"github.com/sirupsen/logrus"
	"github.com/wings-software/dlite/client"
	"github.com/wings-software/dlite/delegate"
)

type ExecutionStatus int

type RunFunc func(ctx context.Context, step *spec.Step, output io.Writer, isDrone bool, isHosted bool) (*runtime.State, error)

type StepStatus struct {
	Status               ExecutionStatus
	State                *runtime.State
	StepErr              error
	Outputs              map[string]string
	Envs                 map[string]string
	Artifact             []byte
	OutputV2             []*api.OutputV2
	OptimizationState    string
	TelemetryData        *types.TelemetryData
	NativeArtifactOutput string
	GitCloneMetadata     string
	LogServiceStats      *api.LogServiceStats
}

const (
	NotStarted ExecutionStatus = iota
	Running
	Complete
	defaultStepTimeout     = 10 * time.Hour // default step timeout
	stepStatusUpdate       = "DLITE_CI_VM_EXECUTE_TASK_V2"
	maxStepTimeout         = 24 * 7 * time.Hour // 1 week max timeout
	logServiceResilienceFF = "CI_LOG_SERVICE_RESILIENCE"
)

type StepExecutor struct {
	engine     *engine.Engine
	mu         sync.Mutex
	stepStatus map[string]StepStatus
	stepLog    map[string]*StepLog
	stepWaitCh map[string][]chan StepStatus
	recorder   telemetry.Recorder
}

func NewStepExecutor(engine *engine.Engine) *StepExecutor {
	return &StepExecutor{
		engine:     engine,
		recorder:   telemetry.Default().Recorder(),
		mu:         sync.Mutex{},
		stepWaitCh: make(map[string][]chan StepStatus),
		stepLog:    make(map[string]*StepLog),
		stepStatus: make(map[string]StepStatus),
	}
}

func (e *StepExecutor) StartStep(ctx context.Context, r *api.StartStepRequest) error {
	if r.ID == "" {
		return &errors.BadRequestError{Msg: "ID needs to be set"}
	}
	maskHarToken(r)
	redirect.Scrub(r.Envs)

	e.mu.Lock()
	_, ok := e.stepStatus[r.ID]
	if ok {
		e.mu.Unlock()
		return nil
	}

	e.stepStatus[r.ID] = StepStatus{Status: Running}
	e.mu.Unlock()

	safego.WithContext(ctx, "step_executor", func(ctx context.Context) {
		// Workload Identity: register declared identities (inject handle + mint URL; tokens held in
		// lite-engine, never exposed to the step) and evict on completion. Detached steps are cleared at
		// stage teardown (ClearWorkloadIdentities in Destroy). No-op when none are declared.
		defer setupWorkloadIdentity(r)()

		// Read r.Envs BEFORE executeStep: a detached step (Detach && Image=="")
		// runs in its own goroutine that mutates the step env map, so reading
		// r.Envs after executeStep would race that writer. See toStep's copyEnvs
		// (which now also breaks the map sharing); this keeps the read ordered
		// before any writer can start as defense in depth.
		ffEnabled := isAnnotationsEnabled(r.Envs)

		wr := getLogStreamWriter(r)
		state, outputs, envs, artifact, outputV2, telemetrydata, optimizationState, stepErr := e.executeStep(r, wr)
		nativeArtifactRaw, artifactVars := readNativeArtifact(r.ID, artifactLookupEnvs(e.engine.GetPipelineEnvs(), r.Envs))
		gitCloneMetadata := readGitCloneMetadata(r.ID)
		outputs = mergeArtifactVars(outputs, artifactVars)
		status := StepStatus{Status: Complete, State: state, StepErr: stepErr, Outputs: outputs, Envs: envs,
			Artifact: artifact, OutputV2: outputV2, OptimizationState: optimizationState, TelemetryData: telemetrydata,
			NativeArtifactOutput: nativeArtifactRaw, GitCloneMetadata: gitCloneMetadata,
			LogServiceStats: logServiceStatsFrom(wr)}

		if stepErr == nil && state.ExitCode == 0 && ffEnabled {
			logrus.WithContext(ctx).WithField("id", r.ID).Infoln("ANNOTATIONS: scheduling annotations post")
			go e.postAnnotationsToPipeline(context.Background(), r)
		}

		e.mu.Lock()
		e.stepStatus[r.ID] = status
		channels := e.stepWaitCh[r.ID]
		e.mu.Unlock()

		for _, ch := range channels {
			ch <- status
		}
	})
	return nil
}

// getStepTimeout calculates the timeout duration with bounds checking
func getStepTimeout(timeoutSeconds int) time.Duration {
	timeout := time.Duration(timeoutSeconds) * time.Second
	if timeout < defaultStepTimeout {
		return defaultStepTimeout
	}
	if timeout > maxStepTimeout {
		return maxStepTimeout
	}
	return timeout
}

// categorizeStepError performs error categorization if the step failed
func (e *StepExecutor) categorizeStepError(r *api.StartStepRequest, state *runtime.State, pollResponse *api.PollStepResponse) *api.ErrorDetails {
	if pollResponse.Error == "" && (state == nil || state.ExitCode == 0) {
		return nil
	}
	exitCode := 1
	if state != nil {
		exitCode = state.ExitCode
	}
	return errorcat.CategorizeErrorWithTimeout(r, exitCode, e.engine.GetPipelineEnvs())
}

func (e *StepExecutor) StartStepWithStatusUpdate(ctx context.Context, r *api.StartStepRequest) error {
	if r.ID == "" {
		return &errors.BadRequestError{Msg: "ID needs to be set"}
	}
	maskHarToken(r)
	redirect.Scrub(r.Envs)

	// Idempotency: if a step with this ID is already running (or has already
	// completed) we silently return success. The runner-side retry loop and
	// HTTP/2 stream issues can cause the same start_step request to arrive
	// more than once. Without this check, each duplicate spawns its own
	// vm_task_executor goroutine, which would race on the same log stream,
	// run the command twice, and double-report status to the manager.
	e.mu.Lock()
	if _, ok := e.stepStatus[r.ID]; ok {
		e.mu.Unlock()
		log.Printf("api: duplicate start step ignored, step already running id=%s", r.ID)
		return nil
	}
	e.stepStatus[r.ID] = StepStatus{Status: Running}
	e.mu.Unlock()

	safego.SafeGo("vm_task_executor", func() {
		done := make(chan api.VMTaskExecutionResponse, 1)
		var resp api.VMTaskExecutionResponse
		var wr logstream.Writer
		timeout := getStepTimeout(r.Timeout)

		safego.SafeGo("step_execution", func() {
			if r.StageRuntimeID != "" && r.Image == "" {
				setPrevStepExportEnvs(r)
			}
			// Workload Identity: register declared identities (handle + mint URL; tokens held in
			// lite-engine) and evict on completion; detached steps cleared at stage teardown. No-op when none.
			defer setupWorkloadIdentity(r)()
			// Read r.Envs BEFORE executeStep: a detached step runs in its own
			// goroutine that mutates the step env map, so reading r.Envs after
			// executeStep would race that writer. See toStep's copyEnvs.
			ffEnabled := isAnnotationsEnabled(r.Envs)

			wr = getLogStreamWriter(r)
			state, outputs, envs, artifact, outputV2, telemetryData, optimizationState, stepErr := e.executeStep(r, wr)
			nativeArtifactRaw, artifactVars := readNativeArtifact(r.ID, artifactLookupEnvs(e.engine.GetPipelineEnvs(), r.Envs))
			gitCloneMetadata := readGitCloneMetadata(r.ID)
			outputs = mergeArtifactVars(outputs, artifactVars)
			status := StepStatus{Status: Complete, State: state, StepErr: stepErr, Outputs: outputs, Envs: envs,
				Artifact: artifact, OutputV2: outputV2, OptimizationState: optimizationState, TelemetryData: telemetryData,
				NativeArtifactOutput: nativeArtifactRaw, GitCloneMetadata: gitCloneMetadata,
				LogServiceStats: logServiceStatsFrom(wr)}
			pollResponse := convertStatus(status)
			if stepErr == nil && state.ExitCode == 0 && ffEnabled {
				logrus.WithContext(ctx).WithField("id", r.ID).Infoln("ANNOTATIONS: scheduling annotations post")
				go e.postAnnotationsToPipeline(context.Background(), r)
			}

			if r.StageRuntimeID != "" && len(pollResponse.Envs) > 0 {
				pipeline.GetEnvState().Add(r.StageRuntimeID, pollResponse.Envs)
			}

			errorDetails := pollResponse.ErrorDetails
			if errorDetails == nil {
				errorDetails = e.categorizeStepError(r, state, pollResponse)
			}
			logutil.CleanupLogFiles(r.ID)

			if errorDetails != nil {
				logrus.WithContext(ctx).WithFields(logrus.Fields{
					"step_id":                r.ID,
					"failure_type":           errorDetails.FailureType,
					"failure_subtype":        errorDetails.FailureSubType,
					"message":                errorDetails.Message,
					"matched_rule":           errorDetails.MatchedRule,
					"source":                 errorDetails.Source,
					"evaluation_duration_ms": errorDetails.EvaluationDurationMs,
					"stdout_size_bytes":      errorDetails.StdoutSizeBytes,
					"stderr_size_bytes":      errorDetails.StderrSizeBytes,
					"rule_count":             errorDetails.RuleCount,
					"timed_out":              errorDetails.TimedOut,
				}).Infoln("Custom error categorization result")
			}
			resp = convertPollResponseWithErrorDetails(pollResponse, r.Envs, errorDetails)
			done <- resp
		})

		select {
		case resp = <-done:
			e.sendStepStatus(r, &resp)
			return
		case <-time.After(timeout):
			// close the log stream if timeout
			if wr != nil {
				wr.Close()
			}
			resp = api.VMTaskExecutionResponse{CommandExecutionStatus: api.Timeout, ErrorMessage: api.StepTimeoutMessage,
				LogServiceStats: logServiceStatsFrom(wr), ErrorDetails: api.TimeoutErrorDetails()}
			e.sendStepStatus(r, &resp)
			return
		}
	})
	return nil
}

func (e *StepExecutor) PollStep(ctx context.Context, r *api.PollStepRequest) (*api.PollStepResponse, error) {
	id := r.ID
	if r.ID == "" {
		return &api.PollStepResponse{}, &errors.BadRequestError{Msg: "ID needs to be set"}
	}

	e.mu.Lock()
	s, ok := e.stepStatus[id]
	if !ok {
		e.mu.Unlock()
		return &api.PollStepResponse{}, &errors.BadRequestError{Msg: "Step has not started"}
	}

	if s.Status == Complete {
		e.mu.Unlock()
		return convertStatus(s), nil
	}

	ch := make(chan StepStatus, 1)
	if _, ok := e.stepWaitCh[id]; !ok {
		e.stepWaitCh[id] = append(e.stepWaitCh[id], ch)
	} else {
		e.stepWaitCh[id] = []chan StepStatus{ch}
	}
	e.mu.Unlock()

	status := <-ch
	return convertStatus(status), nil
}

func (e *StepExecutor) StreamOutput(ctx context.Context, r *api.StreamOutputRequest) (oldOut []byte, newOut <-chan []byte, err error) {
	id := r.ID
	if id == "" {
		err = &errors.BadRequestError{Msg: "ID needs to be set"}
		return
	}

	var stepLog *StepLog

	// the runner will call this function just before the call to start step, so we wait a while for the step to start
	for ts := time.Now(); ; {
		e.mu.Lock()
		stepLog = e.stepLog[id]
		e.mu.Unlock()

		if stepLog != nil {
			break
		}

		const timeoutDelay = 5 * time.Second
		if time.Since(ts) >= timeoutDelay {
			err = &errors.BadRequestError{Msg: "Step has not started"}
			return
		}

		const retryDelay = 100 * time.Millisecond
		select {
		case <-time.After(retryDelay):
		case <-ctx.Done():
			err = ctx.Err()
			return
		}
	}

	// subscribe to new data messages, and unsubscribe when the request context finished or when the step is done
	chData := make(chan []byte)
	oldOut, err = stepLog.Subscribe(chData, r.Offset)
	if err != nil {
		return
	}

	safego.WithContext(ctx, "stream_cleanup", func(ctx context.Context) {
		select {
		case <-ctx.Done():
			// the api request has finished/aborted
		case <-stepLog.Done():
			// the step has finished
		}
		close(chData)
		stepLog.Unsubscribe(chData)
	})

	newOut = chData

	return //nolint:nakedret
}

func (e *StepExecutor) executeStepDrone(r *api.StartStepRequest) (*runtime.State, error) {
	ctx := context.Background()
	var cancel context.CancelFunc
	if r.Timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, time.Second*time.Duration(r.Timeout))
	} else {
		ctx, cancel = context.WithCancel(ctx)
	}

	stepLog := NewStepLog(ctx) // step output will terminate when the ctx is canceled

	logr := logrus.WithContext(ctx).
		WithField("id", r.ID).
		WithField("step", r.Name)

	e.mu.Lock()
	e.stepLog[r.ID] = stepLog
	e.mu.Unlock()

	runStep := func() (*runtime.State, error) {
		defer cancel()

		r.Kind = api.Run // only this kind is supported

		exited, _, _, _, _, _, _, err := run(ctx, e.engine.Run, r, stepLog, pipeline.GetState().GetTIConfig())
		if ctx.Err() == context.Canceled || ctx.Err() == context.DeadlineExceeded {
			logr.WithError(err).Warnln("step execution canceled")
			return nil, ctx.Err()
		}
		if err != nil {
			logr.WithError(err).Warnln("step execution failed")
			return nil, err
		}

		if exited != nil {
			if exited.OOMKilled {
				logr.Infoln("step received oom kill")
			} else {
				logr.WithField("exitCode", exited.ExitCode).Infoln("step terminated")
			}
		}

		return exited, nil
	}

	// if the step is configured as a daemon, it is detached
	// from the main process and executed separately.
	if r.Detach {
		safego.SafeGo("detached_run_step", func() {
			runStep() //nolint:errcheck
		})
		return &runtime.State{Exited: false}, nil
	}

	return runStep()
}

func (e *StepExecutor) executeStep(r *api.StartStepRequest, wr logstream.Writer) (*runtime.State, map[string]string, //nolint:gocritic
	map[string]string, []byte, []*api.OutputV2, *types.TelemetryData, string, error) {
	if r.LogDrone {
		state, err := e.executeStepDrone(r)
		return state, nil, nil, nil, nil, nil, "", err
	}

	// First try to get TI Config from pipeline state, if empty then use the one from step request
	var tiConfig *tiCfg.Cfg
	state := pipeline.GetState()
	if state != nil {
		tiConfig = state.GetTIConfig()
	}
	if (tiConfig == nil || tiConfig.GetURL() == "") && r.TIConfig.URL != "" {
		tiConfig = getTiCfg(&r.TIConfig, &r.MtlsConfig, r.Envs)
	}
	ctx := context.Background()
	logResilience := e.engine.GetPipelineEnvs()[logServiceResilienceFF] == trueValue
	return executeStepHelper(ctx, r, trackedRunFunc(e.engine.Run, e.recorder), wr, tiConfig, false, logResilience)
}

// executeStepHelper is a helper function which is used both by this step executor as well as the
// stateless step executor. This is done so as to not duplicate logic across multiple implementations.
// Eventually, we should deprecate this step executor in favor of the stateless executor.
func executeStepHelper( //nolint:gocritic,gocyclo
	ctx context.Context,
	r *api.StartStepRequest,
	f RunFunc,
	wr logstream.Writer,
	tiCfg *tiCfg.Cfg,
	enableDebugLogs bool,
	logServiceResilience bool) (*runtime.State, map[string]string,
	map[string]string, []byte, []*api.OutputV2, *types.TelemetryData, string, error) {
	// if the step is configured as a daemon, it is detached
	// from the main process and executed separately.
	// We do here only for non-container step.
	if r.Detach && r.Image == "" {
		safego.WithContext(ctx, "detached_step", func(parentCtx context.Context) {
			var cancel context.CancelFunc
			if r.Timeout > 0 {
				ctx, cancel = context.WithTimeout(ctx, time.Second*time.Duration(r.Timeout))
				defer cancel()
			}
			run(ctx, f, r, wr, tiCfg) //nolint:errcheck
			wr.Close()
		})
		return &runtime.State{Exited: false}, nil, nil, nil, nil, nil, "", nil
	}

	var result error

	var cancel context.CancelFunc
	if r.Timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, time.Second*time.Duration(r.Timeout))
		defer cancel()
	}

	ctx, runRequest, startupOutputs, err := prepareDetachedStartupOutputs(ctx, r)
	if err != nil {
		if closeErr := wr.Close(); closeErr != nil {
			err = multierror.Append(err, closeErr)
		}
		return nil, nil, nil, nil, nil, nil, "", err
	}
	exited, outputs, envs, artifact, outputV2, telemetryData, optimizationState, err :=
		run(ctx, f, runRequest, wr, tiCfg)
	if startupOutputs != nil {
		outputV2 = append(outputV2, startupOutputs()...)
	}

	if enableDebugLogs {
		fields := logrus.Fields{
			"step_id":   r.ID,
			"step_name": r.Name,
		}
		if err != nil {
			fields["error"] = err.Error()
		}
		if exited != nil {
			fields["exit_code"] = exited.ExitCode
			fields["exited"] = exited.Exited
			fields["oom_killed"] = exited.OOMKilled
		}
		logrus.WithFields(fields).Debugln("step execution completed")
	}

	if err != nil {
		result = multierror.Append(result, err)
	}

	// if err is not nil or it's not a detach step then always close the stream
	if err != nil || !r.Detach {
		// close the stream. If the session is a remote session, the
		// full log buffer is uploaded to the remote server.
		if closeErr := wr.Close(); closeErr != nil {
			if logServiceResilience && result == nil && exited != nil && exited.ExitCode == 0 {
				logrus.WithError(closeErr).WithField("key", r.LogKey).
					Warnln("failed to upload/close log stream, ignoring since step execution passed")
			} else {
				result = multierror.Append(result, closeErr)
			}
		}
	}

	// if the context was canceled and returns a canceled or
	// DeadlineExceeded error this indicates the step was timed out.
	switch ctx.Err() {
	case context.Canceled, context.DeadlineExceeded:
		if enableDebugLogs {
			logrus.WithError(ctx.Err()).WithFields(logrus.Fields{
				"step_id":   r.ID,
				"step_name": r.Name,
			}).Debugln("returning due to context error")
		}
		return nil, nil, nil, nil, nil, nil, "", ctx.Err()
	}

	if exited != nil {
		if exited.ExitCode != 0 {
			if wr.Error() != nil {
				result = multierror.Append(result, err)
			}
		}

		if exited.OOMKilled {
			logrus.WithContext(ctx).WithField("id", r.ID).Infoln("received oom kill.")
		} else {
			logrus.WithContext(ctx).WithField("id", r.ID).Infof("received exit code %d\n", exited.ExitCode)
		}
	}
	return exited, outputs, envs, artifact, outputV2, telemetryData, optimizationState, result
}

func run(ctx context.Context, f RunFunc, r *api.StartStepRequest, out io.Writer, tiConfig *tiCfg.Cfg) ( //nolint:gocritic
	*runtime.State, map[string]string, map[string]string, []byte, []*api.OutputV2, *types.TelemetryData, string, error) {
	if r.Kind == api.Run {
		return executeRunStep(ctx, f, r, out, tiConfig)
	}
	if r.Kind == api.RunTestsV2 {
		return executeRunTestsV2Step(ctx, f, r, out, tiConfig)
	}
	return executeRunTestStep(ctx, f, r, out, tiConfig)
}

func getLogStreamWriter(r *api.StartStepRequest) logstream.Writer {
	if r.LogDrone {
		return nil
	}
	pipelineState := pipeline.GetState()
	secrets := slices.Concat(pipelineState.GetSecrets(), r.Secrets)

	// Create a log stream for step logs
	client := pipelineState.GetLogStreamClient()

	// SkipOpeningStream and SkipClosingStream params are set only via runner else no effect of consuming these params via old flow.
	// pipelineState.GetLogConfig() is being set during setup time (init).
	// SkipOpeningStream and SkipClosingStream from pipelineState.LogConfig are not being set during setup (init) time.
	// Consuming SkipOpeningStream and SkipClosingStream params during execution time through StartStepRequest.
	// For local infra we are not going through this flow, everything is handled from runner side.
	// The topic is taken per step: steps in the same stage can route to different topics.
	logCtx := remote.WithCustomKafkaTopic(context.Background(), remote.CustomKafkaTopicFromEnvs(r.Envs))
	wc := livelog.New(logCtx, client, r.LogKey, r.Name, getNudges(), false,
		pipelineState.GetLogConfig().TrimNewLineSuffix,
		r.LogConfig.SkipOpeningStream,
		r.LogConfig.SkipClosingStream)

	if pipelineState.GetLogConfig().DualLoggingEnabled {
		tiCfg := pipelineState.GetTIConfig()
		taskID := r.StepStatus.TaskID
		if taskID == "" {
			taskID = os.Getenv("HARNESS_DELEGATE_TASK_ID")
		}
		meta := &duallog.Meta{
			AccountID:       pipelineState.GetLogConfig().AccountID,
			OrgID:           tiCfg.GetOrgID(),
			ProjectID:       tiCfg.GetProjectID(),
			PipelineID:      tiCfg.GetPipelineID(),
			RunSequence:     tiCfg.GetBuildID(),
			PlanExecutionID: os.Getenv("HARNESS_EXECUTION_ID"),
			StageIdentifier: tiCfg.GetStageID(),
			StepIdentifier:  r.Name,
			TaskID:          taskID,
		}
		wc.SetDualLogConfig(meta, "EXECUTION_LOGS")
	}

	wr := logstream.NewReplacerWithEnvs(wc, secrets, r.Envs)
	safego.SafeGo("log_stream_open", func() {
		wr.Open() //nolint:errcheck
	})
	return wr
}

// This is used for Github Actions to set the envs from prev step.
// TODO: This needs to be changed once HARNESS_ENV changes come
func setPrevStepExportEnvs(r *api.StartStepRequest) {
	prevStepExportEnvs := pipeline.GetEnvState().Get(r.StageRuntimeID)
	for k, v := range prevStepExportEnvs {
		if r.Envs == nil {
			r.Envs = make(map[string]string)
		}
		r.Envs[k] = v
	}
}

func (e *StepExecutor) sendStepStatus(r *api.StartStepRequest, response *api.VMTaskExecutionResponse) {
	delegateClient := delegate.NewFromToken(r.StepStatus.Endpoint, r.StepStatus.AccountID, r.StepStatus.Token, true, "")
	// The status call goes to the control plane, not through the egress proxy.
	redirect.ApplyClient(delegateClient.Client)

	if err := e.sendStatus(r, delegateClient, response); err != nil {
		logrus.WithField("id", r.ID).WithError(err).Errorln("failed to send step status")
		return
	}
	logrus.WithField("id", r.ID).Infoln("successfully sent step status")
}

func (e *StepExecutor) sendStatus(r *api.StartStepRequest, delegateClient *delegate.HTTPClient, response *api.VMTaskExecutionResponse) error {
	if r.StepStatus.RunnerResponse {
		return e.sendRunnerResponseStatus(r, delegateClient, response)
	} else if r.StepStatus.TaskStatusV2 {
		return e.sendResponseStatusV2(r, delegateClient, response)
	} else { //nolint:revive // indent-error-flow: else structure is intentional for clarity
		return e.sendResponseStatus(r, delegateClient, response)
	}
}

func (e *StepExecutor) sendRunnerResponseStatus(r *api.StartStepRequest, delegateClient *delegate.HTTPClient, response *api.VMTaskExecutionResponse) error {
	logrus.WithField("id", r.ID).Infoln("Sending runner step status")
	taskResponse := getRunnerTaskResponse(r, response)
	return delegateClient.SendRunnerStatus(context.Background(), r.StepStatus.DelegateID, r.StepStatus.TaskID, taskResponse)
}

func (e *StepExecutor) sendResponseStatusV2(r *api.StartStepRequest, delegateClient *delegate.HTTPClient, response *api.VMTaskExecutionResponse) error {
	logrus.WithField("id", r.ID).Infoln("Sending step status to V2 Endpoint")
	taskResponse := getRunnerTaskResponse(r, response)
	return delegateClient.SendStatusV2(context.Background(), r.StepStatus.DelegateID, r.StepStatus.TaskID, taskResponse)
}

func (e *StepExecutor) sendResponseStatus(r *api.StartStepRequest, delegateClient *delegate.HTTPClient, response *api.VMTaskExecutionResponse) error {
	// For legacy backwards compatibility treat timeout as failure
	if response.CommandExecutionStatus == api.Timeout {
		response.CommandExecutionStatus = api.Failure
	}
	jsonData, err := json.Marshal(response)
	if err != nil {
		return err
	}
	taskResponse := &client.TaskResponse{
		Data: json.RawMessage(jsonData),
		Code: "OK",
		Type: stepStatusUpdate,
	}
	return delegateClient.SendStatus(context.Background(), r.StepStatus.DelegateID, r.StepStatus.TaskID, taskResponse)
}

func getRunnerTaskResponse(r *api.StartStepRequest, response *api.VMTaskExecutionResponse) *client.RunnerTaskResponse {
	status := client.Success
	if response.CommandExecutionStatus == api.Failure {
		status = client.Failure
	} else if response.CommandExecutionStatus == api.Timeout {
		status = client.Timeout
	}

	jsonData, err := json.Marshal(response)
	// In case of invalid response data, send failure response
	if err != nil {
		logrus.WithField("id", r.ID).WithError(err).Errorln("failed to marshal the response, failing the task")
		response.ErrorMessage = "Failed to marshal the response data"
		status = client.Failure
	}

	return &client.RunnerTaskResponse{
		ID:    r.StepStatus.TaskID,
		Data:  json.RawMessage(jsonData),
		Code:  status,
		Error: response.ErrorMessage,
		Type:  stepStatusUpdate,
	}
}

func convertStatus(status StepStatus) *api.PollStepResponse { //nolint:gocritic
	r := &api.PollStepResponse{
		Exited:               true,
		Outputs:              status.Outputs,
		Envs:                 status.Envs,
		Artifact:             status.Artifact,
		OutputV2:             status.OutputV2,
		OptimizationState:    status.OptimizationState,
		TelemetryData:        status.TelemetryData,
		NativeArtifactOutput: status.NativeArtifactOutput,
		GitCloneMetadata:     status.GitCloneMetadata,
		LogServiceStats:      status.LogServiceStats,
	}

	stepErr := status.StepErr

	if status.State != nil {
		r.Exited = status.State.Exited
		r.OOMKilled = status.State.OOMKilled
		r.ExitCode = status.State.ExitCode
		if status.State.OOMKilled {
			stepErr = multierror.Append(stepErr, fmt.Errorf("oom killed"))
		} else if status.State.ExitCode != 0 {
			stepErr = multierror.Append(stepErr, fmt.Errorf("exit status %d", status.State.ExitCode))
		}
	}

	if status.StepErr != nil {
		r.ExitCode = 255
	}

	if stepErr != nil {
		r.Error = stepErr.Error()
	}

	// If the step was killed because its own configured timeout elapsed, tag the
	// failure as a timeout so manager-side failure strategies keyed on timeout
	// match regardless of which timeout watcher reports first. A manual abort
	// surfaces as context.Canceled and is deliberately not tagged.
	if stderrors.Is(status.StepErr, context.DeadlineExceeded) {
		r.ErrorDetails = api.TimeoutErrorDetails()
	}
	return r
}

func convertPollResponse(r *api.PollStepResponse, envs map[string]string) api.VMTaskExecutionResponse {
	return convertPollResponseWithErrorDetails(r, envs, r.ErrorDetails)
}

// readNativeArtifact reads the hcli artifact JSON written to
// HARNESS_ARTIFACT_FILE_PATH once and returns both the raw JSON string (for CI
// Manager DB persistence via upsertFromArtifactOutput) and the derived output
// variables (ARTIFACT_COUNT, ARTIFACT_BYTES, ARTIFACT_BYTES_HUMAN,
// ARTIFACT_URLS). Both are empty/nil when the step did not call hcli.
func readNativeArtifact(stepID string, envs map[string]string) (rawJSON string, vars map[string]string) {
	filePath := fmt.Sprintf("%s/%s-artifact.json", pipeline.GetSharedVolPath(), stepID)
	data, err := os.ReadFile(filePath)
	if err != nil {
		return "", nil
	}
	rawJSON = string(data)

	var out struct {
		ArtifactName string `json:"artifactName"`
		Version      string `json:"version"`
		Registry     string `json:"registry"`
		FileCount    int    `json:"fileCount"`
		TotalBytes   int64  `json:"totalBytes"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		logrus.Warnf("Failed to parse native artifact output file for step %s: %v", stepID, err)
		return rawJSON, nil
	}

	// Same URL as the Kubernetes addon: HARNESS_REGISTRY_API_URL is the app host.
	// HARNESS_HAR_URL is the package host used for uploads and is only a fallback.
	// Version is the v-prefixed value hcli wrote to the artifact file.
	baseURL := strings.TrimSuffix(artifactEnv(envs, "HARNESS_REGISTRY_API_URL"), "/")
	if baseURL == "" {
		baseURL = strings.TrimSuffix(artifactEnv(envs, "HARNESS_HAR_URL"), "/")
	}
	accountID := artifactEnv(envs, "HARNESS_ACCOUNT_ID")
	orgID := artifactEnv(envs, "HARNESS_ORG_ID")
	projectID := artifactEnv(envs, "HARNESS_PROJECT_ID")
	artifactURL := ""
	if baseURL != "" && accountID != "" && orgID != "" && projectID != "" &&
		out.Registry != "" && out.ArtifactName != "" && out.Version != "" {
		artifactURL = fmt.Sprintf("%s/ng/account/%s/module/har/orgs/%s/projects/%s/registries/%s/artifacts/%s/versions/%s/artifact_details",
			baseURL, accountID, orgID, projectID, out.Registry, out.ArtifactName, out.Version)
	}

	logrus.Infof("Native artifact output variables collected for step %s: fileCount=%d", stepID, out.FileCount)
	vars = map[string]string{
		"ARTIFACT_COUNT":       fmt.Sprintf("%d", out.FileCount),
		"ARTIFACT_BYTES":       fmt.Sprintf("%d", out.TotalBytes),
		"ARTIFACT_BYTES_HUMAN": formatBytesHuman(out.TotalBytes),
		"ARTIFACT_URLS":        artifactURL,
	}
	return rawJSON, vars
}

const (
	gitCloneMetadataFileSuffix = "-git-clone-metadata.json"
	// Receipt JSON is a handful of fields (URL, SHA, branch). Anything larger
	// is treated as invalid so a junk file cannot inflate engine memory.
	maxGitCloneMetadataBytes = 64 << 10
)

// gitCloneMetadataHostPath is the engine-owned receipt path on the host:

func gitCloneMetadataHostPath(stepID string) (string, bool) {
	if stepID == "" || stepID != filepath.Base(stepID) {
		return "", false
	}
	shared := filepath.Clean(pipeline.GetSharedVolPath())
	path := filepath.Clean(filepath.Join(shared, stepID+gitCloneMetadataFileSuffix))
	if !pathIsUnder(shared, path) {
		return "", false
	}
	return path, true
}

func pathIsUnder(root, path string) bool {
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(path))
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

// removeStaleGitCloneMetadata drops a leftover receipt from a previous
// execution of this step ID, so a run that writes nothing cannot surface
// stale metadata.
func removeStaleGitCloneMetadata(stepID string) {
	if path, ok := gitCloneMetadataHostPath(stepID); ok {
		_ = os.Remove(path)
	}
}

// injectGitCloneMetadataFileEnv always sets HARNESS_GIT_CLONE_METADATA_FILE to
// the engine-owned path (container-visible via PathConverter). A preset env
// from the step request is overwritten so the producer cannot aim the host
// reader at an arbitrary file.
func injectGitCloneMetadataFileEnv(step *spec.Step) {
	path, ok := gitCloneMetadataHostPath(step.ID)
	if !ok {
		return
	}
	if step.Envs == nil {
		step.Envs = map[string]string{}
	}
	step.Envs["HARNESS_GIT_CLONE_METADATA_FILE"] = engine.PathConverter(path)
}

// readGitCloneMetadata reads the raw JSON the drone-git image wrote at the
// engine-owned path (repo URL + commit SHA) and returns it unparsed — parsing
// happens on the manager. Returns "" when the step did not write clone
// metadata, the path escapes the shared volume, the file is not a regular
// file within maxGitCloneMetadataBytes, or it is unreadable. The file is
// removed after the attempt; the returned string is what later polls use.
// Never uses HARNESS_GIT_CLONE_METADATA_FILE as a host path.
func readGitCloneMetadata(stepID string) string {
	path, ok := gitCloneMetadataHostPath(stepID)
	if !ok {
		return ""
	}
	defer os.Remove(path) //nolint:errcheck

	// Check and read one descriptor, so the path cannot be swapped between them.
	f, err := openRegularNoFollow(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.Size() <= 0 || info.Size() > maxGitCloneMetadataBytes {
		return ""
	}
	data, err := io.ReadAll(io.LimitReader(f, maxGitCloneMetadataBytes+1))
	if err != nil || int64(len(data)) > maxGitCloneMetadataBytes {
		return ""
	}
	return string(data)
}

// mergeArtifactVars merges artifactVars into outputs and returns the result.
func mergeArtifactVars(outputs, artifactVars map[string]string) map[string]string {
	if len(artifactVars) == 0 {
		return outputs
	}
	if outputs == nil {
		return artifactVars
	}
	for k, v := range artifactVars {
		outputs[k] = v
	}
	return outputs
}

func formatBytesHuman(b int64) string {
	const unit = int64(1024)
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := unit, 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(b)/float64(div), "kMGTPE"[exp])
}

func logServiceStatsFrom(wr logstream.Writer) *api.LogServiceStats {
	s := logstream.CopyStats(wr)
	if s == nil {
		return nil
	}
	return &api.LogServiceStats{
		Open:   api.LogServiceOpStats{Count: s.Open.Count, ErrorCount: s.Open.ErrorCount, LatencyMs: s.Open.LatencyMs},
		Write:  api.LogServiceOpStats{Count: s.Write.Count, ErrorCount: s.Write.ErrorCount, LatencyMs: s.Write.LatencyMs},
		Close:  api.LogServiceOpStats{Count: s.Close.Count, ErrorCount: s.Close.ErrorCount, LatencyMs: s.Close.LatencyMs},
		Upload: api.LogServiceOpStats{Count: s.Upload.Count, ErrorCount: s.Upload.ErrorCount, LatencyMs: s.Upload.LatencyMs},
	}
}

func convertPollResponseWithErrorDetails(r *api.PollStepResponse, envs map[string]string, errorDetails *api.ErrorDetails) api.VMTaskExecutionResponse {
	if r.Error == "" {
		return api.VMTaskExecutionResponse{
			CommandExecutionStatus: api.Success,
			OutputVars:             r.Outputs,
			Artifact:               r.Artifact,
			Outputs:                r.OutputV2,
			OptimizationState:      r.OptimizationState,
			TelemetryData:          r.TelemetryData,
			NativeArtifactOutput:   r.NativeArtifactOutput,
			GitCloneMetadata:       r.GitCloneMetadata,
			LogServiceStats:        r.LogServiceStats,
		}
	}
	if report.TestSummaryAsOutputEnabled(envs) {
		return api.VMTaskExecutionResponse{
			CommandExecutionStatus: api.Failure,
			OutputVars:             r.Outputs,
			Outputs:                r.OutputV2,
			ErrorMessage:           r.Error,
			OptimizationState:      r.OptimizationState,
			TelemetryData:          withoutCoverageTelemetry(r.TelemetryData),
			ErrorDetails:           errorDetails,
			NativeArtifactOutput:   r.NativeArtifactOutput,
			GitCloneMetadata:       r.GitCloneMetadata,
			LogServiceStats:        r.LogServiceStats,
		}
	}
	return api.VMTaskExecutionResponse{
		CommandExecutionStatus: api.Failure,
		ErrorMessage:           r.Error,
		OptimizationState:      r.OptimizationState,
		ErrorDetails:           errorDetails,
		NativeArtifactOutput:   r.NativeArtifactOutput,
		GitCloneMetadata:       r.GitCloneMetadata,
		LogServiceStats:        r.LogServiceStats,
	}
}

// artifactLookupEnvs overlays step env on stage/pipeline env. Stage identity vars
// (HARNESS_ACCOUNT_ID and friends) are injected on the VM, not copied onto every
// step request, so the URL builder has to see both.
func artifactLookupEnvs(pipelineEnvs, stepEnvs map[string]string) map[string]string {
	if len(pipelineEnvs) == 0 {
		return stepEnvs
	}
	merged := make(map[string]string, len(pipelineEnvs)+len(stepEnvs))
	for k, v := range pipelineEnvs {
		merged[k] = v
	}
	for k, v := range stepEnvs {
		if strings.TrimSpace(v) != "" {
			merged[k] = v
		}
	}
	return merged
}

// artifactEnv reads a Harness identity var from the step/pipeline env map, then
// from the process environment. On VM these live on the stage env and are not
// always copied onto the step request.
func artifactEnv(envs map[string]string, key string) string {
	if v := strings.TrimSpace(envs[key]); v != "" {
		return v
	}
	return strings.TrimSpace(os.Getenv(key))
}
