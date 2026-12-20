// Copyright 2026 Harness Inc. All rights reserved.
// Use of this source code is governed by the PolyForm Free Trial 1.0.0 license
// that can be found in the licenses directory at the root of this repository, also available at
// https://polyformproject.org/wp-content/uploads/2020/05/PolyForm-Free-Trial-1.0.0.txt.

package runtime

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"

	"github.com/harness/lite-engine/engine"
	"github.com/harness/lite-engine/engine/spec"
	"github.com/harness/lite-engine/pipeline"
	"github.com/harness/ti-client/types"
	"github.com/sirupsen/logrus"
)

const (
	coverageTelemetryEnv   = "HARNESS_COVERAGE_TELEMETRY_FILE"
	maxCoverageMarkerBytes = 64 << 10
)

// Detached steps report no telemetry, so they get no marker that could be left behind.
func setCoverageTelemetryEnv(step *spec.Step) string {
	if step.Detach {
		return ""
	}
	if step.Envs == nil {
		step.Envs = map[string]string{}
	}
	path := fmt.Sprintf("%s/%s-coverage-telemetry.json", pipeline.GetSharedVolPath(), step.ID)
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		logrus.WithError(err).WithField("path", path).Warnln("failed to remove stale coverage telemetry marker")
	}
	step.Envs[coverageTelemetryEnv] = engine.PathConverter(path)
	return path
}

func fillCoverageTelemetry(path string, telemetryData *types.TelemetryData) {
	if path == "" {
		return
	}
	defer os.Remove(path) //nolint:errcheck

	f, err := openRegularNoFollow(path)
	if err != nil {
		if !os.IsNotExist(err) {
			logrus.WithError(err).WithField("path", path).Warnln("failed to open coverage telemetry marker")
		}
		return
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxCoverageMarkerBytes+1))
	if err != nil {
		logrus.WithError(err).WithField("path", path).Warnln("failed to read coverage telemetry marker")
		return
	}
	if len(data) > maxCoverageMarkerBytes {
		logrus.WithField("path", path).WithField("max_bytes", maxCoverageMarkerBytes).
			Warnln("coverage telemetry marker is too large, ignoring it")
		return
	}

	// The JSON keys must match the marker written by the harness CLI and hcli.
	var m types.CoverageMetaData
	if err := json.Unmarshal(data, &m); err != nil {
		logrus.WithError(err).WithField("path", path).Warnln("failed to parse coverage telemetry marker")
		return
	}
	var targets []types.CoverageTarget
	for _, t := range m.Targets {
		// ci-manager and the K8s addon carry counts as int32.
		if t.ReportCount >= 1 && t.ReportCount <= math.MaxInt32 {
			targets = append(targets, t)
		}
	}
	if len(targets) == 0 {
		return
	}
	telemetryData.CoverageMetaData = types.CoverageMetaData{Uploaded: true, Targets: targets}
}
