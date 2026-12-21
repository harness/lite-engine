package errors

import (
	"os"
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
