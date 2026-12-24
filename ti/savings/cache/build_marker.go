// Copyright 2025 Drone.IO Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package cache

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"

	"github.com/harness/ti-client/types"
	"github.com/sirupsen/logrus"
)

const bazelMarkerScopeEnv = "HARNESS_BI_MARKER_SCOPE"

// bazelMarkerName mirrors harness-cache's local-runner marker naming. A scoped
// stage must never consume the legacy shared marker: an older proxy may not
// support scoped reporting, but its marker cannot safely be attributed here.
func bazelMarkerName(envs map[string]string) string {
	name := "bi-bazel"
	if envs == nil || envs[bazelMarkerScopeEnv] == "" {
		return name
	}
	digest := sha256.Sum256([]byte(envs[bazelMarkerScopeEnv]))
	return name + "-" + hex.EncodeToString(digest[:])
}

// checkBuildToolMarkers checks for marker files under baseDir (the shared
// engine volume, mounted into every step container by lite-engine — see
// pipeline.GetSharedVolPath) and sets the corresponding flags in the
// telemetry data.
func checkBuildToolMarkers(
	baseDir string, telemetryData *types.TelemetryData, log *logrus.Logger, envs map[string]string) {
	// Check Maven marker file
	if checkMarkerFileExists(filepath.Join(baseDir, "bi-maven"), log) {
		telemetryData.BuildIntelligenceMetaData.IsMavenBIUsed = true
	}

	// Check Gradle marker file
	if checkMarkerFileExists(filepath.Join(baseDir, "bi-gradle"), log) {
		telemetryData.BuildIntelligenceMetaData.IsGradleBIUsed = true
	}

	// Check Bazel marker file
	if checkMarkerFileExists(filepath.Join(baseDir, bazelMarkerName(envs)), log) {
		telemetryData.BuildIntelligenceMetaData.IsBazelBIUsed = true
	}

	// Check Go marker file
	if checkMarkerFileExists(filepath.Join(baseDir, "bi-go"), log) {
		telemetryData.BuildIntelligenceMetaData.IsGoBIUsed = true
	}
}

// checkMarkerFileExists checks if a marker file exists and logs if found
// After reading the marker file, it renames the file to prevent subsequent reads
func checkMarkerFileExists(path string, log *logrus.Logger) bool {
	if _, err := os.Stat(path); err == nil {
		log.Infof("Build tool marker detected: %s", path)
		// Rename the file to indicate it's been processed
		processedPath := path + ".processed"
		if err := os.Rename(path, processedPath); err != nil {
			log.Warnf("Failed to mark file %s as processed: %v", path, err)
		}
		return true
	}
	return false
}
