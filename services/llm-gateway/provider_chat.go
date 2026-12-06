package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

type providerChatMessage struct {
	Role      string `json:"role"`
	Content   string `json:"content"`
	Reasoning string `json:"reasoning,omitempty"`
}

type providerChatRequest struct {
	Model    string                `json:"model"`
	Messages []providerChatMessage `json:"messages"`
}

type chatUsageSummary struct {
	PromptTokens     *int64 `json:"prompt_tokens,omitempty"`
	CompletionTokens *int64 `json:"completion_tokens,omitempty"`
	TotalTokens      *int64 `json:"total_tokens,omitempty"`
}

type providerChatResponse struct {
	Usage           *chatUsageSummary   `json:"usage,omitempty"`
	TokensPerSecond *float64            `json:"tokens_per_second,omitempty"`
	Message         providerChatMessage `json:"message"`
	FinishReason    string              `json:"finish_reason,omitempty"`
	DurationMS      int64               `json:"duration_ms"`
	GenerationMS    int64               `json:"generation_ms"`
}

type upstreamUsagePayload struct {
	PromptTokens     *int64 `json:"prompt_tokens"`
	CompletionTokens *int64 `json:"completion_tokens"`
	InputTokens      *int64 `json:"input_tokens"`
	OutputTokens     *int64 `json:"output_tokens"`
	TotalTokens      *int64 `json:"total_tokens"`
}

type upstreamSpeedStats struct {
	TokensPerSecond *float64 `json:"tokens_per_second"`
}

type upstreamTimings struct {
	PredictedPerSecond *float64 `json:"predicted_per_second"`
}

func (u *upstreamUsagePayload) summary() *chatUsageSummary {
	if u == nil {
		return nil
	}
	prompt := u.PromptTokens
	if prompt == nil {
		prompt = u.InputTokens
	}
	completion := u.CompletionTokens
	if completion == nil {
		completion = u.OutputTokens
	}
	total := u.TotalTokens
	if total == nil && prompt != nil && completion != nil {
		sum := *prompt + *completion
		total = &sum
	}
	if prompt == nil && completion == nil && total == nil {
		return nil
	}
	return &chatUsageSummary{
		PromptTokens:     prompt,
		CompletionTokens: completion,
		TotalTokens:      total,
	}
}

func extractReportedTPS(stats *upstreamSpeedStats, timings *upstreamTimings) *float64 {
	if stats != nil && stats.TokensPerSecond != nil && *stats.TokensPerSecond > 0 {
		v := *stats.TokensPerSecond
		return &v
	}
	if timings != nil && timings.PredictedPerSecond != nil && *timings.PredictedPerSecond > 0 {
		v := *timings.PredictedPerSecond
		return &v
	}
	return nil
}

func computeTokensPerSecond(reported *float64, usage *chatUsageSummary, genMS int64) *float64 {
	if reported != nil && *reported > 0 {
		return reported
	}
	if usage != nil && usage.CompletionTokens != nil && *usage.CompletionTokens > 0 && genMS > 0 {
		v := float64(*usage.CompletionTokens) / (float64(genMS) / 1000.0)
		return &v
	}
	return nil
}

