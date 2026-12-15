package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

func (s *service) getIndexedMeasurements(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	traceID := strings.TrimSpace(q.Get("trace_id"))
	if traceID != "" && !isTraceID(traceID) {
		s.fail(w, http.StatusBadRequest, errors.New("trace_id must be 32 lowercase hex characters"))
		return
	}
	kind := strings.TrimSpace(q.Get("kind"))
	if kind != "" && kind != kindUsage && kind != kindExecution && kind != kindJudge {
		s.fail(w, http.StatusBadRequest, errors.New("kind must be usage, execution, or judge"))
		return
	}
	limit := strings.TrimSpace(q.Get("limit"))
	if n, err := strconv.Atoi(limit); err != nil || n < 1 || n > s.settings.MeasurementMaxLimit {
		s.fail(w, http.StatusBadRequest, errors.New("limit is outside the configured measurement bounds"))
		return
	}
	values := url.Values{"limit": {limit}}
	if traceID != "" {
		values.Set("trace_id", traceID)
	}
	if kind != "" {
		values.Set("kind", kind)
	}
	status, raw, ok := s.fetchMeasurementIndex(w, r, "/api/measurements?"+values.Encode())
	if !ok {
		return
	}
	if status/100 != 2 {
		s.writeRawJSON(w, status, raw, "writing indexed measurements error response failed")
		return
	}
	var rawPage indexedMeasurementRawPage
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&rawPage); err != nil {
		s.fail(w, http.StatusBadGateway, err)
		return
	}
	measurements, err := s.hydrateIndexedMeasurements(r.Context(), rawPage.Measurements)
	if err != nil {
		s.fail(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, indexedMeasurementPage{NextCursor: rawPage.NextCursor, Measurements: measurements})
}

func (s *service) getRunRetention(w http.ResponseWriter, r *http.Request) {
	traceID := r.PathValue("trace_id")
	if !isTraceID(traceID) {
		s.fail(w, http.StatusBadRequest, errors.New("trace id must be 32 lowercase hex characters"))
		return
	}
	s.proxyMeasurementIndex(w, r, "/api/run-retention/"+traceID)
}

// getRunMeasurements exposes sqldb's indexed aggregate without allowing agents
// to address sqldb or choose an arbitrary internal path.
func (s *service) getRunMeasurements(w http.ResponseWriter, r *http.Request) {
	traceID := r.PathValue("trace_id")
	if !isTraceID(traceID) {
		s.fail(w, http.StatusBadRequest, errors.New("trace id must be 32 lowercase hex characters"))
		return
	}
	s.proxyMeasurementIndex(w, r, "/api/run-measurements/"+traceID)
}

func (s *service) fetchMeasurementIndex(w http.ResponseWriter, r *http.Request, path string) (status int, raw []byte, ok bool) {
	if s.sqldb == "" || s.http == nil {
		s.fail(w, http.StatusServiceUnavailable, errors.New("measurement index is unavailable"))
		return 0, nil, false
	}
	base, err := url.Parse(s.sqldb)
	if err != nil {
		s.fail(w, http.StatusInternalServerError, errors.New("measurement index URL is invalid"))
		return 0, nil, false
	}
	rawPath, rawQuery, _ := strings.Cut(path, "?")
	base.Path = strings.TrimRight(base.Path, "/") + rawPath
	base.RawQuery = rawQuery
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, base.String(), http.NoBody)
	if err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return 0, nil, false
	}
	resp, err := s.http.Do(req)
	if err != nil {
		s.fail(w, http.StatusBadGateway, errors.New("measurement index is unreachable"))
		return 0, nil, false
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil && s.log != nil {
			s.log.Warn("closing run measurement response failed", "error", closeErr)
		}
	}()
	raw, err = io.ReadAll(io.LimitReader(resp.Body, s.settings.MaxJSONResponseBytes+1))
	if err != nil {
		s.fail(w, http.StatusBadGateway, err)
		return 0, nil, false
	}
	if int64(len(raw)) > s.settings.MaxJSONResponseBytes {
		s.fail(w, http.StatusBadGateway, errors.New("measurement index response is too large"))
		return 0, nil, false
	}
	return resp.StatusCode, raw, true
}

func (s *service) proxyMeasurementIndex(w http.ResponseWriter, r *http.Request, path string) {
	status, raw, ok := s.fetchMeasurementIndex(w, r, path)
	if !ok {
		return
	}
	s.writeRawJSON(w, status, raw, "writing run measurement response failed")
}

func (s *service) writeRawJSON(w http.ResponseWriter, status int, raw []byte, logMsg string) {
	var payload any
	if err := json.Unmarshal(raw, &payload); err != nil {
		s.fail(w, http.StatusBadGateway, errors.New("measurement index returned invalid JSON"))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(payload); err != nil && s.log != nil {
		s.log.Warn(logMsg, "error", err)
	}
}
