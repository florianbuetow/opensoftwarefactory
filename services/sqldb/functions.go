package main

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"time"
)

// FunctionBuildRow tracks an authoring build artifact's ownership, digest, and expiry.
type FunctionBuildRow struct {
	BuildID          string `json:"build_id"`
	Creator          string `json:"creator"`
	DraftFingerprint string `json:"draft_fingerprint"`
	ObjectID         string `json:"object_id"`
	WASMHash         string `json:"wasm_sha256"`
	MetadataObjectID string `json:"metadata_object_id,omitempty"`
	CreatedAt        string `json:"created_at"`
	ExpiresAt        string `json:"expires_at"`
	WASMSize         int    `json:"wasm_size"`
}

// FunctionDiagnosticRow is one bounded diagnostic record indexed by operation_id and trace_id.
type FunctionDiagnosticRow struct {
	OperationID      string `json:"operation_id"`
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
	ObjectID         string `json:"object_id,omitempty"`
	DurationMS       int64  `json:"duration_ms"`
	LoadDurationMS   int64  `json:"load_duration_ms,omitempty"`
	ExecDurationMS   int64  `json:"exec_duration_ms,omitempty"`
	InputBytes       int64  `json:"input_bytes,omitempty"`
	OutputBytes      int64  `json:"output_bytes,omitempty"`
	MemoryBytes      int64  `json:"memory_bytes,omitempty"`
	Round            int    `json:"round,omitempty"`
	Attempt          int    `json:"attempt,omitempty"`
	Truncated        bool   `json:"truncated,omitempty"`
}

// RunArtifactRow records producer-to-file authorization for one artifact produced in a run.
type RunArtifactRow struct {
	ObjectID    string `json:"object_id"`
	TraceID     string `json:"trace_id"`
	ExecutionID string `json:"execution_id,omitempty"`
	StepID      string `json:"step_id,omitempty"`
	Creator     string `json:"creator,omitempty"`
	CreatedAt   string `json:"created_at,omitempty"`
	Round       int    `json:"round,omitempty"`
}

func (s *service) postFunctionBuild(w http.ResponseWriter, r *http.Request) {
	var row FunctionBuildRow
	if err := s.decodeJSON(r, &row); err != nil {
		s.fail(w, http.StatusBadRequest, err)
		return
	}
	if strings.TrimSpace(row.BuildID) == "" || strings.TrimSpace(row.ObjectID) == "" {
		s.fail(w, http.StatusBadRequest, errors.New("build_id and object_id are required"))
		return
	}
	_, err := s.db.ExecContext(r.Context(), `
		INSERT INTO function_builds (build_id, creator, draft_fingerprint, object_id, wasm_sha256, wasm_size, metadata_object_id, created_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(build_id) DO UPDATE SET
			creator = excluded.creator,
			draft_fingerprint = excluded.draft_fingerprint,
			object_id = excluded.object_id,
			wasm_sha256 = excluded.wasm_sha256,
			wasm_size = excluded.wasm_size,
			metadata_object_id = excluded.metadata_object_id,
			created_at = excluded.created_at,
			expires_at = excluded.expires_at
	`, row.BuildID, row.Creator, row.DraftFingerprint, row.ObjectID, row.WASMHash, row.WASMSize, row.MetadataObjectID, row.CreatedAt, row.ExpiresAt)
	if err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusCreated, row)
}

func (s *service) getFunctionBuild(w http.ResponseWriter, r *http.Request) {
	buildID := strings.TrimSpace(r.PathValue("id"))
	if buildID == "" {
		s.fail(w, http.StatusBadRequest, errors.New("build_id is required"))
		return
	}
	var row FunctionBuildRow
	err := s.db.QueryRowContext(r.Context(), `
		SELECT build_id, creator, draft_fingerprint, object_id, wasm_sha256, wasm_size, metadata_object_id, created_at, expires_at
		FROM function_builds WHERE build_id = ?
	`, buildID).Scan(&row.BuildID, &row.Creator, &row.DraftFingerprint, &row.ObjectID, &row.WASMHash, &row.WASMSize, &row.MetadataObjectID, &row.CreatedAt, &row.ExpiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		s.fail(w, http.StatusNotFound, errors.New("build not found"))
		return
	}
	if err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, row)
}