func decodeProviderChatRequest(r *http.Request, maxBodyBytes int64) (providerChatRequest, error) {
	var req providerChatRequest
	dec := json.NewDecoder(io.LimitReader(r.Body, maxBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return req, fmt.Errorf("invalid JSON request")
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return req, fmt.Errorf("expected one JSON object")
	}
	req.Model = strings.TrimSpace(req.Model)
	if req.Model == "" || strings.ContainsAny(req.Model, "\r\n") {
		return req, fmt.Errorf("a model is required")
	}
	if len(req.Messages) == 0 {
		return req, fmt.Errorf("at least one message is required")
	}
	for i := range req.Messages {
		msg := &req.Messages[i]
		msg.Role = strings.TrimSpace(msg.Role)
		switch msg.Role {
		case "system", "user", "assistant":
		default:
			return req, fmt.Errorf("unsupported message role")
		}
		if strings.TrimSpace(msg.Content) == "" {
			return req, fmt.Errorf("messages cannot be empty")
		}
	}
	return req, nil
}

func (g *Gateway) resolveProviderModel(p *Provider, requested string) string {
	g.mu.RLock()
	defer g.mu.RUnlock()
	active := p.Models
	if sel, ok := g.selections[p.Name]; ok {
		active = sel
	}
	if upstream, ok := active[requested]; ok && strings.TrimSpace(upstream) != "" {
		return upstream
	}
	return requested
}

// handleProviderChat forwards a single operator test chat turn through the chosen provider
// without requiring the model to be enabled in the agent catalog, returning streamed SSE
// deltas (with final usage and tok/s) or a single JSON completion for non-streaming providers.
func (g *Gateway) handleProviderChat(w http.ResponseWriter, r *http.Request, p *Provider) int {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		if err := apiError(w, http.StatusMethodNotAllowed, "Method not allowed", "invalid_request_error"); err != nil {
			g.log.ErrorContext(r.Context(), "provider chat error write failed", "error", err)
		}
		return http.StatusMethodNotAllowed
	}
	reqBody, err := decodeProviderChatRequest(r, g.limits.maxRequestBodyBytes)
	if err != nil {
		if writeErr := apiError(w, http.StatusBadRequest, err.Error(), "invalid_request_error"); writeErr != nil {
			g.log.ErrorContext(r.Context(), "provider chat error write failed", "error", writeErr)
		}
		return http.StatusBadRequest
	}
	upstreamModel := g.resolveProviderModel(p, reqBody.Model)
	forwardMessages := make([]map[string]string, len(reqBody.Messages))
	for i, m := range reqBody.Messages {
		forwardMessages[i] = map[string]string{"role": m.Role, "content": m.Content}
	}
	payload := map[string]any{
		"model":    upstreamModel,
		"messages": forwardMessages,
		"stream":   p.Streaming,
	}
	if p.Streaming {
		payload["stream_options"] = map[string]any{"include_usage": true}
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		if writeErr := apiError(w, http.StatusInternalServerError, "Unable to encode upstream request", "api_error"); writeErr != nil {
			g.log.ErrorContext(r.Context(), "provider chat error write failed", "error", writeErr)
		}
		return http.StatusInternalServerError
	}
	upstream, err := http.NewRequestWithContext(r.Context(), http.MethodPost, p.BaseURL+"/chat/completions", bytes.NewReader(encoded))
	if err != nil {
		if writeErr := apiError(w, http.StatusBadGateway, "Unable to construct upstream request", "api_error"); writeErr != nil {
			g.log.ErrorContext(r.Context(), "provider chat error write failed", "error", writeErr)
		}
		return http.StatusBadGateway
	}
	upstream.Header.Set("Content-Type", "application/json")
	upstream.Header.Set("Accept", "application/json")
	if p.Streaming {
		upstream.Header.Set("Accept", "text/event-stream, application/json")
	}
	authorize(upstream, p)

	started := time.Now()
	resp, err := g.transport.RoundTrip(upstream)
	if err != nil {
		if writeErr := apiError(w, http.StatusBadGateway, "Upstream connection failed", "api_error"); writeErr != nil {
			g.log.ErrorContext(r.Context(), "provider chat error write failed", "error", writeErr)
		}
		return http.StatusBadGateway
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			g.log.ErrorContext(r.Context(), "provider chat response close failed", "provider", p.Name, "error", closeErr)
		}
	}()

	if resp.StatusCode >= 400 {
		msg := upstreamErrorSummary(resp.Body, resp.StatusCode, g.limits.maxDrainBytes)
		if writeErr := apiError(w, resp.StatusCode, msg, "api_error"); writeErr != nil {
			g.log.ErrorContext(r.Context(), "provider chat error write failed", "error", writeErr)
		}
		return resp.StatusCode
	}

	if strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
		g.streamProviderChat(w, resp.Body, started)
		return http.StatusOK
	}
	return g.bufferedProviderChat(w, r, resp.Body, started)
}

