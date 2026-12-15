// Package store provides HTTP clients for blobstore, registry, and sqldb used by function-runner.
package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"
)

import (
	"opensoftwarefactory/function-runner/internal/config"
	"opensoftwarefactory/function-runner/internal/resolver"
)

const (
	headerCreator     = "X-Creator"
	headerTrace       = "X-Trace-Id"
	headerRegistryKey = "X-Factory-Registry-Key"
)

// ErrNotFound indicates a requested object or record does not exist.
var ErrNotFound = errors.New("not found")

// BuildArtifactRecord tracks an authoring build's ownership, fingerprint, digest, and expiry.
type BuildArtifactRecord struct {
	BuildID          string `json:"build_id"`
	Creator          string `json:"creator"`
	DraftFingerprint string `json:"draft_fingerprint"`
	ObjectID         string `json:"object_id"`
	MetadataObjectID string `json:"metadata_object_id,omitempty"`
	WASMHash         string `json:"wasm_sha256"`
	MetadataJSON     string `json:"metadata_json,omitempty"`
	CreatedAt        string `json:"created_at"`
	ExpiresAt        string `json:"expires_at"`
	WASMSize         int    `json:"wasm_size"`
}

// sqldbBuildRow is the bounded metadata index payload written to sqldb (never includes MetadataJSON).
type sqldbBuildRow struct {
	BuildID          string `json:"build_id"`
	Creator          string `json:"creator"`
	DraftFingerprint string `json:"draft_fingerprint"`
	ObjectID         string `json:"object_id"`
	MetadataObjectID string `json:"metadata_object_id"`
	WASMHash         string `json:"wasm_sha256"`
	CreatedAt        string `json:"created_at"`
	ExpiresAt        string `json:"expires_at"`
	WASMSize         int    `json:"wasm_size"`
}

// DiagnosticRecord is one bounded completed operation or activity attempt diagnostic record.
type DiagnosticRecord struct {
	OperationID      string `json:"operation_id"`
	ObjectID         string `json:"object_id,omitempty"`
	Timestamp        string `json:"timestamp"`
	Severity         string `json:"severity"`
	Phase            string `json:"phase"`
	ErrorCode        string `json:"error_code,omitempty"`
	Message          string `json:"message,omitempty"`
	SourceLocation   string `json:"source_location,omitempty"`
	Actor            string `json:"actor,omitempty"`
	FunctionRef      string `json:"function_ref,omitempty"`
	DraftFingerprint string `json:"draft_fingerprint,omitempty"`
	WASMHash         string `json:"wasm_sha256,omitempty"`
	Outcome          string `json:"outcome"`
	WorkflowVersion  string `json:"workflow_version,omitempty"`
	TraceID          string `json:"trace_id,omitempty"`
	ExecutionID      string `json:"execution_id,omitempty"`
	StepID           string `json:"step_id,omitempty"`
	DetailsJSON      string `json:"details_json,omitempty"`
	DurationMS       int64  `json:"duration_ms"`
	LoadDurationMS   int64  `json:"load_duration_ms,omitempty"`
	ExecDurationMS   int64  `json:"exec_duration_ms,omitempty"`
	InputBytes       int64  `json:"input_bytes,omitempty"`
	OutputBytes      int64  `json:"output_bytes,omitempty"`
	MemoryBytes      uint64 `json:"memory_bytes,omitempty"`
	Round            int    `json:"round,omitempty"`
	Attempt          int    `json:"attempt,omitempty"`
	Truncated        bool   `json:"truncated,omitempty"`
}

