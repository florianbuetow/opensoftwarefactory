package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
)

type runRetention struct {
	TraceID        string `json:"trace_id"`
	EvaluationSets []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"evaluation_sets"`
	Retained bool `json:"retained"`
}

func (s *server) runRetention(ctx context.Context, trace string) (out runRetention, err error) {
	if s.evaluationURL == "" || s.httpClient == nil {
		return out, errors.New("evaluation retention service is unavailable")
	}
	requestCtx, cancel := context.WithTimeout(ctx, s.registryTimeout)
	defer cancel()
	endpoint := strings.TrimRight(s.evaluationURL, "/") + "/api/run-retention/" + url.PathEscape(trace)
	req, err := http.NewRequestWithContext(requestCtx, http.MethodGet, endpoint, http.NoBody)
	if err != nil {
		return out, err
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return out, err
	}
	defer func() { err = errors.Join(err, resp.Body.Close()) }()
	if resp.StatusCode != http.StatusOK {
		return out, errors.New("evaluation retention service refused the query")
	}
	if decodeErr := json.NewDecoder(io.LimitReader(resp.Body, s.maxBodyBytes)).Decode(&out); decodeErr != nil {
		return out, decodeErr
	}
	if out.TraceID != trace || out.EvaluationSets == nil {
		return out, errors.New("evaluation retention service returned an invalid answer")
	}
	return out, nil
}
