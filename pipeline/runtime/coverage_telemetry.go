// Copyright 2026 Harness Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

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

// The JSON keys must match the marker written by the harness CLI and hcli.
type coverageTelemetryMarker struct {
	Uploaded bool                   `json:"uploaded"`
	Targets  []types.CoverageTarget `json:"targets"`
}

func setCoverageTelemetryEnv(step *spec.Step) string {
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

// fillCoverageTelemetry lifts the marker, if the step wrote one, into
// telemetryData and deletes it. Missing or malformed markers are ignored.
func fillCoverageTelemetry(path string, telemetryData *types.TelemetryData) {
	if telemetryData == nil {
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
	if err != nil || len(data) > maxCoverageMarkerBytes {
		logrus.WithError(err).WithField("path", path).Warnln("failed to read coverage telemetry marker")
		return
	}

	var m coverageTelemetryMarker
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

// Failed steps report no coverage; only the test-summary failure path forwards telemetry at all.
func withoutCoverageTelemetry(t *types.TelemetryData) *types.TelemetryData {
	if t == nil || !t.CoverageMetaData.Uploaded {
		return t
	}
	stripped := *t
	stripped.CoverageMetaData = types.CoverageMetaData{}
	return &stripped
}
