// Package server implements the HTTP authoring/test API and Temporal worker activity for function-runner.
package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
)

import (
	"opensoftwarefactory/function-runner/internal/builder"
	"opensoftwarefactory/function-runner/internal/config"
	"opensoftwarefactory/function-runner/internal/protocol"
	"opensoftwarefactory/function-runner/internal/resolver"
	"opensoftwarefactory/function-runner/internal/runtime"
	"opensoftwarefactory/function-runner/internal/store"
	"opensoftwarefactory/function-runner/sdk"
)

const (
	headerCreator = "X-Factory-Creator"
	buildPrefix   = "_function_builds/"
	severityError = "error"
	outcomeFailed = "failed"
)

// BuildStore abstracts build artifact metadata persistence (backed by sqldb in production).
type BuildStore interface {
	RegisterBuild(ctx context.Context, rec *store.BuildArtifactRecord) error
	GetBuild(ctx context.Context, buildID string) (store.BuildArtifactRecord, error)
	ReleaseBuild(ctx context.Context, buildID string) error
}

// DiagnosticStore abstracts diagnostic record persistence (backed by sqldb in production).
type DiagnosticStore interface {
	PutDiagnostic(ctx context.Context, rec *store.DiagnosticRecord) error
	GetDiagnostic(ctx context.Context, operationID string) (store.DiagnosticRecord, error)
	ListDiagnostics(ctx context.Context, traceID string) ([]store.DiagnosticRecord, error)
}

// BlobStore abstracts bounded blobstore reads/writes/deletes.
type BlobStore interface {
	resolver.BlobReader
	GetBatch(ctx context.Context, ids []string) (map[string][]byte, error)
	Put(ctx context.Context, objectID string, data []byte, contentType, creator, traceID string) error
	Delete(ctx context.Context, objectID string) error
}

// Registry abstracts versioned function catalog reads and publishes.
type Registry interface {
	GetVersion(ctx context.Context, name, version string) (store.FunctionVersionResponse, error)
	GetWASM(ctx context.Context, name, version string, maxBytes int) ([]byte, error)
	Publish(ctx context.Context, name, creator string, body store.PublishRequest) (store.PublishResult, int, error)
}

// Service coordinates builds, tests, saves, diagnostics, and Temporal workflow step execution.
type Service struct {
	builder  *builder.Builder
	executor *runtime.Executor
	blobs    BlobStore
	registry Registry
	builds   BuildStore
	diags    DiagnosticStore
	auth     resolver.Authorizer
	logger   *slog.Logger
	active   map[string]context.CancelFunc
	cfg      config.Config
	mu       sync.Mutex
}

// NewService constructs a Service with all dependencies.
func NewService(
	cfg *config.Config,
	b *builder.Builder,
	exec *runtime.Executor,
	blobs BlobStore,
	reg Registry,
	builds BuildStore,
	diags DiagnosticStore,
	auth resolver.Authorizer,
	logger *slog.Logger,
) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{
		cfg:      *cfg,
		builder:  b,
		executor: exec,
		blobs:    blobs,
		registry: reg,
		builds:   builds,
		diags:    diags,
		auth:     auth,
		logger:   logger,
		active:   map[string]context.CancelFunc{},
	}
}

// Handler returns the HTTP handler for function-runner.
func (s *Service) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.handleHealthz)
	mux.HandleFunc("GET /readyz", s.handleReadyz)
	mux.HandleFunc("POST /api/format", s.handleFormat)
	mux.HandleFunc("POST /api/resolve", s.handleResolve)
	mux.HandleFunc("POST /api/build", s.handleBuild)
	mux.HandleFunc("POST /api/test", s.handleTest)
	mux.HandleFunc("POST /api/test-all", s.handleTestAll)
	mux.HandleFunc("POST /api/abort/{id}", s.handleAbort)
	mux.HandleFunc("POST /api/save", s.handleSave)
	mux.HandleFunc("GET /api/diagnostics/{id}", s.handleGetDiagnostic)
	mux.HandleFunc("GET /api/diagnostics", s.handleListDiagnostics)
	return mux
}

func (s *Service) registerActive(opID string, cancel context.CancelFunc) {
	s.mu.Lock()
	s.active[opID] = cancel
	s.mu.Unlock()
}

func (s *Service) unregisterActive(opID string) {
	s.mu.Lock()
	delete(s.active, opID)
	s.mu.Unlock()
}

func (s *Service) abortOperation(opID string) bool {
	s.mu.Lock()
	cancel, ok := s.active[opID]
	s.mu.Unlock()
	if ok && cancel != nil {
		cancel()
		return true
	}
	return false
}

func (s *Service) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Service) handleReadyz(w http.ResponseWriter, r *http.Request) {
	if err := s.cfg.Validate(); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ready": false, "error": err.Error()})
		return
	}
	if _, err := exec.LookPath(s.cfg.GoBinary); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ready": false, "error": fmt.Sprintf("go toolchain unavailable: %v", err)})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ready":            true,
		"compiler":         s.builder.GoVersion(),
		"sdk_version":      sdk.Version,
		"protocol_version": sdk.ProtocolVersion,
	})
}

func (s *Service) handleFormat(w http.ResponseWriter, r *http.Request) {
	var req struct {
		MainGo string `json:"main_go"`
	}
	if err := decodeBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	formatted, diags, err := s.builder.Format(req.MainGo)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":          false,
			"diagnostics": diags,
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"main_go": formatted,
	})
}

