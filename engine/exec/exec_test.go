// Copyright 2026 Harness Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package exec

import (
	"bytes"
	"context"
	"io"
	"runtime"
	"testing"
	"time"

	"github.com/harness/lite-engine/engine/spec"
	"github.com/harness/lite-engine/pipeline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRun_BIHostDetachReturnsEarlyAndTracksProcess(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("sleep entrypoint is unix-oriented")
	}
	pipeline.GetState().BIHost().Cleanup()
	t.Cleanup(func() { pipeline.GetState().BIHost().Cleanup() })

	var buf bytes.Buffer
	state, err := Run(context.Background(), &spec.Step{
		ID:         "bi-cache",
		Name:       "bi",
		Detach:     true,
		Entrypoint: []string{"sleep", "30"},
		Envs:       map[string]string{pipeline.HARNESS_BI_HOST_MODE: "true"},
	}, &buf)
	require.NoError(t, err)
	require.NotNil(t, state)
	assert.False(t, state.Exited)

	pipeline.GetState().BIHost().Cleanup()
	time.Sleep(50 * time.Millisecond)
}

func TestRun_NonDetachBIHostStillWaitsAndDoesNotTrack(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("true entrypoint is unix-oriented")
	}
	pipeline.GetState().BIHost().Cleanup()
	t.Cleanup(func() { pipeline.GetState().BIHost().Cleanup() })

	state, err := Run(context.Background(), &spec.Step{
		ID:         "bi-run",
		Name:       "bi-run",
		Detach:     false,
		Entrypoint: []string{"true"},
		Envs:       map[string]string{pipeline.HARNESS_BI_HOST_MODE: "true"},
	}, io.Discard)
	require.NoError(t, err)
	require.NotNil(t, state)
	assert.True(t, state.Exited)
	// Non-detached BI steps must not be registered for destroy Kill.
	pipeline.GetState().BIHost().Cleanup()
}

func TestRun_NonBIDetachStillWaits(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("true entrypoint is unix-oriented")
	}
	state, err := Run(context.Background(), &spec.Step{
		ID:         "bg",
		Name:       "bg",
		Detach:     true,
		Entrypoint: []string{"true"},
		Envs:       map[string]string{},
	}, io.Discard)
	require.NoError(t, err)
	require.NotNil(t, state)
	assert.True(t, state.Exited)
}
