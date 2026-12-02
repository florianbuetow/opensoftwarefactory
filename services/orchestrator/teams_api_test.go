package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

import "opensoftwarefactory/orchestrator/pipeline"

func newCommsTestServer(t *testing.T) (*httptest.Server, *fakeRunner, *memStore) {
	t.Helper()
	workflows := storeWorkflows(t, sampleConfig)
	runner, store := &fakeRunner{}, newMemStore()
	comms := pipeline.NewMemComms()
	s := &server{
		workflows:             workflows,
		blobs:                 store,
		comms:                 comms,
		commsConfig:           testTeamCommsSettings(),
		runner:                runner,
		logger:                slog.New(slog.DiscardHandler),
		maxBodyBytes:          testMaxBodyBytes,
		metadataSchemaVersion: testMetadataSchemaVersion,
		limits:                testOperationalLimits(),
	}
	srv := httptest.NewServer(s.routes())
	t.Cleanup(srv.Close)
	return srv, runner, store
}

func TestShutdownEndpointsValidateAndSignalWorkflow(t *testing.T) {
	srv, runner, store := newCommsTestServer(t)
	trace := testSampleTraceID

	// Whole-run cooperative shutdown writes runs/<trace>/shutdown.json and signals Pipeline.
	code, body := call(t, http.MethodPost, srv.URL+"/api/runs/"+trace+"/shutdown", `{"mode":"cooperative","reason":"wrap up"}`)
	if code != http.StatusAccepted || !strings.Contains(body, `"mode":"cooperative"`) {
		t.Fatalf("whole-run cooperative = %d %s", code, body)
	}
	if _, ok := store.data["runs/"+trace+"/shutdown.json"]; !ok {
		t.Fatal("missing runs/<trace>/shutdown.json marker")
	}
	if got := runner.shutdowns[trace]; got.Mode != pipeline.ShutdownCooperative || got.Step != "" || got.Reason != "wrap up" {
		t.Fatalf("runner.shutdowns[trace] = %+v", got)
	}

	// Step-level forced shutdown signals specific step without writing cooperative marker.
	code, body = call(t, http.MethodPost, srv.URL+"/api/runs/"+trace+"/steps/worker/shutdown", `{"mode":"forced"}`)
	if code != http.StatusAccepted || !strings.Contains(body, `"step":"worker"`) {
		t.Fatalf("step forced = %d %s", code, body)
	}
	if got := runner.shutdowns[trace]; got.Mode != pipeline.ShutdownForced || got.Step != "worker" {
		t.Fatalf("runner.shutdowns[trace] after forced = %+v", got)
	}

	// Step-level cooperative shutdown writes step + team markers.
	code, body = call(t, http.MethodPost, srv.URL+"/api/runs/"+trace+"/steps/squad/shutdown", `{}`)
	if code != http.StatusAccepted || !strings.Contains(body, `"mode":"cooperative"`) {
		t.Fatalf("step cooperative = %d %s", code, body)
	}
	if _, ok := store.data["runs/"+trace+"/steps/squad/shutdown.json"]; !ok {
		t.Fatal("missing step shutdown marker")
	}

	// Runner errRunNotFound maps to 404.
	runner.shutdownErr = errRunNotFound
	if got, _ := call(t, http.MethodPost, srv.URL+"/api/runs/"+trace+"/shutdown", `{}`); got != http.StatusNotFound {
		t.Fatalf("missing run shutdown = %d", got)
	}
	runner.shutdownErr = nil

	// Invalid mode / trace rejected.
	if code, _ := call(t, http.MethodPost, srv.URL+"/api/runs/bad/shutdown", `{}`); code != http.StatusBadRequest {
		t.Fatalf("invalid trace status = %d", code)
	}
	if code, _ := call(t, http.MethodPost, srv.URL+"/api/runs/"+trace+"/shutdown", `{"mode":"pause"}`); code != http.StatusBadRequest {
		t.Fatalf("invalid mode status = %d", code)
	}
}

