// Copyright 2022 Drone.IO Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package runtime

import (
	"context"
	"io"

	"github.com/harness/lite-engine/api"
	"github.com/harness/lite-engine/engine"
	"github.com/harness/lite-engine/engine/docker"
	errorcat "github.com/harness/lite-engine/engine/errors"
	"github.com/harness/lite-engine/engine/logutil"
	"github.com/harness/lite-engine/engine/spec"
	"github.com/harness/lite-engine/errors"
	"github.com/harness/lite-engine/logstream"
	"github.com/harness/lite-engine/pipeline"
	"github.com/harness/ti-client/types"
	"github.com/moby/moby/client"
	"github.com/sirupsen/logrus"

	"github.com/drone/runner-go/pipeline/runtime"
	tiCfg "github.com/harness/lite-engine/ti/config"
)

type StepExecutorStateless struct {
	stepStatus StepStatus
}

func NewStepExecutorStateless() *StepExecutorStateless {
	return &StepExecutorStateless{
		stepStatus: StepStatus{},
	}
}

func (e *StepExecutorStateless) Status() StepStatus {
	return e.stepStatus
}

func (e *StepExecutorStateless) Run(
	ctx context.Context,
	r *api.StartStepRequest,
	cfg *spec.PipelineConfig,
	dockerClient client.APIClient,
	writer logstream.Writer,
) (api.VMTaskExecutionResponse, error) {
	if r.ID == "" {
		return api.VMTaskExecutionResponse{}, &errors.BadRequestError{Msg: "ID needs to be set"}
	}

	maskHarToken(r)
	e.stepStatus = StepStatus{Status: Running}

	state, outputs, envs, artifact, outputV2, telemetryData, optimizationState, stepErr := e.executeStep(ctx, r, cfg, dockerClient, writer)
	gitCloneMetadata := readGitCloneMetadata(r.ID)
	e.stepStatus = StepStatus{Status: Complete, State: state, StepErr: stepErr, Outputs: outputs, Envs: envs,
		Artifact: artifact, OutputV2: outputV2, OptimizationState: optimizationState, TelemetryData: telemetryData,
		GitCloneMetadata: gitCloneMetadata}

	// Post annotations if step succeeded and feature is enabled
	// Posting is done synchronously since we're returning the final result immediately.
	ffEnabled := isAnnotationsEnabled(r.Envs)
	if stepErr == nil && state != nil && state.ExitCode == 0 && ffEnabled {
		logrus.WithContext(ctx).WithField("id", r.ID).Infoln("ANNOTATIONS: posting annotations for local/docker execution")
		postAnnotationsToPipeline(ctx, r)
	}

	pollResponse := convertStatus(e.stepStatus)
	errorDetails := pollResponse.ErrorDetails
	if errorDetails == nil && (pollResponse.Error != "" || (state != nil && state.ExitCode != 0)) {
		exitCode := 1
		if state != nil {
			exitCode = state.ExitCode
		}
		errorDetails = errorcat.CategorizeErrorWithTimeout(r, exitCode, cfg.Envs)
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
	return convertPollResponseWithErrorDetails(pollResponse, r.Envs, errorDetails), nil
}

func (e *StepExecutorStateless) executeStep( //nolint:gocritic
	ctx context.Context,
	r *api.StartStepRequest,
	cfg *spec.PipelineConfig,
	dockerClient client.APIClient,
	writer logstream.Writer,
) (*runtime.State, map[string]string,
	map[string]string, []byte, []*api.OutputV2, *types.TelemetryData, string, error) {
	runFunc := func(ctx context.Context, step *spec.Step, output io.Writer, isDrone bool, isHosted bool) (*runtime.State, error) {
		return engine.RunStep(ctx, engine.Opts{Opts: docker.Opts{DockerClient: dockerClient}}, step, output, cfg, isDrone, isHosted)
	}
	//  Temporary: this should be removed once we have a better way of handling test intelligence.
	tiConfig := getTiCfg(&r.TIConfig, &r.MtlsConfig, r.Envs)

	r.DeleteTempStepFiles = true
	logResilience := cfg.Envs[logServiceResilienceFF] == trueValue
	return executeStepHelper(ctx, r, runFunc, writer, tiConfig, true, logResilience)
}

func getTiCfg(t *api.TIConfig, mtlsConfig *spec.MtlsConfig, envs map[string]string) *tiCfg.Cfg {
	var clientCert, clientCertKey string
	if mtlsConfig != nil {
		clientCert = mtlsConfig.ClientCert
		clientCertKey = mtlsConfig.ClientCertKey
	}
	// Extract parent unique ID from environment variables
	parentUniqueID := ""
	if envs != nil {
		parentUniqueID = envs["HARNESS_PARENT_UNIQUE_ID"]
	}
	cfg := tiCfg.New(t.URL, t.Token, t.AccountID, t.OrgID, t.ProjectID, t.PipelineID, t.BuildID, t.StageID, t.Repo,
		t.Sha, t.CommitLink, t.SourceBranch, t.TargetBranch, t.CommitBranch, pipeline.GetSharedVolPath(), parentUniqueID, false, clientCert, clientCertKey)
	return &cfg
}
