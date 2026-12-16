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
	return convertPollResponse(pollResponse, r.Envs), nil
}

func (e *StepExecutorStateless) executeStep( //nolint:gocritic
	ctx context.Context,
	r *api.StartStepRequest,
	cfg *spec.PipelineConfig,
	dockerClient client.APIClient,
	writer logstream.Writer,
) (*runtime.State, map[string]string,
	map[string]string, []byte, []*api.OutputV2, *types.TelemetryData, string, error) {
	// Host-only BI: allocate a per-execution port when the caller has not already
	// set CACHE_SERVICE_HTTPS_BIND (Unified runner applies stage-scoped ports).
	// Pass nil so ApplyStatelessBIHostEnvs uses a local BIHostState — Stateless
	// shares no process-global port. Detached host BI PIDs are tracked under
	// HARNESS_BI_STAGE_KEY on the global BIHostState; Unified runner EndTransaction
	// calls CleanupKey for that stage.
	envs, biErr := pipeline.ApplyStatelessBIHostEnvs(r.Envs, nil)
	if biErr != nil {
		return nil, nil, nil, nil, nil, nil, "", biErr
	}
	r.Envs = envs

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
