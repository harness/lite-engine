// Copyright 2026 Drone.IO Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package api

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestEgressPolicy_MarshalUnmarshal ensures the reshaped struct round-trips
// cleanly through JSON with the field names we ship on the wire.
func TestEgressPolicy_MarshalUnmarshal(t *testing.T) {
	in := EgressPolicy{Username: "acct-abc", Password: "tok-xyz"}
	b, err := json.Marshal(in) //nolint:gosec // test fixture value, not a secret
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	got := string(b)
	if !strings.Contains(got, `"username":"acct-abc"`) || !strings.Contains(got, `"password":"tok-xyz"`) {
		t.Fatalf("unexpected JSON: %s", got)
	}
	// Confirm the old field names are gone.
	if strings.Contains(got, "enabled") || strings.Contains(got, "allowed_ips") {
		t.Fatalf("legacy fields leaked: %s", got)
	}

	var out EgressPolicy
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if out != in {
		t.Fatalf("roundtrip mismatch: %+v vs %+v", out, in)
	}
}

// TestStartStepRequest_EgressPolicyRoundtrip verifies that the newly-added
// EgressPolicy field on StartStepRequest survives JSON marshal/unmarshal
// under the "egress_policy" key.
func TestStartStepRequest_EgressPolicyRoundtrip(t *testing.T) {
	req := StartStepRequest{
		ID:   "step-1",
		Name: "run-build",
		EgressPolicy: &EgressPolicy{
			Username: "acct-abc",
			Password: "tok-xyz",
		},
	}
	b, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(b), `"egress_policy":{"username":"acct-abc","password":"tok-xyz"}`) {
		t.Fatalf("unexpected JSON: %s", string(b))
	}

	var out StartStepRequest
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if out.EgressPolicy == nil {
		t.Fatalf("egress_policy dropped on unmarshal")
	}
	if out.EgressPolicy.Username != "acct-abc" || out.EgressPolicy.Password != "tok-xyz" {
		t.Fatalf("egress_policy fields mismatched: %+v", out.EgressPolicy)
	}
}

// TestStartStepRequest_EgressPolicyOmitEmpty verifies that omitting the
// field produces a JSON without an "egress_policy" key at all — protects
// downstream consumers from receiving a null.
func TestStartStepRequest_EgressPolicyOmitEmpty(t *testing.T) {
	req := StartStepRequest{ID: "step-1", Name: "run-build"}
	b, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(b), "egress_policy") {
		t.Fatalf("expected egress_policy omitted, got: %s", string(b))
	}
}

func TestVMTaskExecutionResponse_TaskExecutionStartedAtMillisRoundtrip(t *testing.T) {
	in := VMTaskExecutionResponse{TaskExecutionStartedAtMillis: 1_700_000_000_000}
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(b), `"task_execution_started_at_millis":1700000000000`) {
		t.Fatalf("unexpected JSON: %s", string(b))
	}

	var out VMTaskExecutionResponse
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if out.TaskExecutionStartedAtMillis != in.TaskExecutionStartedAtMillis {
		t.Fatalf("timestamp mismatch: %d vs %d", out.TaskExecutionStartedAtMillis, in.TaskExecutionStartedAtMillis)
	}
}

func TestTimeoutErrorDetails(t *testing.T) {
	d := TimeoutErrorDetails()
	if d == nil {
		t.Fatal("expected non-nil ErrorDetails")
	}
	if FailureTypeTimeout != "TIMEOUT_FAILURE" {
		t.Fatalf("FailureTypeTimeout must match the platform FailureType proto enum, got %q", FailureTypeTimeout)
	}
	if d.FailureType != FailureTypeTimeout {
		t.Fatalf("failure type: got %q, want %q", d.FailureType, FailureTypeTimeout)
	}
	if d.Message != StepTimeoutMessage {
		t.Fatalf("message: got %q, want %q", d.Message, StepTimeoutMessage)
	}
	if !d.TimedOut {
		t.Fatal("expected TimedOut to be true")
	}
}

// TestStartStepRequest_HarConfigWireKeys pins the JSON keys of har_config, which CI Manager has to send exactly
// like this. A renamed key would not fail: the lite engine would see no config and skip the upload.
func TestStartStepRequest_HarConfigWireKeys(t *testing.T) {
	const wire = `{"id":"step1","har_config":{"url":"https://pkg.example.com","account_id":"acc",` +
		`"registry":"harness-playwright-registry-proj","pipeline_unique_id":"pipe","build_id":"7",` +
		`"token":"tok","workspace":"/harness"}}`

	var in StartStepRequest
	if err := json.Unmarshal([]byte(wire), &in); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	want := HarConfig{URL: "https://pkg.example.com", AccountID: "acc", Registry: "harness-playwright-registry-proj",
		PipelineUniqueID: "pipe", BuildID: "7", Token: "tok", Workspace: "/harness"}
	if in.HarConfig != want {
		t.Fatalf("har_config = %+v, want %+v", in.HarConfig, want)
	}

	b, err := json.Marshal(want)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var keys map[string]string
	if err := json.Unmarshal(b, &keys); err != nil {
		t.Fatalf("unmarshal keys: %v", err)
	}
	for _, k := range []string{"url", "account_id", "registry", "pipeline_unique_id", "build_id", "token", "workspace"} {
		if keys[k] == "" {
			t.Errorf("key %q missing from %s", k, b)
		}
	}
	if len(keys) != 7 {
		t.Errorf("unexpected keys in %s", b)
	}
}
