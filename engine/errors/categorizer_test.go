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

func TestCategorizeErrorWithTimeoutHandlesCLIError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test helper uses a shell script")
	}

	workdir := t.TempDir()
	t.Setenv("HARNESS_WORKDIR", workdir)
	binDir := t.TempDir()
	script := "#!/bin/sh\nprintf 'not-json'\n"
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "harness"), []byte(script), 0755))
	t.Setenv("PATH", binDir)

	rulesPath := filepath.Join(workdir, "errors.yaml")
	require.NoError(t, os.WriteFile(rulesPath, []byte("version: \"1\"\nruleGroups: []\n"), 0644))
	step := &api.StartStepRequest{ID: "step-cli-error", Envs: map[string]string{
		logutil.CustomErrorCategorizationEnvVar: "true",
		HarnessErrorsYAMLPathEnv:                rulesPath,
	}}

	require.Nil(t, CategorizeErrorWithTimeout(step, 1, map[string]string{}))
}