func (s *Service) handleResolve(w http.ResponseWriter, r *http.Request) {
	var req struct {
		OperationID string                 `json:"operation_id,omitempty"`
		MainGo      string                 `json:"main_go"`
		GoMod       string                 `json:"go_mod"`
		GoSum       string                 `json:"go_sum"`
		Imports     []builder.ModuleImport `json:"imports"`
	}
	if err := decodeBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	opID := ensureOpID(req.OperationID)
	actor := actorFromRequest(r)

	opCtx, cancel := context.WithCancel(r.Context())
	s.registerActive(opID, cancel)
	defer func() {
		cancel()
		s.unregisterActive(opID)
	}()

	res := s.builder.Resolve(opCtx, builder.ResolveRequest{
		MainGo:  req.MainGo,
		GoMod:   req.GoMod,
		GoSum:   req.GoSum,
		Imports: req.Imports,
	})

	outcome := "completed"
	severity := "info"
	errCode := ""
	msg := "dependencies resolved"
	if !res.OK {
		severity = severityError
		if opCtx.Err() != nil {
			outcome = runtime.ReasonCancelled
			errCode = runtime.ReasonCancelled
			msg = "dependency resolution cancelled"
		} else {
			outcome = outcomeFailed
			errCode = "resolve_error"
			if len(res.Diagnostics) > 0 {
				msg = res.Diagnostics[0].Message
			}
		}
	}
	s.recordDiagnostic(context.Background(), &store.DiagnosticRecord{
		OperationID: opID,
		Timestamp:   time.Now().UTC().Format(time.RFC3339Nano),
		Severity:    severity,
		Phase:       "resolve",
		ErrorCode:   errCode,
		Message:     protocol.Redact(msg),
		Actor:       actor,
		DurationMS:  res.DurationMS,
		Outcome:     outcome,
	})

	writeJSON(w, http.StatusOK, map[string]any{
		"operation_id": opID,
		"ok":           res.OK,
		"go_mod":       res.GoMod,
		"go_sum":       res.GoSum,
		"direct":       res.Direct,
		"transitive":   res.Transitive,
		"diagnostics":  res.Diagnostics,
		"duration_ms":  res.DurationMS,
	})
}

func (s *Service) handleBuild(w http.ResponseWriter, r *http.Request) {
	var req struct {
		OperationID     string `json:"operation_id,omitempty"`
		PreviousBuildID string `json:"previous_build_id,omitempty"`
		MainGo          string `json:"main_go"`
		GoMod           string `json:"go_mod"`
		GoSum           string `json:"go_sum"`
	}
	if err := decodeBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	opID := ensureOpID(req.OperationID)
	actor := actorFromRequest(r)

	opCtx, cancel := context.WithCancel(r.Context())
	s.registerActive(opID, cancel)
	defer func() {
		cancel()
		s.unregisterActive(opID)
	}()

	start := time.Now()
	res := s.builder.Build(opCtx, builder.BuildRequest{
		MainGo: req.MainGo,
		GoMod:  req.GoMod,
		GoSum:  req.GoSum,
	})
	durationMS := time.Since(start).Milliseconds()

	if !res.OK {
		outcome := outcomeFailed
		errCode := "compile_error"
		msg := "build failed"
		srcLoc := ""
		if opCtx.Err() != nil {
			outcome = runtime.ReasonCancelled
			errCode = runtime.ReasonCancelled
			msg = "build cancelled"
		} else if len(res.Diagnostics) > 0 {
			msg = res.Diagnostics[0].Message
			if res.Diagnostics[0].File != "" && res.Diagnostics[0].Line > 0 {
				srcLoc = fmt.Sprintf("%s:%d:%d", res.Diagnostics[0].File, res.Diagnostics[0].Line, res.Diagnostics[0].Column)
			}
		}
		s.recordDiagnostic(context.Background(), &store.DiagnosticRecord{
			OperationID:      opID,
			Timestamp:        time.Now().UTC().Format(time.RFC3339Nano),
			Severity:         severityError,
			Phase:            "build",
			ErrorCode:        errCode,
			Message:          protocol.Redact(msg),
			SourceLocation:   srcLoc,
			Actor:            actor,
			DraftFingerprint: s.builder.DraftFingerprint(req.MainGo, req.GoMod, req.GoSum),
			DurationMS:       durationMS,
			Outcome:          outcome,
			Truncated:        res.Truncated,
		})
		writeJSON(w, http.StatusOK, map[string]any{
			"operation_id": opID,
			"ok":           false,
			"diagnostics":  res.Diagnostics,
			"raw_output":   res.RawOutput,
			"truncated":    res.Truncated,
			"omitted":      res.Omitted,
			"duration_ms":  durationMS,
		})
		return
	}

	buildID := uuid.NewString()
	objectID := buildPrefix + buildID + ".wasm"
	if err := s.blobs.Put(r.Context(), objectID, res.WASM, "application/wasm", actor, ""); err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("storing compiled WASM artifact: %v", err))
		return
	}

	metaBytes, err := json.Marshal(res.Metadata)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("encoding build metadata: %v", err))
		return
	}
	now := time.Now().UTC()
	metaObjectID := buildMetaObjectID(buildID)
	rec := store.BuildArtifactRecord{
		BuildID:          buildID,
		Creator:          actor,
		DraftFingerprint: res.Metadata.DraftFingerprint,
		ObjectID:         objectID,
		MetadataObjectID: metaObjectID,
		WASMHash:         res.Metadata.WASMHash,
		WASMSize:         res.Metadata.WASMSize,
		MetadataJSON:     string(metaBytes),
		CreatedAt:        now.Format(time.RFC3339),
		ExpiresAt:        now.Add(config.Seconds(s.cfg.BuildArtifactTTLSeconds)).Format(time.RFC3339),
	}
	// Persist canonical build metadata in blobstore; sqldb holds only the bounded expiry/lookup index.
	recJSON, err := json.Marshal(rec)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("encoding build record: %v", err))
		return
	}
	if err := s.blobs.Put(r.Context(), metaObjectID, recJSON, "application/json", actor, ""); err != nil {
		s.deleteBlobBestEffort(context.Background(), objectID)
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("storing build metadata: %v", err))
		return
	}
	if err := s.builds.RegisterBuild(r.Context(), &rec); err != nil {
		s.deleteBlobBestEffort(context.Background(), objectID)
		s.deleteBlobBestEffort(context.Background(), metaObjectID)
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("indexing build artifact: %v", err))
		return
	}

	// Release replaced build artifact if one was provided.
	if req.PreviousBuildID != "" {
		s.releaseBuildBestEffort(context.Background(), req.PreviousBuildID)
	}

	s.recordDiagnostic(context.Background(), &store.DiagnosticRecord{
		OperationID:      opID,
		Timestamp:        now.Format(time.RFC3339Nano),
		Severity:         "info",
		Phase:            "build",
		Message:          "build succeeded",
		Actor:            actor,
		DraftFingerprint: res.Metadata.DraftFingerprint,
		WASMHash:         res.Metadata.WASMHash,
		DurationMS:       durationMS,
		Outcome:          "completed",
	})

	writeJSON(w, http.StatusOK, map[string]any{
		"operation_id": opID,
		"build_id":     buildID,
		"ok":           true,
		"metadata":     res.Metadata,
		"expires_at":   rec.ExpiresAt,
		"duration_ms":  durationMS,
	})
}

