package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

import "opensoftwarefactory/orchestrator/pipeline"

func TestAgentRegistryReadFunction(t *testing.T) {
	var gotKey string
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey = r.Header.Get("X-Factory-Registry-Key")
		gotPath = r.URL.Path
		switch r.URL.Path {
		case "/functions/ops/parse/v1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"files": map[string]any{
					"build.json": map[string]any{
						"wasm_sha256":      "abc123",
						"sdk_version":      "0.2.0",
						"compiler":         "tinygo",
						"protocol_version": 1,
						"wasm_size":        4096,
					},
				},
			})
		case "/functions/ops/nobuild/v1":
			_ = json.NewEncoder(w).Encode(map[string]any{"files": map[string]any{}})
		case "/functions/ops/badbuild/v1":
			_ = json.NewEncoder(w).Encode(map[string]any{"files": map[string]any{"build.json": "not-an-object"}})
		case "/functions/ops/badjson/v1":
			_, _ = w.Write([]byte("{bad"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	reg := agentRegistry{client: srv.Client(), base: srv.URL}

	t.Setenv("FACTORY_REGISTRY_KEY", "secret-key")
	got, err := reg.readFunction(t.Context(), "ops/parse@v1")
	if err != nil {
		t.Fatalf("readFunction valid: %v", err)
	}
	if got.WASMHash != "abc123" || got.SDKVersion != "0.2.0" || got.Compiler != "tinygo" || got.ProtocolVersion != 1 || got.WASMSize != 4096 {
		t.Fatalf("unexpected FunctionSettings: %+v", got)
	}
	if gotKey != "secret-key" || gotPath != "/functions/ops/parse/v1" {
		t.Fatalf("request = (key=%q, path=%q)", gotKey, gotPath)
	}

	empty, err := reg.readFunction(t.Context(), "ops/nobuild@v1")
	if err != nil || empty != (FunctionSettings{}) {
		t.Fatalf("readFunction without build.json = (%+v, %v)", empty, err)
	}

	for _, ref := range []string{"", "no-version", "@v1", "fn@"} {
		if _, err := reg.readFunction(t.Context(), ref); err == nil {
			t.Fatalf("expected error for invalid ref %q", ref)
		}
	}
	if _, err := reg.readFunction(t.Context(), "ops/missing@v1"); err == nil || !strings.Contains(err.Error(), "HTTP 404") {
		t.Fatalf("expected 404 error, got %v", err)
	}
	if _, err := reg.readFunction(t.Context(), "ops/badjson@v1"); err == nil {
		t.Fatal("expected decode error for bad JSON")
	}
	if _, err := reg.readFunction(t.Context(), "ops/badbuild@v1"); err == nil || !strings.Contains(err.Error(), "build.json") {
		t.Fatalf("expected build.json unmarshal error, got %v", err)
	}

	badBase := agentRegistry{client: srv.Client(), base: "http://[::1]:namedport"}
	if _, err := badBase.readFunction(t.Context(), "ops/parse@v1"); err == nil {
		t.Fatal("expected URL parse error for bad base")
	}

	closedSrv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	closedSrv.Close()
	downReg := agentRegistry{client: closedSrv.Client(), base: closedSrv.URL}
	if _, err := downReg.readFunction(t.Context(), "ops/parse@v1"); err == nil {
		t.Fatal("expected transport error for closed server")
	}
}

func TestRunMetadataFunctionsAndPolicyEdgeCases(t *testing.T) {
	def := &pipeline.Definition{
		Name:    "meta-test",
		Version: 1,
		Steps: []pipeline.Step{
			{ID: "a1", Service: "agent", Agent: "a/one@v1"},
			{ID: "a2", Service: "agent", Agent: "a/two@v1", DependsOn: []string{"a1"}},
			{ID: "f1", Service: pipeline.FunctionService, Function: "fn/ok@v1", DependsOn: []string{"a2"}},
			{ID: "f2", Service: pipeline.FunctionService, Function: "fn/fail@v1", DependsOn: []string{"f1"}},
		},
	}
	rec := &RunRecord{
		TraceID:   "trace-1",
		Started:   time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		StartedBy: "test",
	}

	// Nil agent and function registries record agentError entries instead of failing.
	srvNil := &server{registryTimeout: time.Second, metadataSchemaVersion: 1}
	meta, err := srvNil.runMetadata(t.Context(), Config{}, def, rec, nil)
	if err != nil {
		t.Fatalf("runMetadata nil registries: %v", err)
	}
	if _, ok := meta.Agents["a/one@v1"].(agentError); !ok {
		t.Fatalf("expected agentError for nil agents, got %#v", meta.Agents["a/one@v1"])
	}
	if _, ok := meta.Functions["fn/ok@v1"].(agentError); !ok {
		t.Fatalf("expected agentError for nil functions, got %#v", meta.Functions["fn/ok@v1"])
	}

	// Mixed policy versions across agents are omitted from summary Policies,
	// while functions record both success and error entries.
	srvMixed := &server{
		registryTimeout:       time.Second,
		metadataSchemaVersion: 1,
		agents: func(_ context.Context, ref string) (AgentSettings, error) {
			if ref == "a/one@v1" {
				return AgentSettings{Model: "m1", PolicyVersions: map[string]string{"shared": "v1", "diff": "v1"}}, nil
			}
			return AgentSettings{Model: "m2", PolicyVersions: map[string]string{"shared": "v1", "diff": "v2"}}, nil
		},
		functions: func(_ context.Context, ref string) (FunctionSettings, error) {
			if ref == "fn/ok@v1" {
				return FunctionSettings{WASMHash: "deadbeef"}, nil
			}
			return FunctionSettings{}, errors.New("registry unavailable")
		},
	}
	meta, err = srvMixed.runMetadata(t.Context(), Config{}, def, rec, nil)
	if err != nil {
		t.Fatalf("runMetadata mixed: %v", err)
	}
	if meta.Policies["shared"] != "v1" {
		t.Fatalf("expected shared policy v1, got %+v", meta.Policies)
	}
	if _, exists := meta.Policies["diff"]; exists {
		t.Fatalf("expected mixed policy 'diff' to be omitted, got %+v", meta.Policies)
	}
	if fn, ok := meta.Functions["fn/ok@v1"].(FunctionSettings); !ok || fn.WASMHash != "deadbeef" {
		t.Fatalf("unexpected fn/ok@v1: %#v", meta.Functions["fn/ok@v1"])
	}
	if fnErr, ok := meta.Functions["fn/fail@v1"].(agentError); !ok || fnErr.Error != "registry unavailable" {
		t.Fatalf("unexpected fn/fail@v1: %#v", meta.Functions["fn/fail@v1"])
	}

	// Pinned policies require agentsWithPolicies and propagate its errors.
	pins := &replayPolicyPins{OriginalAgents: map[string]AgentSettings{}}
	if _, err := srvMixed.runMetadata(t.Context(), Config{}, def, rec, pins); err == nil {
		t.Fatal("expected error when agentsWithPolicies is nil")
	}
	srvMixed.agentsWithPolicies = func(context.Context, string, *replayPolicyPins) (AgentSettings, error) {
		return AgentSettings{}, errors.New("policy pin mismatch")
	}
	if _, err := srvMixed.runMetadata(t.Context(), Config{}, def, rec, pins); err == nil || !strings.Contains(err.Error(), "policy pin mismatch") {
		t.Fatalf("expected policy pin mismatch error, got %v", err)
	}
}
