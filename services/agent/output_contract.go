package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// OutputContract is the part of agent.json that says what the agent's answer must contain.
type OutputContract struct {
	Format   string          `json:"format"`
	Mappings []OutputMapping `json:"mappings"`
}

// OutputMapping names one value of the answer by its JSON pointer and its type.
type OutputMapping struct {
	Path string `json:"path"`
	Name string `json:"name"`
	Type string `json:"type"`
}

func validateOutput(output string, contract OutputContract) string {
	var document any
	d := json.NewDecoder(strings.NewReader(output))
	d.UseNumber()
	if err := d.Decode(&document); err != nil {
		return "invalid JSON: " + err.Error()
	}
	var extra any
	if err := d.Decode(&extra); err != io.EOF {
		return "invalid JSON: expected one value"
	}
	for _, mapping := range contract.Mappings {
		value, ok := resolveJSONPointer(document, mapping.Path)
		if !ok {
			return fmt.Sprintf("mapping %q: path %q is missing", mapping.Name, mapping.Path)
		}
		switch mapping.Type {
		case "number":
			if _, ok := value.(json.Number); !ok {
				return fmt.Sprintf("mapping %q: path %q is not a number", mapping.Name, mapping.Path)
			}
		case "string":
			if _, ok := value.(string); !ok {
				return fmt.Sprintf("mapping %q: path %q is not a string", mapping.Name, mapping.Path)
			}
		}
	}
	return outputValid
}

// outputValid is the validation result of an answer that meets its output contract.
const outputValid = "valid"

func resolveJSONPointer(document any, pointer string) (any, bool) {
	if pointer == "" {
		return document, true
	}
	if !strings.HasPrefix(pointer, "/") {
		return nil, false
	}
	value := document
	for _, raw := range strings.Split(pointer[1:], "/") {
		part := strings.ReplaceAll(strings.ReplaceAll(raw, "~1", "/"), "~0", "~")
		switch current := value.(type) {
		case map[string]any:
			var ok bool
			value, ok = current[part]
			if !ok {
				return nil, false
			}
		case []any:
			index, err := strconv.Atoi(part)
			if err != nil || index < 0 || index >= len(current) {
				return nil, false
			}
			value = current[index]
		default:
			return nil, false
		}
	}
	return value, true
}

type extractionRequest struct {
	ProducerTraceID   string          `json:"producer_trace_id"`
	TargetTraceID     string          `json:"target_trace_id"`
	TargetExecutionID string          `json:"target_execution_id"`
	ArtifactID        string          `json:"artifact_id"`
	AgentRef          string          `json:"agent_ref"`
	MappingVersion    string          `json:"mapping_version"`
	Mappings          []OutputMapping `json:"mappings"`
}

type extractionIntent struct {
	ID         string            `json:"id"`
	Validation string            `json:"validation"`
	CreatedAt  time.Time         `json:"created_at"`
	UpdatedAt  time.Time         `json:"updated_at"`
	Status     string            `json:"status"`
	LastError  string            `json:"last_error,omitempty"`
	Request    extractionRequest `json:"request"`
}

// The statuses of an extraction intent.
const (
	intentPending   = "pending"
	intentFailed    = "failed"
	intentDelivered = "delivered"
)

type extractionPending struct {
	IntentID string `json:"intent_id"`
}

const (
	extractionIntentPrefix  = "judge-extractions"
	extractionPendingPrefix = "judge-extractions-pending"
)

func makeExtractionIntent(req *StepRequest, agentRef string, contract OutputContract, validation string) (*extractionIntent, error) {
	if req.TargetTraceID == "" || req.TargetExecutionID == "" {
		return nil, nil
	}
	producer := req.ProducerTraceID
	if producer == "" {
		producer = req.TraceID
	}
	payload := extractionRequest{
		ProducerTraceID: producer, TargetTraceID: req.TargetTraceID, TargetExecutionID: req.TargetExecutionID,
		ArtifactID: req.OutputArtifact, AgentRef: agentRef, MappingVersion: agentRef, Mappings: contract.Mappings,
	}
	payloadData, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshaling extraction payload: %w", err)
	}
	sum := sha256.Sum256(payloadData)
	id := fmt.Sprintf("%x", sum[:])
	now := time.Now().UTC()
	return &extractionIntent{ID: id, Request: payload, Validation: validation, CreatedAt: now, UpdatedAt: now, Status: intentPending}, nil
}

