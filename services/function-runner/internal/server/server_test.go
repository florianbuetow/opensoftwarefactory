package server_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"go.temporal.io/sdk/testsuite"
)

import (
	"opensoftwarefactory/function-runner/internal/builder"
	"opensoftwarefactory/function-runner/internal/config"
	"opensoftwarefactory/function-runner/internal/resolver"
	"opensoftwarefactory/function-runner/internal/runtime"
	"opensoftwarefactory/function-runner/internal/server"
	"opensoftwarefactory/function-runner/internal/store"
)

type fakeEnv struct {
	blobs       map[string]resolver.BlobObject
	builds      map[string]store.BuildArtifactRecord
	diags       map[string]store.DiagnosticRecord
	versions    map[string]store.FunctionVersionResponse
	wasms       map[string][]byte
	authorized  map[string]resolver.AuthorizedArtifact
	publishNext int
	batchCalls  int
	mu          sync.Mutex
}

func newFakeEnv() *fakeEnv {
	return &fakeEnv{
		blobs:      map[string]resolver.BlobObject{},
		builds:     map[string]store.BuildArtifactRecord{},
		diags:      map[string]store.DiagnosticRecord{},
		versions:   map[string]store.FunctionVersionResponse{},
		wasms:      map[string][]byte{},
		authorized: map[string]resolver.AuthorizedArtifact{},
	}
}

func (f *fakeEnv) GetBounded(_ context.Context, objectID string, maxBytes int) (resolver.BlobObject, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	obj, ok := f.blobs[objectID]
	if !ok {
		return resolver.BlobObject{}, store.ErrNotFound
	}
	if maxBytes > 0 && len(obj.Data) > maxBytes {
		return resolver.BlobObject{}, http.ErrContentLength
	}
	return obj, nil
}

func (f *fakeEnv) GetBatch(_ context.Context, ids []string) (map[string][]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.batchCalls++
	out := make(map[string][]byte, len(ids))
	for _, id := range ids {
		if obj, ok := f.blobs[id]; ok {
			cp := make([]byte, len(obj.Data))
			copy(cp, obj.Data)
			out[id] = cp
		}
	}
	return out, nil
}

func (f *fakeEnv) Put(_ context.Context, objectID string, data []byte, _, creator, traceID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := make([]byte, len(data))
	copy(cp, data)
	f.blobs[objectID] = resolver.BlobObject{ObjectID: objectID, Revision: "r1", Creator: creator, TraceID: traceID, Data: cp}
	return nil
}

func (f *fakeEnv) Delete(_ context.Context, objectID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.blobs, objectID)
	return nil
}

func (f *fakeEnv) RegisterBuild(_ context.Context, rec *store.BuildArtifactRecord) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	// Mirror sqldb: bounded index only, never storing MetadataJSON.
	idx := *rec
	idx.MetadataJSON = ""
	f.builds[rec.BuildID] = idx
	return nil
}

func (f *fakeEnv) GetBuild(_ context.Context, buildID string) (store.BuildArtifactRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rec, ok := f.builds[buildID]
	if !ok {
		return store.BuildArtifactRecord{}, store.ErrNotFound
	}
	return rec, nil
}

func (f *fakeEnv) ReleaseBuild(_ context.Context, buildID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.builds, buildID)
	return nil
}

func (f *fakeEnv) PutDiagnostic(_ context.Context, rec *store.DiagnosticRecord) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	// Mirror sqldb: bounded index only, never storing Message or DetailsJSON.
	idx := *rec
	idx.Message = ""
	idx.DetailsJSON = ""
	f.diags[rec.OperationID] = idx
	return nil
}

func (f *fakeEnv) GetDiagnostic(_ context.Context, opID string) (store.DiagnosticRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rec, ok := f.diags[opID]
	if !ok {
		return store.DiagnosticRecord{}, store.ErrNotFound
	}
	return rec, nil
}

