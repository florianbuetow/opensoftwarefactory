package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

var errPrecondition = errors.New("blob revision precondition failed")

type storedObject struct {
	Created  time.Time
	Revision string
	Data     []byte
}

// closeAfter closes c and adds a failed Close to the error the caller returns.
func closeAfter(err error, c io.Closer) error {
	if closeErr := c.Close(); closeErr != nil {
		return errors.Join(err, closeErr)
	}
	return err
}

func (s *service) newRequest(ctx context.Context, base, method, path string, body io.Reader) (*http.Request, error) {
	baseURL, err := url.Parse(base)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, baseURL.String(), body)
	if err != nil {
		return nil, err
	}
	req.URL.Path = strings.TrimRight(baseURL.Path, "/") + path
	return req, nil
}

func (s *service) readObject(ctx context.Context, id string) (object storedObject, err error) {
	req, err := s.newRequest(ctx, s.blobs, http.MethodGet, "/blobs/"+id, http.NoBody)
	if err != nil {
		return storedObject{}, err
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return storedObject{}, err
	}
	defer func() { err = closeAfter(err, resp.Body) }()
	if resp.StatusCode == http.StatusNotFound {
		return storedObject{}, errNotFound
	}
	if resp.StatusCode/100 != 2 {
		return storedObject{}, fmt.Errorf("reading blob %s: %s", id, resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, s.settings.MaxBlobBytes))
	if err != nil {
		return storedObject{}, err
	}
	var created time.Time
	if rawCreated := resp.Header.Get("X-Created"); rawCreated != "" {
		var parseErr error
		created, parseErr = time.Parse(time.RFC3339Nano, rawCreated)
		if parseErr != nil {
			return storedObject{}, fmt.Errorf("parsing X-Created header for blob %s: %w", id, parseErr)
		}
	}
	return storedObject{Data: data, Revision: trimETag(resp.Header.Get("ETag")), Created: created}, nil
}

func (s *service) readObjectLimited(ctx context.Context, id string, limit int64) (object storedObject, size int64, err error) {
	req, err := s.newRequest(ctx, s.blobs, http.MethodGet, "/blobs/"+id, http.NoBody)
	if err != nil {
		return storedObject{}, 0, err
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return storedObject{}, 0, err
	}
	defer func() { err = closeAfter(err, resp.Body) }()
	if resp.StatusCode == 404 {
		return storedObject{}, 0, errNotFound
	}
	if resp.StatusCode/100 != 2 {
		return storedObject{}, 0, fmt.Errorf("reading blob %s: %s", id, resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return storedObject{}, 0, err
	}
	var total int64
	if rawLen := resp.Header.Get("Content-Length"); rawLen != "" {
		var parseErr error
		total, parseErr = strconv.ParseInt(rawLen, 10, 64)
		if parseErr != nil {
			return storedObject{}, 0, fmt.Errorf("parsing Content-Length header for blob %s: %w", id, parseErr)
		}
	}
	if total <= 0 {
		total = int64(len(data))
	}
	var created time.Time
	if rawCreated := resp.Header.Get("X-Created"); rawCreated != "" {
		var parseErr error
		created, parseErr = time.Parse(time.RFC3339Nano, rawCreated)
		if parseErr != nil {
			return storedObject{}, 0, fmt.Errorf("parsing X-Created header for blob %s: %w", id, parseErr)
		}
	}
	return storedObject{Data: data, Revision: trimETag(resp.Header.Get("ETag")), Created: created}, total, nil
}

func (s *service) writeObject(ctx context.Context, id string, value any, condition string) (revision string, err error) {
	data, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	req, err := s.newRequest(ctx, s.blobs, http.MethodPut, "/blobs/"+id, bytes.NewReader(data))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Creator", "evaluation")
	if condition == "*" {
		req.Header.Set("If-None-Match", "*")
	} else if condition != "" {
		req.Header.Set("If-Match", quoteETag(condition))
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { err = closeAfter(err, resp.Body) }()
	if resp.StatusCode == http.StatusPreconditionFailed {
		return "", errPrecondition
	}
	if resp.StatusCode == http.StatusBadRequest {
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, s.settings.MaxErrorBodyBytes))
		if readErr != nil {
			return "", fmt.Errorf("invalid conditional blob write (reading error body failed: %w)", readErr)
		}
		return "", fmt.Errorf("invalid conditional blob write: %s", strings.TrimSpace(string(body)))
	}
	if resp.StatusCode/100 != 2 {
		return "", fmt.Errorf("writing blob %s: %s", id, resp.Status)
	}
	return trimETag(resp.Header.Get("ETag")), nil
}

