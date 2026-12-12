package main

import (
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
	s.proxyMeasurementIndex(w, r, "/api/measurements?"+values.Encode())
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

func (s *service) proxyMeasurementIndex(w http.ResponseWriter, r *http.Request, path string) {
	if s.sqldb == "" || s.http == nil {
		s.fail(w, http.StatusServiceUnavailable, errors.New("measurement index is unavailable"))
		return
	}
	base, err := url.Parse(s.sqldb)
	if err != nil {
		s.fail(w, http.StatusInternalServerError, errors.New("measurement index URL is invalid"))
		return
	}
	rawPath, rawQuery, _ := strings.Cut(path, "?")
	base.Path = strings.TrimRight(base.Path, "/") + rawPath
	base.RawQuery = rawQuery
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, base.String(), http.NoBody)
	if err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	resp, err := s.http.Do(req)
	if err != nil {
		s.fail(w, http.StatusBadGateway, errors.New("measurement index is unreachable"))
		return
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil && s.log != nil {
			s.log.Warn("closing run measurement response failed", "error", closeErr)
		}
	}()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, s.settings.MaxJSONResponseBytes+1))
	if err != nil {
		s.fail(w, http.StatusBadGateway, err)
		return
	}
	if int64(len(raw)) > s.settings.MaxJSONResponseBytes {
		s.fail(w, http.StatusBadGateway, errors.New("measurement index response is too large"))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	if _, err = w.Write(raw); err != nil && s.log != nil {
		s.log.Warn("writing run measurement response failed", "error", err)
	}
}
