package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const selectionPrefix string = "llm-gateway/providers/"

// DiscoveredModel describes one model offered or configured on an upstream provider.
type DiscoveredModel struct {
	ID              string   `json:"id"`
	Alias           string   `json:"alias,omitempty"`
	Name            string   `json:"name,omitempty"`
	Family          string   `json:"family,omitempty"`
	Parameters      string   `json:"parameters,omitempty"`
	Version         string   `json:"version,omitempty"`
	Quantization    string   `json:"quantization,omitempty"`
	Format          string   `json:"format,omitempty"`
	Pricing         string   `json:"pricing,omitempty"`
	Capabilities    []string `json:"capabilities,omitempty"`
	SizeBytes       int64    `json:"size_bytes,omitempty"`
	ContextWindow   int      `json:"context_window,omitempty"`
	MaxOutputTokens int      `json:"max_output_tokens,omitempty"`
	Enabled         bool     `json:"enabled"`
	Available       bool     `json:"available"`
	Configured      bool     `json:"configured"`
	Free            bool     `json:"free,omitempty"`
}

// ProviderSummary describes one configured LLM gateway provider without exposing credentials.
type ProviderSummary struct {
	Name          string `json:"name"`
	BaseURL       string `json:"base_url"`
	AuthType      string `json:"auth_type"`
	EnabledCount  int    `json:"enabled_count"`
	Streaming     bool   `json:"streaming"`
	OverrideSaved bool   `json:"override_saved"`
}

type providerSelection struct {
	Models   map[string]string `json:"models"`
	Disabled []string          `json:"disabled,omitempty"`
}

var (
	paramPattern   = regexp.MustCompile(`(?i)(?:^|[-_/: ])(\d+(?:\.\d+)?[bm](?:-a\d+(?:\.\d+)?[bm])?)(?:$|[-_/: ,)])`)
	versionPattern = regexp.MustCompile(`(?i)(?:^|[-_/ a-z])v?(\d+\.\d+(?:\.\d+)?)(?:$|[-_/: ])`)
)

func (g *Gateway) selectionBlobID(providerName string) string {
	return selectionPrefix + providerName + ".json"
}

func (g *Gateway) loadSelections(ctx context.Context) error {
	if g.blobstoreURL == "" {
		return nil
	}
	loaded := make(map[string]providerSelection)
	for _, p := range g.providers {
		sel, ok, err := g.fetchSelection(ctx, p.Name)
		if err != nil {
			return fmt.Errorf("loading selection for %s: %w", p.Name, err)
		}
		if ok {
			loaded[p.Name] = sel
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.selections = loaded
	return g.rebuildRoutesLocked()
}

func (g *Gateway) waitForSelections(ctx context.Context) error {
	if g.blobstoreURL == "" {
		return nil
	}
	deadline := time.Now().Add(g.timeouts.selectionWait)
	for {
		err := g.loadSelections(ctx)
		if err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return err
		}
		g.log.Warn("waiting for blobstore", "error", err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(g.timeouts.selectionPollInterval):
		}
	}
}

func (g *Gateway) fetchSelection(ctx context.Context, providerName string) (sel providerSelection, found bool, err error) {
	endpoint := g.blobstoreURL + "/blobs/" + g.selectionBlobID(providerName)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, http.NoBody)
	if err != nil {
		return providerSelection{}, false, err
	}
	resp, err := g.evidenceClient.Do(req)
	if err != nil {
		return providerSelection{}, false, err
	}
	defer func() { err = closeAfter(err, resp.Body) }()
	if resp.StatusCode == http.StatusNotFound {
		if _, drainErr := io.Copy(io.Discard, io.LimitReader(resp.Body, g.limits.maxDrainBytes)); drainErr != nil {
			return providerSelection{}, false, drainErr
		}
		return providerSelection{}, false, nil
	}
	if resp.StatusCode != http.StatusOK {
		return providerSelection{}, false, fmt.Errorf("blobstore GET %s: %s", providerName, resp.Status)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, g.limits.maxEvidenceResponseBytes)).Decode(&sel); err != nil {
		return providerSelection{}, false, fmt.Errorf("decoding selection for %s: %w", providerName, err)
	}
	if sel.Models == nil {
		sel.Models = map[string]string{}
	}
	for alias, upstream := range sel.Models {
		if strings.TrimSpace(alias) == "" || strings.TrimSpace(upstream) == "" {
			return providerSelection{}, false, fmt.Errorf("stored selection for %s contains empty model name", providerName)
		}
	}
	return sel, true, nil
}