func (s *Service) deliverExtraction(ctx context.Context, intent *extractionIntent, traceID string, log *slog.Logger) {
	if intent == nil {
		return
	}
	durableCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.Settings.ExtractionDeliveryTimeout)
	defer cancel()
	if err := s.persistExtractionIntent(durableCtx, intent, traceID, true); err != nil {
		log.Error("judge extraction intent persistence failed", "error", err)
		return
	}
	if err := s.submitExtraction(durableCtx, &intent.Request); err != nil {
		intent.Status = intentFailed
		intent.LastError = err.Error()
		intent.UpdatedAt = time.Now().UTC()
		if persistErr := s.persistExtractionIntent(durableCtx, intent, traceID, false); persistErr != nil {
			log.Error("persisting failed extraction intent failed", "artifact", intent.Request.ArtifactID, "error", persistErr)
		}
		log.Error("judge extraction delivery failed", "artifact", intent.Request.ArtifactID, "error", err)
		return
	}
	intent.Status = intentDelivered
	intent.LastError = ""
	intent.UpdatedAt = time.Now().UTC()
	if err := s.persistExtractionIntent(durableCtx, intent, traceID, false); err != nil {
		log.Error("persisting delivered extraction intent failed", "artifact", intent.Request.ArtifactID, "error", err)
	}
	if store, ok := s.Store.(PrefixStore); ok {
		if err := store.Delete(durableCtx, extractionPendingPrefix+"/"+intent.ID+".json"); err != nil {
			log.Warn("deleting pending extraction marker failed", "artifact", intent.Request.ArtifactID, "error", err)
		}
	}
	log.Info("judge extraction submitted", "artifact", intent.Request.ArtifactID, "target_trace_id", intent.Request.TargetTraceID, "validation", intent.Validation)
}

func (s *Service) persistExtractionIntent(ctx context.Context, intent *extractionIntent, traceID string, createPending bool) error {
	data, err := json.Marshal(intent)
	if err != nil {
		return err
	}
	err = s.Store.Put(ctx, extractionIntentPrefix+"/"+intent.ID+".json", data, Meta{Creator: "agent:" + intent.Request.AgentRef, TraceID: traceID})
	if err != nil {
		return err
	}
	if createPending {
		marker, err := json.Marshal(extractionPending{IntentID: extractionIntentPrefix + "/" + intent.ID + ".json"})
		if err != nil {
			return err
		}
		return s.Store.Put(ctx, extractionPendingPrefix+"/"+intent.ID+".json", marker, Meta{Creator: "agent:" + intent.Request.AgentRef, TraceID: traceID})
	}
	return nil
}

