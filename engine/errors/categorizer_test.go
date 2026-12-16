package errors

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/harness/lite-engine/api"
	"github.com/harness/lite-engine/engine/logutil"
	"github.com/stretchr/testify/require"
)

func TestCategorizeErrorWithTimeout(t *testing.T) {
	t.Run("disabled", func(t *testing.T) {
		step := &api.StartStepRequest{ID: "step-1", Envs: map[string]string{}}
		require.Nil(t, CategorizeErrorWithTimeout(step, 1, map[string]string{}))
	})

	t.Run("matched result and log metrics", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("test helper uses a shell script")
		}
		workdir := t.TempDir()
		t.Setenv("HARNESS_WORKDIR", workdir)
		binDir := t.TempDir()
		script := `#!/bin/sh
printf '%s' '{"matched":true,"category":"build","subcategory":"maven","message":"build failed","matched_rule":"rule-1","source":"custom","rule_count":1}'
`
		require.NoError(t, os.WriteFile(filepath.Join(binDir, "harness"), []byte(script), 0755))
		t.Setenv("PATH", binDir)

		yamlPath := filepath.Join(workdir, "errors.yaml")
		require.NoError(t, os.WriteFile(yamlPath, []byte("version: \"1\"\nruleGroups: []\n"), 0644))
		require.NoError(t, logutil.EnsureLogDirectory())
		stdoutPath := logutil.GetStdoutLogFilePath("step-1")
		stderrPath := logutil.GetStderrLogFilePath("step-1")
		require.NoError(t, os.WriteFile(stdoutPath, []byte("BUILD FAILED\n"), 0644))
		require.NoError(t, os.WriteFile(stderrPath, []byte("compiler error\n"), 0644))

		step := &api.StartStepRequest{ID: "step-1", Envs: map[string]string{}}
		details := CategorizeErrorWithTimeout(step, 1, map[string]string{
			logutil.CustomErrorCategorizationEnvVar: "true",
			HarnessErrorsYAMLPathEnv:                yamlPath,
		})
		require.NotNil(t, details)
		require.Equal(t, "BUILD", details.FailureType)
		require.Equal(t, "MAVEN", details.FailureSubType)
		require.Equal(t, "build failed", details.Message)
		require.Equal(t, "rule-1", details.MatchedRule)
		require.Equal(t, "custom", details.Source)
		require.Equal(t, int32(1), details.RuleCount)
		require.Equal(t, int64(len("BUILD FAILED\n")), details.StdoutSizeBytes)
		require.Equal(t, int64(len("compiler error\n")), details.StderrSizeBytes)
		require.False(t, details.TimedOut)
	})

	t.Run("missing rules file", func(t *testing.T) {
		workdir := t.TempDir()
		t.Setenv("HARNESS_WORKDIR", workdir)
		step := &api.StartStepRequest{ID: "step-1", Envs: map[string]string{
			logutil.CustomErrorCategorizationEnvVar: "true",
			DroneWorkspaceEnv:                       workdir,
		}}
		require.Nil(t, CategorizeErrorWithTimeout(step, 1, map[string]string{}))
	})
}

func TestToErrorDetails(t *testing.T) {
	require.Nil(t, toErrorDetails(categorizationResult{}, 0, 0))

	details := toErrorDetails(categorizationResult{
		result: &EvaluationResult{
			Matched: true, Category: "build", Subcategory: "maven", Message: "failed",
			MatchedRule: "rule-1", Source: "custom", RuleCount: 2,
		},
		durationMs: 25,
	}, 100, 50)
	require.Equal(t, "BUILD", details.FailureType)
	require.Equal(t, "MAVEN", details.FailureSubType)
	require.Equal(t, "failed", details.Message)
	require.Equal(t, "rule-1", details.MatchedRule)
	require.Equal(t, "custom", details.Source)
	require.Equal(t, int32(2), details.RuleCount)
	require.Equal(t, int64(25), details.EvaluationDurationMs)
	require.Equal(t, int64(100), details.StdoutSizeBytes)
	require.Equal(t, int64(50), details.StderrSizeBytes)

	timedOut := toErrorDetails(categorizationResult{durationMs: 10, timedOut: true}, 1, 2)
	require.True(t, timedOut.TimedOut)
	require.Equal(t, int64(10), timedOut.EvaluationDurationMs)
}

func TestStepIdentifiers(t *testing.T) {
	step := &api.StartStepRequest{}
	step.TIConfig.StageID = "ti-stage"
	step.TIConfig.PipelineID = "ti-pipeline"
	step.Envs = map[string]string{
		"HARNESS_STAGE_ID":    "env-stage",
		"HARNESS_PIPELINE_ID": "env-pipeline",
	}
	require.Equal(t, "ti-stage", getStageID(step))
	require.Equal(t, "ti-pipeline", getPipelineID(step))

	step.TIConfig.StageID = ""
	step.TIConfig.PipelineID = ""
	require.Equal(t, "env-stage", getStageID(step))
	require.Equal(t, "env-pipeline", getPipelineID(step))

	step.Envs = nil
	require.Empty(t, getStageID(step))
	require.Empty(t, getPipelineID(step))
	require.Empty(t, normalizeEnumName(""))
	require.Equal(t, "BUILD", normalizeEnumName("build"))
}
