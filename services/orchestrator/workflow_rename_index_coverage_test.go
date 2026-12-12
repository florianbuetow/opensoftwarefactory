package main

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestWorkflowRenameIndexesNewIdentityAndPreservesOldAlias(t *testing.T) {
	paths := []string{}
	index := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	}))
	defer index.Close()
	workflows := storeWorkflows(t, sampleConfig)
	s := &server{
		workflows: workflows, blobs: newMemStore(), sqldbURL: index.URL, httpClient: index.Client(),
		sqldbTimeout: time.Second, maxBodyBytes: testMaxBodyBytes, logger: slog.New(slog.DiscardHandler), limits: testOperationalLimits(),
	}
	srv := httptest.NewServer(s.routes())
	defer srv.Close()
	code, body := call(t, http.MethodPost, srv.URL+"/api/workflows/sample/rename", `{"name":"renamed"}`)
	if code != http.StatusOK || !strings.Contains(body, `"name":"renamed"`) {
		t.Fatalf("rename = %d %s", code, body)
	}
	if strings.Join(paths, ",") != "PUT /api/config-versions,PUT /api/config-references" {
		t.Fatalf("index requests %v", paths)
	}
	c, err := workflows.snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if def, found, resolveErr := s.findWorkflow(t.Context(), c, sampleWorkflow, 1); resolveErr != nil || !found || def.Name != "renamed" {
		t.Fatalf("old alias = %+v %v %v", def, found, resolveErr)
	}
	origins, err := workflows.origins(t.Context(), "renamed")
	if err != nil || len(origins) != 1 || origins[0] != sampleWorkflow {
		t.Fatalf("origins %v %v", origins, err)
	}
}