// TestInputCase defines one test invocation for /api/test or /api/test-all.
type TestInputCase struct {
	Files             map[string]string `json:"files,omitempty"`
	FilesBase64       map[string]string `json:"files_base64,omitempty"`
	Params            json.RawMessage   `json:"params,omitempty"`
	Name              string            `json:"name,omitempty"`
	InputText         string            `json:"input_text,omitempty"`
	InputBase64       string            `json:"input_base64,omitempty"`
	ExpectedType      string            `json:"expected_type,omitempty"`
	ExpectedOutput    string            `json:"expected_output,omitempty"`
	ExpectedErrorCode string            `json:"expected_error_code,omitempty"`
	Inputs            []TestInputItem   `json:"inputs,omitempty"`
}

// TestInputItem is one explicit ordered input item in a test case.
type TestInputItem struct {
	Source     string `json:"source"`
	Kind       string `json:"kind,omitempty"`
	Text       string `json:"text,omitempty"`
	DataBase64 string `json:"data_base64,omitempty"`
	Round      int    `json:"round"`
}

// TestCaseResult is the structured result of running one test case.
type TestCaseResult struct {
	Assertion         *AssertionResult `json:"assertion,omitempty"`
	Name              string           `json:"name,omitempty"`
	ContentType       string           `json:"content_type,omitempty"`
	OutputText        string           `json:"output_text,omitempty"`
	OutputBase64      string           `json:"output_base64,omitempty"`
	TerminationReason string           `json:"termination_reason"`
	ErrorCode         string           `json:"error_code,omitempty"`
	ErrorMessage      string           `json:"error_message,omitempty"`
	ErrorStack        string           `json:"error_stack,omitempty"`
	Stderr            string           `json:"stderr,omitempty"`
	WASMHash          string           `json:"wasm_sha256,omitempty"`
	Logs              []sdk.LogEntry   `json:"logs,omitempty"`
	LoadDurationMS    int64            `json:"load_duration_ms"`
	ExecDurationMS    int64            `json:"exec_duration_ms"`
	InputBytes        int64            `json:"input_bytes"`
	OutputBytes       int64            `json:"output_bytes"`
	MemoryBytes       uint64           `json:"memory_bytes"`
	LogsOmitted       int              `json:"logs_omitted,omitempty"`
	StderrOmitted     int              `json:"stderr_omitted,omitempty"`
	OK                bool             `json:"ok"`
	LogsTruncated     bool             `json:"logs_truncated,omitempty"`
	StderrTruncated   bool             `json:"stderr_truncated,omitempty"`
}

// AssertionResult compares expected vs actual test output.
type AssertionResult struct {
	Mode     string `json:"mode"`
	Expected string `json:"expected,omitempty"`
	Actual   string `json:"actual,omitempty"`
	Message  string `json:"message,omitempty"`
	Passed   bool   `json:"passed"`
}

func (s *Service) handleTest(w http.ResponseWriter, r *http.Request) {
	var req struct {
		OperationID string        `json:"operation_id,omitempty"`
		BuildID     string        `json:"build_id,omitempty"`
		FunctionRef string        `json:"function_ref,omitempty"`
		Case        TestInputCase `json:"case"`
	}
	if err := decodeBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	opID := ensureOpID(req.OperationID)
	actor := actorFromRequest(r)

	opCtx, cancel := context.WithCancel(r.Context())
	s.registerActive(opID, cancel)
	defer func() {
		cancel()
		s.unregisterActive(opID)
	}()

	wasmBytes, expectedHash, err := s.loadTargetWASM(opCtx, req.BuildID, req.FunctionRef, actor)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	res := s.runOneTestCase(opCtx, wasmBytes, expectedHash, &req.Case)

	outcome := res.TerminationReason
	severity := "info"
	if !res.OK || (res.Assertion != nil && !res.Assertion.Passed) {
		severity = severityError
	}
	s.recordDiagnostic(context.Background(), &store.DiagnosticRecord{
		OperationID:    opID,
		Timestamp:      time.Now().UTC().Format(time.RFC3339Nano),
		Severity:       severity,
		Phase:          "test",
		ErrorCode:      res.ErrorCode,
		Message:        protocol.Redact(res.ErrorMessage),
		Actor:          actor,
		FunctionRef:    req.FunctionRef,
		WASMHash:       res.WASMHash,
		DurationMS:     res.LoadDurationMS + res.ExecDurationMS,
		LoadDurationMS: res.LoadDurationMS,
		ExecDurationMS: res.ExecDurationMS,
		InputBytes:     res.InputBytes,
		OutputBytes:    res.OutputBytes,
		MemoryBytes:    res.MemoryBytes,
		Outcome:        outcome,
		Truncated:      res.LogsTruncated || res.StderrTruncated,
	})

	writeJSON(w, http.StatusOK, map[string]any{
		"operation_id": opID,
		"result":       res,
	})
}

func (s *Service) handleTestAll(w http.ResponseWriter, r *http.Request) {
	var req struct {
		OperationID string          `json:"operation_id,omitempty"`
		BuildID     string          `json:"build_id,omitempty"`
		FunctionRef string          `json:"function_ref,omitempty"`
		Cases       []TestInputCase `json:"cases"`
	}
	if err := decodeBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	opID := ensureOpID(req.OperationID)
	actor := actorFromRequest(r)

	opCtx, cancel := context.WithCancel(r.Context())
	s.registerActive(opID, cancel)
	defer func() {
		cancel()
		s.unregisterActive(opID)
	}()

	wasmBytes, expectedHash, err := s.loadTargetWASM(opCtx, req.BuildID, req.FunctionRef, actor)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	results := make([]TestCaseResult, 0, len(req.Cases))
	allPassed := true
	for i := range req.Cases {
		if opCtx.Err() != nil {
			allPassed = false
			break
		}
		res := s.runOneTestCase(opCtx, wasmBytes, expectedHash, &req.Cases[i])
		if res.Assertion != nil {
			if !res.Assertion.Passed {
				allPassed = false
			}
		} else if !res.OK {
			allPassed = false
		}
		results = append(results, res)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"operation_id": opID,
		"all_passed":   allPassed,
		"results":      results,
	})
}

func (s *Service) handleAbort(w http.ResponseWriter, r *http.Request) {
	opID := r.PathValue("id")
	aborted := s.abortOperation(opID)
	writeJSON(w, http.StatusOK, map[string]any{
		"operation_id": opID,
		"aborted":      aborted,
	})
}