func (g *Gateway) storeSelection(ctx context.Context, providerName string, sel providerSelection) (err error) {
	if g.blobstoreURL == "" {
		return nil
	}
	data, err := json.MarshalIndent(sel, "", "  ")
	if err != nil {
		return err
	}
	endpoint := g.blobstoreURL + "/blobs/" + g.selectionBlobID(providerName)
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, endpoint, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Creator", "llm-gateway")
	resp, err := g.evidenceClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { err = closeAfter(err, resp.Body) }()
	if _, drainErr := io.Copy(io.Discard, io.LimitReader(resp.Body, g.limits.maxDrainBytes)); drainErr != nil {
		return drainErr
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("blobstore PUT %s: %s", providerName, resp.Status)
	}
	return nil
}

// activeModelsLocked merges config.yaml models with any saved UI selection.
// Models added to config.yaml stay active unless explicitly listed in Disabled.
func (g *Gateway) activeModelsLocked(p *Provider) map[string]string {
	active := make(map[string]string, len(p.Models))
	for alias, upstream := range p.Models {
		active[alias] = upstream
	}
	sel, ok := g.selections[p.Name]
	if !ok {
		return active
	}
	for _, alias := range sel.Disabled {
		delete(active, alias)
	}
	for alias, upstream := range sel.Models {
		active[alias] = upstream
	}
	return active
}

func (g *Gateway) rebuildRoutesLocked() error {
	next := make(map[string]route)
	for _, p := range g.providers {
		for alias, upstream := range g.activeModelsLocked(p) {
			if existing, dup := next[alias]; dup {
				return fmt.Errorf("model alias %q is already configured on provider %q", alias, existing.provider.Name)
			}
			next[alias] = route{provider: p, model: upstream}
		}
	}
	g.routes = next
	return nil
}

func (g *Gateway) findProvider(name string) *Provider {
	for _, p := range g.providers {
		if p.Name == name {
			return p
		}
	}
	return nil
}

func (g *Gateway) providerSummaryLocked(p *Provider) ProviderSummary {
	_, hasOverride := g.selections[p.Name]
	active := g.activeModelsLocked(p)
	return ProviderSummary{
		Name:          p.Name,
		BaseURL:       p.BaseURL,
		AuthType:      p.Auth.Type,
		Streaming:     p.Streaming,
		OverrideSaved: hasOverride,
		EnabledCount:  len(active),
	}
}

func (g *Gateway) handleProviders(w http.ResponseWriter, r *http.Request) int {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		if err := apiError(w, http.StatusMethodNotAllowed, "Method not allowed", "invalid_request_error"); err != nil {
			g.log.ErrorContext(r.Context(), "providers error write failed", "error", err)
		}
		return http.StatusMethodNotAllowed
	}
	if r.URL.RawQuery != "" {
		if err := apiError(w, http.StatusBadRequest, "Query parameters are not supported", "invalid_request_error"); err != nil {
			g.log.ErrorContext(r.Context(), "providers error write failed", "error", err)
		}
		return http.StatusBadRequest
	}
	g.mu.RLock()
	summaries := make([]ProviderSummary, len(g.providers))
	for i, p := range g.providers {
		summaries[i] = g.providerSummaryLocked(p)
	}
	g.mu.RUnlock()
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(map[string]any{"providers": summaries}); err != nil {
		g.log.ErrorContext(r.Context(), "providers write failed", "error", err)
	}
	return http.StatusOK
}

