package errors

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestInvokeHcliEvaluateUsesHarnessCLI(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test helper uses a shell script")
	}

	dir := t.TempDir()
	argsPath := filepath.Join(dir, "args")
	script := `#!/bin/sh
printf '%s\n' "$@" > "$HARNESS_CLI_ARGS_FILE"
printf '%s' '{"matched":true,"category":"infra","subcategory":"timeout","message":"step timed out","matched_rule":"rule-1","source":"custom","rule_count":2}'
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "harness"), []byte(script), 0755))
	t.Setenv("PATH", dir)
	t.Setenv("HARNESS_CLI_ARGS_FILE", argsPath)

	result, err := InvokeHcliEvaluate(t.Context(), "rules.yaml", "cache", "stdout.log", "stderr.log",
		1, "step-1", "stage-1", "pipeline-1")
	require.NoError(t, err)
	require.Equal(t, &EvaluationResult{
		Matched:     true,
		Category:    "infra",
		Subcategory: "timeout",
		Message:     "step timed out",
		MatchedRule: "rule-1",
		Source:      "custom",
		RuleCount:   2,
	}, result)

	argsOutput, err := os.ReadFile(argsPath)
	require.NoError(t, err)
	require.Equal(t, []string{
		"execute",
		"error:evaluate",
		"--yaml-path=rules.yaml",
		"--cache-dir=cache",
		"--stdout-path=stdout.log",
		"--stderr-path=stderr.log",
		"--exit-code=1",
		"--step-id=step-1",
		"--stage-id=stage-1",
		"--pipeline-id=pipeline-1",
	}, strings.Split(strings.TrimSpace(string(argsOutput)), "\n"))
}

func TestInvokeHcliEvaluateOutcomes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test helper uses shell scripts")
	}

	tests := []struct {
		name       string
		script     string
		wantResult *EvaluationResult
		wantErr    string
	}{
		{
			name:   "no match",
			script: "printf '%s' '{\"matched\":false,\"rule_count\":3}'",
		},
		{
			name:       "evaluation timed out",
			script:     "printf '%s' '{\"matched\":false,\"timed_out\":true,\"rule_count\":4}'",
			wantResult: &EvaluationResult{RuleCount: 4, TimedOut: true},
		},
		{
			name:    "command failure includes stderr",
			script:  "printf 'failed to read rules' >&2; exit 1",
			wantErr: "failed to read rules",
		},
		{
			name:    "invalid JSON",
			script:  "printf 'not-json'",
			wantErr: "failed to parse harness execute error:evaluate output",
		},
		{
			name:    "evaluation error",
			script:  "printf '%s' '{\"matched\":false,\"error\":\"invalid rules\"}'",
			wantErr: "harness execute error:evaluate error: invalid rules",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			script := "#!/bin/sh\n" + tt.script + "\n"
			require.NoError(t, os.WriteFile(filepath.Join(dir, "harness"), []byte(script), 0755))
			t.Setenv("PATH", dir)

			result, err := InvokeHcliEvaluate(t.Context(), "rules.yaml", "cache", "stdout.log", "stderr.log",
				1, "step-1", "stage-1", "pipeline-1")
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				require.Nil(t, result)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.wantResult, result)
		})
	}
}

func TestInvokeHcliEvaluateContextCancellation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test helper uses a shell script")
	}

	dir := t.TempDir()
	script := "#!/bin/sh\nprintf '%s' '{\"matched\":true}'\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "harness"), []byte(script), 0755))
	t.Setenv("PATH", dir)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	result, err := InvokeHcliEvaluate(ctx, "rules.yaml", "cache", "stdout.log", "stderr.log",
		1, "step-1", "stage-1", "pipeline-1")
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, result)
}

func TestInvokeHcliEvaluateFallsBackToHcli(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test helper uses a shell script")
	}

	dir := t.TempDir()
	argsPath := filepath.Join(dir, "args")
	script := `#!/bin/sh
printf '%s\n' "$@" > "$HCLI_ARGS_FILE"
printf '%s' '{"matched":true,"category":"BUILD","subcategory":"MAVEN","matched_rule":"legacy-rule","rule_count":1}'
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "hcli"), []byte(script), 0755))
	t.Setenv("PATH", dir)
	t.Setenv("HCLI_ARGS_FILE", argsPath)

	_, harnessErr := exec.LookPath("harness")
	require.Error(t, harnessErr, "harness CLI must not exist for the fallback test")
	_, hcliErr := exec.LookPath("hcli")
	require.NoError(t, hcliErr, "hcli must exist for the fallback test")

	result, err := InvokeHcliEvaluate(t.Context(), "rules.yaml", "cache", "stdout.log", "stderr.log",
		1, "step-1", "stage-1", "pipeline-1")
	require.NoError(t, err)
	require.Equal(t, "BUILD", result.Category)
	require.Equal(t, "legacy-rule", result.MatchedRule)

	argsOutput, err := os.ReadFile(argsPath)
	require.NoError(t, err)
	require.Equal(t, []string{
		"errors",
		"evaluate",
		"--yaml-path=rules.yaml",
		"--cache-dir=cache",
		"--stdout-path=stdout.log",
		"--stderr-path=stderr.log",
		"--exit-code=1",
		"--step-id=step-1",
		"--stage-id=stage-1",
		"--pipeline-id=pipeline-1",
	}, strings.Split(strings.TrimSpace(string(argsOutput)), "\n"))
}