func (s *service) deleteFunctionBuild(w http.ResponseWriter, r *http.Request) {
	buildID := strings.TrimSpace(r.PathValue("id"))
	if buildID == "" {
		s.fail(w, http.StatusBadRequest, errors.New("build_id is required"))
		return
	}
	if _, err := s.db.ExecContext(r.Context(), `DELETE FROM function_builds WHERE build_id = ?`, buildID); err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *service) listExpiredFunctionBuilds(w http.ResponseWriter, r *http.Request) {
	now := strings.TrimSpace(r.URL.Query().Get("before"))
	if now == "" {
		now = time.Now().UTC().Format(time.RFC3339)
	}
	rows, err := s.db.QueryContext(r.Context(), `
		SELECT build_id, creator, draft_fingerprint, object_id, wasm_sha256, wasm_size, metadata_object_id, created_at, expires_at
		FROM function_builds WHERE expires_at != '' AND expires_at < ? ORDER BY expires_at ASC LIMIT 100
	`, now)
	if err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	defer closeLogged(s.log, "closing expired function builds", rows)
	out := []FunctionBuildRow{}
	for rows.Next() {
		var row FunctionBuildRow
		if scanErr := rows.Scan(&row.BuildID, &row.Creator, &row.DraftFingerprint, &row.ObjectID, &row.WASMHash, &row.WASMSize, &row.MetadataObjectID, &row.CreatedAt, &row.ExpiresAt); scanErr != nil {
			s.fail(w, http.StatusInternalServerError, scanErr)
			return
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"builds": out})
}

func (s *service) postFunctionDiagnostic(w http.ResponseWriter, r *http.Request) {
	var row FunctionDiagnosticRow
	if err := s.decodeJSON(r, &row); err != nil {
		s.fail(w, http.StatusBadRequest, err)
		return
	}
	if strings.TrimSpace(row.OperationID) == "" {
		s.fail(w, http.StatusBadRequest, errors.New("operation_id is required"))
		return
	}
	truncInt := 0
	if row.Truncated {
		truncInt = 1
	}
	_, err := s.db.ExecContext(r.Context(), `
		INSERT INTO function_diagnostics (
			operation_id, timestamp, severity, phase, error_code, source_location,
			actor, function_ref, draft_fingerprint, wasm_sha256, outcome, workflow_version,
			trace_id, execution_id, step_id, round, attempt, duration_ms, load_duration_ms,
			exec_duration_ms, input_bytes, output_bytes, memory_bytes, truncated, object_id
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(operation_id) DO UPDATE SET
			timestamp = excluded.timestamp,
			severity = excluded.severity,
			phase = excluded.phase,
			error_code = excluded.error_code,
			source_location = excluded.source_location,
			outcome = excluded.outcome,
			duration_ms = excluded.duration_ms,
			object_id = excluded.object_id
	`, row.OperationID, row.Timestamp, row.Severity, row.Phase, row.ErrorCode, row.SourceLocation,
		row.Actor, row.FunctionRef, row.DraftFingerprint, row.WASMHash, row.Outcome, row.WorkflowVersion,
		row.TraceID, row.ExecutionID, row.StepID, row.Round, row.Attempt, row.DurationMS, row.LoadDurationMS,
		row.ExecDurationMS, row.InputBytes, row.OutputBytes, row.MemoryBytes, truncInt, row.ObjectID)
	if err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusCreated, row)
}

func (s *service) getFunctionDiagnostic(w http.ResponseWriter, r *http.Request) {
	opID := strings.TrimSpace(r.PathValue("id"))
	if opID == "" {
		s.fail(w, http.StatusBadRequest, errors.New("operation_id is required"))
		return
	}
	var row FunctionDiagnosticRow
	var trunc int
	err := s.db.QueryRowContext(r.Context(), `
		SELECT operation_id, timestamp, severity, phase, error_code, source_location,
			actor, function_ref, draft_fingerprint, wasm_sha256, outcome, workflow_version,
			trace_id, execution_id, step_id, round, attempt, duration_ms, load_duration_ms,
			exec_duration_ms, input_bytes, output_bytes, memory_bytes, truncated, object_id
		FROM function_diagnostics WHERE operation_id = ?
	`, opID).Scan(
		&row.OperationID, &row.Timestamp, &row.Severity, &row.Phase, &row.ErrorCode, &row.SourceLocation,
		&row.Actor, &row.FunctionRef, &row.DraftFingerprint, &row.WASMHash, &row.Outcome, &row.WorkflowVersion,
		&row.TraceID, &row.ExecutionID, &row.StepID, &row.Round, &row.Attempt, &row.DurationMS, &row.LoadDurationMS,
		&row.ExecDurationMS, &row.InputBytes, &row.OutputBytes, &row.MemoryBytes, &trunc, &row.ObjectID,
	)
	if errors.Is(err, sql.ErrNoRows) {
		s.fail(w, http.StatusNotFound, errors.New("diagnostic not found"))
		return
	}
	if err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	row.Truncated = trunc != 0
	writeJSON(w, http.StatusOK, row)
}