func (s *Service) handleSave(w http.ResponseWriter, r *http.Request) {
	var req struct {
		OperationID string          `json:"operation_id,omitempty"`
		Name        string          `json:"name"`
		Description string          `json:"description,omitempty"`
		BaseVersion string          `json:"base_version,omitempty"`
		BuildID     string          `json:"build_id"`
		MainGo      string          `json:"main_go"`
		GoMod       string          `json:"go_mod"`
		GoSum       string          `json:"go_sum"`
		Tests       json.RawMessage `json:"tests,omitempty"`
	}
	if err := decodeBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	actor := actorFromRequest(r)
	if actor == "" {
		writeError(w, http.StatusBadRequest, "X-Factory-Creator header is required to save a function version")
		return
	}
	if strings.TrimSpace(req.Name) == "" {
		writeError(w, http.StatusBadRequest, "function name is required")
		return
	}
	if strings.TrimSpace(req.BuildID) == "" {
		writeError(w, http.StatusBadRequest, "build_id is required; build the function before saving")
		return
	}

	buildRec, err := s.builds.GetBuild(r.Context(), req.BuildID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusConflict, "build artifact has expired or does not exist; rebuild before saving")
			return
		}
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("loading build artifact: %v", err))
		return
	}
	if buildRec.Creator != "" && buildRec.Creator != actor {
		writeError(w, http.StatusForbidden, "build artifact belongs to a different actor; rebuild before saving")
		return
	}
	if exp, parseErr := time.Parse(time.RFC3339, buildRec.ExpiresAt); parseErr == nil && time.Now().UTC().After(exp) {
		s.releaseBuildBestEffort(context.Background(), req.BuildID)
		writeError(w, http.StatusConflict, "build artifact has expired; rebuild before saving")
		return
	}

	expectedFP := s.builder.DraftFingerprint(req.MainGo, req.GoMod, req.GoSum)
	if buildRec.DraftFingerprint != expectedFP {
		writeError(w, http.StatusConflict, "draft has changed since the last build; rebuild before saving")
		return
	}

	wasmObj, err := s.blobs.GetBounded(r.Context(), buildRec.ObjectID, s.cfg.MaxWASMBytes)
	if err != nil {
		writeError(w, http.StatusConflict, fmt.Sprintf("build binary unavailable: %v; rebuild before saving", err))
		return
	}
	actualHash := sha256Hex(wasmObj.Data)
	if !strings.EqualFold(actualHash, buildRec.WASMHash) {
		writeError(w, http.StatusConflict, "build binary digest mismatch; rebuild before saving")
		return
	}

	if strings.TrimSpace(buildRec.MetadataObjectID) == "" {
		writeError(w, http.StatusInternalServerError, "build metadata reference missing; rebuild before saving")
		return
	}
	metaObj, err := s.blobs.GetBounded(r.Context(), buildRec.MetadataObjectID, s.cfg.MaxDiagnosticBytes)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusConflict, fmt.Sprintf("build metadata unavailable: %v; rebuild before saving", err))
			return
		}
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("loading build metadata: %v", err))
		return
	}
	var canonicalBuild store.BuildArtifactRecord
	if unmarshalErr := json.Unmarshal(metaObj.Data, &canonicalBuild); unmarshalErr != nil || strings.TrimSpace(canonicalBuild.MetadataJSON) == "" {
		writeError(w, http.StatusInternalServerError, "build metadata record is invalid; rebuild before saving")
		return
	}

	goMod := req.GoMod
	if strings.TrimSpace(goMod) == "" {
		goMod = builder.DefaultGoMod
	}
	testsRaw := bytes.TrimSpace(req.Tests)
	if len(testsRaw) == 0 {
		testsRaw = []byte(`{"cases":[]}`)
	} else if testsRaw[0] == '[' {
		testsRaw = append(append([]byte(`{"cases":`), testsRaw...), '}')
	}

	fnYAML := fmt.Sprintf("description: %q\nsdk_version: %q\nprotocol_version: %d\n",
		strings.TrimSpace(req.Description), sdk.Version, sdk.ProtocolVersion)

	files := map[string]json.RawMessage{
		"function.yaml": mustJSONString(fnYAML),
		"main.go":       mustJSONString(req.MainGo),
		"go.mod":        mustJSONString(goMod),
		"go.sum":        mustJSONString(req.GoSum),
		"tests.json":    testsRaw,
		"build.json":    json.RawMessage(canonicalBuild.MetadataJSON),
	}

	opID := ensureOpID(req.OperationID)
	pubRes, status, err := s.registry.Publish(r.Context(), req.Name, actor, store.PublishRequest{
		Files:       files,
		BaseVersion: req.BaseVersion,
		OperationID: opID,
		WASMBase64:  base64.StdEncoding.EncodeToString(wasmObj.Data),
	})
	if err != nil {
		if status == http.StatusConflict {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		if status >= 400 && status < 500 {
			writeError(w, status, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	// Release authoring build artifact after successful promotion.
	s.releaseBuildBestEffort(context.Background(), req.BuildID)

	writeJSON(w, http.StatusCreated, map[string]any{
		"operation_id": opID,
		"name":         pubRes.Name,
		"version":      pubRes.Version,
		"creator":      pubRes.Creator,
		"wasm_sha256":  actualHash,
	})
}

func (s *Service) handleGetDiagnostic(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	row, err := s.diags.GetDiagnostic(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "diagnostic not found")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if strings.TrimSpace(row.ObjectID) == "" {
		writeError(w, http.StatusInternalServerError, "diagnostic object_id missing")
		return
	}
	obj, err := s.blobs.GetBounded(r.Context(), row.ObjectID, s.cfg.MaxDiagnosticBytes)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "diagnostic blob not found")
			return
		}
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("loading diagnostic blob: %v", err))
		return
	}
	var full store.DiagnosticRecord
	if err := json.Unmarshal(obj.Data, &full); err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("decoding diagnostic blob: %v", err))
		return
	}
	writeJSON(w, http.StatusOK, full)
}

