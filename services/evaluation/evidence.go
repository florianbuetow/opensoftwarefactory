package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

type indexedMeasurementPage struct {
	NextCursor   string        `json:"next_cursor"`
	Measurements []Measurement `json:"measurements"`
}

func (s *service) readExecutionEvidence(w http.ResponseWriter, r *http.Request) {
	traceID, executionID, ok := s.validateEvidenceScope(w, r)
	if !ok {
		return
	}
	limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil || limit < 1 || limit > 500 {
		s.fail(w, http.StatusBadRequest, errors.New("limit must be between 1 and 500"))
		return
	}
	cursor := strings.TrimSpace(r.URL.Query().Get("cursor"))
	if len(cursor) > 2048 {
		s.fail(w, http.StatusBadRequest, errors.New("cursor is too long"))
		return
	}
	scope, err := s.executionScope(r.Context(), executionID)
	if errors.Is(err, errNotFound) {
		s.fail(w, http.StatusNotFound, errors.New("workflow execution not found"))
		return
	}
	if err != nil {
		s.dependencyFailure(w, err)
		return
	}
	if scope.TraceID != traceID {
		s.fail(w, http.StatusForbidden, errors.New("execution does not belong to trace"))
		return
	}
	page, err := s.indexedExecutionMeasurements(r, traceID, cursor, limit)
	if err != nil {
		s.dependencyFailure(w, err)
		return
	}
	spans := make([]Measurement, 0, len(page.Measurements))
	artifacts := []map[string]string{}
	seenArtifacts := map[string]bool{}
	for i := range page.Measurements {
		measurement := &page.Measurements[i]
		if measurement.ExecutionID != executionID {
			continue
		}
		spans = append(spans, *measurement)
		if measurement.ArtifactID != "" && artifactInScope(measurement.ArtifactID, scope.ArtifactPrefix) && !seenArtifacts[measurement.ArtifactID] {
			seenArtifacts[measurement.ArtifactID] = true
			artifacts = append(artifacts, map[string]string{"artifact_id": measurement.ArtifactID})
		}
	}
	status := "available"
	if len(spans) == 0 && page.NextCursor == "" {
		status = "unknown"
	} else if page.NextCursor != "" {
		status = "partial"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"trace_id": traceID, "execution_id": executionID, "spans": spans, "artifacts": artifacts,
		"source_status": status, "query_complete": page.NextCursor == "", "next_cursor": page.NextCursor,
	})
}

func (s *service) validateEvidenceScope(w http.ResponseWriter, r *http.Request) (traceID, executionID string, ok bool) {
	traceID = strings.TrimSpace(r.URL.Query().Get("trace_id"))
	executionID = strings.TrimSpace(r.URL.Query().Get("execution_id"))
	if !isTraceID(traceID) {
		s.fail(w, http.StatusBadRequest, errors.New("trace_id must be 32 lowercase hex characters"))
		return "", "", false
	}
	if !validRecordID(executionID) {
		s.fail(w, http.StatusBadRequest, errors.New("execution_id is invalid"))
		return "", "", false
	}
	return traceID, executionID, true
}

func (s *service) indexedExecutionMeasurements(r *http.Request, traceID, cursor string, limit int) (indexedMeasurementPage, error) {
	if s.sqldb == "" || s.http == nil {
		return indexedMeasurementPage{}, errors.New("measurement index is unavailable")
	}
	base, err := url.Parse(s.sqldb)
	if err != nil {
		return indexedMeasurementPage{}, err
	}
	base.Path = strings.TrimRight(base.Path, "/") + "/api/measurements"
	query := url.Values{"trace_id": {traceID}, "limit": {strconv.Itoa(limit)}}
	if cursor != "" {
		query.Set("cursor", cursor)
	}
	base.RawQuery = query.Encode()
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, base.String(), http.NoBody)
	if err != nil {
		return indexedMeasurementPage{}, err
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return indexedMeasurementPage{}, err
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil && s.log != nil {
			s.log.Warn("closing indexed evidence response failed", "error", closeErr)
		}
	}()
	if resp.StatusCode/100 != 2 {
		return indexedMeasurementPage{}, fmt.Errorf("measurement index returned %s", resp.Status)
	}
	var rawPage indexedMeasurementRawPage
	decoder := json.NewDecoder(io.LimitReader(resp.Body, s.settings.MaxJSONResponseBytes))
	decoder.UseNumber()
	if decodeErr := decoder.Decode(&rawPage); decodeErr != nil {
		return indexedMeasurementPage{}, decodeErr
	}
	measurements, err := s.hydrateIndexedMeasurements(r.Context(), rawPage.Measurements)
	if err != nil {
		return indexedMeasurementPage{}, err
	}
	return indexedMeasurementPage{NextCursor: rawPage.NextCursor, Measurements: measurements}, nil
}

