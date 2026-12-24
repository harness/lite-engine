// Copyright 2026 Harness Inc. All rights reserved.
// Use of this source code is governed by the PolyForm Free Trial 1.0.0 license
// that can be found in the licenses directory at the root of this repository, also available at
// https://polyformproject.org/wp-content/uploads/2020/05/PolyForm-Free-Trial-1.0.0.txt.

package runtime

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	runnerRuntime "github.com/drone/runner-go/pipeline/runtime"
	"github.com/harness/lite-engine/api"
	"github.com/harness/lite-engine/engine"
	"github.com/harness/lite-engine/engine/spec"
	"github.com/harness/lite-engine/pipeline"
	tiCfg "github.com/harness/lite-engine/ti/config"
	"github.com/harness/ti-client/types"
	"github.com/stretchr/testify/require"
)

func TestSetCoverageTelemetryEnv(t *testing.T) {
	t.Setenv("HARNESS_WORKDIR", t.TempDir())

	t.Run("removes a stale marker and sets the env", func(t *testing.T) {
		step := &spec.Step{ID: "step1"}
		require.NoError(t, os.MkdirAll(pipeline.GetSharedVolPath(), 0o755))
		staleMarker := pipeline.GetSharedVolPath() + "/step1-coverage-telemetry.json"
		require.NoError(t, os.WriteFile(staleMarker, []byte("stale"), 0o644))

		path := setCoverageTelemetryEnv(step)

		require.Equal(t, staleMarker, path)
		require.Equal(t, engine.PathConverter(staleMarker), step.Envs[coverageTelemetryEnv])
		_, err := os.Stat(staleMarker)
		require.True(t, os.IsNotExist(err), "stale marker must be removed before the step starts")
	})

	t.Run("detached steps get no marker", func(t *testing.T) {
		step := &spec.Step{ID: "step2", Detach: true}
		require.Empty(t, setCoverageTelemetryEnv(step))
		require.NotContains(t, step.Envs, coverageTelemetryEnv)
	})
}

func TestExecuteRunStepCoverageTelemetryEnv(t *testing.T) {
	t.Setenv("HARNESS_WORKDIR", t.TempDir())
	require.NoError(t, os.MkdirAll(pipeline.GetSharedVolPath(), 0o755))
	tiConfig := tiCfg.New("", "", "", "", "", "", "", "", "", "", "", "", "", "", "", "", false, "", "")

	for _, tc := range []struct {
		name       string
		command    []string
		wantMarker bool
	}{
		{name: "run step", command: []string{"true"}, wantMarker: true},
		{name: "plugin step"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := &api.StartStepRequest{ID: "coverage-env", Envs: map[string]string{}}
			request.Run.Command = tc.command
			var called, gotMarker bool
			run := func(_ context.Context, step *spec.Step, _ io.Writer, _, _ bool) (*runnerRuntime.State, error) {
				called = true
				_, gotMarker = step.Envs[coverageTelemetryEnv]
				return &runnerRuntime.State{Exited: true, ExitCode: 0}, nil
			}

			_, _, _, _, _, _, _, err := executeRunStep(context.Background(), run, request, io.Discard, &tiConfig) //nolint:dogsled
			require.NoError(t, err)
			require.True(t, called, "step was not executed")
			require.Equal(t, tc.wantMarker, gotMarker)
		})
	}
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
		{
			name: "marker uploaded flag is not trusted",
			body: `{"uploaded":false,"targets":[{"commit":"ok","report_count":1}]}`,
			want: types.CoverageMetaData{Uploaded: true, Targets: []types.CoverageTarget{{Commit: "ok", ReportCount: 1}}},
		},
		{name: "no targets", body: `{"uploaded":true}`},
		{name: "malformed json", body: "{"},
		{
			name: "larger than the size cap",
			body: `{"targets":[{"report_count":1,"provider":"` + strings.Repeat("a", maxCoverageMarkerBytes) + `"}]}`,
		},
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
		if err := os.Symlink(target, link); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		td := &types.TelemetryData{}

		fillCoverageTelemetry(link, td)

		require.Equal(t, types.CoverageMetaData{}, td.CoverageMetaData)
	})
}
