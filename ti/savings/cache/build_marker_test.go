// Copyright 2025 Drone.IO Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package cache

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"github.com/harness/ti-client/types"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
)

func TestCheckBuildToolMarkers(t *testing.T) {
	tests := []struct {
		name        string
		markerFiles []string
		assertFn    func(t *testing.T, data *types.TelemetryData)
	}{
		{
			name:        "maven marker present",
			markerFiles: []string{"bi-maven"},
			assertFn: func(t *testing.T, data *types.TelemetryData) {
				assert.True(t, data.BuildIntelligenceMetaData.IsMavenBIUsed)
				assert.False(t, data.BuildIntelligenceMetaData.IsGradleBIUsed)
				assert.False(t, data.BuildIntelligenceMetaData.IsBazelBIUsed)
			},
		},
		{
			name:        "gradle marker present",
			markerFiles: []string{"bi-gradle"},
			assertFn: func(t *testing.T, data *types.TelemetryData) {
				assert.False(t, data.BuildIntelligenceMetaData.IsMavenBIUsed)
				assert.True(t, data.BuildIntelligenceMetaData.IsGradleBIUsed)
				assert.False(t, data.BuildIntelligenceMetaData.IsBazelBIUsed)
			},
		},
		{
			name:        "bazel marker present",
			markerFiles: []string{"bi-bazel"},
			assertFn: func(t *testing.T, data *types.TelemetryData) {
				assert.False(t, data.BuildIntelligenceMetaData.IsMavenBIUsed)
				assert.False(t, data.BuildIntelligenceMetaData.IsGradleBIUsed)
				assert.True(t, data.BuildIntelligenceMetaData.IsBazelBIUsed)
			},
		},
		{
			name:        "all markers present",
			markerFiles: []string{"bi-maven", "bi-gradle", "bi-bazel"},
			assertFn: func(t *testing.T, data *types.TelemetryData) {
				assert.True(t, data.BuildIntelligenceMetaData.IsMavenBIUsed)
				assert.True(t, data.BuildIntelligenceMetaData.IsGradleBIUsed)
				assert.True(t, data.BuildIntelligenceMetaData.IsBazelBIUsed)
			},
		},
		{
			name:        "no markers present",
			markerFiles: nil,
			assertFn: func(t *testing.T, data *types.TelemetryData) {
				assert.False(t, data.BuildIntelligenceMetaData.IsMavenBIUsed)
				assert.False(t, data.BuildIntelligenceMetaData.IsGradleBIUsed)
				assert.False(t, data.BuildIntelligenceMetaData.IsBazelBIUsed)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			baseDir := t.TempDir()

			for _, marker := range tt.markerFiles {
				f, err := os.Create(filepath.Join(baseDir, marker))
				assert.NoError(t, err)
				f.Close()
			}

			telemetryData := &types.TelemetryData{}
			checkBuildToolMarkers(baseDir, telemetryData, logrus.New(), nil)

			tt.assertFn(t, telemetryData)
		})
	}
}

func TestCheckBuildToolMarkers_RenamesProcessedFile(t *testing.T) {
	baseDir := t.TempDir()

	markerPath := filepath.Join(baseDir, "bi-bazel")
	f, err := os.Create(markerPath)
	assert.NoError(t, err)
	f.Close()

	telemetryData := &types.TelemetryData{}
	checkBuildToolMarkers(baseDir, telemetryData, logrus.New(), nil)

	assert.True(t, telemetryData.BuildIntelligenceMetaData.IsBazelBIUsed)

	_, err = os.Stat(markerPath)
	assert.True(t, os.IsNotExist(err), "original marker file should have been renamed away")

	_, err = os.Stat(markerPath + ".processed")
	assert.NoError(t, err, "marker file should have been renamed to .processed")
}

