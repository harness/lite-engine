// Copyright 2026 Harness Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package runtime

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/harness/lite-engine/api"
	"github.com/harness/lite-engine/engine/logutil"
	"github.com/harness/lite-engine/engine/spec"
	"github.com/harness/lite-engine/logstream"
	"github.com/harness/lite-engine/pipeline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStepExecutorStatelessRunCategorizesFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test helper uses a shell script")
	}

	workdir := t.TempDir()
	t.Setenv("HARNESS_WORKDIR", workdir)
	require.NoError(t, os.MkdirAll(pipeline.GetSharedVolPath(), 0755))

	binDir := t.TempDir()
	harnessScript := `#!/bin/sh
printf '%s' '{"matched":true,"category":"BUILD","subcategory":"MAVEN","message":"Maven Build Failed","matched_rule":"Local Docker Rule","source":"custom","rule_count":1}'
`
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "harness"), []byte(harnessScript), 0755))
	t.Setenv("PATH", binDir)

	yamlPath := filepath.Join(workdir, "errors.yaml")
	require.NoError(t, os.WriteFile(yamlPath, []byte("version: \"1\"\nruleGroups: []\n"), 0644))

	req := &api.StartStepRequest{
		ID:         "stateless-error-categorization",
		Name:       "failing-step",
		Kind:       api.Run,
		WorkingDir: workdir,
		Envs: map[string]string{
			logutil.CustomErrorCategorizationEnvVar: "true",
		},
		Run: api.RunConfig{
			Entrypoint: []string{"/bin/sh", "-c"},
			Command:    []string{"echo 'BUILD FAILED'; exit 1"},
		},
	}
	disableDocker := false
	cfg := &spec.PipelineConfig{
		EnableDockerSetup: &disableDocker,
		Envs: map[string]string{
			logutil.CustomErrorCategorizationEnvVar: "true",
			"HARNESS_ERRORS_YAML_PATH":              yamlPath,
		},
	}

	resp, err := NewStepExecutorStateless().Run(context.Background(), req, cfg, nil, logstream.NopWriter())
	require.NoError(t, err)
	assert.Equal(t, api.Failure, resp.CommandExecutionStatus)
	require.NotNil(t, resp.ErrorDetails)
	assert.Equal(t, "BUILD", resp.ErrorDetails.FailureType)
	assert.Equal(t, "MAVEN", resp.ErrorDetails.FailureSubType)
	assert.Equal(t, "Maven Build Failed", resp.ErrorDetails.Message)
	assert.Equal(t, "Local Docker Rule", resp.ErrorDetails.MatchedRule)
	assert.Equal(t, "custom", resp.ErrorDetails.Source)
	assert.Equal(t, int32(1), resp.ErrorDetails.RuleCount)
	assert.Positive(t, resp.ErrorDetails.StdoutSizeBytes)
	assert.False(t, resp.ErrorDetails.TimedOut)
}

func TestStepExecutorStatelessRunRejectsEmptyID(t *testing.T) {
	resp, err := NewStepExecutorStateless().Run(context.Background(), &api.StartStepRequest{},
		&spec.PipelineConfig{}, nil, logstream.NopWriter())
	require.ErrorContains(t, err, "ID needs to be set")
	assert.Empty(t, resp)
}

func TestStepExecutorStatelessRunPreservesTimeoutDetails(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test helper uses a shell script")
	}

	workdir := t.TempDir()
	t.Setenv("HARNESS_WORKDIR", workdir)
	t.Setenv("PATH", "/usr/bin:/bin")
	require.NoError(t, os.MkdirAll(pipeline.GetSharedVolPath(), 0755))
	yamlPath := filepath.Join(workdir, "errors.yaml")
	require.NoError(t, os.WriteFile(yamlPath, []byte("version: \"1\"\nruleGroups: []\n"), 0644))

	req := &api.StartStepRequest{
		ID:         "stateless-timeout",
		Name:       "timeout-step",
		Kind:       api.Run,
		WorkingDir: workdir,
		Timeout:    1,
		Envs: map[string]string{
			logutil.CustomErrorCategorizationEnvVar: "true",
		},
		Run: api.RunConfig{
			Entrypoint: []string{"/bin/sh", "-c"},
			Command:    []string{"sleep 2"},
		},
	}
	disableDocker := false
	cfg := &spec.PipelineConfig{
		EnableDockerSetup: &disableDocker,
		Envs: map[string]string{
			logutil.CustomErrorCategorizationEnvVar: "true",
			"HARNESS_ERRORS_YAML_PATH":              yamlPath,
		},
	}

	resp, err := NewStepExecutorStateless().Run(context.Background(), req, cfg, nil, logstream.NopWriter())
	require.NoError(t, err)
	require.NotNil(t, resp.ErrorDetails)
	assert.Equal(t, api.FailureTypeTimeout, resp.ErrorDetails.FailureType)
	assert.Equal(t, api.StepTimeoutMessage, resp.ErrorDetails.Message)
	assert.True(t, resp.ErrorDetails.TimedOut)
}
