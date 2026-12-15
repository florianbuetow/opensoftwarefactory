package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

type service struct {
	db     *sql.DB
	http   *http.Client
	log    *slog.Logger
	blobs  string
	config resolvedConfig
	mu     sync.Mutex // serializes compound read-modify-write operations and backfill
}

// RunRow is one workflow run indexed in SQLite, keyed by trace_id.
type RunRow struct {
	TraceID         string `json:"trace_id"`
	Workflow        string `json:"workflow"`
	Started         string `json:"started"`
	Finished        string `json:"finished,omitempty"`
	Status          string `json:"status"`
	StartedBy       string `json:"started_by,omitempty"`
	InputArtifact   string `json:"input_artifact,omitempty"`
	Source          string `json:"source,omitempty"`
	WorkflowVersion int    `json:"workflow_version"`
}

// MeasurementRow is one usage, execution, or judge measurement indexed in SQLite.
type MeasurementRow struct {
	ID                  string   `json:"id"`
	Kind                string   `json:"kind"`
	TraceID             string   `json:"trace_id"`
	ExecutionID         string   `json:"execution_id,omitempty"`
	Workflow            string   `json:"workflow,omitempty"`
	Agent               string   `json:"agent,omitempty"`
	Vendor              string   `json:"vendor,omitempty"`
	Model               string   `json:"model,omitempty"`
	Effort              string   `json:"effort,omitempty"`
	OccurredAt          string   `json:"occurred_at"`
	InputTokens         *int64   `json:"input_tokens,omitempty"`
	OutputTokens        *int64   `json:"output_tokens,omitempty"`
	CachedInputTokens   *int64   `json:"cached_input_tokens,omitempty"`
	UncachedInputTokens *int64   `json:"uncached_input_tokens,omitempty"`
	ReasoningTokens     *int64   `json:"reasoning_tokens,omitempty"`
	DurationMS          *int64   `json:"duration_ms,omitempty"`
	MetricName          string   `json:"metric_name,omitempty"`
	NumberValue         *float64 `json:"number_value,omitempty"`
	BoolValue           *bool    `json:"bool_value,omitempty"`
	ProducerTraceID     string   `json:"producer_trace_id,omitempty"`
	TargetTraceID       string   `json:"target_trace_id,omitempty"`
	ArtifactID          string   `json:"artifact_id,omitempty"`
	Status              string   `json:"status,omitempty"`
	HasText             bool     `json:"has_text,omitempty"`
}

// CostRow is the current calculated cost for one usage measurement.
type CostRow struct {
	UsageID           string `json:"usage_id"`
	AmountNumerator   string `json:"amount_numerator,omitempty"`
	AmountDenominator string `json:"amount_denominator,omitempty"`
	Currency          string `json:"currency,omitempty"`
	Status            string `json:"status"`
	Generation        int64  `json:"generation"`
}