func (s *Service) handleListDiagnostics(w http.ResponseWriter, r *http.Request) {
	traceID := strings.TrimSpace(r.URL.Query().Get("trace_id"))
	if traceID == "" {
		writeError(w, http.StatusBadRequest, "trace_id query parameter is required")
		return
	}
	rows, err := s.diags.ListDiagnostics(r.Context(), traceID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if len(rows) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"diagnostics": []store.DiagnosticRecord{}})
		return
	}
	ids := make([]string, 0, len(rows))
	for i := range rows {
		if strings.TrimSpace(rows[i].ObjectID) == "" {
			writeError(w, http.StatusInternalServerError, fmt.Sprintf("diagnostic %q missing object_id", rows[i].OperationID))
			return
		}
		ids = append(ids, rows[i].ObjectID)
	}
	blobs, err := s.blobs.GetBatch(r.Context(), ids)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("loading diagnostics from blobstore: %v", err))
		return
	}
	out := make([]store.DiagnosticRecord, 0, len(rows))
	for i := range rows {
		raw, ok := blobs[rows[i].ObjectID]
		if !ok {
			writeError(w, http.StatusInternalServerError, fmt.Sprintf("diagnostic blob %q not found", rows[i].ObjectID))
			return
		}
		var full store.DiagnosticRecord
		if err := json.Unmarshal(raw, &full); err != nil {
			writeError(w, http.StatusInternalServerError, fmt.Sprintf("decoding diagnostic blob %q: %v", rows[i].ObjectID, err))
			return
		}
		out = append(out, full)
	}
	writeJSON(w, http.StatusOK, map[string]any{"diagnostics": out})
}

// StepRequest mirrors orchestrator/pipeline.StepRequest for the function Temporal queue.
type StepRequest struct {
	Params         json.RawMessage         `json:"params,omitempty"`
	TraceID        string                  `json:"trace_id"`
	ExecutionID    string                  `json:"execution_id,omitempty"`
	Workflow       string                  `json:"workflow"`
	StepID         string                  `json:"step_id"`
	Function       string                  `json:"function"`
	OutputArtifact string                  `json:"output_artifact"`
	Inputs         []resolver.StepInputRef `json:"inputs"`
	Files          []resolver.FileBinding  `json:"files,omitempty"`
	TimeoutSeconds int                     `json:"timeout_seconds,omitempty"`
}

// StepResult mirrors orchestrator/pipeline.StepResult.
type StepResult struct {
	Artifact string `json:"artifact"`
}

