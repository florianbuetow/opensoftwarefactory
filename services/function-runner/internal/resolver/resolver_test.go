package resolver_test

import (
	"bytes"
	"context"
	"errors"
	"testing"
)

import (
	"opensoftwarefactory/function-runner/internal/config"
	"opensoftwarefactory/function-runner/internal/resolver"
)

type memReader struct {
	objs  map[string]resolver.BlobObject
	reads map[string]int
}

func (m *memReader) GetBounded(_ context.Context, objectID string, maxBytes int) (resolver.BlobObject, error) {
	if m.reads == nil {
		m.reads = map[string]int{}
	}
	m.reads[objectID]++
	obj, ok := m.objs[objectID]
	if !ok {
		return resolver.BlobObject{}, errors.New("not found")
	}
	if len(obj.Data) > maxBytes {
		return resolver.BlobObject{}, errors.New("exceeds max bytes")
	}
	return obj, nil
}

type memAuth struct {
	allowed map[string]resolver.AuthorizedArtifact
}

func (a *memAuth) Authorize(_ context.Context, traceID, _, objectID string) (resolver.AuthorizedArtifact, bool, error) {
	rec, ok := a.allowed[objectID]
	if !ok || rec.TraceID != traceID {
		return resolver.AuthorizedArtifact{}, false, nil
	}
	return rec, true, nil
}

func resolverCfg() config.Config {
	return config.Config{
		MaxInputBytes:      1024,
		MaxFileCount:       4,
		MaxFileBytes:       1024,
		MaxTotalInputBytes: 2048,
	}
}

func TestResolvePointersEscapedKeysArraysAndDeduplication(t *testing.T) {
	traceID := "01900000-0000-7000-8000-000000000001"
	binaryData := []byte{0x00, 'c', 's', 'v', 0x00, 0xff}
	reader := &memReader{
		objs: map[string]resolver.BlobObject{
			"runs/" + traceID + "/export": {
				ObjectID: "runs/" + traceID + "/export",
				Revision: "rev-1",
				TraceID:  traceID,
				Data:     []byte(`{"report":{"a/b":{"c~d":["runs/` + traceID + `/blob"]}}}`),
			},
			"runs/" + traceID + "/blob": {
				ObjectID: "runs/" + traceID + "/blob",
				Revision: "rev-2",
				TraceID:  traceID,
				Data:     binaryData,
			},
		},
	}
	auth := &memAuth{
		allowed: map[string]resolver.AuthorizedArtifact{
			"runs/" + traceID + "/blob": {
				ObjectID:    "runs/" + traceID + "/blob",
				TraceID:     traceID,
				ExecutionID: "exec-1",
				StepID:      "produce",
				Round:       1,
			},
		},
	}

	cfg := resolverCfg()
	res, err := resolver.Resolve(
		context.Background(),
		&cfg,
		reader,
		auth,
		traceID,
		"exec-2",
		"summarize",
		[]resolver.StepInputRef{{Source: "export", Artifact: "runs/" + traceID + "/export", Round: 1}},
		[]resolver.FileBinding{
			{Name: "first", From: "export", Pointer: "/report/a~1b/c~0d/0"},
			{Name: "second", From: "export", Pointer: "/report/a~1b/c~0d/0"},
		},
	)
	if err != nil {
		t.Fatalf("Resolve failed: %v", err)
	}
	if !bytes.Equal(res.Files["first"], binaryData) || !bytes.Equal(res.Files["second"], binaryData) {
		t.Fatalf("binary data mismatch")
	}
	if reader.reads["runs/"+traceID+"/blob"] != 1 {
		t.Fatalf("expected deduplicated single read, got %d", reader.reads["runs/"+traceID+"/blob"])
	}
	if len(res.Manifest.Files) != 2 || res.Manifest.Files[0].Revision != "rev-2" || res.Manifest.Files[0].SHA256 == "" {
		t.Fatalf("unexpected manifest: %+v", res.Manifest)
	}
}