// ConversionRow is a configured currency exchange rate between two currencies.
type ConversionRow struct {
	FromCurrency string `json:"from_currency"`
	ToCurrency   string `json:"to_currency"`
	Rate         string `json:"rate"`
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() (err error) {
	configPath := flag.String("config", "/config/config.yaml", "configuration file")
	flag.Parse()
	rawConfig, err := loadConfig(*configPath)
	if err != nil {
		return err
	}
	c, err := rawConfig.resolve()
	if err != nil {
		return err
	}
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	dbPath, err := requiredEnv("SQLDB_PATH")
	if err != nil {
		return err
	}
	blobstoreURL, err := requiredEnv("BLOBSTORE_URL")
	if err != nil {
		return err
	}
	listenAddr, err := requiredEnv("SQLDB_ADDR")
	if err != nil {
		return err
	}
	db, err := openDB(dbPath)
	if err != nil {
		return err
	}
	defer func() { err = closeAfter(err, db) }()

	s := &service{
		db:     db,
		blobs:  strings.TrimRight(blobstoreURL, "/"),
		http:   &http.Client{Timeout: c.Backfill.HTTPTimeout},
		log:    log,
		config: c,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if s.blobs != "" {
		go s.backfillLoop(ctx)
	}

	srv := &http.Server{
		Addr:              listenAddr,
		Handler:           s.routes(),
		ReadHeaderTimeout: c.Server.ReadHeaderTimeout,
		IdleTimeout:       c.Server.IdleTimeout,
	}
	done := make(chan error, 1)
	go func() {
		log.Info("sqldb listening", "address", srv.Addr, "db", dbPath)
		done <- srv.ListenAndServe()
	}()
	select {
	case err = <-done:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-ctx.Done():
		drain, cancel := context.WithTimeout(context.Background(), c.Server.ShutdownTimeout)
		defer cancel()
		return srv.Shutdown(drain)
	}
	return nil
}

func (s *service) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /api/runs", s.listRuns)
	mux.HandleFunc("PUT /api/runs/{trace_id}", s.putRun)
	mux.HandleFunc("DELETE /api/runs/{trace_id}", s.deleteRun)
	mux.HandleFunc("PUT /api/measurements/{id}", s.putMeasurement)
	mux.HandleFunc("GET /api/measurements", s.listMeasurements)
	mux.HandleFunc("GET /api/run-measurements/{trace_id}", s.getRunMeasurements)
	mux.HandleFunc("PUT /api/evaluation-sets/{id}", s.putEvaluationSet)
	mux.HandleFunc("DELETE /api/evaluation-sets/{id}", s.deleteEvaluationSet)
	mux.HandleFunc("GET /api/run-retention/{trace_id}", s.getRunRetention)
	mux.HandleFunc("PUT /api/costs/{usage_id}", s.putCost)
	mux.HandleFunc("PUT /api/conversions", s.putConversion)
	mux.HandleFunc("DELETE /api/conversions", s.deleteConversion)
	mux.HandleFunc("GET /api/series", s.getSeries)
	mux.HandleFunc("PUT /api/config-references", s.putConfigReferences)
	mux.HandleFunc("GET /api/config-dependents", s.getConfigDependents)
	mux.HandleFunc("GET /api/config-dependencies", s.getConfigDependencies)
	mux.HandleFunc("PUT /api/config-versions", s.putConfigVersion)
	mux.HandleFunc("GET /api/config-versions", s.getConfigVersions)
	mux.HandleFunc("DELETE /api/config-versions", s.deleteConfigVersion)
	mux.HandleFunc("GET /api/config-entries", s.getConfigEntries)
	mux.HandleFunc("GET /api/config-version-head", s.getConfigVersionHead)
	mux.HandleFunc("GET /api/config-version-state", s.getConfigVersionState)
	mux.HandleFunc("GET /api/config-reference-migration/runs", s.listConfigReferenceMigrationRuns)
	mux.HandleFunc("POST /api/config-retirements/prepare", s.prepareConfigRetirement)
	mux.HandleFunc("POST /api/config-retirements/commit", s.commitConfigRetirement)
	mux.HandleFunc("POST /api/config-retirements/abort", s.abortConfigRetirement)
	mux.HandleFunc("POST /api/backfill", s.handleBackfill)
	mux.HandleFunc("POST /api/function-builds", s.postFunctionBuild)
	mux.HandleFunc("GET /api/function-builds/{id}", s.getFunctionBuild)
	mux.HandleFunc("DELETE /api/function-builds/{id}", s.deleteFunctionBuild)
	mux.HandleFunc("GET /api/function-builds/expired", s.listExpiredFunctionBuilds)
	mux.HandleFunc("POST /api/function-diagnostics", s.postFunctionDiagnostic)
	mux.HandleFunc("GET /api/function-diagnostics/{id}", s.getFunctionDiagnostic)
	mux.HandleFunc("GET /api/function-diagnostics", s.listFunctionDiagnostics)
	mux.HandleFunc("POST /api/function-artifacts", s.postRunArtifact)
	mux.HandleFunc("GET /api/function-artifacts/authorize", s.authorizeRunArtifact)
	return mux
}

func (s *service) listConfigReferenceMigrationRuns(w http.ResponseWriter, r *http.Request) {
	cursor := strings.TrimSpace(r.URL.Query().Get("cursor"))
	limit := s.config.Runs.DefaultLimit
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > s.config.Runs.MaxLimit {
			s.fail(w, http.StatusBadRequest, fmt.Errorf("limit must be between 1 and %d", s.config.Runs.MaxLimit))
			return
		}
		limit = parsed
	}
	rows, err := s.db.QueryContext(r.Context(), `SELECT trace_id FROM runs WHERE removed = 0 AND trace_id > ? ORDER BY trace_id LIMIT ?`, cursor, limit+1)
	if err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	defer closeLogged(s.log, "closing reference migration run rows", rows)
	type migrationRun struct {
		TraceID string `json:"trace_id"`
	}
	runs := []migrationRun{}
	for rows.Next() {
		var run migrationRun
		if err = rows.Scan(&run.TraceID); err != nil {
			s.fail(w, http.StatusInternalServerError, err)
			return
		}
		runs = append(runs, run)
	}
	if err = rows.Err(); err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	nextCursor := ""
	if len(runs) > limit {
		nextCursor = runs[limit-1].TraceID
		runs = runs[:limit]
	}
	writeJSON(w, http.StatusOK, map[string]any{"runs": runs, "next_cursor": nextCursor})
}