func (f *fakeEnv) ListDiagnostics(_ context.Context, traceID string) ([]store.DiagnosticRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []store.DiagnosticRecord
	for k := range f.diags {
		if f.diags[k].TraceID == traceID {
			out = append(out, f.diags[k])
		}
	}
	return out, nil
}

func (f *fakeEnv) Authorize(_ context.Context, traceID, _, objectID string) (resolver.AuthorizedArtifact, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rec, ok := f.authorized[objectID]
	if !ok || rec.TraceID != traceID {
		return resolver.AuthorizedArtifact{}, false, nil
	}
	return rec, true, nil
}

func (f *fakeEnv) GetVersion(_ context.Context, name, version string) (store.FunctionVersionResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.versions[name+"@"+version]
	if !ok {
		return store.FunctionVersionResponse{}, store.ErrNotFound
	}
	return v, nil
}

func (f *fakeEnv) GetWASM(_ context.Context, name, version string, _ int) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, ok := f.wasms[name+"@"+version]
	if !ok {
		return nil, store.ErrNotFound
	}
	return b, nil
}

func (f *fakeEnv) Publish(_ context.Context, name, creator string, body store.PublishRequest) (store.PublishResult, int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.publishNext++
	ver := "v1"
	if f.publishNext > 1 {
		ver = "v2"
	}
	wasm, err := base64.StdEncoding.DecodeString(body.WASMBase64)
	if err != nil {
		return store.PublishResult{}, http.StatusBadRequest, err
	}
	f.versions[name+"@"+ver] = store.FunctionVersionResponse{
		Name: name, Version: ver, Creator: creator, Files: body.Files,
	}
	f.wasms[name+"@"+ver] = wasm
	return store.PublishResult{Name: name, Version: ver, Creator: creator}, http.StatusCreated, nil
}

func serverCfg() config.Config {
	return config.Config{
		GoProxy:                  "off",
		GoSumDB:                  "off",
		GoBinary:                 "go",
		HTTPReadTimeoutSeconds:   30,
		HTTPWriteTimeoutSeconds:  60,
		HTTPIdleTimeoutSeconds:   60,
		HTTPShutdownSeconds:      10,
		BlobstoreTimeoutSeconds:  10,
		RegistryTimeoutSeconds:   10,
		SQLDBTimeoutSeconds:      10,
		TemporalDialSeconds:      10,
		TemporalRetrySeconds:     1,
		HeartbeatIntervalSeconds: 2,
		TelemetryShutdownSeconds: 5,
		BuildConcurrency:         2,
		BuildTimeoutSeconds:      60,
		ResolveTimeoutSeconds:    30,
		FormatTimeoutSeconds:     5,
		BuildArtifactTTLSeconds:  300,
		ExecConcurrency:          2,
		ExecTimeoutSeconds:       60,
		TestTimeoutSeconds:       60,
		ReportHeadroomSeconds:    1,
		MaxMemoryPages:           512,
		MaxSourceBytes:           262144,
		MaxModuleDownloadBytes:   33554432,
		MaxWASMBytes:             16777216,
		MaxCompilerOutputBytes:   131072,
		MaxInputBytes:            1048576,
		MaxFileCount:             16,
		MaxFileBytes:             1048576,
		MaxTotalInputBytes:       4194304,
		MaxOutputBytes:           262144,
		MaxLogEntries:            64,
		MaxLogBytes:              16384,
		MaxStderrBytes:           16384,
		MaxDiagnosticBytes:       65536,
		DiagnosticRetentionSecs:  3600,
	}
}