func extractUpstreamError(raw []byte) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return ""
	}
	var parsed struct {
		Error any `json:"error"`
	}
	if json.Unmarshal(raw, &parsed) == nil {
		switch v := parsed.Error.(type) {
		case string:
			if msg := strings.TrimSpace(v); msg != "" {
				return msg
			}
		case map[string]any:
			msg, _ := v["message"].(string)
			msg = strings.TrimSpace(msg)
			code, _ := v["code"].(string)
			code = strings.TrimSpace(code)
			switch {
			case code != "" && msg != "" && code != msg:
				return fmt.Sprintf("[%s] %s", code, msg)
			case msg != "":
				return msg
			case code != "":
				return code
			}
		}
	}
	return trimmed
}

func upstreamErrorSummary(body io.Reader, statusCode int, maxBytes int64) string {
	raw, err := io.ReadAll(io.LimitReader(body, maxBytes))
	if err != nil {
		return fmt.Sprintf("upstream HTTP %d", statusCode)
	}
	if msg := extractUpstreamError(raw); msg != "" {
		return fmt.Sprintf("upstream HTTP %d: %s", statusCode, msg)
	}
	return fmt.Sprintf("upstream HTTP %d", statusCode)
}

type providerStreamChunk struct {
	Usage   *upstreamUsagePayload `json:"usage"`
	Stats   *upstreamSpeedStats   `json:"stats"`
	Timings *upstreamTimings      `json:"timings"`
	Error   *struct {
		Message string `json:"message"`
	} `json:"error"`
	Choices []struct {
		FinishReason *string `json:"finish_reason"`
		Delta        struct {
			Content          string `json:"content"`
			Reasoning        string `json:"reasoning"`
			ReasoningContent string `json:"reasoning_content"`
		} `json:"delta"`
	} `json:"choices"`
}