// RunFunctionActivity executes a pinned function version as a Temporal workflow activity.
func (s *Service) RunFunctionActivity(ctx context.Context, req *StepRequest) (StepResult, error) {
	start := time.Now()
	info := activity.GetInfo(ctx)
	attempt := int(info.Attempt)
	if attempt <= 0 {
		attempt = 1
	}
	opID := fmt.Sprintf("fn-%s-%s-a%d", req.TraceID, req.StepID, attempt)

	stopHeartbeat := startHeartbeatLoop(ctx, config.Seconds(s.cfg.HeartbeatIntervalSeconds))
	defer stopHeartbeat()

	fnName, fnVersion, err := splitPinnedRef(req.Function)
	if err != nil {
		return StepResult{}, s.failActivity(ctx, opID, req, attempt, start, "invalid_input", err.Error(), "", 0, 0, 0, 0, nil, "", true)
	}

	// Read exact pinned metadata and raw WASM binary from registry. Never rebuild or substitute latest.
	verMeta, err := s.registry.GetVersion(ctx, fnName, fnVersion)
	if err != nil {
		nonRetry := errors.Is(err, store.ErrNotFound)
		return StepResult{}, s.failActivity(ctx, opID, req, attempt, start, "function_not_found", err.Error(), "", 0, 0, 0, 0, nil, "", nonRetry)
	}
	var buildMeta builder.BuildMetadata
	if rawBuild, ok := verMeta.Files["build.json"]; ok {
		if unmarshalErr := json.Unmarshal(rawBuild, &buildMeta); unmarshalErr != nil {
			return StepResult{}, s.failActivity(ctx, opID, req, attempt, start, "invalid_metadata", unmarshalErr.Error(), "", 0, 0, 0, 0, nil, "", true)
		}
	}
	if buildMeta.ProtocolVersion != 0 && buildMeta.ProtocolVersion != sdk.ProtocolVersion {
		msg := fmt.Sprintf("function %s uses unsupported protocol version %d (runner supports %d)", req.Function, buildMeta.ProtocolVersion, sdk.ProtocolVersion)
		return StepResult{}, s.failActivity(ctx, opID, req, attempt, start, "unsupported_abi", msg, buildMeta.WASMHash, 0, 0, 0, 0, nil, "", true)
	}

	wasmBytes, err := s.registry.GetWASM(ctx, fnName, fnVersion, s.cfg.MaxWASMBytes)
	if err != nil {
		nonRetry := errors.Is(err, store.ErrNotFound)
		return StepResult{}, s.failActivity(ctx, opID, req, attempt, start, "wasm_unavailable", err.Error(), buildMeta.WASMHash, 0, 0, 0, 0, nil, "", nonRetry)
	}
	actualHash := sha256Hex(wasmBytes)
	if buildMeta.WASMHash != "" && !strings.EqualFold(actualHash, buildMeta.WASMHash) {
		msg := fmt.Sprintf("WASM digest mismatch for %s: expected %s, got %s", req.Function, buildMeta.WASMHash, actualHash)
		return StepResult{}, s.failActivity(ctx, opID, req, attempt, start, "digest_mismatch", msg, actualHash, 0, 0, 0, 0, nil, "", true)
	}

	// Resolve ordered inputs and JSON Pointer file bindings before guest startup.
	resolved, err := resolver.Resolve(ctx, &s.cfg, s.blobs, s.auth, req.TraceID, req.ExecutionID, req.StepID, req.Inputs, req.Files)
	if err != nil {
		return StepResult{}, s.failActivity(ctx, opID, req, attempt, start, "file_resolution_error", err.Error(), actualHash, 0, 0, 0, 0, nil, "", true)
	}

	// Compute local execution timeout inside Temporal activity deadline with reporting headroom.
	execTimeout := config.Seconds(s.cfg.ExecTimeoutSeconds)
	if req.TimeoutSeconds > 0 {
		stepDur := config.Seconds(req.TimeoutSeconds)
		headroom := config.Seconds(s.cfg.ReportHeadroomSeconds)
		if stepDur > headroom {
			execTimeout = stepDur - headroom
		}
	}
	if dl, ok := ctx.Deadline(); ok {
		remaining := time.Until(dl) - config.Seconds(s.cfg.ReportHeadroomSeconds)
		if remaining > 0 && remaining < execTimeout {
			execTimeout = remaining
		}
	}

	invRes := s.executor.Execute(ctx, &runtime.InvocationRequest{
		WASM:       wasmBytes,
		ExpectedSH: actualHash,
		Inputs:     resolved.Inputs,
		Params:     req.Params,
		Files:      resolved.Files,
		Timeout:    execTimeout,
	})

	// Check cancellation before publishing output.
	if ctx.Err() != nil {
		return StepResult{}, s.failActivity(
			context.Background(), opID, req, attempt, start,
			runtime.ReasonCancelled, "activity cancelled", actualHash,
			invRes.LoadDurationMS, invRes.ExecDurationMS, invRes.InputBytes, invRes.MemoryBytes,
			invRes.Logs, invRes.Stderr, true,
		)
	}

	if !invRes.OK {
		return StepResult{}, s.failActivity(
			context.Background(), opID, req, attempt, start,
			invRes.ErrorCode, invRes.ErrorMessage, actualHash,
			invRes.LoadDurationMS, invRes.ExecDurationMS, invRes.InputBytes, invRes.MemoryBytes,
			invRes.Logs, invRes.Stderr, true,
		)
	}

	// Persist evidence (manifest, logs, metrics) under runs/<trace>/_evidence/.
	creator := "function:" + req.Function
	evidenceID := fmt.Sprintf("runs/%s/_evidence/function-%s-attempt-%d.json", req.TraceID, req.StepID, attempt)
	evidencePayload, err := json.Marshal(map[string]any{
		"function":           req.Function,
		"wasm_sha256":        actualHash,
		"step_id":            req.StepID,
		"attempt":            attempt,
		"outcome":            runtime.ReasonCompleted,
		"content_type":       invRes.ContentType,
		"load_duration_ms":   invRes.LoadDurationMS,
		"exec_duration_ms":   invRes.ExecDurationMS,
		"input_bytes":        invRes.InputBytes,
		"output_bytes":       invRes.OutputBytes,
		"memory_bytes":       invRes.MemoryBytes,
		"params":             json.RawMessage(nonEmptyJSON(req.Params)),
		"manifest":           resolved.Manifest,
		"logs":               invRes.Logs,
		"logs_truncated":     invRes.LogsTruncated,
		"logs_omitted":       invRes.LogsOmitted,
		"stderr":             invRes.Stderr,
		"stderr_truncated":   invRes.StderrTruncated,
		"stderr_omitted":     invRes.StderrOmitted,
		"output_artifact_id": req.OutputArtifact,
	})
	if err != nil {
		return StepResult{}, fmt.Errorf("encoding function evidence: %w", err)
	}
	if putErr := s.blobs.Put(ctx, evidenceID, evidencePayload, "application/json", creator, req.TraceID); putErr != nil {
		return StepResult{}, fmt.Errorf("writing function evidence %q: %w", evidenceID, putErr)
	}

	// Publish single complete business output artifact.
	if putErr := s.blobs.Put(ctx, req.OutputArtifact, invRes.Output, invRes.ContentType, creator, req.TraceID); putErr != nil {
		return StepResult{}, fmt.Errorf("writing function output %q: %w", req.OutputArtifact, putErr)
	}
	if recorder, ok := s.auth.(interface {
		RecordRunArtifact(ctx context.Context, objectID, traceID, executionID, stepID string, round int, creator string) error
	}); ok {
		if recErr := recorder.RecordRunArtifact(ctx, req.OutputArtifact, req.TraceID, req.ExecutionID, req.StepID, 1, creator); recErr != nil {
			s.logger.Warn("indexing function output artifact failed", "object_id", req.OutputArtifact, "error", recErr)
		}
	}

	s.recordDiagnostic(context.Background(), &store.DiagnosticRecord{
		OperationID:     opID,
		Timestamp:       time.Now().UTC().Format(time.RFC3339Nano),
		Severity:        "info",
		Phase:           "execute",
		Message:         "completed",
		Actor:           creator,
		FunctionRef:     req.Function,
		WASMHash:        actualHash,
		DurationMS:      time.Since(start).Milliseconds(),
		LoadDurationMS:  invRes.LoadDurationMS,
		ExecDurationMS:  invRes.ExecDurationMS,
		InputBytes:      invRes.InputBytes,
		OutputBytes:     invRes.OutputBytes,
		MemoryBytes:     invRes.MemoryBytes,
		Outcome:         runtime.ReasonCompleted,
		WorkflowVersion: req.Workflow,
		TraceID:         req.TraceID,
		ExecutionID:     req.ExecutionID,
		StepID:          req.StepID,
		Attempt:         attempt,
		DetailsJSON:     string(evidencePayload),
		Truncated:       invRes.LogsTruncated || invRes.StderrTruncated,
	})

	return StepResult{Artifact: req.OutputArtifact}, nil
}

func (s *Service) failActivity(
	ctx context.Context,
	opID string,
	req *StepRequest,
	attempt int,
	start time.Time,
	code, msg, wasmHash string,
	loadMS, execMS, inBytes int64,
	memBytes uint64,
	logs []sdk.LogEntry,
	stderr string,
	nonRetryable bool,
) error {
	cleanMsg := protocol.Redact(msg)
	outcome := outcomeFailed
	if code == runtime.ReasonCancelled {
		outcome = runtime.ReasonCancelled
	}
	details, marshalErr := json.Marshal(map[string]any{
		"function":         req.Function,
		"wasm_sha256":      wasmHash,
		"step_id":          req.StepID,
		"attempt":          attempt,
		"outcome":          outcome,
		"error_code":       code,
		"error_message":    cleanMsg,
		"load_duration_ms": loadMS,
		"exec_duration_ms": execMS,
		"input_bytes":      inBytes,
		"memory_bytes":     memBytes,
		"params":           json.RawMessage(nonEmptyJSON(req.Params)),
		"inputs":           req.Inputs,
		"files":            req.Files,
		"logs":             logs,
		"stderr":           stderr,
	})
	if marshalErr != nil {
		s.logger.Warn("marshaling failure details failed", "operation_id", opID, "error", marshalErr)
	}
	if req.TraceID != "" && s.blobs != nil && len(details) > 0 {
		evidenceID := fmt.Sprintf("runs/%s/_evidence/function-%s-attempt-%d.json", req.TraceID, req.StepID, attempt)
		if putErr := s.blobs.Put(ctx, evidenceID, details, "application/json", "function:"+req.Function, req.TraceID); putErr != nil {
			s.logger.Warn("storing failure evidence failed", "object_id", evidenceID, "error", putErr)
		}
	}
	s.recordDiagnostic(ctx, &store.DiagnosticRecord{
		OperationID:     opID,
		Timestamp:       time.Now().UTC().Format(time.RFC3339Nano),
		Severity:        severityError,
		Phase:           "execute",
		ErrorCode:       code,
		Message:         cleanMsg,
		Actor:           "function:" + req.Function,
		FunctionRef:     req.Function,
		WASMHash:        wasmHash,
		DurationMS:      time.Since(start).Milliseconds(),
		LoadDurationMS:  loadMS,
		ExecDurationMS:  execMS,
		InputBytes:      inBytes,
		MemoryBytes:     memBytes,
		Outcome:         outcome,
		WorkflowVersion: req.Workflow,
		TraceID:         req.TraceID,
		ExecutionID:     req.ExecutionID,
		StepID:          req.StepID,
		Attempt:         attempt,
		DetailsJSON:     string(details),
	})
	if nonRetryable {
		return temporal.NewNonRetryableApplicationError(cleanMsg, code, nil)
	}
	return fmt.Errorf("%s: %s", code, cleanMsg)
}