func (s *Service) submitExtraction(ctx context.Context, payload *extractionRequest) (err error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	deliveryCtx, cancel := context.WithTimeout(ctx, s.Settings.ExtractionDeliveryTimeout)
	defer cancel()
	endpoint := strings.TrimRight(s.EvaluationURL, "/") + "/api/extractions"
	httpReq, err := http.NewRequestWithContext(deliveryCtx, http.MethodPost, endpoint, bytes.NewReader(data))
	if err != nil {
		return err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := s.HTTP.Do(httpReq)
	if err != nil {
		return err
	}
	defer func() { err = closeAfter(err, resp.Body) }()
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, s.Settings.MaxExtractionResponseBytes))
	if readErr != nil {
		return fmt.Errorf("reading evaluation extraction response (%s): %w", resp.Status, readErr)
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("evaluation extraction: %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	return nil
}

func (s *Service) replayExtractionIntents(ctx context.Context) error {
	store, ok := s.Store.(PrefixStore)
	if !ok {
		return nil
	}
	ids, err := store.List(ctx, extractionPendingPrefix)
	if err != nil {
		return err
	}
	var failures []string
	for _, id := range ids {
		data, err := store.Get(ctx, id)
		if err != nil {
			failures = append(failures, err.Error())
			continue
		}
		var pending extractionPending
		if json.Unmarshal(data, &pending) != nil {
			failures = append(failures, "invalid intent "+id)
			continue
		}
		intentData, err := store.Get(ctx, pending.IntentID)
		if err != nil {
			failures = append(failures, err.Error())
			continue
		}
		var intent extractionIntent
		if json.Unmarshal(intentData, &intent) != nil {
			failures = append(failures, "invalid extraction record "+pending.IntentID)
			continue
		}
		if intent.Status == intentDelivered {
			if err := store.Delete(ctx, id); err != nil {
				failures = append(failures, err.Error())
			}
			continue
		}
		if err := s.submitExtraction(ctx, &intent.Request); err != nil {
			intent.Status = intentFailed
			intent.LastError = err.Error()
			intent.UpdatedAt = time.Now().UTC()
			if persistErr := s.persistExtractionIntent(ctx, &intent, "", false); persistErr != nil {
				failures = append(failures, persistErr.Error())
			}
			failures = append(failures, err.Error())
			continue
		}
		intent.Status = intentDelivered
		intent.LastError = ""
		intent.UpdatedAt = time.Now().UTC()
		if err := s.persistExtractionIntent(ctx, &intent, "", false); err != nil {
			failures = append(failures, err.Error())
			continue
		}
		if err := store.Delete(ctx, extractionPendingPrefix+"/"+intent.ID+".json"); err != nil {
			failures = append(failures, err.Error())
		}
	}
	if len(failures) > 0 {
		return fmt.Errorf("extraction replay: %s", strings.Join(failures, "; "))
	}
	return nil
}

func (s *Service) reconcileExtractionIntents(ctx context.Context, limit int) error {
	store, ok := s.Store.(PrefixStore)
	if !ok {
		return nil
	}
	ids, err := store.List(ctx, extractionIntentPrefix)
	if err != nil {
		return err
	}
	if len(ids) == 0 {
		return nil
	}
	s.reconcileMu.Lock()
	start := s.intentReconcileOffset % len(ids)
	count := min(limit, len(ids))
	s.intentReconcileOffset = (start + count) % len(ids)
	s.reconcileMu.Unlock()
	for i := 0; i < count; i++ {
		id := ids[(start+i)%len(ids)]
		data, err := store.Get(ctx, id)
		if err != nil {
			return err
		}
		var intent extractionIntent
		if json.Unmarshal(data, &intent) != nil {
			return fmt.Errorf("invalid extraction record %s", id)
		}
		if intent.Status == intentDelivered {
			continue
		}
		marker, err := json.Marshal(extractionPending{IntentID: id})
		if err != nil {
			return err
		}
		if err := s.Store.Put(ctx, extractionPendingPrefix+"/"+intent.ID+".json", marker, Meta{Creator: "agent:" + intent.Request.AgentRef}); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) reconcileCompletedRunObligations(ctx context.Context, limit int) error {
	store, ok := s.Store.(TreeStore)
	if !ok {
		return nil
	}
	s.reconcileMu.Lock()
	defer s.reconcileMu.Unlock()
	if len(s.reconcileDirs) == 0 {
		s.reconcileDirs = []string{"D:runs"}
	}
	var failures []string
	for processed := 0; processed < limit && len(s.reconcileDirs) > 0; processed++ {
		item := s.reconcileDirs[0]
		s.reconcileDirs = s.reconcileDirs[1:]
		if strings.HasPrefix(item, "D:") {
			dir := strings.TrimPrefix(item, "D:")
			dirs, objects, err := store.ListChildren(ctx, dir)
			if err != nil {
				failures = append(failures, err.Error())
				continue
			}
			for _, child := range dirs {
				s.reconcileDirs = append(s.reconcileDirs, "D:"+child)
			}
			for _, object := range objects {
				s.reconcileDirs = append(s.reconcileDirs, "O:"+object)
			}
			continue
		}
		id := strings.TrimPrefix(item, "O:")
		if !strings.HasSuffix(id, ".run.json") || strings.Contains(id, ".attempt-") {
			continue
		}
		data, err := store.Get(ctx, id)
		if err != nil {
			failures = append(failures, err.Error())
			continue
		}
		var record RunRecord
		if json.Unmarshal(data, &record) != nil || record.Status != statusCompleted || record.ExtractionObligation == nil || record.ExtractionObligation.Status == intentDelivered {
			continue
		}
		s.deliverExtraction(ctx, record.ExtractionObligation, record.TraceID, s.Logger)
		output := strings.TrimSuffix(id, ".run.json")
		if err := s.persistRunRecord(&record, output, Meta{Creator: "agent:" + record.Agent, TraceID: record.TraceID}); err != nil {
			failures = append(failures, err.Error())
		}
	}
	if len(failures) > 0 {
		return fmt.Errorf("completed extraction reconciliation: %s", strings.Join(failures, "; "))
	}
	return nil
}

func (s *Service) replayExtractionLoop(ctx context.Context) {
	ticker := time.NewTicker(s.Settings.ExtractionReplayInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			replayCtx, cancel := context.WithTimeout(ctx, s.Settings.ExtractionReplayTimeout)
			if err := s.reconcileExtractionIntents(replayCtx, 100); err != nil {
				s.Logger.Warn("judge extraction intent reconciliation incomplete", "error", err)
			}
			if err := s.reconcileCompletedRunObligations(replayCtx, 100); err != nil {
				s.Logger.Warn("completed judge extraction reconciliation incomplete", "error", err)
			}
			if err := s.replayExtractionIntents(replayCtx); err != nil {
				s.Logger.Warn("judge extraction replay incomplete", "error", err)
			}
			cancel()
		}
	}
}