func (s *service) listFunctionDiagnostics(w http.ResponseWriter, r *http.Request) {
	traceID := strings.TrimSpace(r.URL.Query().Get("trace_id"))
	if traceID == "" {
		s.fail(w, http.StatusBadRequest, errors.New("trace_id is required"))
		return
	}
	rows, err := s.db.QueryContext(r.Context(), `
		SELECT operation_id, timestamp, severity, phase, error_code, source_location,
			actor, function_ref, draft_fingerprint, wasm_sha256, outcome, workflow_version,
			trace_id, execution_id, step_id, round, attempt, duration_ms, load_duration_ms,
			exec_duration_ms, input_bytes, output_bytes, memory_bytes, truncated, object_id
		FROM function_diagnostics WHERE trace_id = ? ORDER BY timestamp ASC
	`, traceID)
	if err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	defer closeLogged(s.log, "closing function diagnostics", rows)
	out := []FunctionDiagnosticRow{}
	for rows.Next() {
		var row FunctionDiagnosticRow
		var trunc int
		if scanErr := rows.Scan(
			&row.OperationID, &row.Timestamp, &row.Severity, &row.Phase, &row.ErrorCode, &row.SourceLocation,
			&row.Actor, &row.FunctionRef, &row.DraftFingerprint, &row.WASMHash, &row.Outcome, &row.WorkflowVersion,
			&row.TraceID, &row.ExecutionID, &row.StepID, &row.Round, &row.Attempt, &row.DurationMS, &row.LoadDurationMS,
			&row.ExecDurationMS, &row.InputBytes, &row.OutputBytes, &row.MemoryBytes, &trunc, &row.ObjectID,
		); scanErr != nil {
			s.fail(w, http.StatusInternalServerError, scanErr)
			return
		}
		row.Truncated = trunc != 0
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"diagnostics": out})
}

func (s *service) postRunArtifact(w http.ResponseWriter, r *http.Request) {
	var row RunArtifactRow
	if err := s.decodeJSON(r, &row); err != nil {
		s.fail(w, http.StatusBadRequest, err)
		return
	}
	if strings.TrimSpace(row.ObjectID) == "" || strings.TrimSpace(row.TraceID) == "" {
		s.fail(w, http.StatusBadRequest, errors.New("object_id and trace_id are required"))
		return
	}
	if row.CreatedAt == "" {
		row.CreatedAt = time.Now().UTC().Format(time.RFC3339)
	}
	_, err := s.db.ExecContext(r.Context(), `
		INSERT INTO run_artifacts (object_id, trace_id, execution_id, step_id, round, creator, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(object_id) DO UPDATE SET
			trace_id = excluded.trace_id,
			execution_id = excluded.execution_id,
			step_id = excluded.step_id,
			round = excluded.round,
			creator = excluded.creator
	`, row.ObjectID, row.TraceID, row.ExecutionID, row.StepID, row.Round, row.Creator, row.CreatedAt)
	if err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusCreated, row)
}

func (s *service) authorizeRunArtifact(w http.ResponseWriter, r *http.Request) {
	traceID := strings.TrimSpace(r.URL.Query().Get("trace_id"))
	objectID := strings.TrimSpace(r.URL.Query().Get("object_id"))
	if traceID == "" || objectID == "" {
		s.fail(w, http.StatusBadRequest, errors.New("trace_id and object_id are required"))
		return
	}
	var row RunArtifactRow
	err := s.db.QueryRowContext(r.Context(), `
		SELECT object_id, trace_id, execution_id, step_id, round, creator, created_at
		FROM run_artifacts WHERE object_id = ? AND trace_id = ?
	`, objectID, traceID).Scan(&row.ObjectID, &row.TraceID, &row.ExecutionID, &row.StepID, &row.Round, &row.Creator, &row.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		writeJSON(w, http.StatusOK, map[string]any{"authorized": false})
		return
	}
	if err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"authorized": true,
		"artifact":   row,
	})
}