func (s *Service) loadTargetWASM(ctx context.Context, buildID, fnRef, actor string) (wasm []byte, expectedHash string, err error) {
	if buildID != "" {
		rec, err := s.builds.GetBuild(ctx, buildID)
		if err != nil {
			return nil, "", fmt.Errorf("build artifact %q not found or expired; rebuild first", buildID)
		}
		if rec.Creator != "" && actor != "" && rec.Creator != actor {
			return nil, "", errors.New("build artifact belongs to another actor")
		}
		if exp, parseErr := time.Parse(time.RFC3339, rec.ExpiresAt); parseErr == nil && time.Now().UTC().After(exp) {
			s.releaseBuildBestEffort(context.Background(), buildID)
			return nil, "", errors.New("build artifact has expired; rebuild first")
		}
		obj, err := s.blobs.GetBounded(ctx, rec.ObjectID, s.cfg.MaxWASMBytes)
		if err != nil {
			return nil, "", fmt.Errorf("loading build binary: %w", err)
		}
		return obj.Data, rec.WASMHash, nil
	}
	if fnRef != "" {
		name, version, err := splitPinnedRef(fnRef)
		if err != nil {
			return nil, "", err
		}
		verMeta, err := s.registry.GetVersion(ctx, name, version)
		if err != nil {
			return nil, "", err
		}
		var buildMeta builder.BuildMetadata
		if rawBuild, ok := verMeta.Files["build.json"]; ok {
			if unmarshalErr := json.Unmarshal(rawBuild, &buildMeta); unmarshalErr != nil {
				return nil, "", fmt.Errorf("decoding build.json: %w", unmarshalErr)
			}
		}
		wasmBytes, err := s.registry.GetWASM(ctx, name, version, s.cfg.MaxWASMBytes)
		if err != nil {
			return nil, "", err
		}
		return wasmBytes, buildMeta.WASMHash, nil
	}
	return nil, "", errors.New("either build_id or function_ref is required")
}

func (s *Service) runOneTestCase(ctx context.Context, wasmBytes []byte, expectedHash string, tc *TestInputCase) TestCaseResult {
	var inputs []sdk.Input
	switch {
	case len(tc.Inputs) > 0:
		for _, item := range tc.Inputs {
			var data []byte
			if item.DataBase64 != "" {
				decoded, err := base64.StdEncoding.DecodeString(item.DataBase64)
				if err != nil {
					return TestCaseResult{Name: tc.Name, TerminationReason: "invalid_input", ErrorCode: "invalid_input", ErrorMessage: fmt.Sprintf("decoding base64 input %q: %v", item.Source, err)}
				}
				data = decoded
			} else {
				data = []byte(item.Text)
			}
			r := item.Round
			if r <= 0 {
				r = 1
			}
			inputs = append(inputs, sdk.Input{Source: item.Source, Round: r, Kind: item.Kind, Data: data})
		}
	case tc.InputBase64 != "":
		decoded, err := base64.StdEncoding.DecodeString(tc.InputBase64)
		if err != nil {
			return TestCaseResult{Name: tc.Name, TerminationReason: "invalid_input", ErrorCode: "invalid_input", ErrorMessage: fmt.Sprintf("decoding input_base64: %v", err)}
		}
		inputs = []sdk.Input{{Source: "input", Round: 1, Data: decoded}}
	case tc.InputText != "":
		inputs = []sdk.Input{{Source: "input", Round: 1, Data: []byte(tc.InputText)}}
	}

	files := map[string][]byte{}
	for k, v := range tc.Files {
		files[k] = []byte(v)
	}
	for k, v := range tc.FilesBase64 {
		decoded, err := base64.StdEncoding.DecodeString(v)
		if err != nil {
			return TestCaseResult{Name: tc.Name, TerminationReason: "invalid_input", ErrorCode: "invalid_input", ErrorMessage: fmt.Sprintf("decoding file %q: %v", k, err)}
		}
		files[k] = decoded
	}

	invRes := s.executor.Execute(ctx, &runtime.InvocationRequest{
		WASM:       wasmBytes,
		ExpectedSH: expectedHash,
		Inputs:     inputs,
		Params:     tc.Params,
		Files:      files,
		Timeout:    config.Seconds(s.cfg.TestTimeoutSeconds),
	})

	out := TestCaseResult{
		Name:              tc.Name,
		OK:                invRes.OK,
		ContentType:       invRes.ContentType,
		OutputText:        string(invRes.Output),
		OutputBase64:      base64.StdEncoding.EncodeToString(invRes.Output),
		TerminationReason: invRes.TerminationReason,
		ErrorCode:         invRes.ErrorCode,
		ErrorMessage:      invRes.ErrorMessage,
		ErrorStack:        invRes.ErrorStack,
		Logs:              invRes.Logs,
		LogsTruncated:     invRes.LogsTruncated,
		LogsOmitted:       invRes.LogsOmitted,
		Stderr:            invRes.Stderr,
		StderrTruncated:   invRes.StderrTruncated,
		StderrOmitted:     invRes.StderrOmitted,
		WASMHash:          invRes.WASMHash,
		LoadDurationMS:    invRes.LoadDurationMS,
		ExecDurationMS:    invRes.ExecDurationMS,
		InputBytes:        invRes.InputBytes,
		OutputBytes:       invRes.OutputBytes,
		MemoryBytes:       invRes.MemoryBytes,
	}
	out.Assertion = evaluateAssertion(tc, &invRes)
	return out
}