func parseProviderActionPath(path string) (name, action string, ok bool) {
	rest := strings.TrimPrefix(path, "/api/providers/")
	n, tail, found := strings.Cut(rest, "/")
	if !found || n == "" || (tail != "models" && tail != "chat") {
		return "", "", false
	}
	decoded, err := url.PathUnescape(n)
	if err != nil || decoded == "" {
		return "", "", false
	}
	return decoded, tail, true
}

func (g *Gateway) handleProviderEndpoint(w http.ResponseWriter, r *http.Request) (operation string, status int, provider string) {
	name, action, ok := parseProviderActionPath(r.URL.Path)
	if !ok {
		if err := apiError(w, http.StatusNotFound, "Not found", "invalid_request_error"); err != nil {
			g.log.ErrorContext(r.Context(), "provider endpoint error write failed", "error", err)
		}
		return "providers.unknown", http.StatusNotFound, ""
	}
	operation = "providers." + action
	if r.URL.RawQuery != "" {
		if err := apiError(w, http.StatusBadRequest, "Query parameters are not supported", "invalid_request_error"); err != nil {
			g.log.ErrorContext(r.Context(), "provider endpoint error write failed", "error", err)
		}
		return operation, http.StatusBadRequest, name
	}
	p := g.findProvider(name)
	if p == nil {
		if err := apiError(w, http.StatusNotFound, "Provider not configured", "invalid_request_error"); err != nil {
			g.log.ErrorContext(r.Context(), "provider endpoint error write failed", "error", err)
		}
		return operation, http.StatusNotFound, name
	}
	if action == "chat" {
		return operation, g.handleProviderChat(w, r, p), name
	}
	switch r.Method {
	case http.MethodGet:
		return operation, g.getProviderModels(w, r, p), name
	case http.MethodPut:
		return operation, g.putProviderModels(w, r, p), name
	default:
		w.Header().Set("Allow", "GET, PUT")
		if err := apiError(w, http.StatusMethodNotAllowed, "Method not allowed", "invalid_request_error"); err != nil {
			g.log.ErrorContext(r.Context(), "provider models error write failed", "error", err)
		}
		return operation, http.StatusMethodNotAllowed, name
	}
}

