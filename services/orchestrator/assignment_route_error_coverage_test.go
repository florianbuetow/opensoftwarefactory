package main

import "testing"

func TestRecordedWorkflowReferenceRejectsMalformedAndUnresolvableEvidence(t *testing.T) {
	store := newMemStore()
	trace := assignmentTraceID
	store.data["runs/"+trace+"/metadata.json"] = []byte(`{`)
	s := &server{blobs: store}
	if got := s.recordedWorkflowRef(t.Context(), trace, "missing"); got != "" {
		t.Fatalf("malformed metadata resolved as %q", got)
	}
	if _, err := s.migrationRunMetadata(t.Context(), trace); err == nil {
		t.Fatal("malformed migration metadata accepted")
	}
	store.data["runs/"+trace+"/metadata.json"] = []byte(`{"workflow":{"name":"top","version":1}}`)
	if got := s.recordedWorkflowRef(t.Context(), trace, "route"); got != "" {
		t.Fatalf("workflow without configuration resolved as %q", got)
	}
	if allowed, err := s.agentAssignedToStep(t.Context(), trace, "route", "step", "agent@v1"); err == nil || allowed {
		t.Fatalf("assignment without workflow store = %v, %v", allowed, err)
	}
}
