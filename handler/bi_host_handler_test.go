// Copyright 2026 Harness Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/harness/lite-engine/api"
	"github.com/harness/lite-engine/engine"
	"github.com/harness/lite-engine/engine/spec"
	"github.com/harness/lite-engine/pipeline"
	pruntime "github.com/harness/lite-engine/pipeline/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHandleStartStep_AppliesBIHostEnvs(t *testing.T) {
	pipeline.GetState().BIHost().Cleanup()
	t.Cleanup(func() { pipeline.GetState().BIHost().Cleanup() })

	exec := pruntime.NewStepExecutor(nil)
	body, err := json.Marshal(api.StartStepRequest{
		// Empty ID forces StartStep to return BadRequest after BI env apply.
		Envs: map[string]string{pipeline.HARNESS_BI_HOST_MODE: "true"},
		Name: "bi",
	})
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	HandleStartStep(exec)(rec, req)

	assert.NotEqual(t, 0, pipeline.GetState().BIHost().Port(), "BI port should be allocated before StartStep validation")
	assert.NotEqual(t, http.StatusOK, rec.Code)
}

func TestHandleDestroy_CleansBIHost(t *testing.T) {
	bi := pipeline.GetState().BIHost()
	_, err := bi.AllocatePort()
	require.NoError(t, err)
	require.Greater(t, bi.Port(), 0)
	t.Cleanup(func() { bi.Cleanup() })

	disableDocker := false
	eng := &engine.Engine{}
	require.NoError(t, eng.Setup(context.Background(), &spec.PipelineConfig{
		EnableDockerSetup: &disableDocker,
		Envs:              map[string]string{},
	}))

	body, err := json.Marshal(api.DestroyRequest{})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/destroy", bytes.NewReader(body))
	rec := httptest.NewRecorder()

	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { _ = recover() }()
		// Engine.docker is nil; Destroy panics after BI cleanup — OK for this unit test.
		HandleDestroy(eng)(rec, req)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("HandleDestroy did not return")
	}
	assert.Equal(t, 0, bi.Port())
}