// sqldbDiagnosticRow is the bounded metadata index payload written to sqldb (never includes Message or DetailsJSON).
type sqldbDiagnosticRow struct {
	OperationID      string `json:"operation_id"`
	ObjectID         string `json:"object_id,omitempty"`
	Timestamp        string `json:"timestamp"`
	Severity         string `json:"severity"`
	Phase            string `json:"phase"`
	ErrorCode        string `json:"error_code,omitempty"`
	SourceLocation   string `json:"source_location,omitempty"`
	Actor            string `json:"actor,omitempty"`
	FunctionRef      string `json:"function_ref,omitempty"`
	DraftFingerprint string `json:"draft_fingerprint,omitempty"`
	WASMHash         string `json:"wasm_sha256,omitempty"`
	Outcome          string `json:"outcome"`
	WorkflowVersion  string `json:"workflow_version,omitempty"`
	TraceID          string `json:"trace_id,omitempty"`
	ExecutionID      string `json:"execution_id,omitempty"`
	StepID           string `json:"step_id,omitempty"`
	DurationMS       int64  `json:"duration_ms"`
	LoadDurationMS   int64  `json:"load_duration_ms,omitempty"`
	ExecDurationMS   int64  `json:"exec_duration_ms,omitempty"`
	InputBytes       int64  `json:"input_bytes,omitempty"`
	OutputBytes      int64  `json:"output_bytes,omitempty"`
	MemoryBytes      uint64 `json:"memory_bytes,omitempty"`
	Round            int    `json:"round,omitempty"`
	Attempt          int    `json:"attempt,omitempty"`
	Truncated        bool   `json:"truncated,omitempty"`
}

// BlobClient reads and writes artifacts in blobstore by exact key.
type BlobClient struct {
	client  *http.Client
	baseURL string
}

// NewBlobClient creates a BlobClient with configured timeout.
func NewBlobClient(baseURL string, timeout time.Duration) *BlobClient {
	return &BlobClient{
		baseURL: strings.TrimRight(baseURL, "/"),
		client:  &http.Client{Timeout: timeout},
	}
}

// GetBounded fetches objectID by exact key, enforcing maxBytes before reading the full body.
func (c *BlobClient) GetBounded(ctx context.Context, objectID string, maxBytes int) (resolver.BlobObject, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/blobs/"+objectID, http.NoBody)
	if err != nil {
		return resolver.BlobObject{}, err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return resolver.BlobObject{}, fmt.Errorf("blobstore get %q: %w", objectID, err)
	}
	defer closeBody(resp.Body)

	if resp.StatusCode == http.StatusNotFound {
		return resolver.BlobObject{}, fmt.Errorf("artifact %q: %w", objectID, ErrNotFound)
	}
	if resp.StatusCode != http.StatusOK {
		body := readErrorBody(resp.Body)
		return resolver.BlobObject{}, fmt.Errorf("blobstore get %q: HTTP %d: %s", objectID, resp.StatusCode, body)
	}
	if maxBytes > 0 && resp.ContentLength > int64(maxBytes) {
		return resolver.BlobObject{}, fmt.Errorf("artifact %q size %d exceeds limit %d bytes", objectID, resp.ContentLength, maxBytes)
	}
	var data []byte
	if maxBytes > 0 {
		limited := io.LimitReader(resp.Body, int64(maxBytes)+1)
		data, err = io.ReadAll(limited)
		if err != nil {
			return resolver.BlobObject{}, fmt.Errorf("reading artifact %q: %w", objectID, err)
		}
		if len(data) > maxBytes {
			return resolver.BlobObject{}, fmt.Errorf("artifact %q exceeds limit %d bytes", objectID, maxBytes)
		}
	} else {
		data, err = io.ReadAll(resp.Body)
		if err != nil {
			return resolver.BlobObject{}, fmt.Errorf("reading artifact %q: %w", objectID, err)
		}
	}
	return resolver.BlobObject{
		ObjectID: objectID,
		Revision: strings.Trim(resp.Header.Get("ETag"), `"`),
		Creator:  resp.Header.Get(headerCreator),
		TraceID:  resp.Header.Get(headerTrace),
		Data:     data,
	}, nil
}

