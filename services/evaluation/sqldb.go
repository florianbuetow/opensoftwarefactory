package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

func (s *service) putEvaluationSetIndex(ctx context.Context, set *EvaluationSet) (err error) {
	if s.sqldb == "" || s.http == nil {
		return fmt.Errorf("evaluation set index is unavailable")
	}
	runIDs := make([]string, 0, len(set.Runs))
	for i := range set.Runs {
		runIDs = append(runIDs, set.Runs[i].TraceID)
	}
	raw, err := json.Marshal(map[string]any{"id": set.ID, "name": set.Name, "run_ids": runIDs})
	if err != nil {
		return err
	}
	req, err := s.newRequest(ctx, s.sqldb, http.MethodPut, "/api/evaluation-sets/"+url.PathEscape(set.ID), bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.http.Do(req)
	if err != nil {
		return fmt.Errorf("indexing evaluation set: %w", err)
	}
	defer func() { err = closeAfter(err, resp.Body) }()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("indexing evaluation set: %s", resp.Status)
	}
	return nil
}

func (s *service) deleteEvaluationSetIndex(ctx context.Context, id string) (err error) {
	if s.sqldb == "" || s.http == nil {
		return fmt.Errorf("evaluation set index is unavailable")
	}
	req, err := s.newRequest(ctx, s.sqldb, http.MethodDelete, "/api/evaluation-sets/"+url.PathEscape(id), http.NoBody)
	if err != nil {
		return err
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { err = closeAfter(err, resp.Body) }()
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusNotFound {
		return fmt.Errorf("deleting evaluation set index: %s", resp.Status)
	}
	return nil
}

func (s *service) sendSQLDB(ctx context.Context, method, path string, query url.Values, body []byte, action string, attrs ...any) {
	reqCtx, cancel := context.WithTimeout(ctx, s.settings.SQLDBTimeout)
	defer cancel()
	var reader io.Reader = http.NoBody
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := s.newRequest(reqCtx, s.sqldb, method, path, reader)
	if err != nil {
		if s.log != nil {
			s.log.Warn(action+" request build failed", append(attrs, "error", err)...)
		}
		return
	}
	if query != nil {
		req.URL.RawQuery = query.Encode()
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.http.Do(req)
	if err != nil {
		if s.log != nil {
			s.log.Warn(action+" failed", append(attrs, "error", err)...)
		}
		return
	}
	if closeErr := resp.Body.Close(); closeErr != nil && s.log != nil {
		s.log.Warn(action+" response close failed", append(attrs, "error", closeErr)...)
	}
}

type sqldbMeasurementRow struct {
	ID                  string      `json:"id"`
	Kind                string      `json:"kind"`
	TraceID             string      `json:"trace_id,omitempty"`
	ExecutionID         string      `json:"execution_id,omitempty"`
	Workflow            string      `json:"workflow,omitempty"`
	Agent               string      `json:"agent,omitempty"`
	Vendor              string      `json:"vendor,omitempty"`
	Model               string      `json:"model,omitempty"`
	Effort              string      `json:"effort,omitempty"`
	OccurredAt          string      `json:"occurred_at,omitempty"`
	InputTokens         *int64      `json:"input_tokens,omitempty"`
	OutputTokens        *int64      `json:"output_tokens,omitempty"`
	CachedInputTokens   *int64      `json:"cached_input_tokens,omitempty"`
	UncachedInputTokens *int64      `json:"uncached_input_tokens,omitempty"`
	ReasoningTokens     *int64      `json:"reasoning_tokens,omitempty"`
	DurationMS          *int64      `json:"duration_ms,omitempty"`
	MetricName          string      `json:"metric_name,omitempty"`
	NumberValue         json.Number `json:"number_value,omitempty"`
	ProducerTraceID     string      `json:"producer_trace_id,omitempty"`
	TargetTraceID       string      `json:"target_trace_id,omitempty"`
	ArtifactID          string      `json:"artifact_id,omitempty"`
	Status              string      `json:"status,omitempty"`
	HasText             bool        `json:"has_text"`
}

type indexedMeasurementRow struct {
	Measurement
	HasText bool `json:"has_text,omitempty"`
}

type indexedMeasurementRawPage struct {
	NextCursor   string                  `json:"next_cursor"`
	Measurements []indexedMeasurementRow `json:"measurements"`
}

func needsMeasurementHydration(row *indexedMeasurementRow) bool {
	return row.HasText || row.Status == statusMissing || row.Status == statusInvalid
}

func (s *service) hydrateIndexedMeasurements(ctx context.Context, rows []indexedMeasurementRow) ([]Measurement, error) {
	out := make([]Measurement, len(rows))
	ids := make([]string, 0)
	seen := make(map[string]struct{})
	needIdx := make([]int, 0)
	for i := range rows {
		out[i] = rows[i].Measurement
		if !needsMeasurementHydration(&rows[i]) {
			continue
		}
		if rows[i].Kind == "" || rows[i].ID == "" {
			return nil, fmt.Errorf("indexed measurement missing kind or id for hydration")
		}
		objectID := measurementObject(rows[i].Kind, rows[i].ID)
		needIdx = append(needIdx, i)
		if _, dup := seen[objectID]; !dup {
			seen[objectID] = struct{}{}
			ids = append(ids, objectID)
		}
	}
	if len(ids) == 0 {
		return out, nil
	}
	blobs, err := s.readObjectsBatch(ctx, ids)
	if err != nil {
		return nil, err
	}
	for _, i := range needIdx {
		objectID := measurementObject(rows[i].Kind, rows[i].ID)
		raw, ok := blobs[objectID]
		if !ok {
			continue
		}
		var canonical struct {
			TextValue *string  `json:"text_value,omitempty"`
			Missing   []string `json:"missing"`
		}
		if err := json.Unmarshal(raw, &canonical); err != nil {
			return nil, fmt.Errorf("decoding measurement blob %s: %w", objectID, err)
		}
		out[i].TextValue = canonical.TextValue
		out[i].Missing = canonical.Missing
	}
	return out, nil
}

func (s *service) syncMeasurementToSQLDB(ctx context.Context, m *Measurement) {
	if s.sqldb == "" || s.http == nil || m == nil || m.ID == "" {
		return
	}
	occurredAt := ""
	if !m.OccurredAt.IsZero() {
		occurredAt = m.OccurredAt.UTC().Format(time.RFC3339Nano)
	}
	row := sqldbMeasurementRow{
		ID:                  m.ID,
		Kind:                m.Kind,
		TraceID:             m.TraceID,
		ExecutionID:         m.ExecutionID,
		Workflow:            m.Workflow,
		Agent:               m.Agent,
		Vendor:              m.Vendor,
		Model:               m.Model,
		Effort:              m.Effort,
		OccurredAt:          occurredAt,
		InputTokens:         m.InputTokens,
		OutputTokens:        m.OutputTokens,
		CachedInputTokens:   m.CachedInputTokens,
		UncachedInputTokens: m.UncachedInputTokens,
		ReasoningTokens:     m.ReasoningTokens,
		DurationMS:          m.DurationMS,
		MetricName:          m.MetricName,
		NumberValue:         m.NumberValue,
		ProducerTraceID:     m.ProducerTraceID,
		TargetTraceID:       m.TargetTraceID,
		ArtifactID:          m.ArtifactID,
		Status:              m.Status,
		HasText:             m.TextValue != nil,
	}
	raw, err := json.Marshal(row)
	if err != nil {
		if s.log != nil {
			s.log.Warn("marshaling measurement for sqldb failed", "id", m.ID, "error", err)
		}
		return
	}
	s.sendSQLDB(ctx, http.MethodPut, "/api/measurements/"+url.PathEscape(m.ID), nil, raw, "syncing measurement to sqldb", "id", m.ID)
}

func (s *service) syncCostToSQLDB(ctx context.Context, cost *CurrentCost) {
	if s.sqldb == "" || s.http == nil || cost == nil || cost.UsageID == "" {
		return
	}
	raw, err := json.Marshal(cost)
	if err != nil {
		if s.log != nil {
			s.log.Warn("marshaling cost for sqldb failed", "usage_id", cost.UsageID, "error", err)
		}
		return
	}
	s.sendSQLDB(ctx, http.MethodPut, "/api/costs/"+url.PathEscape(cost.UsageID), nil, raw, "syncing cost to sqldb", "usage_id", cost.UsageID)
}

func (s *service) syncConversionToSQLDB(ctx context.Context, c *Conversion) {
	if s.sqldb == "" || s.http == nil || c == nil {
		return
	}
	raw, err := json.Marshal(c)
	if err != nil {
		if s.log != nil {
			s.log.Warn("marshaling conversion for sqldb failed", "from", c.FromCurrency, "to", c.ToCurrency, "error", err)
		}
		return
	}
	s.sendSQLDB(ctx, http.MethodPut, "/api/conversions", nil, raw, "syncing conversion to sqldb", "from", c.FromCurrency, "to", c.ToCurrency)
}

func (s *service) deleteConversionFromSQLDB(ctx context.Context, key ConversionKey) {
	if s.sqldb == "" || s.http == nil {
		return
	}
	query := url.Values{"from_currency": {key.FromCurrency}, "to_currency": {key.ToCurrency}}
	s.sendSQLDB(ctx, http.MethodDelete, "/api/conversions", query, nil, "deleting conversion from sqldb", "from", key.FromCurrency, "to", key.ToCurrency)
}