func (s *service) putRun(w http.ResponseWriter, r *http.Request) {
	traceID := strings.TrimSpace(r.PathValue("trace_id"))
	if traceID == "" {
		s.fail(w, http.StatusBadRequest, errors.New("trace_id is required"))
		return
	}
	var row RunRow
	if err := s.decodeJSON(r, &row); err != nil {
		s.fail(w, http.StatusBadRequest, err)
		return
	}
	row.TraceID = traceID
	if err := s.upsertRun(r.Context(), &row, false); err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, row)
}

func (s *service) upsertRun(ctx context.Context, row *RunRow, removed bool) error {
	if row.TraceID == "" {
		return errors.New("trace_id is required")
	}
	if row.Status == "" {
		row.Status = "Running"
	} else {
		row.Status = titleStatus(row.Status)
	}
	removedInt := 0
	if removed {
		removedInt = 1
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO runs (trace_id, workflow, workflow_version, started_at, finished_at, status, started_by, input_artifact, source, removed)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(trace_id) DO UPDATE SET
			workflow         = CASE WHEN excluded.workflow != '' THEN excluded.workflow ELSE runs.workflow END,
			workflow_version = CASE WHEN excluded.workflow_version > 0 THEN excluded.workflow_version ELSE runs.workflow_version END,
			started_at       = CASE WHEN excluded.started_at != '' THEN excluded.started_at ELSE runs.started_at END,
			finished_at      = CASE WHEN excluded.finished_at != '' THEN excluded.finished_at ELSE runs.finished_at END,
			status           = CASE WHEN excluded.status != '' THEN excluded.status ELSE runs.status END,
			started_by       = CASE WHEN excluded.started_by != '' THEN excluded.started_by ELSE runs.started_by END,
			input_artifact   = CASE WHEN excluded.input_artifact != '' THEN excluded.input_artifact ELSE runs.input_artifact END,
			source           = CASE WHEN excluded.source != '' THEN excluded.source ELSE runs.source END,
			removed          = CASE WHEN excluded.removed = 1 THEN 1 ELSE runs.removed END
	`, row.TraceID, row.Workflow, row.WorkflowVersion, row.Started, row.Finished, row.Status, row.StartedBy, row.InputArtifact, row.Source, removedInt)
	return err
}

func (s *service) deleteRun(w http.ResponseWriter, r *http.Request) {
	traceID := strings.TrimSpace(r.PathValue("trace_id"))
	if traceID == "" {
		s.fail(w, http.StatusBadRequest, errors.New("trace_id is required"))
		return
	}
	// Mark as removed instead of hard-deleting so Metrics outcome filters still know how
	// historical runs ended even after their run folders were cleaned up.
	_, err := s.db.ExecContext(r.Context(), `UPDATE runs SET removed = 1 WHERE trace_id = ?`, traceID)
	if err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	if _, err := s.db.ExecContext(r.Context(), `DELETE FROM function_diagnostics WHERE trace_id = ?`, traceID); err != nil {
		s.log.Warn("deleting function diagnostics for removed run failed", "trace_id", traceID, "error", err)
	}
	if _, err := s.db.ExecContext(r.Context(), `DELETE FROM run_artifacts WHERE trace_id = ?`, traceID); err != nil {
		s.log.Warn("deleting run artifacts for removed run failed", "trace_id", traceID, "error", err)
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *service) listRuns(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	since := strings.TrimSpace(q.Get("since"))
	startedAfter := strings.TrimSpace(q.Get("started_after"))
	startedBefore := strings.TrimSpace(q.Get("started_before"))
	if since != "" && startedAfter != "" {
		s.fail(w, http.StatusBadRequest, errors.New("since and started_after cannot be used together"))
		return
	}
	if startedAfter == "" {
		startedAfter = since
	}
	var afterTime, beforeTime time.Time
	if startedAfter != "" {
		var err error
		afterTime, err = time.Parse(time.RFC3339Nano, startedAfter)
		if err != nil {
			s.fail(w, http.StatusBadRequest, errors.New("started_after must be RFC3339"))
			return
		}
		startedAfter = afterTime.UTC().Format(time.RFC3339Nano)
	}
	if startedBefore != "" {
		var err error
		beforeTime, err = time.Parse(time.RFC3339Nano, startedBefore)
		if err != nil {
			s.fail(w, http.StatusBadRequest, errors.New("started_before must be RFC3339"))
			return
		}
		startedBefore = beforeTime.UTC().Format(time.RFC3339Nano)
	}
	if !afterTime.IsZero() && !beforeTime.IsZero() && afterTime.After(beforeTime) {
		s.fail(w, http.StatusBadRequest, errors.New("started_after must be at or before started_before"))
		return
	}
	workflow := strings.TrimSpace(q.Get("workflow"))
	status := strings.TrimSpace(q.Get("status"))
	source := strings.TrimSpace(q.Get("source"))
	workflowVersion := 0
	if rawVersion := strings.TrimSpace(q.Get("version")); rawVersion != "" {
		var err error
		workflowVersion, err = strconv.Atoi(rawVersion)
		if err != nil || workflowVersion < 1 {
			s.fail(w, http.StatusBadRequest, errors.New("version must be a positive integer"))
			return
		}
	}
	runLimit := s.config.Runs.DefaultLimit
	if rawLimit := strings.TrimSpace(q.Get("limit")); rawLimit != "" {
		n, err := strconv.Atoi(rawLimit)
		if err != nil || n <= 0 || n > s.config.Runs.MaxLimit {
			s.fail(w, http.StatusBadRequest, fmt.Errorf("limit must be between 1 and %d", s.config.Runs.MaxLimit))
			return
		}
		runLimit = n
	}
	const query = `
		SELECT trace_id, workflow, workflow_version, started_at, finished_at, status, started_by, input_artifact, source
		FROM runs
		WHERE removed = 0
		  AND (? = '' OR started_at >= ?)
		  AND (? = '' OR started_at <= ?)
		  AND (? = '' OR workflow = ?)
		  AND (? = '' OR LOWER(status) = LOWER(?))
		  AND (? = '' OR source = ?)
		  AND (? = 0 OR workflow_version = ?)
		ORDER BY started_at DESC, trace_id DESC
		LIMIT ?`
	rows, err := s.db.QueryContext(r.Context(), query, startedAfter, startedAfter, startedBefore, startedBefore, workflow, workflow, status, status, source, source, workflowVersion, workflowVersion, runLimit)
	if err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	defer closeLogged(s.log, "closing runs rows", rows)
	out := []RunRow{}
	for rows.Next() {
		var r RunRow
		if err := rows.Scan(&r.TraceID, &r.Workflow, &r.WorkflowVersion, &r.Started, &r.Finished, &r.Status, &r.StartedBy, &r.InputArtifact, &r.Source); err != nil {
			s.fail(w, http.StatusInternalServerError, err)
			return
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"runs": out})
}

func (s *service) putMeasurement(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		s.fail(w, http.StatusBadRequest, errors.New("id is required"))
		return
	}
	var m MeasurementRow
	if err := s.decodeJSON(r, &m); err != nil {
		s.fail(w, http.StatusBadRequest, err)
		return
	}
	m.ID = id
	if err := s.upsertMeasurement(r.Context(), &m); err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, m)
}

func (s *service) upsertMeasurement(ctx context.Context, m *MeasurementRow) error {
	if m.ID == "" || m.Kind == "" {
		return errors.New("id and kind are required")
	}
	if m.TraceID == "" && m.TargetTraceID != "" {
		m.TraceID = m.TargetTraceID
	}
	hasText := 0
	if m.HasText {
		hasText = 1
	}
	var boolVal *int
	if m.BoolValue != nil {
		v := 0
		if *m.BoolValue {
			v = 1
		}
		boolVal = &v
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO measurements (
			id, kind, trace_id, execution_id, workflow, agent, vendor, model, effort, occurred_at,
			input_tokens, output_tokens, cached_input_tokens, uncached_input_tokens, reasoning_tokens,
			duration_ms, metric_name, number_value, has_text, bool_value,
			producer_trace_id, target_trace_id, artifact_id, status
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			kind = excluded.kind,
			trace_id = excluded.trace_id,
			execution_id = excluded.execution_id,
			workflow = excluded.workflow,
			agent = excluded.agent,
			vendor = excluded.vendor,
			model = excluded.model,
			effort = excluded.effort,
			occurred_at = excluded.occurred_at,
			input_tokens = excluded.input_tokens,
			output_tokens = excluded.output_tokens,
			cached_input_tokens = excluded.cached_input_tokens,
			uncached_input_tokens = excluded.uncached_input_tokens,
			reasoning_tokens = excluded.reasoning_tokens,
			duration_ms = excluded.duration_ms,
			metric_name = excluded.metric_name,
			number_value = excluded.number_value,
			has_text = excluded.has_text,
			bool_value = excluded.bool_value,
			producer_trace_id = excluded.producer_trace_id,
			target_trace_id = excluded.target_trace_id,
			artifact_id = excluded.artifact_id,
			status = excluded.status
	`,
		m.ID, m.Kind, m.TraceID, m.ExecutionID, m.Workflow, m.Agent, m.Vendor, m.Model, m.Effort, normalizeRFC3339(m.OccurredAt),
		m.InputTokens, m.OutputTokens, m.CachedInputTokens, m.UncachedInputTokens, m.ReasoningTokens,
		m.DurationMS, m.MetricName, m.NumberValue, hasText, boolVal,
		m.ProducerTraceID, m.TargetTraceID, m.ArtifactID, m.Status,
	)
	return err
}