func TestResolveFailsClosedOnUnauthorizedForeignRegistryTraversalAndMalformed(t *testing.T) {
	traceID := "01900000-0000-7000-8000-000000000001"
	foreignTrace := "01900000-0000-7000-8000-000000000099"

	cases := []struct {
		extra   map[string]resolver.BlobObject
		allowed map[string]resolver.AuthorizedArtifact
		name    string
		jsonDoc string
		pointer string
	}{
		{name: "malformed JSON", jsonDoc: "{bad", pointer: "/id"},
		{name: "non-string pointer", jsonDoc: `{"id":123}`, pointer: "/id"},
		{name: "empty string", jsonDoc: `{"id":""}`, pointer: "/id"},
		{name: "traversal", jsonDoc: `{"id":"runs/../secret"}`, pointer: "/id"},
		{name: "registry key", jsonDoc: `{"id":"agents/test/v1/agent.json"}`, pointer: "/id"},
		{
			name: "unauthorized sibling", jsonDoc: `{"id":"runs/` + traceID + `/unregistered"}`, pointer: "/id",
			extra: map[string]resolver.BlobObject{
				"runs/" + traceID + "/unregistered": {ObjectID: "runs/" + traceID + "/unregistered", TraceID: traceID, Data: []byte("x")},
			},
		},
		{
			name: "foreign trace metadata", jsonDoc: `{"id":"runs/` + foreignTrace + `/out"}`, pointer: "/id",
			extra: map[string]resolver.BlobObject{
				"runs/" + foreignTrace + "/out": {ObjectID: "runs/" + foreignTrace + "/out", TraceID: foreignTrace, Data: []byte("x")},
			},
			allowed: map[string]resolver.AuthorizedArtifact{
				"runs/" + foreignTrace + "/out": {ObjectID: "runs/" + foreignTrace + "/out", TraceID: traceID},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			objs := map[string]resolver.BlobObject{
				"runs/" + traceID + "/src": {ObjectID: "runs/" + traceID + "/src", TraceID: traceID, Data: []byte(tc.jsonDoc)},
			}
			for k, v := range tc.extra {
				objs[k] = v
			}
			reader := &memReader{objs: objs}
			auth := &memAuth{allowed: tc.allowed}
			cfg := resolverCfg()
			_, err := resolver.Resolve(
				context.Background(),
				&cfg,
				reader,
				auth,
				traceID,
				"exec-1",
				"step",
				[]resolver.StepInputRef{{Source: "src", Artifact: "runs/" + traceID + "/src", Round: 1}},
				[]resolver.FileBinding{{Name: "f", From: "src", Pointer: tc.pointer}},
			)
			if err == nil {
				t.Fatalf("expected error for case %q, got nil", tc.name)
			}
		})
	}

	// Binding validation edges: empty name, duplicate name, too many bindings, bad pointer, missing predecessor, ambiguous round.
	cfg := resolverCfg()
	reader := &memReader{objs: map[string]resolver.BlobObject{
		"runs/" + traceID + "/a": {ObjectID: "runs/" + traceID + "/a", TraceID: traceID, Data: []byte(`{"id":"x"}`)},
	}}
	auth := &memAuth{}
	for _, bindings := range [][]resolver.FileBinding{
		{{Name: "", From: "a", Pointer: "/id"}},
		{{Name: "dup", From: "a", Pointer: "/id"}, {Name: "dup", From: "a", Pointer: "/id"}},
		{{Name: "f1", From: "a", Pointer: "/id"}, {Name: "f2", From: "a", Pointer: "/id"}, {Name: "f3", From: "a", Pointer: "/id"}, {Name: "f4", From: "a", Pointer: "/id"}, {Name: "f5", From: "a", Pointer: "/id"}},
		{{Name: "badptr", From: "a", Pointer: "noslash"}},
		{{Name: "badesc", From: "a", Pointer: "/a~2b"}},
		{{Name: "missingfrom", From: "nope", Pointer: "/id"}},
	} {
		if _, err := resolver.Resolve(context.Background(), &cfg, reader, auth, traceID, "e1", "s1",
			[]resolver.StepInputRef{{Source: "a", Artifact: "runs/" + traceID + "/a", Round: 1}}, bindings); err == nil {
			t.Fatalf("expected error for bindings %+v", bindings)
		}
	}
	if _, err := resolver.Resolve(context.Background(), &cfg, reader, auth, traceID, "e1", "s1",
		[]resolver.StepInputRef{
			{Source: "a", Artifact: "runs/" + traceID + "/a", Round: 1},
			{Source: "a", Artifact: "runs/" + traceID + "/a", Round: 1},
		},
		[]resolver.FileBinding{{Name: "amb", From: "a", Pointer: "/id"}}); err == nil {
		t.Fatal("expected ambiguous round error")
	}
	// Pointer edge cases: array bounds, leading zero, '-', scalar traversal, nil authorizer, invalid input object ID.
	for _, ptr := range []string{"/arr/-", "/arr/01", "/arr/9", "/arr/abc", "/num/x", "/missing"} {
		if _, err := resolver.ResolvePointer([]byte(`{"arr":["x"],"num":42}`), ptr); err == nil {
			t.Fatalf("expected pointer error for %q", ptr)
		}
	}
	if _, err := resolver.Resolve(context.Background(), &cfg, reader, nil, traceID, "e1", "s1",
		[]resolver.StepInputRef{{Source: "a", Artifact: "runs/" + traceID + "/a", Round: 1}},
		[]resolver.FileBinding{{Name: "f", From: "a", Pointer: "/id"}}); err == nil {
		t.Fatal("expected error for nil authorizer")
	}
	if _, err := resolver.Resolve(context.Background(), &cfg, reader, auth, traceID, "e1", "s1",
		[]resolver.StepInputRef{{Source: "a", Artifact: "../bad", Round: 1}}, nil); err == nil {
		t.Fatal("expected error for invalid input object ID")
	}
	for _, badID := range []string{"", "/leading", "trailing/", "a\\b", "a\x00b", "a//b", "policies/x/v1"} {
		if err := resolver.ValidateCanonicalObjectID(badID); err == nil {
			t.Fatalf("expected error for bad object ID %q", badID)
		}
	}
}