// GetBatch fetches multiple objects by exact key via POST /blobs/batch.
// Only objects reported as found are included in the returned map.
func (c *BlobClient) GetBatch(ctx context.Context, ids []string) (map[string][]byte, error) {
	if len(ids) == 0 {
		return map[string][]byte{}, nil
	}
	raw, err := json.Marshal(struct {
		IDs []string `json:"ids"`
	}{IDs: ids})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/blobs/batch", bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("blobstore batch get: %w", err)
	}
	defer closeBody(resp.Body)
	if resp.StatusCode != http.StatusOK {
		body := readErrorBody(resp.Body)
		return nil, fmt.Errorf("blobstore batch get: HTTP %d: %s", resp.StatusCode, body)
	}
	var payload struct {
		Items map[string]struct {
			Data  []byte `json:"data"`
			Found bool   `json:"found"`
		} `json:"items"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, fmt.Errorf("decoding blobstore batch response: %w", err)
	}
	out := make(map[string][]byte, len(payload.Items))
	for id, item := range payload.Items {
		if item.Found {
			out[id] = item.Data
		}
	}
	return out, nil
}

// Put stores one complete object in blobstore.
func (c *BlobClient) Put(ctx context.Context, objectID string, data []byte, contentType, creator, traceID string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, c.baseURL+"/blobs/"+objectID, bytes.NewReader(data))
	if err != nil {
		return err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if creator != "" {
		req.Header.Set(headerCreator, creator)
	}
	if traceID != "" {
		req.Header.Set(headerTrace, traceID)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return fmt.Errorf("blobstore put %q: %w", objectID, err)
	}
	defer closeBody(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body := readErrorBody(resp.Body)
		return fmt.Errorf("blobstore put %q: HTTP %d: %s", objectID, resp.StatusCode, body)
	}
	return nil
}

// Delete removes an object from blobstore.
func (c *BlobClient) Delete(ctx context.Context, objectID string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.baseURL+"/blobs/"+objectID, http.NoBody)
	if err != nil {
		return err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return fmt.Errorf("blobstore delete %q: %w", objectID, err)
	}
	defer closeBody(resp.Body)
	if resp.StatusCode == http.StatusNotFound {
		return nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body := readErrorBody(resp.Body)
		return fmt.Errorf("blobstore delete %q: HTTP %d: %s", objectID, resp.StatusCode, body)
	}
	return nil
}

// FunctionRegistryClient accesses the versioned functions collection in registry.
type FunctionRegistryClient struct {
	client      *http.Client
	baseURL     string
	registryKey string
}

// NewFunctionRegistryClient creates a client for the functions registry.
func NewFunctionRegistryClient(baseURL, registryKey string, timeout time.Duration) *FunctionRegistryClient {
	return &FunctionRegistryClient{
		baseURL:     strings.TrimRight(baseURL, "/"),
		registryKey: registryKey,
		client:      &http.Client{Timeout: timeout},
	}
}

// FunctionVersionResponse is the JSON payload returned by GET /functions/{name}/{version}.
type FunctionVersionResponse struct {
	Files   map[string]json.RawMessage `json:"files"`
	Name    string                     `json:"name"`
	Version string                     `json:"version"`
	Creator string                     `json:"creator"`
	Created string                     `json:"created"`
}

// GetVersion fetches metadata and text files for name@version (without WASM bytes).
func (c *FunctionRegistryClient) GetVersion(ctx context.Context, name, version string) (FunctionVersionResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/functions/"+name+"/"+version, http.NoBody)
	if err != nil {
		return FunctionVersionResponse{}, err
	}
	if c.registryKey != "" {
		req.Header.Set(headerRegistryKey, c.registryKey)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return FunctionVersionResponse{}, fmt.Errorf("registry get %s@%s: %w", name, version, err)
	}
	defer closeBody(resp.Body)
	if resp.StatusCode == http.StatusNotFound {
		return FunctionVersionResponse{}, fmt.Errorf("function %s@%s: %w", name, version, ErrNotFound)
	}
	if resp.StatusCode != http.StatusOK {
		body := readErrorBody(resp.Body)
		return FunctionVersionResponse{}, fmt.Errorf("registry get %s@%s: HTTP %d: %s", name, version, resp.StatusCode, body)
	}
	var out FunctionVersionResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return FunctionVersionResponse{}, fmt.Errorf("decoding function %s@%s: %w", name, version, err)
	}
	return out, nil
}

// GetWASM fetches the raw binary function.wasm for name@version.
func (c *FunctionRegistryClient) GetWASM(ctx context.Context, name, version string, maxBytes int) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/functions/"+name+"/"+version+"/wasm", http.NoBody)
	if err != nil {
		return nil, err
	}
	if c.registryKey != "" {
		req.Header.Set(headerRegistryKey, c.registryKey)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("registry get wasm %s@%s: %w", name, version, err)
	}
	defer closeBody(resp.Body)
	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("function wasm %s@%s: %w", name, version, ErrNotFound)
	}
	if resp.StatusCode != http.StatusOK {
		body := readErrorBody(resp.Body)
		return nil, fmt.Errorf("registry get wasm %s@%s: HTTP %d: %s", name, version, resp.StatusCode, body)
	}
	limited := io.LimitReader(resp.Body, int64(maxBytes)+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		return nil, fmt.Errorf("reading wasm %s@%s: %w", name, version, err)
	}
	if len(data) > maxBytes {
		return nil, fmt.Errorf("function wasm %s@%s exceeds limit %d bytes", name, version, maxBytes)
	}
	return data, nil
}

// PublishRequest is sent to registry to store an immutable function version including its raw WASM binary.
type PublishRequest struct {
	Files       map[string]json.RawMessage `json:"files"`
	BaseVersion string                     `json:"base_version,omitempty"`
	OperationID string                     `json:"operation_id,omitempty"`
	WASMBase64  string                     `json:"wasm_base64"`
}

// PublishResult is returned by registry on successful immutable version creation.
type PublishResult struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	Creator string `json:"creator"`
}

// Publish stores a new immutable function version in registry.
func (c *FunctionRegistryClient) Publish(ctx context.Context, name, creator string, body PublishRequest) (PublishResult, int, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return PublishResult{}, 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/functions/"+name, bytes.NewReader(raw))
	if err != nil {
		return PublishResult{}, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	if creator != "" {
		req.Header.Set(headerCreator, creator)
	}
	if c.registryKey != "" {
		req.Header.Set(headerRegistryKey, c.registryKey)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return PublishResult{}, 0, fmt.Errorf("registry publish %s: %w", name, err)
	}
	defer closeBody(resp.Body)
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		errBody := readErrorBody(resp.Body)
		return PublishResult{}, resp.StatusCode, fmt.Errorf("registry publish %s: HTTP %d: %s", name, resp.StatusCode, errBody)
	}
	var out PublishResult
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return PublishResult{}, resp.StatusCode, fmt.Errorf("decoding publish result: %w", err)
	}
	return out, resp.StatusCode, nil
}

// SQLDBClient persists indexed build ownership, diagnostics, and checks artifact authorization.
type SQLDBClient struct {
	client  *http.Client
	baseURL string
}

// NewSQLDBClient creates an SQLDBClient with configured timeout.
func NewSQLDBClient(baseURL string, timeout time.Duration) *SQLDBClient {
	return &SQLDBClient{
		baseURL: strings.TrimRight(baseURL, "/"),
		client:  &http.Client{Timeout: timeout},
	}
}

// RecordRunArtifact indexes a completed artifact's producer-to-file association in sqldb.
func (c *SQLDBClient) RecordRunArtifact(ctx context.Context, objectID, traceID, executionID, stepID string, round int, creator string) error {
	return c.postJSON(ctx, "/api/function-artifacts", map[string]any{
		"object_id":    objectID,
		"trace_id":     traceID,
		"execution_id": executionID,
		"step_id":      stepID,
		"round":        round,
		"creator":      creator,
	})
}

// Authorize checks whether objectID is an authorized completed output or attached file of traceID.
func (c *SQLDBClient) Authorize(ctx context.Context, traceID, executionID, objectID string) (resolver.AuthorizedArtifact, bool, error) {
	u := c.baseURL + "/api/function-artifacts/authorize?trace_id=" + url.QueryEscape(traceID) +
		"&execution_id=" + url.QueryEscape(executionID) +
		"&object_id=" + url.QueryEscape(objectID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, http.NoBody)
	if err != nil {
		return resolver.AuthorizedArtifact{}, false, err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return resolver.AuthorizedArtifact{}, false, fmt.Errorf("sqldb authorize: %w", err)
	}
	defer closeBody(resp.Body)
	if resp.StatusCode == http.StatusNotFound {
		return resolver.AuthorizedArtifact{}, false, nil
	}
	if resp.StatusCode != http.StatusOK {
		body := readErrorBody(resp.Body)
		return resolver.AuthorizedArtifact{}, false, fmt.Errorf("sqldb authorize: HTTP %d: %s", resp.StatusCode, body)
	}
	var payload struct {
		Artifact   resolver.AuthorizedArtifact `json:"artifact"`
		Authorized bool                        `json:"authorized"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return resolver.AuthorizedArtifact{}, false, err
	}
	return payload.Artifact, payload.Authorized, nil
}

