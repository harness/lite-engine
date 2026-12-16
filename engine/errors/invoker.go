// Copyright 2026 Drone.IO Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package errors

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strconv"
	"strings"

	"github.com/sirupsen/logrus"
)

// EvaluationResult mirrors the JSON response from `harness execute error:evaluate`.
// Field tags use snake_case to match the Harness CLI's JSON output format.
type EvaluationResult struct {
	Matched     bool   `json:"matched"`
	Category    string `json:"category,omitempty"`
	Subcategory string `json:"subcategory,omitempty"`
	Message     string `json:"message,omitempty"`
	MatchedRule string `json:"matched_rule,omitempty"`
	Source      string `json:"source,omitempty"`
	RuleCount   int32  `json:"rule_count,omitempty"`
	TimedOut    bool   `json:"timed_out,omitempty"`
	Error       string `json:"error,omitempty"`
}

// InvokeHcliEvaluate runs `harness execute error:evaluate` as a subprocess and parses its JSON output.
// Returns nil result (not an error) when no rule matched and the Harness CLI did not time out.
// The ctx deadline is propagated to the subprocess via exec.CommandContext.
func InvokeHcliEvaluate(ctx context.Context, yamlPath, cacheDir, stdoutPath, stderrPath string,
	exitCode int, stepID, stageID, pipelineID string) (*EvaluationResult, error) {
	cmdArgs := []string{
		"execute", "error:evaluate",
		"--yaml-path=" + yamlPath,
		"--cache-dir=" + cacheDir,
		"--stdout-path=" + stdoutPath,
		"--stderr-path=" + stderrPath,
		"--exit-code=" + strconv.Itoa(exitCode),
		"--step-id=" + stepID,
		"--stage-id=" + stageID,
		"--pipeline-id=" + pipelineID,
	}

	logrus.WithFields(logrus.Fields{
		"step_id":   stepID,
		"yaml_path": yamlPath,
		"exit_code": exitCode,
	}).Infoln("Running harness execute error:evaluate")

	cmd := exec.CommandContext(ctx, "harness", cmdArgs...)
	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf

	output, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			logrus.WithFields(logrus.Fields{
				"step_id": stepID,
			}).Warnln("harness execute error:evaluate timed out")
			return nil, fmt.Errorf("harness execute error:evaluate timed out: %w", ctx.Err())
		}
		stderrStr := strings.TrimSpace(stderrBuf.String())
		logrus.WithFields(logrus.Fields{
			"step_id": stepID,
			"error":   err,
			"stderr":  stderrStr,
		}).Warnln("harness execute error:evaluate command failed")
		return nil, fmt.Errorf("harness execute error:evaluate failed: %w (stderr: %s)", err, stderrStr)
	}

	logrus.WithFields(logrus.Fields{
		"step_id":    stepID,
		"raw_output": strings.TrimSpace(string(output)),
	}).Infoln("Harness CLI evaluation returned")

	var result EvaluationResult
	if err := json.Unmarshal(output, &result); err != nil {
		logrus.WithFields(logrus.Fields{
			"step_id":    stepID,
			"raw_output": strings.TrimSpace(string(output)),
			"stderr":     strings.TrimSpace(stderrBuf.String()),
		}).Warnln("harness returned non-JSON output")
		return nil, fmt.Errorf("failed to parse harness execute error:evaluate output: %w", err)
	}

	if result.Error != "" {
		return nil, fmt.Errorf("harness execute error:evaluate error: %s", result.Error)
	}

	if !result.Matched && !result.TimedOut {
		return nil, nil
	}

	return &result, nil
}
