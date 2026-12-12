package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestMissingFactoryNamespaceNeverFallsThrough(t *testing.T) {
	var external bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == namespacesPath {
			writeBody(t, w, `{"namespaces":[]}`)
			return
		}
		external = true
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()
	s := Service{HTTP: srv.Client(), ToolGatewayURL: srv.URL, MCPGatewayURL: srv.URL, Settings: testAgentSettings()}
	if _, _, err := s.discoverTools(context.Background(), []string{"factory/agent_get"}); err == nil || external {
		t.Fatalf("missing namespace reached external gateway: %v, %v", external, err)
	}
}

func TestOnlyBuiltInMCPGetsAssignmentCapability(t *testing.T) {
	var sent []http.Header
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent = append(sent, r.Header.Clone())
		w.WriteHeader(http.StatusAccepted)
	}))
	defer target.Close()
	req := &StepRequest{TraceID: "test", StepID: "read", Workflow: "test/catalog@v1", DevPod: "workspace"}
	ctx := withWorkspace(withCorrelation(t.Context(), req, "test/reader@v1", 1), "teams/test/read", "reader")
	ctx = context.WithValue(ctx, assignmentKey{}, &assignment{token: "assignment-secret"})
	for _, builtIn := range []bool{true, false} {
		client := mcpClient{http: target.Client(), url: target.URL, builtIn: builtIn}
		resp, err := client.post(ctx, map[string]string{"method": "tools/list"})
		if err != nil {
			t.Fatal(err)
		}
		if closeErr := resp.Body.Close(); closeErr != nil {
			t.Fatal(closeErr)
		}
	}
	for name, value := range map[string]string{
		"Authorization": "Bearer assignment-secret", "X-Workflow-Ref": req.Workflow, "X-Factory-Pod": req.DevPod,
		"X-Factory-Member": "reader", "X-Factory-Workspace": "teams/test/read",
	} {
		if sent[0].Get(name) != value || sent[1].Get(name) != "" {
			t.Fatalf("incorrect credential isolation for %s", name)
		}
	}
	for _, headers := range sent {
		if headers.Get("X-Factory-Registry-Key") != "" || headers.Get("X-Factory-Gateway-Key") != "" {
			t.Fatal("unexpected service authority")
		}
	}
}