func TestCheckMarkerFileExists(t *testing.T) {
	dir := t.TempDir()
	log := logrus.New()

	t.Run("file does not exist", func(t *testing.T) {
		assert.False(t, checkMarkerFileExists(filepath.Join(dir, "missing"), log))
	})

	t.Run("file exists and gets renamed", func(t *testing.T) {
		path := filepath.Join(dir, "present")
		f, err := os.Create(path)
		assert.NoError(t, err)
		f.Close()

		assert.True(t, checkMarkerFileExists(path, log))
		_, err = os.Stat(path + ".processed")
		assert.NoError(t, err)
	})
}

func scopedBazelMarkerForTest(scope string) string {
	digest := sha256.Sum256([]byte(scope))
	return "bi-bazel-" + hex.EncodeToString(digest[:])
}

func TestBazelMarkerNameMatchesCacheProxyVector(t *testing.T) {
	const want = "bi-bazel-d6019f6f051882fc7d92e676c1618e7f7748e1bb814433475df92a8663da0395"
	got := bazelMarkerName(map[string]string{bazelMarkerScopeEnv: "stage-runtime-A"})
	assert.Equal(t, want, got)
}

func TestCheckBuildToolMarkers_ScopedBazelStagesAreIndependent(t *testing.T) {
	baseDir := t.TempDir()
	markerA := scopedBazelMarkerForTest(`..\stage:A`)
	markerB := scopedBazelMarkerForTest("stage-runtime-B")
	for _, name := range []string{markerA, markerB, "bi-bazel"} {
		if err := os.WriteFile(filepath.Join(baseDir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	telemetryA := &types.TelemetryData{}
	checkBuildToolMarkers(baseDir, telemetryA, logrus.New(), map[string]string{bazelMarkerScopeEnv: `..\stage:A`})
	assert.True(t, telemetryA.BuildIntelligenceMetaData.IsBazelBIUsed)
	assert.NoFileExists(t, filepath.Join(baseDir, markerA))
	assert.FileExists(t, filepath.Join(baseDir, markerA+".processed"))
	assert.FileExists(t, filepath.Join(baseDir, markerB), "consuming A must not consume B")
	assert.FileExists(t, filepath.Join(baseDir, "bi-bazel"), "scoped readers must not consume a legacy marker")

	// A repeated read in A must not fall back to another component's legacy marker.
	repeatedA := &types.TelemetryData{}
	checkBuildToolMarkers(baseDir, repeatedA, logrus.New(), map[string]string{bazelMarkerScopeEnv: `..\stage:A`})
	assert.False(t, repeatedA.BuildIntelligenceMetaData.IsBazelBIUsed)

	telemetryB := &types.TelemetryData{}
	checkBuildToolMarkers(baseDir, telemetryB, logrus.New(), map[string]string{bazelMarkerScopeEnv: "stage-runtime-B"})
	assert.True(t, telemetryB.BuildIntelligenceMetaData.IsBazelBIUsed)
	assert.FileExists(t, filepath.Join(baseDir, markerB+".processed"))
	assert.FileExists(t, filepath.Join(baseDir, "bi-bazel"))
}

func TestCheckBuildToolMarkers_ScopeDoesNotChangeOtherTools(t *testing.T) {
	baseDir := t.TempDir()
	for _, name := range []string{"bi-go", "bi-gradle", "bi-maven"} {
		if err := os.WriteFile(filepath.Join(baseDir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	telemetry := &types.TelemetryData{}
	checkBuildToolMarkers(baseDir, telemetry, logrus.New(), map[string]string{bazelMarkerScopeEnv: "stage-A"})
	assert.True(t, telemetry.BuildIntelligenceMetaData.IsGoBIUsed)
	assert.True(t, telemetry.BuildIntelligenceMetaData.IsGradleBIUsed)
	assert.True(t, telemetry.BuildIntelligenceMetaData.IsMavenBIUsed)
	assert.False(t, telemetry.BuildIntelligenceMetaData.IsBazelBIUsed)
}