// RegisterBuild persists a bounded build artifact index record in sqldb (never sending MetadataJSON).
func (c *SQLDBClient) RegisterBuild(ctx context.Context, rec *BuildArtifactRecord) error {
	row := sqldbBuildRow{
		BuildID:          rec.BuildID,
		Creator:          rec.Creator,
		DraftFingerprint: rec.DraftFingerprint,
		ObjectID:         rec.ObjectID,
		MetadataObjectID: rec.MetadataObjectID,
		WASMHash:         rec.WASMHash,
		CreatedAt:        rec.CreatedAt,
		ExpiresAt:        rec.ExpiresAt,
		WASMSize:         rec.WASMSize,
	}
	return c.postJSON(ctx, "/api/function-builds", row)
}

// GetBuild fetches a build artifact ownership record by build ID.
func (c *SQLDBClient) GetBuild(ctx context.Context, buildID string) (BuildArtifactRecord, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/api/function-builds/"+url.PathEscape(buildID), http.NoBody)
	if err != nil {
		return BuildArtifactRecord{}, err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return BuildArtifactRecord{}, err
	}
	defer closeBody(resp.Body)
	if resp.StatusCode == http.StatusNotFound {
		return BuildArtifactRecord{}, ErrNotFound
	}
	if resp.StatusCode != http.StatusOK {
		body := readErrorBody(resp.Body)
		return BuildArtifactRecord{}, fmt.Errorf("sqldb get build: HTTP %d: %s", resp.StatusCode, body)
	}
	var rec BuildArtifactRecord
	if err := json.NewDecoder(resp.Body).Decode(&rec); err != nil {
		return BuildArtifactRecord{}, err
	}
	return rec, nil
}