func postJSON(t *testing.T, h http.Handler, path, actor string, body any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	if actor != "" {
		req.Header.Set("X-Factory-Creator", actor)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestBuildTestSaveAndTemporalActivityEndToEnd(t *testing.T) {
	cfg := serverCfg()
	env := newFakeEnv()
	exec := runtime.NewExecutor(&cfg)
	bldr := builder.NewBuilder(&cfg, exec)
	svc := server.NewService(&cfg, bldr, exec, env, env, env, env, env, nil)
	h := svc.Handler()

	// 1. Build
	buildResp := postJSON(t, h, "/api/build", "alice", map[string]any{
		"main_go": builder.DefaultMainGo,
		"go_mod":  builder.DefaultGoMod,
	})
	if buildResp.Code != http.StatusOK {
		t.Fatalf("build HTTP %d: %s", buildResp.Code, buildResp.Body.String())
	}
	var built struct {
		BuildID  string                `json:"build_id"`
		Metadata builder.BuildMetadata `json:"metadata"`
		OK       bool                  `json:"ok"`
	}
	if err := json.Unmarshal(buildResp.Body.Bytes(), &built); err != nil || !built.OK || built.BuildID == "" {
		t.Fatalf("unexpected build response: %s", buildResp.Body.String())
	}

	// 2. Run test with JSON structural assertion
	testResp := postJSON(t, h, "/api/test", "alice", map[string]any{
		"build_id": built.BuildID,
		"case": map[string]any{
			"name":            "hello",
			"input_text":      "world",
			"expected_type":   "json",
			"expected_output": `{"text":"world","length":5}`,
		},
	})
	if testResp.Code != http.StatusOK {
		t.Fatalf("test HTTP %d: %s", testResp.Code, testResp.Body.String())
	}
	var tested struct {
		Result server.TestCaseResult `json:"result"`
	}
	if err := json.Unmarshal(testResp.Body.Bytes(), &tested); err != nil || !tested.Result.OK || tested.Result.Assertion == nil || !tested.Result.Assertion.Passed {
		t.Fatalf("unexpected test result: %s", testResp.Body.String())
	}

	// 3. Reject save by different actor
	badActor := postJSON(t, h, "/api/save", "bob", map[string]any{
		"name":     "test/starter",
		"build_id": built.BuildID,
		"main_go":  builder.DefaultMainGo,
		"go_mod":   builder.DefaultGoMod,
	})
	if badActor.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for wrong actor, got %d", badActor.Code)
	}

	// 4. Reject save when draft changed after build
	staleSave := postJSON(t, h, "/api/save", "alice", map[string]any{
		"name":     "test/starter",
		"build_id": built.BuildID,
		"main_go":  builder.DefaultMainGo + "\n// edited\n",
		"go_mod":   builder.DefaultGoMod,
	})
	if staleSave.Code != http.StatusConflict {
		t.Fatalf("expected 409 for stale draft, got %d", staleSave.Code)
	}

	// 5. Save exact tested build byte-for-byte
	saveResp := postJSON(t, h, "/api/save", "alice", map[string]any{
		"name":        "test/starter",
		"description": "starter function",
		"build_id":    built.BuildID,
		"main_go":     builder.DefaultMainGo,
		"go_mod":      builder.DefaultGoMod,
	})
	if saveResp.Code != http.StatusCreated {
		t.Fatalf("save HTTP %d: %s", saveResp.Code, saveResp.Body.String())
	}
	var saved struct {
		Version  string `json:"version"`
		WASMHash string `json:"wasm_sha256"`
	}
	_ = json.Unmarshal(saveResp.Body.Bytes(), &saved)
	if saved.Version != "v1" || saved.WASMHash != built.Metadata.WASMHash {
		t.Fatalf("promoted WASM hash mismatch: saved=%+v built=%s", saved, built.Metadata.WASMHash)
	}
	ver, err := env.GetVersion(context.Background(), "test/starter", "v1")
	if err != nil {
		t.Fatalf("GetVersion after save: %v", err)
	}
	var promotedMeta builder.BuildMetadata
	if unmarshalErr := json.Unmarshal(ver.Files["build.json"], &promotedMeta); unmarshalErr != nil || promotedMeta.WASMHash != built.Metadata.WASMHash {
		t.Fatalf("expected build.json hydrated from blobstore, got %q (err=%v)", string(ver.Files["build.json"]), unmarshalErr)
	}

	// 6. Execute saved function through Temporal Activity TestEnvironment
	traceID := "01900000-0000-7000-8000-000000000007"
	_ = env.Put(context.Background(), "runs/"+traceID+"/input", []byte("temporal"), "text/plain", "alice", traceID)

	var ts testsuite.WorkflowTestSuite
	actEnv := ts.NewTestActivityEnvironment()
	actEnv.RegisterActivity(svc.RunFunctionActivity)

	val, err := actEnv.ExecuteActivity(svc.RunFunctionActivity, &server.StepRequest{
		TraceID:        traceID,
		ExecutionID:    "exec-1",
		Workflow:       "test/demo@v1",
		StepID:         "starter",
		Function:       "test/starter@v1",
		OutputArtifact: "runs/" + traceID + "/starter",
		Inputs:         []resolver.StepInputRef{{Source: "input", Artifact: "runs/" + traceID + "/input", Round: 1}},
	})
	if err != nil {
		t.Fatalf("Temporal activity failed: %v", err)
	}
	var stepRes server.StepResult
	if getErr := val.Get(&stepRes); getErr != nil {
		t.Fatalf("Get result: %v", getErr)
	}
	if stepRes.Artifact != "runs/"+traceID+"/starter" {
		t.Fatalf("unexpected artifact: %s", stepRes.Artifact)
	}
	outObj, err := env.GetBounded(context.Background(), stepRes.Artifact, 1024)
	if err != nil || string(outObj.Data) != `{"length":8,"text":"temporal"}` {
		t.Fatalf("unexpected activity output: %q (%v)", string(outObj.Data), err)
	}
	if outObj.Creator != "function:test/starter@v1" || outObj.TraceID != traceID {
		t.Fatalf("unexpected output metadata: creator=%q trace=%q", outObj.Creator, outObj.TraceID)
	}

	// 7. Exercise /healthz, /readyz, /api/format, /api/test-all, /api/abort, and /api/diagnostics
	for _, path := range []string{"/healthz", "/readyz"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, http.NoBody))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: HTTP %d", path, rec.Code)
		}
	}
	fmtResp := postJSON(t, h, "/api/format", "alice", map[string]any{"main_go": builder.DefaultMainGo})
	if fmtResp.Code != http.StatusOK {
		t.Fatalf("format HTTP %d", fmtResp.Code)
	}
	testAllResp := postJSON(t, h, "/api/test-all", "alice", map[string]any{
		"function_ref": "test/starter@v1",
		"cases": []map[string]any{
			{"name": "c1", "input_text": "hi", "expected_type": "json", "expected_output": `{"length":2,"text":"hi"}`},
			{"name": "c2", "input_text": "no", "expected_type": "exact", "expected_output": `{"length":2,"text":"no"}`},
		},
	})
	if testAllResp.Code != http.StatusOK {
		t.Fatalf("test-all HTTP %d: %s", testAllResp.Code, testAllResp.Body.String())
	}
	abortResp := postJSON(t, h, "/api/abort/nonexistent", "alice", map[string]any{})
	if abortResp.Code != http.StatusOK {
		t.Fatalf("abort HTTP %d", abortResp.Code)
	}
	diagList := httptest.NewRecorder()
	h.ServeHTTP(diagList, httptest.NewRequest(http.MethodGet, "/api/diagnostics?trace_id="+traceID, http.NoBody))
	if diagList.Code != http.StatusOK {
		t.Fatalf("diagnostics list HTTP %d: %s", diagList.Code, diagList.Body.String())
	}
	var listed struct {
		Diagnostics []store.DiagnosticRecord `json:"diagnostics"`
	}
	if err := json.Unmarshal(diagList.Body.Bytes(), &listed); err != nil || len(listed.Diagnostics) != 1 {
		t.Fatalf("unexpected diagnostics list: %s (err=%v)", diagList.Body.String(), err)
	}
	if env.batchCalls == 0 {
		t.Fatal("expected handleListDiagnostics to batch-hydrate via BlobStore.GetBatch")
	}
	gotDiag := listed.Diagnostics[0]
	if gotDiag.Message != "completed" || gotDiag.DetailsJSON == "" || gotDiag.ObjectID == "" {
		t.Fatalf("expected hydrated diagnostic from blobstore, got %+v", gotDiag)
	}
	if len([]rune(gotDiag.ObjectID)) > 128 {
		t.Fatalf("diagnostic object_id exceeds 128 chars: len=%d (%q)", len([]rune(gotDiag.ObjectID)), gotDiag.ObjectID)
	}
	diagOne := httptest.NewRecorder()
	h.ServeHTTP(diagOne, httptest.NewRequest(http.MethodGet, "/api/diagnostics/fn-"+traceID+"-starter-a1", http.NoBody))
	if diagOne.Code != http.StatusOK {
		t.Fatalf("diagnostics get HTTP %d: %s", diagOne.Code, diagOne.Body.String())
	}
	var single store.DiagnosticRecord
	if err := json.Unmarshal(diagOne.Body.Bytes(), &single); err != nil {
		t.Fatalf("decode diagnostic get: %v", err)
	}
	if single.Message != "completed" || single.DetailsJSON == "" || single.ObjectID != gotDiag.ObjectID {
		t.Fatalf("expected single diagnostic hydrated from blobstore, got %+v", single)
	}
	diagMissing := httptest.NewRecorder()
	h.ServeHTTP(diagMissing, httptest.NewRequest(http.MethodGet, "/api/diagnostics/missing-id", http.NoBody))
	if diagMissing.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for missing diagnostic, got %d", diagMissing.Code)
	}

	// 8. Exercise /api/resolve validation and error assertion paths
	resBad := postJSON(t, h, "/api/resolve", "alice", map[string]any{
		"main_go": builder.DefaultMainGo,
		"imports": []map[string]string{{"path": "example.com/x", "version": "latest"}},
	})
	if resBad.Code != http.StatusOK {
		t.Fatalf("resolve bad HTTP %d", resBad.Code)
	}
	// Failed build returns structured diagnostics
	buildBad := postJSON(t, h, "/api/build", "alice", map[string]any{"main_go": "package main\nfunc Broken(\n"})
	if buildBad.Code != http.StatusOK {
		t.Fatalf("build bad HTTP %d", buildBad.Code)
	}
	// Expected error assertion on missing input
	errTest := postJSON(t, h, "/api/test", "alice", map[string]any{
		"function_ref": "test/starter@v1",
		"case": map[string]any{
			"name":                "expect-err",
			"expected_type":       "error",
			"expected_error_code": "guest_error",
		},
	})
	if errTest.Code != http.StatusOK {
		t.Fatalf("errTest HTTP %d: %s", errTest.Code, errTest.Body.String())
	}
	// Activity failure path (unknown function)
	_, actErr := actEnv.ExecuteActivity(svc.RunFunctionActivity, &server.StepRequest{
		TraceID:        traceID,
		ExecutionID:    "exec-2",
		Workflow:       "test/demo@v1",
		StepID:         "missing-step",
		Function:       "test/missing@v1",
		OutputArtifact: "runs/" + traceID + "/missing",
	})
	if actErr == nil {
		t.Fatal("expected error for missing function in activity")
	}
	// Activity failure path (invalid function ref)
	_, actErr2 := actEnv.ExecuteActivity(svc.RunFunctionActivity, &server.StepRequest{
		TraceID:  traceID,
		StepID:   "bad-ref",
		Function: "no-version",
	})
	if actErr2 == nil {
		t.Fatal("expected error for malformed function ref")
	}

	// 9. Cover additional HTTP validation & test input modes (base64, Inputs slice, files, missing fields)
	for _, tc := range []map[string]any{
		{"name": "b64-in", "input_base64": base64.StdEncoding.EncodeToString([]byte("abc")), "expected_type": "json", "expected_output": `{"length":3,"text":"abc"}`},
		{"name": "b64-bad", "input_base64": "!!!not-base64!!!"},
		{"name": "multi-in", "inputs": []map[string]any{{"source": "s1", "text": "xy"}}, "files": map[string]string{"f": "1"}, "files_base64": map[string]string{"fb": base64.StdEncoding.EncodeToString([]byte("2"))}},
		{"name": "multi-b64", "inputs": []map[string]any{{"source": "s1", "data_base64": base64.StdEncoding.EncodeToString([]byte("z"))}}, "expected_type": "exact", "expected_output": "wrong"},
		{"name": "bad-file-b64", "input_text": "x", "files_base64": map[string]string{"fb": "!!!"}},
	} {
		r := postJSON(t, h, "/api/test", "alice", map[string]any{"function_ref": "test/starter@v1", "case": tc})
		if r.Code != http.StatusOK {
			t.Fatalf("test case %v HTTP %d: %s", tc["name"], r.Code, r.Body.String())
		}
	}
	if r := postJSON(t, h, "/api/format", "alice", map[string]any{"main_go": "package main\nfunc (\n"}); r.Code != http.StatusOK {
		t.Fatalf("bad format HTTP %d", r.Code)
	}
	if r := postJSON(t, h, "/api/save", "", map[string]any{"name": "test/x"}); r.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 missing actor, got %d", r.Code)
	}
	if r := postJSON(t, h, "/api/save", "alice", map[string]any{}); r.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 missing name, got %d", r.Code)
	}
	if r := postJSON(t, h, "/api/save", "alice", map[string]any{"name": "test/x"}); r.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 missing build_id, got %d", r.Code)
	}
	if r := postJSON(t, h, "/api/save", "alice", map[string]any{"name": "test/x", "build_id": "missing"}); r.Code != http.StatusConflict {
		t.Fatalf("expected 409 missing build, got %d", r.Code)
	}
	missingTrace := httptest.NewRecorder()
	h.ServeHTTP(missingTrace, httptest.NewRequest(http.MethodGet, "/api/diagnostics", http.NoBody))
	if missingTrace.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 missing trace_id, got %d", missingTrace.Code)
	}

	// 10. Cover expired build, digest mismatch, malformed JSON bodies, and guest error activity
	_ = env.RegisterBuild(context.Background(), &store.BuildArtifactRecord{
		BuildID:          "expired-b",
		Creator:          "alice",
		DraftFingerprint: bldr.DraftFingerprint(builder.DefaultMainGo, builder.DefaultGoMod, ""),
		ObjectID:         "_function_builds/expired-b.wasm",
		WASMHash:         "abc",
		ExpiresAt:        "2020-01-01T00:00:00Z",
	})
	if r := postJSON(t, h, "/api/save", "alice", map[string]any{"name": "test/x", "build_id": "expired-b", "main_go": builder.DefaultMainGo, "go_mod": builder.DefaultGoMod}); r.Code != http.StatusConflict {
		t.Fatalf("expected 409 expired build on save, got %d", r.Code)
	}
	_ = env.RegisterBuild(context.Background(), &store.BuildArtifactRecord{
		BuildID:          "expired-b2",
		Creator:          "alice",
		DraftFingerprint: "fp",
		ObjectID:         "_function_builds/expired-b2.wasm",
		WASMHash:         "abc",
		ExpiresAt:        "2020-01-01T00:00:00Z",
	})
	if r := postJSON(t, h, "/api/test", "alice", map[string]any{"build_id": "expired-b2", "case": map[string]any{}}); r.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 expired build on test, got %d", r.Code)
	}
	if r := postJSON(t, h, "/api/test", "alice", map[string]any{"case": map[string]any{}}); r.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 missing build_id and function_ref, got %d", r.Code)
	}
	if r := postJSON(t, h, "/api/test-all", "alice", map[string]any{"cases": []any{}}); r.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 missing target on test-all, got %d", r.Code)
	}
	for _, ep := range []string{"/api/format", "/api/resolve", "/api/build", "/api/test", "/api/test-all", "/api/save"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, ep, bytes.NewBufferString("{bad")))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 bad JSON on %s, got %d", ep, rec.Code)
		}
	}
	// Activity failure: file resolution error (missing binding predecessor)
	_, actErr3 := actEnv.ExecuteActivity(svc.RunFunctionActivity, &server.StepRequest{
		TraceID:        traceID,
		ExecutionID:    "exec-3",
		Workflow:       "test/demo@v1",
		StepID:         "bad-file",
		Function:       "test/starter@v1",
		OutputArtifact: "runs/" + traceID + "/bad-file",
		Files:          []resolver.FileBinding{{Name: "report", From: "nonexistent", Pointer: "/id"}},
	})
	if actErr3 == nil {
		t.Fatal("expected file resolution error")
	}
	// Activity failure: guest error (no inputs passed to starter)
	_, actErr4 := actEnv.ExecuteActivity(svc.RunFunctionActivity, &server.StepRequest{
		TraceID:        traceID,
		ExecutionID:    "exec-4",
		Workflow:       "test/demo@v1",
		StepID:         "no-input",
		Function:       "test/starter@v1",
		OutputArtifact: "runs/" + traceID + "/no-input",
	})
	if actErr4 == nil {
		t.Fatal("expected guest error on empty input")
	}

	// Readyz with invalid config returns 503
	badCfg := cfg
	badCfg.BuildConcurrency = 0
	badSvc := server.NewService(&badCfg, bldr, exec, env, env, env, env, env, nil)
	r503 := httptest.NewRecorder()
	badSvc.Handler().ServeHTTP(r503, httptest.NewRequest(http.MethodGet, "/readyz", http.NoBody))
	if r503.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 on invalid config readyz, got %d", r503.Code)
	}
}

