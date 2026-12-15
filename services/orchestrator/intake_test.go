package main

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	workflowpb "go.temporal.io/api/workflow/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"google.golang.org/protobuf/types/known/timestamppb"
)

import "opensoftwarefactory/orchestrator/pipeline"

func mustIntakeClaimID(t *testing.T, bindingID, eventID string) string {
	t.Helper()
	id, err := intakeClaimID(bindingID, eventID)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestIntakeClaimIdentityUsesBindingAndEvent(t *testing.T) {
	a := mustIntakeClaimID(t, "quality/main", "event-7")
	if a != mustIntakeClaimID(t, "quality/main", "event-7") {
		t.Fatal("claim identity is not stable")
	}
	if a == mustIntakeClaimID(t, "quality/other", "event-7") || a == mustIntakeClaimID(t, "quality/main", "event-8") {
		t.Fatal("claim identity does not include the full pair")
	}
	if !pipeline.ValidID(a) {
		t.Fatalf("claim id %q is not an object id the blobstore accepts", a)
	}
}

func TestCanonicalIntakeClaimIdentityGolden(t *testing.T) {
	// The SHA-256 of the JSON list ["quality/main","event-7"].
	if got := mustIntakeClaimID(t, "quality/main", "event-7"); got != "intake-claims/48b88392bf98a698106b2e9ace8da14006657710959d09d328b2d0b40126f2d9.json" {
		t.Fatalf("golden=%s", got)
	}
}

func TestCanonicalWorkflowEventIdentityGolden(t *testing.T) {
	if got := workflowEventID("550e8400-e29b-41d4-a716-446655440000", "workflow.finished"); got != "94d4b292-bc24-5c64-83b0-fd41a3f6c979" {
		t.Fatalf("golden=%s", got)
	}
}

func TestWorkflowEventStreamIsDurableWithoutEviction(t *testing.T) {
	cfg := workflowEventStreamConfig("EVENTS")
	if cfg.Storage != jetstream.FileStorage || cfg.Retention != jetstream.LimitsPolicy || cfg.Discard != jetstream.DiscardNew || len(cfg.Subjects) != 2 {
		t.Fatalf("config=%+v", cfg)
	}
}

func TestCanonicalIntakeHashRejectsChangedPinnedPayload(t *testing.T) {
	a := intakeRunRequest{BindingID: "b", EventID: "e", Workflow: "group/score", WorkflowVersion: 3, BindingRevision: "r1", Event: json.RawMessage(`{"b":2,"a":1}`), Binding: json.RawMessage(`{"id":"b","enabled":true}`)}
	def := pipeline.Definition{Name: "group/score", Version: 3}
	b := a
	b.Event = json.RawMessage(`{ "a": 1, "b": 2 }`)
	ha, err := canonicalIntakeHash(&a, &def)
	if err != nil {
		t.Fatal(err)
	}
	hb, err := canonicalIntakeHash(&b, &def)
	if err != nil {
		t.Fatal(err)
	}
	if ha != hb {
		t.Fatalf("semantically identical JSON hashes differ: %s %s", ha, hb)
	}
	b.WorkflowVersion = 4
	hc, _ := canonicalIntakeHash(&b, &pipeline.Definition{Name: "group/score", Version: 4})
	if hc == ha {
		t.Fatal("changed pinned version reused accepted payload hash")
	}
}

func TestWorkflowOutcomeVocabulary(t *testing.T) {
	if got := workflowOutcome(4); got != "cancelled" {
		t.Fatalf("cancelled outcome = %q", got)
	}
	if got := workflowOutcome(5); got != "terminated" {
		t.Fatalf("terminated outcome = %q", got)
	}
	if got := workflowOutcome(6); got != "continued_as_new" {
		t.Fatalf("continued outcome = %q", got)
	}
	if got := workflowOutcome(7); got != "timed_out" {
		t.Fatalf("timeout outcome = %q", got)
	}
}

func TestRootBlockedMetadataNeverChangesChildOutcome(t *testing.T) {
	event := WorkflowEvent{Type: "workflow.finished", Status: "completed", ParentExecutionID: "parent-run"}
	if rootBlockedEligible(&event) {
		t.Fatal("child completion was eligible for root blocked override")
	}
	event.ParentExecutionID = ""
	if !rootBlockedEligible(&event) {
		t.Fatal("root completion was not eligible")
	}
}

func TestExecutionMeasurementUsesTemporalTimestampsAndIdentity(t *testing.T) {
	dc := converter.GetDefaultDataConverter()
	workflowPayload, _ := dc.ToPayload("group/build")
	versionPayload, _ := dc.ToPayload(4)
	tracePayload, _ := dc.ToPayload("business-run")
	start := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	closeTime := start.Add(3250 * time.Millisecond)
	info := &workflowpb.WorkflowExecutionInfo{Execution: &commonpb.WorkflowExecution{WorkflowId: "business-run", RunId: "temporal-run"}, ParentExecution: &commonpb.WorkflowExecution{RunId: "parent-run"}, Memo: &commonpb.Memo{Fields: map[string]*commonpb.Payload{"workflow": workflowPayload, "workflow_version": versionPayload, "trace_id": tracePayload}}, StartTime: timestamppb.New(start), CloseTime: timestamppb.New(closeTime), Status: enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED}
	measurement, ok := executionMeasurementForInfo(info)
	if !ok {
		t.Fatal("measurement missing")
	}
	if measurement["duration_ms"] != int64(3250) || measurement["execution_id"] != "temporal-run" || measurement["parent_execution_id"] != "parent-run" {
		t.Fatalf("measurement=%v", measurement)
	}
}

type fakeWorkflowRun struct {
	client.WorkflowRun
	runID string
}

func (f fakeWorkflowRun) GetRunID() string { return f.runID }

type fakeIntakeTemporalClient struct {
	client.Client
	execRun     client.WorkflowRun
	execErr     error
	describeRes *workflowservice.DescribeWorkflowExecutionResponse
	describeErr error
}

func (f *fakeIntakeTemporalClient) ExecuteWorkflow(context.Context, client.StartWorkflowOptions, any, ...any) (client.WorkflowRun, error) {
	return f.execRun, f.execErr
}

func (f *fakeIntakeTemporalClient) DescribeWorkflowExecution(context.Context, string, string) (*workflowservice.DescribeWorkflowExecutionResponse, error) {
	return f.describeRes, f.describeErr
}

func TestTemporalRunnerStartIntake(t *testing.T) {
	dc := converter.GetDefaultDataConverter()
	toPayload := func(v any) *commonpb.Payload {
		p, err := dc.ToPayload(v)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	in := &pipeline.Input{
		TraceID:    "trace-intake-1",
		Prefix:     "runs/trace-intake-1",
		Definition: pipeline.Definition{Name: "ops/triage", Version: 1},
		Intake:     &pipeline.IntakeInput{BindingID: "b-1", EventID: "e-1"},
	}

	// Fresh start succeeds.
	r := temporalRunner{c: &fakeIntakeTemporalClient{execRun: fakeWorkflowRun{runID: "run-fresh"}}}
	execID, reused, err := r.StartIntake(t.Context(), in, "hash-1")
	if err != nil || reused || execID != "run-fresh" {
		t.Fatalf("fresh StartIntake = (%q, %v, %v)", execID, reused, err)
	}

	// Non-AlreadyStarted error is returned directly.
	r = temporalRunner{c: &fakeIntakeTemporalClient{execErr: errors.New("temporal unavailable")}}
	if _, _, err = r.StartIntake(t.Context(), in, "hash-1"); err == nil {
		t.Fatal("expected non-already-started error")
	}

	alreadyErr := serviceerror.NewWorkflowExecutionAlreadyStarted("already started", "", "run-existing")

	// Describe failure propagates.
	r = temporalRunner{c: &fakeIntakeTemporalClient{execErr: alreadyErr, describeErr: errors.New("describe failed")}}
	if _, _, err = r.StartIntake(t.Context(), in, "hash-1"); err == nil {
		t.Fatal("expected describe error")
	}

	// Missing/corrupt memo fails decode.
	r = temporalRunner{c: &fakeIntakeTemporalClient{
		execErr: alreadyErr,
		describeRes: &workflowservice.DescribeWorkflowExecutionResponse{
			WorkflowExecutionInfo: &workflowpb.WorkflowExecutionInfo{
				Memo: &commonpb.Memo{Fields: map[string]*commonpb.Payload{
					"intake_hash": toPayload(123), // wrong type for string
				}},
			},
		},
	}}
	if _, _, err = r.StartIntake(t.Context(), in, "hash-1"); err == nil {
		t.Fatal("expected memo decode error")
	}

	// Mismatched hash/binding/event returns errIntakeConflict.
	r = temporalRunner{c: &fakeIntakeTemporalClient{
		execErr: alreadyErr,
		describeRes: &workflowservice.DescribeWorkflowExecutionResponse{
			WorkflowExecutionInfo: &workflowpb.WorkflowExecutionInfo{
				Execution: &commonpb.WorkflowExecution{RunId: "run-existing"},
				Memo: &commonpb.Memo{Fields: map[string]*commonpb.Payload{
					"intake_hash":       toPayload("hash-other"),
					"intake_binding_id": toPayload("b-1"),
					"intake_event_id":   toPayload("e-1"),
				}},
			},
		},
	}}
	if _, _, err = r.StartIntake(t.Context(), in, "hash-1"); !errors.Is(err, errIntakeConflict) {
		t.Fatalf("expected errIntakeConflict, got %v", err)
	}

	// Missing RunId returns an error.
	matchingMemo := &commonpb.Memo{Fields: map[string]*commonpb.Payload{
		"intake_hash":       toPayload("hash-1"),
		"intake_binding_id": toPayload("b-1"),
		"intake_event_id":   toPayload("e-1"),
	}}
	r = temporalRunner{c: &fakeIntakeTemporalClient{
		execErr: alreadyErr,
		describeRes: &workflowservice.DescribeWorkflowExecutionResponse{
			WorkflowExecutionInfo: &workflowpb.WorkflowExecutionInfo{Memo: matchingMemo},
		},
	}}
	if _, _, err = r.StartIntake(t.Context(), in, "hash-1"); err == nil {
		t.Fatal("expected error when RunId is empty")
	}

	// Matching memo and RunId returns reused=true.
	r = temporalRunner{c: &fakeIntakeTemporalClient{
		execErr: alreadyErr,
		describeRes: &workflowservice.DescribeWorkflowExecutionResponse{
			WorkflowExecutionInfo: &workflowpb.WorkflowExecutionInfo{
				Execution: &commonpb.WorkflowExecution{RunId: "run-existing"},
				Memo:      matchingMemo,
			},
		},
	}}
	execID, reused, err = r.StartIntake(t.Context(), in, "hash-1")
	if err != nil || !reused || execID != "run-existing" {
		t.Fatalf("reused StartIntake = (%q, %v, %v)", execID, reused, err)
	}
}