// ReleaseBuild deletes a build ownership record after publish, discard, or expiry.
func (c *SQLDBClient) ReleaseBuild(ctx context.Context, buildID string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.baseURL+"/api/function-builds/"+url.PathEscape(buildID), http.NoBody)
	if err != nil {
		return err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer closeBody(resp.Body)
	if resp.StatusCode == http.StatusNotFound || (resp.StatusCode >= 200 && resp.StatusCode < 300) {
		return nil
	}
	body := readErrorBody(resp.Body)
	return fmt.Errorf("sqldb release build: HTTP %d: %s", resp.StatusCode, body)
}

// PutDiagnostic stores a bounded diagnostic index record in sqldb (never sending Message or DetailsJSON).
func (c *SQLDBClient) PutDiagnostic(ctx context.Context, rec *DiagnosticRecord) error {
	row := sqldbDiagnosticRow{
		OperationID:      rec.OperationID,
		ObjectID:         rec.ObjectID,
		Timestamp:        rec.Timestamp,
		Severity:         rec.Severity,
		Phase:            rec.Phase,
		ErrorCode:        rec.ErrorCode,
		SourceLocation:   rec.SourceLocation,
		Actor:            rec.Actor,
		FunctionRef:      rec.FunctionRef,
		DraftFingerprint: rec.DraftFingerprint,
		WASMHash:         rec.WASMHash,
		Outcome:          rec.Outcome,
		WorkflowVersion:  rec.WorkflowVersion,
		TraceID:          rec.TraceID,
		ExecutionID:      rec.ExecutionID,
		StepID:           rec.StepID,
		DurationMS:       rec.DurationMS,
		LoadDurationMS:   rec.LoadDurationMS,
		ExecDurationMS:   rec.ExecDurationMS,
		InputBytes:       rec.InputBytes,
		OutputBytes:      rec.OutputBytes,
		MemoryBytes:      rec.MemoryBytes,
		Round:            rec.Round,
		Attempt:          rec.Attempt,
		Truncated:        rec.Truncated,
	}
	return c.postJSON(ctx, "/api/function-diagnostics", row)
}

