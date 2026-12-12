package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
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

func (s *service) syncMeasurementToSQLDB(ctx context.Context, raw json.RawMessage) {
	if s.sqldb == "" || s.http == nil || len(raw) == 0 {
		return
	}
	var meta struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(raw, &meta) != nil || meta.ID == "" {
		return
	}
	s.sendSQLDB(ctx, http.MethodPut, "/api/measurements/"+url.PathEscape(meta.ID), nil, raw, "syncing measurement to sqldb", "id", meta.ID)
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