func validEvidenceArtifact(id string) bool {
	for _, segment := range strings.Split(id, "/") {
		if !validRecordID(segment) {
			return false
		}
	}
	return true
}

func (s *service) readExecutionArtifact(w http.ResponseWriter, r *http.Request) {
	traceID, executionID, ok := s.validateEvidenceScope(w, r)
	if !ok {
		return
	}
	artifactID := strings.TrimSpace(r.URL.Query().Get("artifact_id"))
	if !validEvidenceArtifact(artifactID) {
		s.fail(w, http.StatusBadRequest, errors.New("artifact_id is invalid"))
		return
	}
	scope, err := s.executionScope(r.Context(), executionID)
	if errors.Is(err, errNotFound) {
		s.fail(w, http.StatusNotFound, errors.New("workflow execution not found"))
		return
	}
	if err != nil {
		s.dependencyFailure(w, err)
		return
	}
	if scope.TraceID != traceID || !artifactInScope(artifactID, scope.ArtifactPrefix) {
		s.fail(w, http.StatusForbidden, errors.New("artifact outside target execution"))
		return
	}
	limit := s.settings.MaxJSONResponseBytes / 2
	object, size, err := s.readObjectLimited(r.Context(), artifactID, limit)
	if errors.Is(err, errNotFound) {
		s.fail(w, http.StatusNotFound, errors.New("artifact not found"))
		return
	}
	if err != nil {
		s.dependencyFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"trace_id": traceID, "execution_id": executionID, "artifact_id": artifactID,
		"content": string(object.Data), "size": size, "truncated": size > int64(len(object.Data)),
	})
}

func (s *service) listWorkflowEvidenceTraces(w http.ResponseWriter, r *http.Request) {
	workflow := strings.TrimSpace(r.URL.Query().Get("workflow"))
	version, err := strconv.Atoi(r.URL.Query().Get("workflow_version"))
	if workflow == "" || version < 1 || err != nil {
		s.fail(w, http.StatusBadRequest, errors.New("workflow and positive workflow_version are required"))
		return
	}
	if s.sqldb == "" || s.http == nil {
		s.fail(w, http.StatusServiceUnavailable, errors.New("run index is unavailable"))
		return
	}
	base, err := url.Parse(s.sqldb)
	if err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	base.Path = strings.TrimRight(base.Path, "/") + "/api/runs"
	base.RawQuery = url.Values{
		"workflow": {workflow}, "version": {strconv.Itoa(version)}, "status": {"Completed"},
		"limit": {strconv.Itoa(s.settings.RunMaxLimit)},
	}.Encode()
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, base.String(), http.NoBody)
	if err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	resp, err := s.http.Do(req)
	if err != nil {
		s.dependencyFailure(w, err)
		return
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil && s.log != nil {
			s.log.Warn("closing indexed run response failed", "error", closeErr)
		}
	}()
	if resp.StatusCode/100 != 2 {
		s.fail(w, http.StatusBadGateway, fmt.Errorf("run index returned %s", resp.Status))
		return
	}
	var page struct {
		NextCursor string `json:"next_cursor"`
		Runs       []struct {
			TraceID string `json:"trace_id"`
		} `json:"runs"`
	}
	if err = json.NewDecoder(io.LimitReader(resp.Body, s.settings.MaxJSONResponseBytes)).Decode(&page); err != nil {
		s.fail(w, http.StatusBadGateway, err)
		return
	}
	traces := make([]map[string]string, 0, len(page.Runs))
	for _, run := range page.Runs {
		if !isTraceID(run.TraceID) {
			s.fail(w, http.StatusBadGateway, errors.New("run index returned invalid trace id"))
			return
		}
		object, readErr := s.readObject(r.Context(), "runs/"+run.TraceID+"/run.json")
		if readErr != nil {
			s.dependencyFailure(w, readErr)
			return
		}
		var record struct {
			ExecutionID   string `json:"execution_id"`
			InputArtifact string `json:"input_artifact"`
		}
		if json.Unmarshal(object.Data, &record) != nil || record.ExecutionID == "" || record.InputArtifact == "" {
			s.fail(w, http.StatusBadGateway, errors.New("stored run evidence is invalid"))
			return
		}
		traces = append(traces, map[string]string{
			"trace_id": run.TraceID, "execution_id": record.ExecutionID, "input_artifact_id": record.InputArtifact,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"traces": traces, "query_complete": page.NextCursor == "", "next_cursor": page.NextCursor,
	})
}