func (s *service) listMeasurements(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	kind := strings.TrimSpace(q.Get("kind"))
	traceID := strings.TrimSpace(q.Get("trace_id"))
	if traceID != "" && !measurementTraceID.MatchString(traceID) {
		s.fail(w, http.StatusBadRequest, errors.New("trace_id must be 32 lowercase hex characters"))
		return
	}
	from := normalizeRFC3339(q.Get("from"))
	to := normalizeRFC3339(q.Get("to"))
	pageSize := s.config.Measurements.DefaultPageSize
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 || n > s.config.Measurements.MaxPageSize {
			s.fail(w, http.StatusBadRequest, fmt.Errorf("limit must be between 1 and %d", s.config.Measurements.MaxPageSize))
			return
		}
		pageSize = n
	}
	offset := 0
	if cursor := strings.TrimSpace(q.Get("cursor")); cursor != "" {
		n, err := strconv.Atoi(cursor)
		if err != nil || n < 0 {
			s.fail(w, http.StatusBadRequest, errors.New("invalid cursor"))
			return
		}
		offset = n
	}
	const query = `
		SELECT id, kind, trace_id, execution_id, workflow, agent, vendor, model, effort, occurred_at,
		       input_tokens, output_tokens, cached_input_tokens, uncached_input_tokens, reasoning_tokens,
		       duration_ms, metric_name, number_value, has_text, bool_value,
		       producer_trace_id, target_trace_id, artifact_id, status
		FROM measurements
		WHERE (? = '' OR kind = ?)
		  AND (? = '' OR trace_id = ?)
		  AND (? = '' OR occurred_at >= ?)
		  AND (? = '' OR occurred_at <= ?)
		ORDER BY occurred_at DESC, id DESC
		LIMIT ? OFFSET ?`
	rows, err := s.db.QueryContext(r.Context(), query, kind, kind, traceID, traceID, from, from, to, to, pageSize+1, offset)
	if err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	defer closeLogged(s.log, "closing measurement rows", rows)
	items := []MeasurementRow{}
	for rows.Next() {
		var m MeasurementRow
		var hasText int
		var boolVal sql.NullInt64
		if err := rows.Scan(
			&m.ID, &m.Kind, &m.TraceID, &m.ExecutionID, &m.Workflow, &m.Agent, &m.Vendor, &m.Model, &m.Effort, &m.OccurredAt,
			&m.InputTokens, &m.OutputTokens, &m.CachedInputTokens, &m.UncachedInputTokens, &m.ReasoningTokens,
			&m.DurationMS, &m.MetricName, &m.NumberValue, &hasText, &boolVal,
			&m.ProducerTraceID, &m.TargetTraceID, &m.ArtifactID, &m.Status,
		); err != nil {
			s.fail(w, http.StatusInternalServerError, err)
			return
		}
		m.HasText = hasText != 0
		if boolVal.Valid {
			v := boolVal.Int64 != 0
			m.BoolValue = &v
		}
		items = append(items, m)
	}
	if err := rows.Err(); err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	nextCursor := ""
	if len(items) > pageSize {
		items = items[:pageSize]
		nextCursor = strconv.Itoa(offset + pageSize)
	}
	writeJSON(w, http.StatusOK, map[string]any{"measurements": items, "next_cursor": nextCursor})
}