func (g *Gateway) streamProviderChat(w http.ResponseWriter, body io.Reader, started time.Time) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	fw := flushWriter{w}
	emit := func(v any) error {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(fw, "data: %s\n\n", b)
		return err
	}

	var contentBuf, reasoningBuf strings.Builder
	var finishReason string
	var usage *chatUsageSummary
	var reportedTPS *float64
	var firstTokenAt time.Time
	var chunkCount int

	processPayload := func(raw string) (done bool, writeErr error) {
		if raw == "" {
			return false, nil
		}
		if raw == "[DONE]" {
			return true, nil
		}
		var chunk providerStreamChunk
		if unmarshalErr := json.Unmarshal([]byte(raw), &chunk); unmarshalErr != nil {
			g.log.Warn("ignoring malformed upstream SSE chunk", "error", unmarshalErr)
			return false, nil
		}
		if chunk.Error != nil && strings.TrimSpace(chunk.Error.Message) != "" {
			return true, emit(map[string]any{"error": strings.TrimSpace(chunk.Error.Message)})
		}
		if u := chunk.Usage.summary(); u != nil {
			usage = u
		}
		if t := extractReportedTPS(chunk.Stats, chunk.Timings); t != nil {
			reportedTPS = t
		}
		var deltaText, reasoningText string
		for _, ch := range chunk.Choices {
			if ch.FinishReason != nil && *ch.FinishReason != "" {
				finishReason = *ch.FinishReason
			}
			deltaText += ch.Delta.Content
			rPart := ch.Delta.Reasoning
			if rPart == "" {
				rPart = ch.Delta.ReasoningContent
			}
			reasoningText += rPart
		}
		if deltaText != "" || reasoningText != "" {
			if firstTokenAt.IsZero() {
				firstTokenAt = time.Now()
			}
			chunkCount++
			contentBuf.WriteString(deltaText)
			reasoningBuf.WriteString(reasoningText)
			if err := emit(map[string]any{
				"delta":      deltaText,
				"reasoning":  reasoningText,
				"elapsed_ms": max(int64(1), time.Since(started).Milliseconds()),
			}); err != nil {
				return true, err
			}
		}
		return false, nil
	}

	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 64<<10), 1<<20)
	var dataLines []string
	var streamErr error
	for scanner.Scan() {
		line := strings.TrimSuffix(scanner.Text(), "\r")
		if line == "" {
			if len(dataLines) > 0 {
				done, wErr := processPayload(strings.Join(dataLines, "\n"))
				dataLines = dataLines[:0]
				if wErr != nil {
					return
				}
				if done {
					goto completed
				}
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if after, ok := strings.CutPrefix(line, "data:"); ok {
			dataLines = append(dataLines, strings.TrimSpace(after))
		}
	}
	if len(dataLines) > 0 {
		_, streamErr = processPayload(strings.Join(dataLines, "\n"))
	}
	if err := scanner.Err(); err != nil {
		if emitErr := emit(map[string]any{"error": fmt.Sprintf("stream read failed: %v", err)}); emitErr != nil {
			g.log.Error("provider chat error emit failed", "error", emitErr)
		}
		return
	}
	if streamErr != nil {
		return
	}

completed:
	finished := time.Now()
	durationMS := max(int64(1), finished.Sub(started).Milliseconds())
	generationMS := durationMS
	if !firstTokenAt.IsZero() && chunkCount > 1 {
		if gen := finished.Sub(firstTokenAt).Milliseconds(); gen > 0 {
			generationMS = gen
		}
	}
	type streamDoneEvent struct {
		Usage           *chatUsageSummary   `json:"usage,omitempty"`
		TokensPerSecond *float64            `json:"tokens_per_second,omitempty"`
		Message         providerChatMessage `json:"message"`
		FinishReason    string              `json:"finish_reason,omitempty"`
		DurationMS      int64               `json:"duration_ms"`
		GenerationMS    int64               `json:"generation_ms"`
		Done            bool                `json:"done"`
	}
	resp := streamDoneEvent{
		Usage:           usage,
		TokensPerSecond: computeTokensPerSecond(reportedTPS, usage, generationMS),
		Message: providerChatMessage{
			Role:      "assistant",
			Content:   contentBuf.String(),
			Reasoning: reasoningBuf.String(),
		},
		FinishReason: finishReason,
		DurationMS:   durationMS,
		GenerationMS: generationMS,
		Done:         true,
	}
	if err := emit(resp); err != nil {
		g.log.Error("provider chat terminal emit failed", "error", err)
	}
}

func (g *Gateway) bufferedProviderChat(w http.ResponseWriter, r *http.Request, body io.Reader, started time.Time) int {
	var parsed struct {
		Usage   *upstreamUsagePayload `json:"usage"`
		Stats   *upstreamSpeedStats   `json:"stats"`
		Timings *upstreamTimings      `json:"timings"`
		Choices []struct {
			Message struct {
				Role             string `json:"role"`
				Content          string `json:"content"`
				Reasoning        string `json:"reasoning"`
				ReasoningContent string `json:"reasoning_content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.NewDecoder(io.LimitReader(body, g.limits.maxProviderResponseBytes)).Decode(&parsed); err != nil || len(parsed.Choices) == 0 {
		if writeErr := apiError(w, http.StatusBadGateway, "Invalid upstream completion", "api_error"); writeErr != nil {
			g.log.ErrorContext(r.Context(), "provider chat error write failed", "error", writeErr)
		}
		return http.StatusBadGateway
	}
	choice := parsed.Choices[0]
	reasoning := choice.Message.Reasoning
	if reasoning == "" {
		reasoning = choice.Message.ReasoningContent
	}
	usage := parsed.Usage.summary()
	reportedTPS := extractReportedTPS(parsed.Stats, parsed.Timings)
	durationMS := max(int64(1), time.Since(started).Milliseconds())
	out := providerChatResponse{
		Message: providerChatMessage{
			Role:      "assistant",
			Content:   choice.Message.Content,
			Reasoning: reasoning,
		},
		Usage:           usage,
		FinishReason:    choice.FinishReason,
		DurationMS:      durationMS,
		GenerationMS:    durationMS,
		TokensPerSecond: computeTokensPerSecond(reportedTPS, usage, durationMS),
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(out); err != nil {
		g.log.ErrorContext(r.Context(), "provider chat response write failed", "error", err)
	}
	return http.StatusOK
}
