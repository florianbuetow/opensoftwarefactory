package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	enumspb "go.temporal.io/api/enums/v1"
	querypb "go.temporal.io/api/query/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
)

import "opensoftwarefactory/orchestrator/pipeline"

func TestTeamsListsRunningTeamSteps(t *testing.T) {
	srv, runner, _, _ := newTestServer(t)
	code, body := call(t, http.MethodGet, srv.URL+"/api/teams", "")
	if code != http.StatusOK || !strings.Contains(body, `"teams":[]`) {
		t.Fatalf("empty teams %d %s", code, body)
	}
	runner.teams = []RunningTeam{{WorkflowID: "t/build", TraceID: "t", Workflow: "team-build", PendingTeam: pipeline.PendingTeam{Step: "team", Team: "teams/t/build/team", WorkflowVersion: 3}, ActiveMembers: []string{"coder", "lead"}}}
	code, body = call(t, http.MethodGet, srv.URL+"/api/teams", "")
	want := `{"workflow_id":"t/build","trace_id":"t","workflow":"team-build","active_members":["coder","lead"],"step":"team","team":"teams/t/build/team","workflow_version":3}`
	if code != http.StatusOK || !strings.Contains(body, want) {
		t.Fatalf("teams %d %s", code, body)
	}
}

func TestRejectionAtAGateWithOnRejectNeedsAComment(t *testing.T) {
	srv, runner, _, _ := newTestServer(t)
	runner.pending = []PendingDecision{
		{WorkflowID: "t/build", TraceID: "t", Workflow: "team-build", PendingGate: pipeline.PendingGate{Step: "review", OnReject: "team", Round: 1}},
		{WorkflowID: "t", TraceID: "t", Workflow: "plain", PendingGate: pipeline.PendingGate{Step: "review", Round: 1}},
	}
	code, body := call(t, http.MethodGet, srv.URL+"/api/decisions", "")
	if code != http.StatusOK || !strings.Contains(body, `"on_reject":"team","inputs":null,"round":1`) || !strings.Contains(body, `"on_reject":"","inputs":null,"round":1`) {
		t.Fatalf("decisions %d %s", code, body)
	}
	for _, comment := range []string{``, `,"comment":"  "`} {
		bad := `{"workflow_id":"t/build","step":"review","decision":"rejected","decided_by":"flo"` + comment + `}`
		if code, body = call(t, http.MethodPost, srv.URL+"/api/decisions", bad); code != http.StatusBadRequest || !strings.Contains(body, "comment") {
			t.Fatalf("rejection without a comment %d %s", code, body)
		}
	}
	if len(runner.decided) != 0 {
		t.Fatalf("decided %+v", runner.decided)
	}
	for _, ok := range []string{
		`{"workflow_id":"t/build","step":"review","decision":"rejected","comment":"redo","decided_by":"flo"}`,
		`{"workflow_id":"t/build","step":"review","decision":"approved","decided_by":"flo"}`,
		`{"workflow_id":"t","step":"review","decision":"rejected","decided_by":"flo"}`,
	} {
		if code, body = call(t, http.MethodPost, srv.URL+"/api/decisions", ok); code != http.StatusAccepted {
			t.Fatalf("%s: %d %s", ok, code, body)
		}
	}
}

func TestSaveRefusesAVersionThatReachesItself(t *testing.T) {
	srv, _, _, workflows := newTestServer(t)
	before, _ := workflowObjects(workflows)
	// The first version of a workflow that names itself would run itself.
	body := `{"steps":[{"id":"n","service":"workflow","workflow":"a"}]}`
	code, out := call(t, http.MethodPost, srv.URL+"/api/workflows/a/versions", body)
	if code != http.StatusUnprocessableEntity || !strings.Contains(out, "a@v1 -\\u003e a@v1") {
		t.Fatalf("%d %s", code, out)
	}
	if after, _ := workflowObjects(workflows); !bytes.Equal(before, after) {
		t.Fatal("an invalid version changed config.yaml")
	}
}

func TestLoadRefusesUnversionedWorkflowsThatReachEachOther(t *testing.T) {
	_, err := parseConfig([]byte(`workflows:
  - name: a
    steps: [{id: n, service: workflow, workflow: b}]
  - name: b
    steps: [{id: n, service: workflow, workflow: a}]
`), new(testOperationalLimits()))
	if err == nil || !strings.Contains(err.Error(), "a@v1 -> b@v1 -> a@v1") {
		t.Fatalf("error %v", err)
	}
}

type teamQueryClient struct {
	client.Client
	answer *client.QueryWorkflowWithOptionsResponse
	err    error
}

func (c teamQueryClient) QueryWorkflowWithOptions(_ context.Context, q *client.QueryWorkflowWithOptionsRequest) (*client.QueryWorkflowWithOptionsResponse, error) {
	if q.WorkflowID != "trace/nested/build.pass-2" || q.QueryType != pipeline.ActiveMembersQuery || q.QueryRejectCondition != enumspb.QUERY_REJECT_CONDITION_NOT_OPEN {
		return nil, errors.New("unexpected team query")
	}
	return c.answer, c.err
}

func TestActiveTeamMembersIgnoresOnlyMissingAndClosedChildren(t *testing.T) {
	unavailable := errors.New("team worker unavailable")
	for _, tc := range []struct {
		query teamQueryClient
		want  error
	}{
		{teamQueryClient{err: serviceerror.NewNotFound("starting")}, nil},
		{teamQueryClient{answer: &client.QueryWorkflowWithOptionsResponse{QueryRejected: &querypb.QueryRejected{Status: enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED}}}, nil},
		{teamQueryClient{err: unavailable}, unavailable},
	} {
		names, err := (temporalRunner{c: tc.query}).activeTeamMembers(context.Background(), "trace/nested/build.pass-2")
		if !errors.Is(err, tc.want) || len(names) != 0 {
			t.Fatalf("members %v, error %v, want no members and %v", names, err, tc.want)
		}
	}
}
