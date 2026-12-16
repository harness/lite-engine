package errors

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/harness/lite-engine/api"
	"github.com/harness/lite-engine/pipeline"
	"github.com/stretchr/testify/require"
)

func TestResolveErrorsYAMLPathPriority(t *testing.T) {
	workdir := t.TempDir()
	t.Setenv("HARNESS_WORKDIR", workdir)
	pipelinePath := writeRulesFile(t, filepath.Join(workdir, "pipeline.yaml"))
	stepPath := writeRulesFile(t, filepath.Join(workdir, "step.yaml"))
	systemPath := writeRulesFile(t, filepath.Join(workdir, "system.yaml"))
	step := &api.StartStepRequest{Envs: map[string]string{HarnessErrorsYAMLPathEnv: stepPath}}

	t.Setenv(HarnessErrorsYAMLPathEnv, systemPath)
	path, err := ResolveErrorsYAMLPath(step, map[string]string{HarnessErrorsYAMLPathEnv: pipelinePath})
	require.NoError(t, err)
	require.Equal(t, pipelinePath, path)

	path, err = ResolveErrorsYAMLPath(step, map[string]string{})
	require.NoError(t, err)
	require.Equal(t, stepPath, path)

	step.Envs = nil
	path, err = ResolveErrorsYAMLPath(step, map[string]string{})
	require.NoError(t, err)
	require.Equal(t, systemPath, path)
}

func TestResolveErrorsYAMLPathWorkspaceSources(t *testing.T) {
	tests := []struct {
		name      string
		configure func(*api.StartStepRequest, map[string]string, string)
		sharedVol bool
	}{
		{
			name: "step drone workspace",
			configure: func(step *api.StartStepRequest, _ map[string]string, workspace string) {
				step.Envs[DroneWorkspaceEnv] = workspace
			},
		},
		{
			name: "pipeline drone workspace",
			configure: func(step *api.StartStepRequest, pipelineEnvs map[string]string, workspace string) {
				pipelineEnvs[DroneWorkspaceEnv] = workspace
			},
		},
		{
			name: "step harness workspace",
			configure: func(step *api.StartStepRequest, _ map[string]string, workspace string) {
				step.Envs[HarnessWorkspaceEnv] = workspace
			},
		},
		{
			name: "pipeline harness workspace",
			configure: func(step *api.StartStepRequest, pipelineEnvs map[string]string, workspace string) {
				pipelineEnvs[HarnessWorkspaceEnv] = workspace
			},
		},
		{
			name: "step working directory",
			configure: func(step *api.StartStepRequest, _ map[string]string, workspace string) {
				step.WorkingDir = workspace
			},
		},
		{
			name:      "shared volume fallback",
			configure: func(_ *api.StartStepRequest, _ map[string]string, _ string) {},
			sharedVol: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			workdir := t.TempDir()
			t.Setenv("HARNESS_WORKDIR", workdir)
			t.Setenv(HarnessErrorsYAMLPathEnv, "")
			workspace := filepath.Join(workdir, "workspace")
			if tt.sharedVol {
				workspace = pipeline.GetSharedVolPath()
			}
			yamlPath := writeRulesFile(t, filepath.Join(workspace, DefaultErrorsYAMLPath))
			step := &api.StartStepRequest{Envs: map[string]string{}}
			pipelineEnvs := map[string]string{}
			tt.configure(step, pipelineEnvs, workspace)

			path, err := ResolveErrorsYAMLPath(step, pipelineEnvs)
			require.NoError(t, err)
			require.Equal(t, yamlPath, path)
		})
	}
}

func TestResolveErrorsYAMLPathFallbacksAndErrors(t *testing.T) {
	workdir := t.TempDir()
	t.Setenv("HARNESS_WORKDIR", workdir)
	workspace := filepath.Join(workdir, "workspace")
	step := &api.StartStepRequest{Envs: map[string]string{DroneWorkspaceEnv: workspace}}

	t.Setenv(HarnessErrorsYAMLPathEnv, filepath.Join(workdir, "missing.yaml"))
	ymlPath := writeRulesFile(t, filepath.Join(workspace, DefaultErrorsYMLPath))
	path, err := ResolveErrorsYAMLPath(step, map[string]string{})
	require.NoError(t, err)
	require.Equal(t, ymlPath, path)

	require.NoError(t, os.Remove(ymlPath))
	_, err = ResolveErrorsYAMLPath(step, map[string]string{})
	require.ErrorContains(t, err, "errors YAML file not found at default locations")
}

func TestGetEnvNilMap(t *testing.T) {
	require.Empty(t, getEnv(nil, "unused"))
}

func writeRulesFile(t *testing.T, path string) string {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0755))
	require.NoError(t, os.WriteFile(path, []byte("version: \"1\"\nruleGroups: []\n"), 0644))
	return path
}