// GetDiagnostic retrieves a diagnostic record by operation ID.
func (c *SQLDBClient) GetDiagnostic(ctx context.Context, operationID string) (DiagnosticRecord, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/api/function-diagnostics/"+url.PathEscape(operationID), http.NoBody)
	if err != nil {
		return DiagnosticRecord{}, err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return DiagnosticRecord{}, err
	}
	defer closeBody(resp.Body)
	if resp.StatusCode == http.StatusNotFound {
		return DiagnosticRecord{}, ErrNotFound
	}
	if resp.StatusCode != http.StatusOK {
		body := readErrorBody(resp.Body)
		return DiagnosticRecord{}, fmt.Errorf("sqldb get diagnostic: HTTP %d: %s", resp.StatusCode, body)
	}
	var rec DiagnosticRecord
	if err := json.NewDecoder(resp.Body).Decode(&rec); err != nil {
		return DiagnosticRecord{}, err
	}
	return rec, nil
}

// ListDiagnostics lists diagnostic records for a trace ID.
func (c *SQLDBClient) ListDiagnostics(ctx context.Context, traceID string) ([]DiagnosticRecord, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/api/function-diagnostics?trace_id="+url.QueryEscape(traceID), http.NoBody)
	if err != nil {
		return nil, err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer closeBody(resp.Body)
	if resp.StatusCode != http.StatusOK {
		body := readErrorBody(resp.Body)
		return nil, fmt.Errorf("sqldb list diagnostics: HTTP %d: %s", resp.StatusCode, body)
	}
	var payload struct {
		Diagnostics []DiagnosticRecord `json:"diagnostics"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, err
	}
	return payload.Diagnostics, nil
}

func (c *SQLDBClient) postJSON(ctx context.Context, path string, body any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer closeBody(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody := readErrorBody(resp.Body)
		return fmt.Errorf("sqldb post %s: HTTP %d: %s", path, resp.StatusCode, errBody)
	}
	return nil
}

// Clients bundles all downstream storage clients for function-runner.
type Clients struct {
	Blobs    *BlobClient
	Registry *FunctionRegistryClient
	SQLDB    *SQLDBClient
}

func closeBody(c io.Closer) {
	if err := c.Close(); err != nil {
		slog.Default().Warn("closing HTTP response body failed", "error", err)
	}
}

func readErrorBody(r io.Reader) string {
	data, err := io.ReadAll(r)
	if err != nil {
		return fmt.Sprintf("read error body failed: %v", err)
	}
	return strings.TrimSpace(string(data))
}

// NewClients initializes all storage clients using timeouts from cfg.
func NewClients(cfg *config.Config, blobURL, registryURL, registryKey, sqldbURL string) *Clients {
	return &Clients{
		Blobs:    NewBlobClient(blobURL, config.Seconds(cfg.BlobstoreTimeoutSeconds)),
		Registry: NewFunctionRegistryClient(registryURL, registryKey, config.Seconds(cfg.RegistryTimeoutSeconds)),
		SQLDB:    NewSQLDBClient(sqldbURL, config.Seconds(cfg.SQLDBTimeoutSeconds)),
	}
}