func TestHydrationFailFastOnMissingObjectIDOrBlob(t *testing.T) {
	cfg := serverCfg()
	env := newFakeEnv()
	exec := runtime.NewExecutor(&cfg)
	bldr := builder.NewBuilder(&cfg, exec)
	svc := server.NewService(&cfg, bldr, exec, env, env, env, env, env, nil)
	h := svc.Handler()

	// 1. handleGetDiagnostic fails fast when index row lacks object_id
	env.diags["op-no-obj"] = store.DiagnosticRecord{OperationID: "op-no-obj", TraceID: "t-missing"}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/diagnostics/op-no-obj", http.NoBody))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 for diagnostic missing object_id, got %d: %s", rec.Code, rec.Body.String())
	}

	// 2. handleGetDiagnostic fails fast when diagnostic blob is missing
	env.diags["op-no-blob"] = store.DiagnosticRecord{
		OperationID: "op-no-blob",
		ObjectID:    "_function_diagnostics/op-no-blob.json",
		TraceID:     "t-missing-blob",
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/diagnostics/op-no-blob", http.NoBody))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for missing diagnostic blob, got %d: %s", rec.Code, rec.Body.String())
	}

	// 3. handleListDiagnostics fails fast when blob is missing from batch
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/diagnostics?trace_id=t-missing-blob", http.NoBody))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 for missing diagnostic blob in list, got %d: %s", rec.Code, rec.Body.String())
	}

	// 4. handleSave fails fast when build index row lacks metadata_object_id
	fp := bldr.DraftFingerprint(builder.DefaultMainGo, builder.DefaultGoMod, "")
	wasm := []byte("\x00asm\x01\x00\x00\x00")
	_ = env.Put(context.Background(), "_function_builds/b-no-meta.wasm", wasm, "application/wasm", "alice", "")
	env.builds["b-no-meta"] = store.BuildArtifactRecord{
		BuildID:          "b-no-meta",
		Creator:          "alice",
		DraftFingerprint: fp,
		ObjectID:         "_function_builds/b-no-meta.wasm",
		WASMHash:         "93a44bbb96c751218e4c00d479e4c14358122a389acca16205b1e4d0dc5f9476",
		ExpiresAt:        "2099-01-01T00:00:00Z",
	}
	saveResp := postJSON(t, h, "/api/save", "alice", map[string]any{
		"name":     "test/starter",
		"build_id": "b-no-meta",
		"main_go":  builder.DefaultMainGo,
		"go_mod":   builder.DefaultGoMod,
	})
	if saveResp.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 for build missing metadata_object_id, got %d: %s", saveResp.Code, saveResp.Body.String())
	}
}
