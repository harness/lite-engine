// Copyright 2026 Harness Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package runtime

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/harness/lite-engine/api"
	"github.com/harness/lite-engine/engine"
	"github.com/harness/lite-engine/engine/spec"
	"github.com/harness/lite-engine/pipeline"
	"github.com/harness/ti-client/types"
	"github.com/stretchr/testify/require"
)

func TestSetCoverageTelemetryEnv(t *testing.T) {
	t.Setenv("HARNESS_WORKDIR", t.TempDir())
	step := &spec.Step{ID: "step1"}
	staleMarker := filepath.Join(pipeline.GetSharedVolPath(), "step1-coverage-telemetry.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(staleMarker), 0o755))
	require.NoError(t, os.WriteFile(staleMarker, []byte("stale"), 0o644))

	path := setCoverageTelemetryEnv(step)

	require.Equal(t, staleMarker, path)
	require.Equal(t, engine.PathConverter(path), step.Envs[coverageTelemetryEnv])
	_, err := os.Stat(staleMarker)
	require.True(t, os.IsNotExist(err), "stale marker must be removed before the step starts")
}

func TestFillCoverageTelemetry(t *testing.T) {
	const full = `{"uploaded":true,"targets":[` +
		`{"provider":"github","owner":"o","identifier":"r","commit":"a","report_count":3,"uploaded_at":42},` +
		`{"provider":"github","owner":"o","identifier":"r","commit":"b","report_count":1,"uploaded_at":43}]}`
	fullWant := types.CoverageMetaData{Uploaded: true, Targets: []types.CoverageTarget{
		{Provider: "github", Owner: "o", Identifier: "r", Commit: "a", ReportCount: 3, UploadedAt: 42},
		{Provider: "github", Owner: "o", Identifier: "r", Commit: "b", ReportCount: 1, UploadedAt: 43},
	}}

	for _, tc := range []struct {
		name string
		body string
		want types.CoverageMetaData
	}{
		{name: "full marker", body: full, want: fullWant},
		{
			name: "invalid counts are dropped",
			body: `{"uploaded":true,"targets":[{"commit":"zero","report_count":0},{"commit":"neg","report_count":-1},` +
				`{"commit":"huge","report_count":2147483648},{"commit":"ok","report_count":2}]}`,
			want: types.CoverageMetaData{Uploaded: true, Targets: []types.CoverageTarget{{Commit: "ok", ReportCount: 2}}},
		},
		{name: "no valid target", body: `{"uploaded":true,"targets":[{"commit":"a","report_count":0}]}`},
		{name: "no targets", body: `{"uploaded":true}`},
		{name: "malformed json", body: "{"},
		{name: "larger than the size cap", body: `{"targets":[{"provider":"` + strings.Repeat("a", maxCoverageMarkerBytes) + `"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "marker.json")
			require.NoError(t, os.WriteFile(path, []byte(tc.body), 0o600))
			td := &types.TelemetryData{}

			fillCoverageTelemetry(path, td)

			require.Equal(t, tc.want, td.CoverageMetaData)
			_, err := os.Stat(path)
			require.True(t, os.IsNotExist(err), "marker must be removed after it is read")
		})
	}

	t.Run("missing file", func(t *testing.T) {
		td := &types.TelemetryData{}
		fillCoverageTelemetry(filepath.Join(t.TempDir(), "missing.json"), td)
		require.Equal(t, types.CoverageMetaData{}, td.CoverageMetaData)
	})

	t.Run("symlink is not followed", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "real.json")
		require.NoError(t, os.WriteFile(target, []byte(full), 0o600))
		link := filepath.Join(dir, "marker.json")
		require.NoError(t, os.Symlink(target, link))
		td := &types.TelemetryData{}

		fillCoverageTelemetry(link, td)

		require.Equal(t, types.CoverageMetaData{}, td.CoverageMetaData)
	})

	t.Run("nil telemetry is a no-op", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "marker.json")
		require.NoError(t, os.WriteFile(path, []byte(full), 0o600))
		require.NotPanics(t, func() { fillCoverageTelemetry(path, nil) })
	})
}

func TestTestSummaryFailureDropsCoverage(t *testing.T) {
	td := &types.TelemetryData{CoverageMetaData: types.CoverageMetaData{
		Uploaded: true, Targets: []types.CoverageTarget{{Commit: "a", ReportCount: 1}},
	}}
	envs := map[string]string{"HARNESS_CI_TEST_SUMMARY_OUTPUT_FF": "true"}

	resp := convertPollResponseWithErrorDetails(&api.PollStepResponse{Error: "tests failed", TelemetryData: td}, envs, nil)

	require.Equal(t, api.Failure, resp.CommandExecutionStatus)
	require.NotNil(t, resp.TelemetryData)
	require.Equal(t, types.CoverageMetaData{}, resp.TelemetryData.CoverageMetaData)
	require.True(t, td.CoverageMetaData.Uploaded, "the step's own telemetry must not be mutated")
}
