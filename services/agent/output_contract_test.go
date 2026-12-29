package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// targetRun is the run the judge in these tests scores.
const targetRun = "target"

func TestJudgeOutputStoredThenExtractionSubmitted(t *testing.T) {
	contract := `{"schema_version":1,"name":"intake","unpack_inputs":true,"timeout_seconds":600,"models":["m1"],"output_contract":{"format":"json","mappings":[{"path":"/score","name":"quality","type":"number"},{"path":"/finding","name":"finding","type":"string"}]}}`
	f := newFakes(t, contract, respond(`{"choices":[{"message":{"role":"assistant","content":"{\"score\":0.8,\"finding\":\"good\"}"}}]}`))
	var extraction extractionRequest
	eval := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		artifact := append([]byte(nil), f.blobs[planArtifact]...)
		f.mu.Unlock()
		if string(artifact) != `{"score":0.8,"finding":"good"}` {
			t.Errorf("artifact not durable before extraction: %q", artifact)
		}
		if err := json.NewDecoder(r.Body).Decode(&extraction); err != nil {
			t.Error(err)
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer eval.Close()
	f.svc.EvaluationURL = eval.URL
	req := request()
	req.ProducerTraceID = "producer"
	req.TargetTraceID = targetRun
	req.TargetExecutionID = "target-exec"
	if _, err := f.svc.Process(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	// A JSON schema that accepts any object: LM Studio refuses the format json_object with 400.
	format, ok := f.llmReqs[0]["response_format"].(map[string]any)
	schema, _ := format["json_schema"].(map[string]any)
	if inner, _ := schema["schema"].(map[string]any); !ok || format["type"] != "json_schema" || inner["type"] != jsonTypeObject {
		t.Fatalf("response format %v", f.llmReqs[0]["response_format"])
	}
	if extraction.ProducerTraceID != "producer" || extraction.TargetTraceID != targetRun || extraction.TargetExecutionID != "target-exec" || extraction.ArtifactID != planArtifact || extraction.AgentRef != intakeRef || extraction.MappingVersion != intakeRef || len(extraction.Mappings) != 2 {
		t.Fatalf("extraction %+v", extraction)
	}
}

func TestExtractionFailureFailsFastWhilePreservingArtifact(t *testing.T) {
	contract := `{"schema_version":1,"name":"intake","unpack_inputs":true,"timeout_seconds":600,"models":["m1"],"output_contract":{"format":"json","mappings":[{"path":"/score","name":"quality","type":"number"}]}}`
	f := newFakes(t, contract, respond(`{"choices":[{"message":{"role":"assistant","content":"not json"}}]}`))
	calls := 0
	eval := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusUnprocessableEntity)
	}))
	defer eval.Close()
	f.svc.EvaluationURL = eval.URL
	req := request()
	req.TargetTraceID = targetRun
	req.TargetExecutionID = "exec"
	if _, err := f.svc.Process(context.Background(), req); err == nil {
		t.Fatal("expected extraction failure to fail fast")
	}
	if len(f.llmReqs) != 1 || calls != 1 || string(f.blobs[planArtifact]) != "not json" {
		t.Fatalf("llm=%d extraction=%d artifact=%q", len(f.llmReqs), calls, f.blobs[planArtifact])
	}
	var record RunRecord
	if err := json.Unmarshal(f.blobs["runs/t1/plan.run.json"], &record); err != nil {
		t.Fatal(err)
	}
	if record.OutputValidation == "" || record.OutputValidation == outputValid {
		t.Fatalf("validation %q", record.OutputValidation)
	}
}

func TestValidateOutputMappings(t *testing.T) {
	c := OutputContract{Format: "json", Mappings: []OutputMapping{{Path: "/nested/~1value", Name: "n", Type: "number"}, {Path: "/text", Name: "t", Type: "string"}}}
	if got := validateOutput(`{"nested":{"/value":1.25},"text":"ok"}`, c); got != outputValid {
		t.Fatal(got)
	}
	if got := validateOutput(`{"nested":{"/value":"bad"},"text":"ok"}`, c); got == outputValid {
		t.Fatal("wrong type accepted")
	}
}

func TestToolTurnLeavesOutputContractForCompletedArtifact(t *testing.T) {
	d := Definition{Models: []string{"fixture"}, OutputContract: &OutputContract{Format: "json"}}
	req := d.chatRequest(nil, []any{"read_file"})
	if len(req.Tools) != 1 || req.ResponseFormat != nil {
		t.Fatalf("tool request: %+v", req)
	}
	if d.chatRequest(nil, nil).ResponseFormat == nil {
		t.Fatal("text-only request lost its schema")
	}
}

func TestWorkspaceOutputContractUsesOneToolFreeFinalTurn(t *testing.T) {
	contract := `{"schema_version":1,"name":"intake","unpack_inputs":true,"timeout_seconds":600,"models":["m1"],"tools":["devpod/read_file"],"max_turns":3,"output_contract":{"format":"json","mappings":[{"path":"/evidence","name":"evidence","type":"string"}]}}`
	f := newFakes(t, contract, podCalls([2]string{"devpod__read_file", `{"path":"marker"}`}), respond(finalResponse), respond(`{"choices":[{"message":{"role":"assistant","content":"{\"evidence\":\"marker\"}"}}]}`))
	gateway := devPodMCP(t, f)
	req := podRequest()
	if _, err := f.svc.Process(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if len(f.llmReqs) != 3 || len(gateway.names) != 1 {
		t.Fatalf("calls %d, tools %v", len(f.llmReqs), gateway.names)
	}
	if f.llmReqs[2]["tools"] != nil || f.llmReqs[2]["response_format"] == nil || f.llmReqs[0]["response_format"] != nil {
		t.Fatalf("unexpected request shapes: %+v", f.llmReqs)
	}
	if string(f.blobs[req.OutputArtifact]) != `{"evidence":"marker"}` {
		t.Errorf("final artifact %s", f.blobs[req.OutputArtifact])
	}
}

func TestWorkspaceOutputContractAcceptsValidJSONWithoutExtraTurn(t *testing.T) {
	contract := `{"schema_version":1,"name":"intake","unpack_inputs":true,"timeout_seconds":600,"models":["m1"],"tools":["devpod/read_file"],"max_turns":3,"output_contract":{"format":"json","mappings":[{"path":"/evidence","name":"evidence","type":"string"}]}}`
	f := newFakes(t, contract, podCalls([2]string{"devpod__read_file", `{"path":"marker"}`}), respond(`{"choices":[{"message":{"role":"assistant","content":"\n\n{\"evidence\":\"marker\"}"}}]}`))
	gateway := devPodMCP(t, f)
	req := podRequest()
	if _, err := f.svc.Process(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if len(f.llmReqs) != 2 || len(gateway.names) != 1 {
		t.Fatalf("calls %d, tools %v", len(f.llmReqs), gateway.names)
	}
	if strings.TrimSpace(string(f.blobs[req.OutputArtifact])) != `{"evidence":"marker"}` {
		t.Errorf("final artifact %q", f.blobs[req.OutputArtifact])
	}
}
