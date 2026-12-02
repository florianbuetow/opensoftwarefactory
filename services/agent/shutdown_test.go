package main

import (
	"context"
	"strings"
	"testing"
)

func TestShutdownRequestedAndPingPromptInProcess(t *testing.T) {
	f := newFakes(t, `{"unpack_inputs":true,"models":["gpt-test"],"max_turns":4,"timeout_seconds":60,"ping_interval_seconds":30,"ping_mode":"after_activity","ping_prompt":"Check in"}`, respond(`{"choices":[{"message":{"role":"assistant","content":"Wrapped up cleanly."}}]}`))
	f.blobs["runs/t1/input"] = []byte("do long work")
	f.blobs["runs/t1/shutdown.json"] = []byte(`{"mode":"cooperative"}`)

	res, err := f.svc.Process(context.Background(), &StepRequest{
		TraceID:        "t1",
		Workflow:       "wf",
		StepID:         "worker",
		Agent:          intakeRef,
		Inputs:         []InputItem{{Source: "input", Artifact: "runs/t1/input", Round: 1}},
		OutputArtifact: "runs/t1/worker",
		TimeoutSeconds: 60,
		Ping:           "Check in",
		ShutdownMarker: "runs/t1/shutdown.json",
	})
	if err != nil {
		t.Fatalf("Process error = %v", err)
	}
	if res.Artifact != "runs/t1/worker" {
		t.Fatalf("Artifact = %q", res.Artifact)
	}
	if got := string(f.blobs["runs/t1/worker"]); !strings.Contains(got, "Wrapped up cleanly.") {
		t.Fatalf("output artifact = %q", got)
	}
	if !f.svc.shutdownRequested(context.Background(), "runs/t1/shutdown.json") {
		t.Fatal("shutdownRequested must return true when marker exists")
	}
	if f.svc.shutdownRequested(context.Background(), "runs/t1/missing.json") {
		t.Fatal("shutdownRequested must return false when marker is missing")
	}
}
