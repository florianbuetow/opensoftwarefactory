package main

import (
	"errors"
	"io"
	"net/http"
)

// getSeries forwards GET /api/series to sqldb.
func (s *service) getSeries(w http.ResponseWriter, r *http.Request) {
	s.proxySQLDBGet(w, r, "/api/series")
}

func (s *service) proxySQLDBGet(w http.ResponseWriter, r *http.Request, path string) {
	if s.sqldb == "" {
		s.fail(w, http.StatusServiceUnavailable, errors.New("sqldb is not configured"))
		return
	}
	req, err := s.newRequest(r.Context(), s.sqldb, http.MethodGet, path, http.NoBody)
	if err != nil {
		s.dependencyFailure(w, err)
		return
	}
	req.URL.RawQuery = r.URL.RawQuery
	resp, err := s.http.Do(req)
	if err != nil {
		s.dependencyFailure(w, err)
		return
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil && s.log != nil {
			s.log.Warn("closing sqldb response failed", "path", path, "error", closeErr)
		}
	}()
	body, err := io.ReadAll(io.LimitReader(resp.Body, s.settings.MaxJSONResponseBytes))
	if err != nil {
		s.dependencyFailure(w, err)
		return
	}
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	} else {
		w.Header().Set("Content-Type", "application/json")
	}
	w.WriteHeader(resp.StatusCode)
	if _, writeErr := w.Write(body); writeErr != nil && s.log != nil {
		s.log.Warn("writing sqldb proxy response failed", "path", path, "error", writeErr)
	}
}