func closedOperationPhase(phase string) bool {
	return phase == opComplete || phase == opCancelled
}

func (s *service) finishOperation(ctx context.Context, activeID, revision string, operation *mutationOperation) error {
	if !closedOperationPhase(operation.Phase) {
		return fmt.Errorf("operation %s is not complete or cancelled", operation.ID)
	}
	if _, err := s.writeObject(ctx, activeID, operation, revision); err != nil {
		return err
	}
	err := s.deleteObject(ctx, activeID)
	if errors.Is(err, errNotFound) {
		return nil
	}
	return err
}

func (s *service) deleteObject(ctx context.Context, id string) (err error) {
	req, err := s.newRequest(ctx, s.blobs, http.MethodDelete, "/blobs/"+id, http.NoBody)
	if err != nil {
		return err
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { err = closeAfter(err, resp.Body) }()
	if resp.StatusCode == http.StatusNotFound {
		return errNotFound
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("deleting blob %s: %s", id, resp.Status)
	}
	return nil
}

func trimETag(v string) string  { return strings.Trim(strings.TrimSpace(v), `"`) }
func quoteETag(v string) string { return `"` + trimETag(v) + `"` }

type blobListing struct {
	Directories []string `json:"directories"`
	Objects     []struct {
		ID string `json:"id"`
	} `json:"objects"`
}

// executionScope is the orchestrator's ledger record of one workflow
// execution. Evaluation only reads it.
type executionScope struct {
	StartedAt         time.Time  `json:"started_at"`
	ClosedAt          *time.Time `json:"closed_at,omitempty"`
	ExecutionID       string     `json:"execution_id"`
	TraceID           string     `json:"trace_id"`
	ParentExecutionID string     `json:"parent_execution_id,omitempty"`
	Workflow          string     `json:"workflow"`
	ArtifactPrefix    string     `json:"artifact_prefix"`
	Status            string     `json:"status"`
	SchemaVersion     int        `json:"schema_version"`
	WorkflowVersion   int        `json:"workflow_version"`
}

func (s *service) executionScope(ctx context.Context, executionID string) (executionScope, error) {
	object, err := s.readObject(ctx, "workflow-executions/"+executionID+".json")
	if err != nil {
		return executionScope{}, err
	}
	var scope executionScope
	if json.Unmarshal(object.Data, &scope) != nil || scope.SchemaVersion != 1 || scope.ExecutionID != executionID || scope.TraceID == "" || scope.ArtifactPrefix == "" {
		return executionScope{}, errors.New("invalid workflow execution ledger record")
	}
	return scope, nil
}

func (s *service) executionForArtifact(ctx context.Context, traceID, artifact string) (executionScope, error) {
	ids, err := s.listObjects(ctx, "workflow-executions")
	if err != nil {
		return executionScope{}, err
	}
	var matches []executionScope
	for _, id := range ids {
		object, e := s.readObject(ctx, id)
		if e != nil {
			return executionScope{}, e
		}
		var scope executionScope
		if json.Unmarshal(object.Data, &scope) == nil && scope.TraceID == traceID && artifactInScope(artifact, scope.ArtifactPrefix) {
			matches = append(matches, scope)
		}
	}
	if len(matches) == 0 {
		return executionScope{}, errNotFound
	}
	sort.Slice(matches, func(i, j int) bool { return len(matches[i].ArtifactPrefix) > len(matches[j].ArtifactPrefix) })
	if len(matches) > 1 && len(matches[0].ArtifactPrefix) == len(matches[1].ArtifactPrefix) {
		return executionScope{}, errors.New("artifact execution scope is ambiguous")
	}
	return matches[0], nil
}

func artifactInScope(artifact, prefix string) bool {
	return artifact == prefix || strings.HasPrefix(artifact, strings.TrimRight(prefix, "/")+"/")
}

func (s *service) listObjects(ctx context.Context, prefix string) ([]string, error) {
	var listing blobListing
	if err := s.getJSON(ctx, s.blobs, "/list/"+prefix, &listing); err != nil {
		if errors.Is(err, errNotFound) {
			return nil, nil
		}
		return nil, err
	}
	ids := make([]string, 0, len(listing.Objects))
	for _, object := range listing.Objects {
		ids = append(ids, object.ID)
	}
	return ids, nil
}

func (s *service) decodeStrictJSON(w http.ResponseWriter, r *http.Request, out any) error {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, s.settings.MaxRequestBodyBytes))
	decoder.UseNumber()
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(out); err != nil {
		return fmt.Errorf("malformed JSON: %w", err)
	}
	if decoder.Decode(&struct{}{}) != io.EOF {
		return errors.New("malformed JSON: multiple values")
	}
	return nil
}