func TestChatsUnreadCounterAndPullAckEndpoints(t *testing.T) {
	srv, runner, store := newCommsTestServer(t)
	trace := testSampleTraceID
	team := "teams/" + trace + "/squad"
	ctx := context.Background()

	manifest := pipeline.TeamManifest{
		Lead:    "lead",
		Human:   true,
		TraceID: trace,
		StepID:  "squad",
		Members: []pipeline.TeamMember{
			{Name: "lead", Kind: pipeline.AgentMember, Ref: "lead@v1", Description: "Lead agent"},
			{Name: "coder", Kind: pipeline.AgentMember, Ref: "coder@v1", Description: "Coder agent"},
			{Name: pipeline.HumanMember, Kind: pipeline.HumanMember, Ref: pipeline.HumanMember},
		},
		Channels: []pipeline.TeamChannel{
			{ID: "coder--lead", Members: []string{"coder", "lead"}},
			{ID: "war-room", Members: []string{"lead", "coder", pipeline.HumanMember}, Senders: []string{"lead", pipeline.HumanMember}},
		},
	}
	raw, _ := json.Marshal(manifest)
	_ = store.Put(ctx, team+"/team.json", raw, pipeline.Meta{TraceID: trace})
	runner.teams = []RunningTeam{{
		WorkflowID:  trace + "/squad",
		TraceID:     trace,
		Workflow:    sampleWorkflow,
		PendingTeam: pipeline.PendingTeam{Step: "squad", Team: team},
	}}

	// Post via HTTP POST /api/teams/messages.
	code, body := call(t, http.MethodPost, srv.URL+"/api/teams/messages", `{"team":"`+team+`","channel":"war-room","from":"lead","text":"Need feedback"}`)
	if code != http.StatusOK || !strings.Contains(body, `"seq":1`) {
		t.Fatalf("POST /api/teams/messages = %d %s", code, body)
	}
	// Restricted sender on war-room is rejected cleanly.
	if st, _ := call(t, http.MethodPost, srv.URL+"/api/teams/messages", `{"team":"`+team+`","channel":"war-room","from":"coder","text":"blocked"}`); st != http.StatusUnprocessableEntity {
		t.Fatalf("restricted sender status = %d", st)
	}
	// Unknown member/empty text rejected.
	if st, _ := call(t, http.MethodPost, srv.URL+"/api/teams/messages", `{"team":"`+team+`","channel":"war-room","from":"lead","text":"   "}`); st != http.StatusBadRequest {
		t.Fatalf("empty text status = %d", st)
	}

	// Internal list_channels & pull_messages endpoints for tool-gateway.
	code, body = call(t, http.MethodGet, srv.URL+"/internal/teams/channels?team="+team+"&member=coder", "")
	if code != http.StatusOK || !strings.Contains(body, `"war-room"`) || !strings.Contains(body, `"unread":1`) {
		t.Fatalf("GET /internal/teams/channels = %d %s", code, body)
	}
	if st, _ := call(t, http.MethodGet, srv.URL+"/internal/teams/channels?team="+team+"&member=ghost", ""); st != http.StatusUnprocessableEntity {
		t.Fatalf("unknown member internal channels = %d", st)
	}
	code, body = call(t, http.MethodPost, srv.URL+"/internal/teams/pull", `{"team":"`+team+`","member":"coder","channel":"war-room","limit":5}`)
	if code != http.StatusOK || !strings.Contains(body, `"Need feedback"`) {
		t.Fatalf("POST /internal/teams/pull = %d %s", code, body)
	}
	if st, _ := call(t, http.MethodPost, srv.URL+"/internal/teams/pull", `{"team":"`+team+`","member":"coder","channel":"war-room","limit":999}`); st != http.StatusBadRequest {
		t.Fatalf("bad pull limit status = %d", st)
	}

	// UI endpoints: /api/teams/channels, /api/teams/messages, /api/chats, /api/teams/ack.
	code, body = call(t, http.MethodGet, srv.URL+"/api/teams/channels?team="+team, "")
	if code != http.StatusOK || !strings.Contains(body, `"war-room"`) || !strings.Contains(body, `"human":true`) {
		t.Fatalf("GET /api/teams/channels = %d %s", code, body)
	}
	code, body = call(t, http.MethodGet, srv.URL+"/api/teams/messages?team="+team+"&channel=war-room", "")
	if code != http.StatusOK || !strings.Contains(body, `"Need feedback"`) {
		t.Fatalf("GET /api/teams/messages = %d %s", code, body)
	}
	if st, _ := call(t, http.MethodGet, srv.URL+"/api/teams/messages?team="+team+"&channel=war-room&after=bad", ""); st != http.StatusBadRequest {
		t.Fatalf("bad after status = %d", st)
	}

	// GET /api/chats reports 1 unread for human and ignores non-human/missing teams cleanly.
	nonHumanTeam := "teams/" + trace + "/quiet"
	nhRaw, _ := json.Marshal(pipeline.TeamManifest{Lead: "lead", Human: false, TraceID: trace, StepID: "quiet"})
	_ = store.Put(ctx, nonHumanTeam+"/team.json", nhRaw, pipeline.Meta{TraceID: trace})
	runner.teams = append(runner.teams,
		RunningTeam{WorkflowID: trace + "/quiet", TraceID: trace, Workflow: sampleWorkflow, PendingTeam: pipeline.PendingTeam{Step: "quiet", Team: nonHumanTeam}},
		RunningTeam{WorkflowID: trace + "/gone", TraceID: trace, Workflow: sampleWorkflow, PendingTeam: pipeline.PendingTeam{Step: "gone", Team: "teams/" + trace + "/gone"}},
	)
	code, body = call(t, http.MethodGet, srv.URL+"/api/chats", "")
	if code != http.StatusOK || !strings.Contains(body, `"unread_total":1`) {
		t.Fatalf("GET /api/chats = %d %s", code, body)
	}
	if len(runner.signaled) == 0 {
		t.Fatal("POST /api/teams/messages did not wake running team")
	}

	// POST /api/teams/ack with explicit seq clears human's unread badge (defaulting empty member to human).
	code, body = call(t, http.MethodPost, srv.URL+"/api/teams/ack", `{"team":"`+team+`","channel":"war-room","seq":1}`)
	if code != http.StatusOK {
		t.Fatalf("POST /api/teams/ack = %d %s", code, body)
	}
	code, body = call(t, http.MethodGet, srv.URL+"/api/chats", "")
	if code != http.StatusOK || !strings.Contains(body, `"unread_total":0`) {
		t.Fatalf("GET /api/chats after ack = %d %s", code, body)
	}

	// Archive snapshot fallback when team is finished & JetStream stream cleared.
	snap, _ := json.Marshal(map[string]any{
		"channel":  "coder--lead",
		"messages": []pipeline.TeamCommsMessage{{Seq: 7, Channel: "coder--lead", From: "lead", Text: "Archived msg"}},
	})
	_ = store.Put(ctx, team+"/channels/coder--lead.json", snap, pipeline.Meta{TraceID: trace})
	_ = store.Put(ctx, team+"/finished.json", []byte(`{"summary":"done","files":[]}`), pipeline.Meta{TraceID: trace})
	code, body = call(t, http.MethodGet, srv.URL+"/api/teams/messages?team="+team+"&channel=coder--lead", "")
	if code != http.StatusOK || !strings.Contains(body, `"Archived msg"`) {
		t.Fatalf("archived GET /api/teams/messages = %d %s", code, body)
	}
	// Finished team refuses new posts with 409.
	if st, _ := call(t, http.MethodPost, srv.URL+"/api/teams/messages", `{"team":"`+team+`","channel":"war-room","from":"human","text":"too late"}`); st != http.StatusConflict {
		t.Fatalf("finished team post = %d", st)
	}
	_ = store.Delete(ctx, team+"/finished.json")
	// Error cases across teams_api endpoints:
	for _, tc := range []struct {
		method, path, body string
		want               int
	}{
		{http.MethodGet, "/internal/teams/channels?team=teams/" + trace + "/missing&member=lead", "", http.StatusNotFound},
		{http.MethodGet, "/internal/teams/channels?team=invalid&member=lead", "", http.StatusBadRequest},
		{http.MethodPost, "/internal/teams/pull", "{bad", http.StatusBadRequest},
		{http.MethodPost, "/internal/teams/pull", `{"team":"teams/` + trace + `/missing","member":"lead","channel":"room"}`, http.StatusNotFound},
		{http.MethodPost, "/internal/teams/pull", `{"team":"` + team + `","member":"ghost","channel":"war-room"}`, http.StatusUnprocessableEntity},
		{http.MethodPost, "/internal/teams/pull", `{"team":"` + team + `","member":"lead","channel":"no-such-ch"}`, http.StatusUnprocessableEntity},
		{http.MethodGet, "/api/teams/channels?team=teams/" + trace + "/missing", "", http.StatusNotFound},
		{http.MethodGet, "/api/teams/messages?team=teams/" + trace + "/missing&channel=war-room", "", http.StatusNotFound},
		{http.MethodGet, "/api/teams/messages?team=" + team + "&channel=no-such-ch", "", http.StatusNotFound},
		{http.MethodPost, "/api/teams/messages", "{bad", http.StatusBadRequest},
		{http.MethodPost, "/api/teams/messages", `{"team":"teams/` + trace + `/missing","channel":"war-room","from":"lead","text":"hi"}`, http.StatusNotFound},
		{http.MethodPost, "/api/teams/messages", `{"team":"` + team + `","channel":"war-room","from":"ghost","text":"hi"}`, http.StatusUnprocessableEntity},
		{http.MethodPost, "/api/teams/messages", `{"team":"` + team + `","channel":"no-such-ch","from":"lead","text":"hi"}`, http.StatusUnprocessableEntity},
		{http.MethodPost, "/api/teams/messages", `{"team":"` + team + `","channel":"war-room","from":"lead","text":"` + strings.Repeat("x", 100001) + `"}`, http.StatusBadRequest},
		{http.MethodPost, "/api/teams/ack", "{bad", http.StatusBadRequest},
		{http.MethodPost, "/api/teams/ack", `{"team":"teams/` + trace + `/missing","member":"human","channel":"war-room"}`, http.StatusNotFound},
		{http.MethodPost, "/api/teams/ack", `{"team":"` + team + `","member":"ghost","channel":"war-room"}`, http.StatusUnprocessableEntity},
		{http.MethodPost, "/api/teams/ack", `{"team":"` + team + `","member":"human","channel":"no-such-ch"}`, http.StatusUnprocessableEntity},
		{http.MethodPost, "/api/runs/" + trace + "/steps/bad step/shutdown", `{}`, http.StatusBadRequest},
		{http.MethodPost, "/api/runs/" + trace + "/shutdown", `{bad`, http.StatusBadRequest},
		{http.MethodPost, "/api/runs/missing/shutdown", `{}`, http.StatusBadRequest},
	} {
		if got, _ := call(t, tc.method, srv.URL+tc.path, tc.body); got != tc.want {
			t.Fatalf("%s %s = %d, want %d", tc.method, tc.path, got, tc.want)
		}
	}

	// Posting from UI without explicit "from" defaults to human when team is still running.
	if got, _ := call(t, http.MethodPost, srv.URL+"/api/teams/messages", `{"team":"`+team+`","channel":"war-room","text":"human default sender"}`); got != http.StatusOK {
		t.Fatalf("default human sender post = %d", got)
	}
	// GET /api/teams/channels with member query + GET messages with ?after=0.
	if got, _ := call(t, http.MethodGet, srv.URL+"/api/teams/channels?team="+team+"&member=lead", ""); got != http.StatusOK {
		t.Fatalf("GET /api/teams/channels member=lead = %d", got)
	}
	if got, _ := call(t, http.MethodGet, srv.URL+"/api/teams/channels?team="+team+"&member=ghost", ""); got != http.StatusUnprocessableEntity {
		t.Fatalf("GET /api/teams/channels member=ghost = %d", got)
	}
	if got, _ := call(t, http.MethodGet, srv.URL+"/api/teams/messages?team="+team+"&channel=war-room&after=0", ""); got != http.StatusOK {
		t.Fatalf("GET /api/teams/messages after=0 = %d", got)
	}
	// Cooperative shutdown on run + step writes shutdown.json markers; invalid mode rejects with 400.
	if got, _ := call(t, http.MethodPost, srv.URL+"/api/runs/"+trace+"/shutdown", `{"mode":"invalid"}`); got != http.StatusBadRequest {
		t.Fatalf("invalid shutdown mode = %d", got)
	}
	if got, _ := call(t, http.MethodPost, srv.URL+"/api/runs/"+trace+"/shutdown", `{}`); got != http.StatusAccepted {
		t.Fatalf("run cooperative shutdown = %d", got)
	}
	if got, _ := call(t, http.MethodPost, srv.URL+"/api/runs/"+trace+"/steps/war/shutdown", `{}`); got != http.StatusAccepted {
		t.Fatalf("step cooperative shutdown = %d", got)
	}

	// Unconfigured TeamComms returns 503 across comms endpoints; missing run shutdown returns 404.
	runner.shutdownErr = errRunNotFound
	if got, _ := call(t, http.MethodPost, srv.URL+"/api/runs/"+trace+"/shutdown", `{"mode":"forced"}`); got != http.StatusNotFound {
		t.Fatalf("missing run shutdown = %d", got)
	}
	noCommsSrv := httptest.NewServer((&server{
		blobs:        store,
		commsConfig:  testTeamCommsSettings(),
		runner:       runner,
		logger:       slog.New(slog.DiscardHandler),
		maxBodyBytes: testMaxBodyBytes,
	}).routes())
	t.Cleanup(noCommsSrv.Close)
	if got, _ := call(t, http.MethodGet, noCommsSrv.URL+"/api/chats", ""); got != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured /api/chats = %d", got)
	}
	if got, _ := call(t, http.MethodGet, noCommsSrv.URL+"/internal/teams/channels?team="+team+"&member=lead", ""); got != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured /internal/teams/channels = %d", got)
	}
	if got, _ := call(t, http.MethodGet, noCommsSrv.URL+"/api/teams/channels?team="+team, ""); got != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured /api/teams/channels = %d", got)
	}
	if got, _ := call(t, http.MethodPost, noCommsSrv.URL+"/api/teams/ack", `{"team":"`+team+`","channel":"war-room"}`); got != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured /api/teams/ack = %d", got)
	}
	if got, _ := call(t, http.MethodPost, noCommsSrv.URL+"/internal/teams/pull", `{"team":"`+team+`","member":"lead","channel":"war-room"}`); got != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured /internal/teams/pull = %d", got)
	}
	if got, _ := call(t, http.MethodPost, noCommsSrv.URL+"/api/teams/messages", `{"team":"`+team+`","channel":"war-room","text":"hi"}`); got != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured /api/teams/messages = %d", got)
	}
	if got, _ := call(t, http.MethodGet, noCommsSrv.URL+"/api/teams/messages?team="+team+"&channel=war-room", ""); got != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured GET /api/teams/messages = %d", got)
	}
	// Team without human uses agent consumer cursors in GET /api/teams/channels.
	nh2 := "teams/" + trace + "/botteam"
	nh2Raw, _ := json.Marshal(pipeline.TeamManifest{
		Lead:     "lead",
		Human:    false,
		TraceID:  trace,
		StepID:   "botteam",
		Members:  []pipeline.TeamMember{{Name: "lead"}, {Name: "coder"}},
		Channels: []pipeline.TeamChannel{{ID: "lead--coder", Members: []string{"lead", "coder"}}},
	})
	_ = store.Put(ctx, nh2+"/team.json", nh2Raw, pipeline.Meta{TraceID: trace})
	if got, _ := call(t, http.MethodGet, srv.URL+"/api/teams/channels?team="+nh2, ""); got != http.StatusOK {
		t.Fatalf("GET /api/teams/channels non-human = %d", got)
	}
}
