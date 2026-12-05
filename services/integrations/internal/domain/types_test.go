package domain

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
)

func TestToolSetAndAuthMaterial(t *testing.T) {
	t.Parallel()
	mat := AuthMaterial{"bot_token": "secret-1", "empty": "", "webhook_secret": "secret-2"}
	if got := mat.Secrets(); len(got) != 2 {
		t.Fatalf("expected 2 non-empty secrets, got %d (%v)", len(got), got)
	}

	ts := NewToolSet(
		ToolSpecHandler{
			Spec: ToolSpec{Name: "alpha", Description: "first", InputSchema: json.RawMessage(`{"type":"object"}`)},
			Handler: func(_ context.Context, _ json.RawMessage, _ AuthProvider, args json.RawMessage) (string, error) {
				return "ok:" + string(args), nil
			},
		},
		ToolSpecHandler{
			Spec: ToolSpec{Name: "beta", Description: "second", InputSchema: json.RawMessage(`{"type":"object"}`)},
			Handler: func(_ context.Context, _ json.RawMessage, _ AuthProvider, _ json.RawMessage) (string, error) {
				return "", errors.New("boom")
			},
		},
	)
	tools := ts.Tools()
	if len(tools) != 2 || tools[0].Name != "alpha" || tools[1].Name != "beta" {
		t.Fatalf("unexpected ordered tools: %+v", tools)
	}
	tools[0].Name = "mutated"
	if ts.Tools()[0].Name != "alpha" {
		t.Fatal("Tools() must return a defensive copy")
	}

	out, err := ts.Call(t.Context(), nil, nil, "alpha", json.RawMessage(`{"x":1}`))
	if err != nil || out != `ok:{"x":1}` {
		t.Fatalf("alpha out=%q err=%v", out, err)
	}
	if _, err := ts.Call(t.Context(), nil, nil, "beta", nil); err == nil {
		t.Fatal("expected beta error")
	}
	if _, err := ts.Call(t.Context(), nil, nil, "missing", nil); err == nil {
		t.Fatal("expected unknown tool error")
	}
}
