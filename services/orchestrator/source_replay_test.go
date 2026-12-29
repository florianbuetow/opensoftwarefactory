package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

import "opensoftwarefactory/orchestrator/pipeline"

func TestWorkspaceReplayHTTP(t *testing.T) {
	config := `workflows:
  - name: test/source
    version: 1
    steps:
      - {id: web, service: devpod, repository: test-web, source_branch: main, work_branch: test/web}
      - {id: api, service: devpod, repository: test-api, source_branch: main, work_branch: test/api}
  - name: test/target
    version: 1
    steps:
      - {id: frontend, service: devpod, repository: test-web, source_branch: main, work_branch: test/web}
      - {id: api, service: devpod, repository: test-api, source_branch: main, work_branch: test/api}
`
	srv, runner, store, _ := serverWith(t, config, nil)
	var original struct {
		Trace string `json:"trace_id"`
	}
	task := "  keep\nexact bytes  "
	if code := send(t, http.MethodPost, srv.URL+"/api/workflows/test%2Fsource/runs?version=1", testUser, task, &original); code != http.StatusAccepted {
		t.Fatalf("launch %d", code)
	}
	base := srv.URL + "/api/runs/" + original.Trace
	if code, _ := call(t, http.MethodPost, base+"/backtest", `{}`); code != http.StatusConflict {
		t.Fatalf("missing evidence accepted: %d", code)
	}
	manifest := pipeline.WorkspaceManifest{SchemaVersion: 1, Creator: teamCommsCreator, TraceID: original.Trace}
	for i, alias := range []string{"web", "api"} {
		c := pipeline.Checkout{Alias: "default", Repository: "test-" + alias, Provider: "gitlab", Instance: "https://git.example", RemoteID: alias, SourceBranch: "main", SourceCommit: strings.Repeat([]string{"a", "b"}[i], 40)}
		manifest.Pods = append(manifest.Pods, pipeline.WorkspacePod{Alias: alias, Execution: "root", Checkouts: []pipeline.Checkout{c}})
	}
	raw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	ref := pipeline.RunPrefix(original.Trace) + "/workspaces.json"
	store.data[ref] = raw
	rename := `"source_mapping":[{"from":{"execution":"root","pod_alias":"web","checkout":"default"},"to":{"execution":"root","pod_alias":"frontend","checkout":"default"}}]`
	edit := `{"execution":"root","pod_alias":"api","checkout":"default","source_commit":"HEAD"}`
	for _, tc := range []struct {
		route, payload string
		status         int
	}{
		{"/backtest", `{}`, 202},
		{"/rerun", `{"source_overrides":[` + edit + `]}`, 202},
		{"/backtest", `{"workflow_name":"test/target",` + rename + `}`, 202},
		{"/backtest", `{"workflow_name":"test/target"}`, 409},
		{"/backtest", `{"source_overrides":[` + edit + `]}`, 400},
		{"/rerun", `{"source_overrides":[` + edit + `,` + edit + `]}`, 409},
		{"/rerun", `{"commit":"HEAD"}`, 409},
	} {
		before := len(runner.started)
		code, body := call(t, http.MethodPost, base+tc.route, tc.payload)
		if code != tc.status {
			t.Fatalf("%s %s: %d %s", tc.route, tc.payload, code, body)
		}
		if code != http.StatusAccepted {
			if len(runner.started) != before {
				t.Fatal("rejected replay launched a workflow")
			}
			continue
		}
		in := runner.started[before]
		if string(store.data[in.Inputs[0].Artifact]) != task || len(in.Sources) != 2 {
			t.Fatalf("task or sources changed: %+v", in)
		}
		if in.Sources[0].SourceCommit != strings.Repeat("a", 40) || in.Sources[0].RemoteID != "web" || in.Sources[1].RemoteID != "api" {
			t.Fatalf("source identities %+v", in.Sources)
		}
		if tc.route == "/rerun" && in.Sources[1].SourceCommit != "HEAD" || tc.route == "/backtest" && in.Sources[1].SourceCommit != strings.Repeat("b", 40) {
			t.Fatalf("wrong starting commits %+v", in.Sources)
		}
		if strings.Contains(tc.payload, "frontend") && in.Sources[0].PodAlias != "frontend" {
			t.Fatal("missing remap")
		}
	}
	if !bytes.Equal(store.data[ref], raw) {
		t.Fatal("replay rewrote original evidence")
	}
}

func TestWorkspaceWriterPreviewAndSaveAgree(t *testing.T) {
	srv, _, _, stored := serverWith(t, "workflows: []", func(_ context.Context, ref string) (AgentSettings, error) {
		if ref == "test/pod-writer@v1" {
			return AgentSettings{Tools: []string{"devpod/write_file"}}, nil
		}
		return AgentSettings{Tools: []string{"devpod/read_file"}}, nil
	})
	body := `{"steps":[{"id":"build","service":"devpod"},{"id":"writer","service":"agent","agent":"test/pod-writer@v1","depends_on":["build"]},{"id":"reader","service":"agent","agent":"test/pod-reader@v1","depends_on":["build"]}]}`
	for _, endpoint := range []string{"validate", "versions"} {
		code, reason := call(t, http.MethodPost, srv.URL+"/api/workflows/test%2Fconflict/"+endpoint, body)
		if code != http.StatusUnprocessableEntity || !strings.Contains(reason, "order access") {
			t.Errorf("%s got %d: %s", endpoint, code, reason)
		}
	}
	config, err := stored.snapshot()
	if err != nil || len(config.Workflows) != 0 {
		t.Fatalf("invalid graph saved: %v %v", config.Workflows, err)
	}
}