func (g *Gateway) getProviderModels(w http.ResponseWriter, r *http.Request, p *Provider) int {
	catalog, discovered, discoveryErr := g.discoverProvider(r.Context(), p)

	g.mu.RLock()
	summary := g.providerSummaryLocked(p)
	activeCopy := g.activeModelsLocked(p)
	g.mu.RUnlock()

	models := mergeDiscoveredAndConfigured(p, catalog, discovered, activeCopy)
	errText := ""
	if discoveryErr != nil {
		errText = discoveryErr.Error()
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(map[string]any{
		"provider":        summary,
		"discovery_error": errText,
		"models":          models,
	}); err != nil {
		g.log.ErrorContext(r.Context(), "provider models write failed", "error", err)
	}
	return http.StatusOK
}

func (g *Gateway) putProviderModels(w http.ResponseWriter, r *http.Request, p *Provider) int {
	var body providerSelection
	dec := json.NewDecoder(io.LimitReader(r.Body, g.limits.maxRequestBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		if writeErr := apiError(w, http.StatusBadRequest, "Invalid JSON request", "invalid_request_error"); writeErr != nil {
			g.log.ErrorContext(r.Context(), "provider models error write failed", "error", writeErr)
		}
		return http.StatusBadRequest
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if writeErr := apiError(w, http.StatusBadRequest, "Expected one JSON object", "invalid_request_error"); writeErr != nil {
			g.log.ErrorContext(r.Context(), "provider models error write failed", "error", writeErr)
		}
		return http.StatusBadRequest
	}
	if body.Models == nil {
		if writeErr := apiError(w, http.StatusBadRequest, "models mapping is required", "invalid_request_error"); writeErr != nil {
			g.log.ErrorContext(r.Context(), "provider models error write failed", "error", writeErr)
		}
		return http.StatusBadRequest
	}
	cleaned := make(map[string]string, len(body.Models))
	for alias, upstream := range body.Models {
		a := strings.TrimSpace(alias)
		u := strings.TrimSpace(upstream)
		if a == "" || u == "" || strings.ContainsAny(a, "\r\n") || strings.ContainsAny(u, "\r\n") {
			if writeErr := apiError(w, http.StatusBadRequest, "model names cannot be empty", "invalid_request_error"); writeErr != nil {
				g.log.ErrorContext(r.Context(), "provider models error write failed", "error", writeErr)
			}
			return http.StatusBadRequest
		}
		cleaned[a] = u
	}

	g.mu.RLock()
	for _, other := range g.providers {
		if other.Name == p.Name {
			continue
		}
		otherModels := g.activeModelsLocked(other)
		for alias := range cleaned {
			if _, exists := otherModels[alias]; exists {
				g.mu.RUnlock()
				if writeErr := apiError(w, http.StatusConflict, fmt.Sprintf("model alias %q is already enabled on provider %q", alias, other.Name), "invalid_request_error"); writeErr != nil {
					g.log.ErrorContext(r.Context(), "provider models error write failed", "error", writeErr)
				}
				return http.StatusConflict
			}
		}
	}
	g.mu.RUnlock()

	var disabled []string
	for alias := range p.Models {
		if _, kept := cleaned[alias]; !kept {
			disabled = append(disabled, alias)
		}
	}
	sort.Strings(disabled)
	nextSel := providerSelection{Models: cleaned, Disabled: disabled}

	if err := g.storeSelection(r.Context(), p.Name, nextSel); err != nil {
		g.log.ErrorContext(r.Context(), "storing provider models failed", "provider", p.Name, "error", err)
		if writeErr := apiError(w, http.StatusBadGateway, fmt.Sprintf("Unable to save model selection: %v", err), "api_error"); writeErr != nil {
			g.log.ErrorContext(r.Context(), "provider models error write failed", "error", writeErr)
		}
		return http.StatusBadGateway
	}

	g.mu.Lock()
	if g.selections == nil {
		g.selections = make(map[string]providerSelection)
	}
	g.selections[p.Name] = nextSel
	rebuildErr := g.rebuildRoutesLocked()
	summary := g.providerSummaryLocked(p)
	g.mu.Unlock()
	if rebuildErr != nil {
		if writeErr := apiError(w, http.StatusConflict, rebuildErr.Error(), "invalid_request_error"); writeErr != nil {
			g.log.ErrorContext(r.Context(), "provider models error write failed", "error", writeErr)
		}
		return http.StatusConflict
	}

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(map[string]any{
		"provider":      summary,
		"enabled_count": len(cleaned),
	}); err != nil {
		g.log.ErrorContext(r.Context(), "provider models write failed", "error", err)
	}
	return http.StatusOK
}

func (g *Gateway) discoverProvider(ctx context.Context, p *Provider) (providerCatalog, []DiscoveredModel, error) {
	ctx, cancel := context.WithTimeout(ctx, g.timeouts.discovery)
	defer cancel()
	endpoint := p.BaseURL + "/models"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, http.NoBody)
	if err != nil {
		return providerCatalog{}, nil, err
	}
	req.Header.Set("Accept", "application/json")
	authorize(req, p)
	res, err := g.transport.RoundTrip(req)
	if err != nil {
		return providerCatalog{}, nil, err
	}
	defer func() {
		if closeErr := res.Body.Close(); closeErr != nil {
			g.log.ErrorContext(ctx, "model discovery close failed", "provider", p.Name, "error", closeErr)
		}
	}()
	if res.StatusCode != http.StatusOK {
		snippet, readErr := io.ReadAll(io.LimitReader(res.Body, g.limits.maxErrorSnippetBytes))
		msg := strings.TrimSpace(string(snippet))
		if readErr == nil && msg != "" {
			return providerCatalog{}, nil, fmt.Errorf("upstream HTTP %d: %s", res.StatusCode, msg)
		}
		return providerCatalog{}, nil, fmt.Errorf("upstream HTTP %d", res.StatusCode)
	}
	return parseOpenAIDiscovery(res.Body, g.limits.maxProviderResponseBytes)
}

func parseOpenAIDiscovery(body io.Reader, maxBytes int64) (providerCatalog, []DiscoveredModel, error) {
	var list struct {
		Data []struct {
			Details *struct {
				Family            string `json:"family"`
				ParameterSize     string `json:"parameter_size"`
				QuantizationLevel string `json:"quantization_level"`
				Format            string `json:"format"`
			} `json:"details"`
			Pricing *struct {
				Prompt     string `json:"prompt"`
				Completion string `json:"completion"`
			} `json:"pricing"`
			TopProvider *struct {
				ContextLength       int `json:"context_length"`
				MaxCompletionTokens int `json:"max_completion_tokens"`
			} `json:"top_provider"`
			ID                  string          `json:"id"`
			Name                string          `json:"name"`
			DisplayName         string          `json:"display_name"`
			OwnedBy             string          `json:"owned_by"`
			Version             string          `json:"version"`
			ParamsString        string          `json:"params_string"`
			Parameters          string          `json:"parameters"`
			Format              string          `json:"format"`
			SupportedParameters []string        `json:"supported_parameters"`
			Architecture        json.RawMessage `json:"architecture"`
			Quantization        json.RawMessage `json:"quantization"`
			ContextLength       int             `json:"context_length"`
			MaxContextLength    int             `json:"max_context_length"`
			MaxCompletionTokens int             `json:"max_completion_tokens"`
			MaxTokens           int             `json:"max_tokens"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(body, maxBytes)).Decode(&list); err != nil {
		return providerCatalog{}, nil, fmt.Errorf("invalid model catalog")
	}
	cat := providerCatalog{loaded: make(map[string]bool, len(list.Data))}
	models := make([]DiscoveredModel, 0, len(list.Data))
	for i := range list.Data {
		m := &list.Data[i]
		id := strings.TrimSpace(m.ID)
		if id == "" {
			continue
		}
		cat.loaded[id] = true
		family, inputModalities := parseArchitecture(m.Architecture)
		if family == "" && m.Details != nil {
			family = strings.TrimSpace(m.Details.Family)
		}
		quant := parseQuantization(m.Quantization)
		if quant == "" && m.Details != nil {
			quant = strings.TrimSpace(m.Details.QuantizationLevel)
		}
		format := strings.TrimSpace(m.Format)
		if format == "" && m.Details != nil {
			format = strings.TrimSpace(m.Details.Format)
		}
		params := strings.TrimSpace(firstNonEmpty(m.ParamsString, m.Parameters))
		if params == "" && m.Details != nil {
			params = strings.TrimSpace(m.Details.ParameterSize)
		}
		ctxLen := m.MaxContextLength
		if ctxLen == 0 {
			ctxLen = m.ContextLength
		}
		if ctxLen == 0 && m.TopProvider != nil {
			ctxLen = m.TopProvider.ContextLength
		}
		maxOut := m.MaxCompletionTokens
		if maxOut == 0 {
			maxOut = m.MaxTokens
		}
		if maxOut == 0 && m.TopProvider != nil {
			maxOut = m.TopProvider.MaxCompletionTokens
		}
		caps := collectCapabilities(m.SupportedParameters, inputModalities)
		var pricing string
		var free bool
		if m.Pricing != nil {
			pricing, free = formatPricing(m.Pricing.Prompt, m.Pricing.Completion)
		}
		dm := DiscoveredModel{
			ID:              id,
			Name:            strings.TrimSpace(firstNonEmpty(m.DisplayName, m.Name)),
			Family:          family,
			Parameters:      params,
			Version:         strings.TrimSpace(m.Version),
			Quantization:    quant,
			Format:          format,
			Pricing:         pricing,
			Capabilities:    caps,
			ContextWindow:   ctxLen,
			MaxOutputTokens: maxOut,
			Available:       true,
			Free:            free,
		}
		enrichDiscoveredModel(&dm, m.OwnedBy)
		models = append(models, dm)
	}
	return cat, models, nil
}

func parseArchitecture(raw json.RawMessage) (family string, inputModalities []string) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte(jsonNull)) {
		return "", nil
	}
	var asString string
	if json.Unmarshal(trimmed, &asString) == nil {
		return strings.TrimSpace(asString), nil
	}
	var arch struct {
		Tokenizer       string   `json:"tokenizer"`
		InstructType    string   `json:"instruct_type"`
		InputModalities []string `json:"input_modalities"`
	}
	if json.Unmarshal(trimmed, &arch) == nil {
		tok := strings.TrimSpace(arch.Tokenizer)
		if strings.EqualFold(tok, "other") {
			tok = ""
		}
		return tok, arch.InputModalities
	}
	return "", nil
}

func parseQuantization(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte(jsonNull)) {
		return ""
	}
	var asString string
	if json.Unmarshal(trimmed, &asString) == nil {
		return strings.TrimSpace(asString)
	}
	var obj struct {
		Name string `json:"name"`
	}
	if json.Unmarshal(trimmed, &obj) == nil {
		return strings.TrimSpace(obj.Name)
	}
	return ""
}

func collectCapabilities(supportedParams, inputModalities []string) []string {
	set := make(map[string]bool)
	for _, p := range supportedParams {
		switch strings.ToLower(strings.TrimSpace(p)) {
		case "tools", "tool_choice":
			set["tools"] = true
		case "reasoning", "include_reasoning":
			set["reasoning"] = true
		case "structured_outputs", "response_format":
			set["json"] = true
		}
	}
	for _, mod := range inputModalities {
		switch strings.ToLower(strings.TrimSpace(mod)) {
		case "image", "audio", "video", "file":
			set[strings.ToLower(strings.TrimSpace(mod))] = true
		}
	}
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for _, key := range []string{"tools", "reasoning", "json", "image", "audio", "video", "file"} {
		if set[key] {
			out = append(out, key)
		}
	}
	return out
}

func formatPricing(promptRaw, completionRaw string) (string, bool) {
	pStr := strings.TrimSpace(promptRaw)
	cStr := strings.TrimSpace(completionRaw)
	if pStr == "" && cStr == "" {
		return "", false
	}
	pVal, pErr := strconv.ParseFloat(pStr, 64)
	cVal, cErr := strconv.ParseFloat(cStr, 64)
	if pErr != nil || cErr != nil {
		return "", false
	}
	if pVal == 0 && cVal == 0 {
		return "Free", true
	}
	if pVal < 0 || cVal < 0 {
		return "Dynamic", false
	}
	return fmt.Sprintf("%s / %s / 1M", formatUSDPerMillion(pVal*1_000_000), formatUSDPerMillion(cVal*1_000_000)), false
}

func formatUSDPerMillion(v float64) string {
	switch {
	case v == 0:
		return "$0"
	case v < 0.01:
		return "$" + strings.TrimRight(strings.TrimRight(fmt.Sprintf("%.4f", v), "0"), ".")
	default:
		return "$" + strings.TrimRight(strings.TrimRight(fmt.Sprintf("%.2f", v), "0"), ".")
	}
}

func enrichDiscoveredModel(m *DiscoveredModel, ownedBy string) {
	if m.Name == "" {
		m.Name = m.ID
	}
	if m.Family == "" {
		owner := strings.TrimSpace(ownedBy)
		if owner != "" && !strings.EqualFold(owner, "system") && !strings.EqualFold(owner, "library") && !strings.EqualFold(owner, "organization-owner") && !strings.EqualFold(owner, "user") {
			m.Family = owner
		} else if prefix, _, ok := strings.Cut(m.ID, "/"); ok && prefix != "" {
			m.Family = prefix
		}
	}
	if m.Parameters == "" {
		if match := paramPattern.FindStringSubmatch(m.ID); len(match) > 1 {
			m.Parameters = strings.ToUpper(match[1])
		} else if match := paramPattern.FindStringSubmatch(m.Name); len(match) > 1 {
			m.Parameters = strings.ToUpper(match[1])
		}
	}
	if m.Version == "" {
		if match := versionPattern.FindStringSubmatch(m.ID); len(match) > 1 {
			m.Version = match[1]
		} else if match := versionPattern.FindStringSubmatch(m.Name); len(match) > 1 {
			m.Version = match[1]
		}
	}
}

func mergeDiscoveredAndConfigured(p *Provider, catalog providerCatalog, discovered []DiscoveredModel, active map[string]string) []DiscoveredModel {
	upstreamAliases := make(map[string][]string)
	for alias, upstream := range active {
		upstreamAliases[upstream] = append(upstreamAliases[upstream], alias)
	}
	for upstream := range upstreamAliases {
		sort.Strings(upstreamAliases[upstream])
	}
	staticAliases := make(map[string]map[string]bool)
	for alias, upstream := range p.Models {
		if staticAliases[upstream] == nil {
			staticAliases[upstream] = make(map[string]bool)
		}
		staticAliases[upstream][alias] = true
	}

	seenUpstreams := make(map[string]bool)
	seenAliases := make(map[string]bool)
	out := make([]DiscoveredModel, 0, len(discovered)+len(active))

	for i := range discovered {
		d := discovered[i]
		seenUpstreams[d.ID] = true
		aliases := upstreamAliases[d.ID]
		if len(aliases) > 0 {
			for _, alias := range aliases {
				row := d
				if alias != d.ID {
					row.Alias = alias
				}
				row.Enabled = true
				row.Configured = staticAliases[d.ID][alias]
				seenAliases[alias] = true
				out = append(out, row)
			}
			continue
		}
		row := d
		out = append(out, row)
	}

	for alias, upstream := range active {
		if seenAliases[alias] {
			continue
		}
		row := DiscoveredModel{
			ID:         upstream,
			Name:       upstream,
			Enabled:    true,
			Available:  catalog.loaded[upstream],
			Configured: p.Models[alias] == upstream,
		}
		if alias != upstream {
			row.Alias = alias
		}
		enrichDiscoveredModel(&row, "")
		out = append(out, row)
		seenAliases[alias] = true
		seenUpstreams[upstream] = true
	}

	for alias, upstream := range p.Models {
		if seenAliases[alias] || seenUpstreams[upstream] {
			continue
		}
		row := DiscoveredModel{
			ID:         upstream,
			Name:       upstream,
			Enabled:    false,
			Available:  catalog.loaded[upstream],
			Configured: true,
		}
		if alias != upstream {
			row.Alias = alias
		}
		enrichDiscoveredModel(&row, "")
		out = append(out, row)
	}

	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Enabled != b.Enabled {
			return a.Enabled
		}
		if a.Available != b.Available {
			return a.Available
		}
		if a.Free != b.Free {
			return a.Free
		}
		nameCmp := strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
		if nameCmp != 0 {
			return nameCmp < 0
		}
		if a.ID != b.ID {
			return a.ID < b.ID
		}
		return a.Alias < b.Alias
	})
	return out
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