func evaluateAssertion(tc *TestInputCase, res *runtime.InvocationResult) *AssertionResult {
	mode := strings.ToLower(strings.TrimSpace(tc.ExpectedType))
	if mode == "" && tc.ExpectedOutput == "" && tc.ExpectedErrorCode == "" {
		return nil
	}
	if mode == "error" || tc.ExpectedErrorCode != "" {
		if res.OK {
			return &AssertionResult{
				Mode:     "error",
				Expected: tc.ExpectedErrorCode,
				Actual:   "completed",
				Passed:   false,
				Message:  fmt.Sprintf("expected error %q, but function succeeded", tc.ExpectedErrorCode),
			}
		}
		passed := tc.ExpectedErrorCode == "" || res.ErrorCode == tc.ExpectedErrorCode
		msg := "matched expected error"
		if !passed {
			msg = fmt.Sprintf("expected error code %q, got %q", tc.ExpectedErrorCode, res.ErrorCode)
		}
		return &AssertionResult{
			Mode:     "error",
			Expected: tc.ExpectedErrorCode,
			Actual:   res.ErrorCode,
			Passed:   passed,
			Message:  msg,
		}
	}
	if !res.OK {
		return &AssertionResult{
			Mode:     mode,
			Expected: tc.ExpectedOutput,
			Actual:   res.ErrorMessage,
			Passed:   false,
			Message:  fmt.Sprintf("function failed (%s): %s", res.ErrorCode, res.ErrorMessage),
		}
	}
	if mode == "json" {
		expCanon, err1 := sdk.CanonicalJSONBytes([]byte(tc.ExpectedOutput))
		actCanon, err2 := sdk.CanonicalJSONBytes(res.Output)
		if err1 != nil || err2 != nil {
			return &AssertionResult{
				Mode:     "json",
				Expected: tc.ExpectedOutput,
				Actual:   string(res.Output),
				Passed:   false,
				Message:  "invalid JSON in expected or actual output",
			}
		}
		passed := bytes.Equal(expCanon, actCanon)
		msg := "JSON matches structurally"
		if !passed {
			msg = "JSON output differs from expected"
		}
		return &AssertionResult{
			Mode:     "json",
			Expected: string(expCanon),
			Actual:   string(actCanon),
			Passed:   passed,
			Message:  msg,
		}
	}
	// Exact text or binary comparison.
	actual := string(res.Output)
	passed := actual == tc.ExpectedOutput
	msg := "output matches exactly"
	if !passed {
		msg = "output differs from expected"
	}
	return &AssertionResult{
		Mode:     "exact",
		Expected: tc.ExpectedOutput,
		Actual:   actual,
		Passed:   passed,
		Message:  msg,
	}
}

func (s *Service) deleteBlobBestEffort(ctx context.Context, objectID string) {
	if err := s.blobs.Delete(ctx, objectID); err != nil {
		s.logger.Warn("deleting blob failed", "object_id", objectID, "error", err)
	}
}

func (s *Service) recordDiagnostic(ctx context.Context, rec *store.DiagnosticRecord) {
	if rec.OperationID != "" {
		rec.ObjectID = diagObjectID(rec)
		if s.blobs != nil {
			raw, err := json.Marshal(rec)
			if err != nil {
				s.logger.Error("marshaling diagnostic blob failed", "operation_id", rec.OperationID, "error", err)
				return
			}
			if putErr := s.blobs.Put(ctx, rec.ObjectID, raw, "application/json", rec.Actor, rec.TraceID); putErr != nil {
				s.logger.Error("storing diagnostic blob failed", "object_id", rec.ObjectID, "error", putErr)
				return
			}
		}
	}
	if s.diags == nil {
		return
	}
	if err := s.diags.PutDiagnostic(ctx, rec); err != nil {
		s.logger.Error("indexing function diagnostic failed", "operation_id", rec.OperationID, "error", err)
	}
}

func (s *Service) releaseBuildBestEffort(ctx context.Context, buildID string) {
	rec, err := s.builds.GetBuild(ctx, buildID)
	metaID := buildMetaObjectID(buildID)
	if err == nil {
		if rec.ObjectID != "" {
			s.deleteBlobBestEffort(ctx, rec.ObjectID)
		}
		if rec.MetadataObjectID != "" {
			metaID = rec.MetadataObjectID
		}
	}
	s.deleteBlobBestEffort(ctx, metaID)
	if relErr := s.builds.ReleaseBuild(ctx, buildID); relErr != nil {
		s.logger.Warn("releasing build index failed", "build_id", buildID, "error", relErr)
	}
}

func buildMetaObjectID(buildID string) string {
	return buildPrefix + buildID + ".json"
}

func diagObjectID(rec *store.DiagnosticRecord) string {
	if rec.TraceID != "" && rec.StepID != "" {
		return fmt.Sprintf("runs/%s/_evidence/fn-diag-%s-a%d.json", rec.TraceID, rec.StepID, rec.Attempt)
	}
	return "_function_diagnostics/" + rec.OperationID + ".json"
}

func splitPinnedRef(ref string) (name, version string, err error) {
	idx := strings.LastIndex(ref, "@")
	if idx <= 0 || idx >= len(ref)-1 {
		return "", "", fmt.Errorf("invalid function reference %q: expected <group>/<name>@v<N>", ref)
	}
	return ref[:idx], ref[idx+1:], nil
}

func ensureOpID(id string) string {
	if strings.TrimSpace(id) != "" {
		return strings.TrimSpace(id)
	}
	return uuid.NewString()
}

func actorFromRequest(r *http.Request) string {
	if v := strings.TrimSpace(r.Header.Get("X-Creator")); v != "" {
		return v
	}
	return strings.TrimSpace(r.Header.Get(headerCreator))
}

func decodeBody(r *http.Request, dst any) error {
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("invalid JSON body: %w", err)
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Default().Warn("encoding JSON response failed", "error", err)
	}
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func mustJSONString(s string) json.RawMessage {
	b, err := json.Marshal(s)
	if err != nil {
		return json.RawMessage(`""`)
	}
	return b
}

func nonEmptyJSON(raw json.RawMessage) []byte {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return []byte("{}")
	}
	return trimmed
}

func startHeartbeatLoop(ctx context.Context, interval time.Duration) func() {
	stop := make(chan struct{})
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				activity.RecordHeartbeat(ctx, "running")
			case <-stop:
				return
			case <-ctx.Done():
				return
			}
		}
	}()
	return func() { close(stop) }
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