func (s *service) putCost(w http.ResponseWriter, r *http.Request) {
	usageID := strings.TrimSpace(r.PathValue("usage_id"))
	if usageID == "" {
		s.fail(w, http.StatusBadRequest, errors.New("usage_id is required"))
		return
	}
	var c CostRow
	if err := s.decodeJSON(r, &c); err != nil {
		s.fail(w, http.StatusBadRequest, err)
		return
	}
	c.UsageID = usageID
	if err := s.upsertCost(r.Context(), &c); err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

func (s *service) upsertCost(ctx context.Context, c *CostRow) error {
	if c.UsageID == "" {
		return errors.New("usage_id is required")
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO costs (usage_id, amount_numerator, amount_denominator, currency, status, generation)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(usage_id) DO UPDATE SET
			amount_numerator   = CASE WHEN excluded.generation >= costs.generation THEN excluded.amount_numerator ELSE costs.amount_numerator END,
			amount_denominator = CASE WHEN excluded.generation >= costs.generation THEN excluded.amount_denominator ELSE costs.amount_denominator END,
			currency           = CASE WHEN excluded.generation >= costs.generation THEN excluded.currency ELSE costs.currency END,
			status             = CASE WHEN excluded.generation >= costs.generation THEN excluded.status ELSE costs.status END,
			generation         = CASE WHEN excluded.generation >= costs.generation THEN excluded.generation ELSE costs.generation END
	`, c.UsageID, c.AmountNumerator, c.AmountDenominator, c.Currency, c.Status, c.Generation)
	return err
}

func (s *service) putConversion(w http.ResponseWriter, r *http.Request) {
	var c ConversionRow
	if err := s.decodeJSON(r, &c); err != nil {
		s.fail(w, http.StatusBadRequest, err)
		return
	}
	if c.FromCurrency == "" || c.ToCurrency == "" || c.Rate == "" {
		s.fail(w, http.StatusBadRequest, errors.New("from_currency, to_currency, and rate are required"))
		return
	}
	if err := s.upsertConversion(r.Context(), &c); err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

func (s *service) upsertConversion(ctx context.Context, c *ConversionRow) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO conversions (from_currency, to_currency, rate) VALUES (?, ?, ?)
		ON CONFLICT(from_currency, to_currency) DO UPDATE SET rate = excluded.rate
	`, c.FromCurrency, c.ToCurrency, c.Rate)
	return err
}

func (s *service) deleteConversion(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	from, to := strings.TrimSpace(q.Get("from_currency")), strings.TrimSpace(q.Get("to_currency"))
	if from == "" || to == "" {
		s.fail(w, http.StatusBadRequest, errors.New("from_currency and to_currency are required"))
		return
	}
	if _, err := s.db.ExecContext(r.Context(), `DELETE FROM conversions WHERE from_currency = ? AND to_currency = ?`, from, to); err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func normalizeRFC3339(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t.UTC().Format(time.RFC3339Nano)
	}
	return raw
}

func (s *service) decodeJSON(r *http.Request, dst any) (err error) {
	defer func() { err = closeAfter(err, r.Body) }()
	return json.NewDecoder(io.LimitReader(r.Body, s.config.Server.MaxBodyBytes)).Decode(dst)
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(value); err != nil {
		slog.Error("writing JSON response", "error", err)
	}
}

// closeAfter closes c and joins any close error with err.
func closeAfter(err error, c io.Closer) error {
	if closeErr := c.Close(); closeErr != nil {
		return errors.Join(err, closeErr)
	}
	return err
}

// closeLogged closes c and logs any error when the caller cannot return it.
func closeLogged(log *slog.Logger, msg string, c io.Closer) {
	if err := c.Close(); err != nil {
		if log == nil {
			log = slog.Default()
		}
		log.Error(msg, "error", err)
	}
}

func (s *service) fail(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

func requiredEnv(key string) (string, error) {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v, nil
	}
	return "", fmt.Errorf("%s is required", key)
}
