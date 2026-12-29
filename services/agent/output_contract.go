package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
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

func makeExtractionRequest(req *StepRequest, agentRef string, contract OutputContract) *extractionRequest {
	if req.TargetTraceID == "" || req.TargetExecutionID == "" {
		return nil
	}
	producer := req.ProducerTraceID
	if producer == "" {
		producer = req.TraceID
	}
	return &extractionRequest{
		ProducerTraceID: producer, TargetTraceID: req.TargetTraceID, TargetExecutionID: req.TargetExecutionID,
		ArtifactID: req.OutputArtifact, AgentRef: agentRef, MappingVersion: agentRef, Mappings: contract.Mappings,
	}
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

// schema constrains direct object fields without interpreting nested pointers as
// top-level property names. validateOutput checks all pointers on the artifact.
func (c *OutputContract) schema() map[string]any {
	properties := map[string]any{}
	var required []string
	for _, mapping := range c.Mappings {
		path, ok := strings.CutPrefix(mapping.Path, "/")
		if !ok || strings.Contains(path, "/") {
			continue
		}
		key := strings.NewReplacer("~1", "/", "~0", "~").Replace(path)
		if _, exists := properties[key]; !exists {
			required = append(required, key)
		}
		properties[key] = map[string]string{"type": mapping.Type}
	}
	schema := map[string]any{"type": jsonTypeObject}
	if len(required) > 0 {
		schema["properties"], schema["required"] = properties, required
	}
	return schema
}
