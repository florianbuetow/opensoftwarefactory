package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

import "opensoftwarefactory/orchestrator/pipeline"

// WorkflowVersion names one version of a workflow.
type WorkflowVersion struct {
	Name    string `json:"name"`
	Version int    `json:"version"`
}

// AgentSettings are the settings of an agent that shape its output, as the agent registry
// held them when the run started. Temperature is left out when the agent sets none.
type AgentSettings struct {
	Commands                  []string          `json:"commands,omitempty"`
	DelegableSkills           []string          `json:"delegable_skills,omitempty"`
	Skills                    map[string]string `json:"skills,omitempty"`
	PolicyVersions            map[string]string `json:"policies,omitempty"`
	Temperature               *float64          `json:"temperature,omitempty"`
	Model                     string            `json:"model"`
	Effort                    string            `json:"effort"`
	PingPrompt                string            `json:"ping_prompt,omitempty"`
	PingMode                  string            `json:"ping_mode,omitempty"`
	Tools                     []string          `json:"tools"`
	MaxTurns                  int               `json:"max_turns"`
	TimeoutSeconds            int               `json:"timeout_seconds,omitempty"`
	SkillScriptTimeoutSeconds int               `json:"skill_script_timeout_seconds,omitempty"`
	PingIntervalSeconds       int               `json:"ping_interval_seconds,omitempty"`
}

// agentError stands in for the settings of an agent that could not be read.
type agentError struct {
	Error string `json:"error"`
}

// FunctionSettings records the exact pinned build metadata of a function used in a run.
type FunctionSettings struct {
	WASMHash        string `json:"wasm_sha256,omitempty"`
	SDKVersion      string `json:"sdk_version,omitempty"`
	Compiler        string `json:"compiler,omitempty"`
	ProtocolVersion int    `json:"protocol_version,omitempty"`
	WASMSize        int    `json:"wasm_size,omitempty"`
}

// RunMetadata is stored as runs/<trace id>/metadata.json when a run starts. The pipeline adds
// finished, status, and error when the run ends.
type RunMetadata struct {
	Workspaces        string          `json:"workspaces,omitempty"`
	TraceID           string          `json:"trace_id"`
	ExecutionID       string          `json:"execution_id,omitempty"`
	ParentExecutionID string          `json:"parent_execution_id,omitempty"`
	Workflow          WorkflowVersion `json:"workflow"`
	Started           string          `json:"started"`
	StartedBy         string          `json:"started_by"`
	InputArtifact     string          `json:"input_artifact"`
	// Agents maps an agent reference to its AgentSettings, or to an agentError.
	Agents map[string]any `json:"agents"`
	// Functions maps a function reference to its pinned FunctionSettings (including WASM SHA-256).
	Functions map[string]any `json:"functions,omitempty"`
	// Policies summarizes pins shared by all consumers. Each agent records its own exact pins.
	Policies map[string]string `json:"policies,omitempty"`
	// DevPod is the run's dev pod. The pipeline adds it when a devpod step created the pod.
	DevPod        *pipeline.DevPod  `json:"dev_pod,omitempty"`
	Workflows     []WorkflowVersion `json:"workflows"`
	SchemaVersion int               `json:"schema_version"`
}

// A candidate may introduce new agent versions. Only the original agent
// references inherit the baseline policy versions.
type replayPolicyPins struct {
	OriginalAgents map[string]AgentSettings
	Sources        []pipeline.RecordedSource
	Candidate      bool
}

// runMetadata collects what produces a run: the workflow version, the nested workflow
// versions it reaches through pinned references, and the settings of every agent they name.
// The workflow a route step starts is chosen during the run and is not listed.
func (s *server) runMetadata(ctx context.Context, c Config, def *pipeline.Definition, record *RunRecord, pinnedPolicies *replayPolicyPins) (RunMetadata, error) {
	meta := RunMetadata{
		SchemaVersion: s.metadataSchemaVersion, TraceID: record.TraceID, ExecutionID: record.ExecutionID, ParentExecutionID: record.ParentExecutionID,
		Workflow:  WorkflowVersion{Name: def.Name, Version: pipeline.DefinitionVersion(def)},
		Workflows: []WorkflowVersion{}, Started: record.Started.Format(time.RFC3339), StartedBy: record.StartedBy,
		InputArtifact: record.InputArtifact, Agents: map[string]any{}, Policies: map[string]string{},
	}
	// A registry that does not answer must not hold up the start of the run for long.
	ctx, cancel := context.WithTimeout(ctx, s.registryTimeout)
	defer cancel()
	nested := pipeline.NestedDefinitions(c.Workflows, def)
	for i := range nested {
		meta.Workflows = append(meta.Workflows, WorkflowVersion{Name: nested[i].Name, Version: pipeline.DefinitionVersion(&nested[i])})
	}

	mixed := map[string]bool{}
	for _, ref := range pipeline.AgentRefs(append([]pipeline.Definition{*def}, nested...)...) {
		if s.agents == nil {
			meta.Agents[ref] = agentError{Error: "the agent registry is not configured"}
			continue
		}
		var settings AgentSettings
		var err error
		if pinnedPolicies != nil {
			if s.agentsWithPolicies == nil {
				return meta, errors.New("exact policy resolver is unavailable")
			}
			settings, err = s.agentsWithPolicies(ctx, ref, pinnedPolicies)
		} else {
			settings, err = s.agents(ctx, ref)
		}
		if err != nil {
			if pinnedPolicies != nil {
				return meta, err
			}
			meta.Agents[ref] = agentError{Error: err.Error()}
			continue
		}
		meta.Agents[ref] = settings
		for id, version := range settings.PolicyVersions {
			if previous, exists := meta.Policies[id]; exists && previous != version {
				mixed[id] = true
				delete(meta.Policies, id)
			}
			if !mixed[id] {
				meta.Policies[id] = version
			}
		}
	}
	for _, graph := range append([]pipeline.Definition{*def}, nested...) {
		if err := pipeline.ValidateWriters(&graph, func(ref string) bool {
			settings, ok := meta.Agents[ref].(AgentSettings)
			return !ok || pipeline.CanMutate(settings.Tools, settings.Skills)
		}); err != nil {
			return meta, err
		}
	}
	fnRefs := pipeline.FunctionRefs(append([]pipeline.Definition{*def}, nested...)...)
	if len(fnRefs) > 0 {
		meta.Functions = map[string]any{}
		for _, ref := range fnRefs {
			if s.functions == nil {
				meta.Functions[ref] = agentError{Error: "the function registry is not configured"}
				continue
			}
			fSettings, err := s.functions(ctx, ref)
			if err != nil {
				meta.Functions[ref] = agentError{Error: err.Error()}
				continue
			}
			meta.Functions[ref] = fSettings
		}
	}
	return meta, nil
}

// agentDefinition is the part of an agent's agent.json the orchestrator reads.
type agentDefinition struct {
	Commands                  []string `json:"commands,omitempty"`
	DelegableSkills           []string `json:"delegable_skills,omitempty"`
	Temperature               *float64 `json:"temperature"`
	Description               string   `json:"description"`
	Effort                    string   `json:"effort"`
	PingPrompt                string   `json:"ping_prompt"`
	PingMode                  string   `json:"ping_mode"`
	Models                    []string `json:"models"`
	Tools                     []string `json:"tools"`
	Skills                    []string `json:"skills"`
	MaxTurns                  int      `json:"max_turns"`
	MaxRetries                int      `json:"max_retries"`
	TimeoutSeconds            int      `json:"timeout_seconds"`
	SkillScriptTimeoutSeconds int      `json:"skill_script_timeout_seconds"`
	PingIntervalSeconds       int      `json:"ping_interval_seconds"`
}

type agentEntry struct {
	SystemPrompt string
	Definition   agentDefinition
}

// agentRegistry reads pinned agents from the agent registry.
type agentRegistry struct {
	client     *http.Client
	base       string
	skillBase  string
	policyBase string
}

// readFunction loads build.json for a pinned function reference (name@vN) from the registry.
func (r agentRegistry) readFunction(ctx context.Context, ref string) (_ FunctionSettings, err error) {
	name, version, ok := strings.Cut(ref, "@")
	if !ok || name == "" || version == "" {
		return FunctionSettings{}, fmt.Errorf("invalid function reference %q", ref)
	}
	segments := strings.Split(name, "/")
	for i, segment := range segments {
		segments[i] = url.PathEscape(segment)
	}
	baseURL, err := url.Parse(r.base)
	if err != nil {
		return FunctionSettings{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL.String(), http.NoBody)
	if err != nil {
		return FunctionSettings{}, err
	}
	req.URL.Path = strings.TrimRight(baseURL.Path, "/") + "/functions/" + strings.Join(segments, "/") + "/" + url.PathEscape(version)
	if key := strings.TrimSpace(os.Getenv("FACTORY_REGISTRY_KEY")); key != "" {
		req.Header.Set("X-Factory-Registry-Key", key)
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return FunctionSettings{}, err
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
	}()
	if resp.StatusCode != http.StatusOK {
		return FunctionSettings{}, fmt.Errorf("function %s not found (HTTP %d)", ref, resp.StatusCode)
	}
	var payload struct {
		Files map[string]json.RawMessage `json:"files"`
	}
	if decErr := json.NewDecoder(resp.Body).Decode(&payload); decErr != nil {
		return FunctionSettings{}, decErr
	}
	var settings FunctionSettings
	if raw, ok := payload.Files["build.json"]; ok {
		if unmarshalErr := json.Unmarshal(raw, &settings); unmarshalErr != nil {
			return FunctionSettings{}, fmt.Errorf("decoding function %s build.json: %w", ref, unmarshalErr)
		}
	}
	return settings, nil
}

// newAgentRegistry uses trusted registry connections to resolve an immutable execution
// assignment before an agent starts. Agents do not receive these registry addresses.
func newAgentRegistry(client *http.Client) (agentRegistry, error) {
	base, err := requiredEnv("AGENT_REGISTRY_URL")
	if err != nil {
		return agentRegistry{}, err
	}
	skillBase, err := requiredEnv("SKILL_REGISTRY_URL")
	if err != nil {
		return agentRegistry{}, err
	}
	policyBase, err := requiredEnv("POLICY_REGISTRY_URL")
	if err != nil {
		return agentRegistry{}, err
	}
	return agentRegistry{base: strings.TrimRight(base, "/"), skillBase: strings.TrimRight(skillBase, "/"), policyBase: strings.TrimRight(policyBase, "/"), client: client}, nil
}

// definition reads the agent.json of a pinned agent such as demo/coder@v1.
func (r agentRegistry) definition(ctx context.Context, ref string) (def agentDefinition, err error) {
	entry, err := r.entry(ctx, ref)
	return entry.Definition, err
}

func (r agentRegistry) entry(ctx context.Context, ref string) (out agentEntry, err error) {
	name, version, ok := strings.Cut(ref, "@")
	if !ok {
		return agentEntry{}, fmt.Errorf("agent %q is not pinned to a version", ref)
	}
	segments := strings.Split(name, "/")
	for i, segment := range segments {
		segments[i] = url.PathEscape(segment)
	}
	baseURL, err := url.Parse(r.base)
	if err != nil {
		return agentEntry{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL.String(), http.NoBody)
	if err != nil {
		return agentEntry{}, err
	}
	req.URL.Path = strings.TrimRight(baseURL.Path, "/") + "/agents/" + strings.Join(segments, "/") + "/" + url.PathEscape(version)
	req.Header.Set("X-Factory-Registry-Key", os.Getenv("FACTORY_REGISTRY_KEY"))
	resp, err := r.client.Do(req)
	if err != nil {
		return agentEntry{}, errors.New("the agent registry is not reachable")
	}
	defer func() { err = closeAfter(err, resp.Body) }()
	if resp.StatusCode == http.StatusNotFound {
		return agentEntry{}, errors.New("the agent registry does not know this agent")
	}
	if resp.StatusCode/100 != 2 {
		return agentEntry{}, fmt.Errorf("the agent registry answered %s", resp.Status)
	}
	var entry struct {
		Files struct {
			SystemPrompt string          `json:"systemprompt.md"`
			Definition   agentDefinition `json:"agent.json"`
		} `json:"files"`
	}
	if err = json.NewDecoder(resp.Body).Decode(&entry); err != nil {
		return agentEntry{}, errors.New("the agent registry returned an agent definition that cannot be read")
	}
	return agentEntry{Definition: entry.Files.Definition, SystemPrompt: entry.Files.SystemPrompt}, nil
}

// settings returns the settings of a pinned agent for the run metadata.
func (r agentRegistry) settings(ctx context.Context, ref string) (AgentSettings, error) {
	return r.settingsWithPolicyVersions(ctx, ref, nil)
}

func (r agentRegistry) settingsWithPolicyVersions(ctx context.Context, ref string, pinnedPolicies *replayPolicyPins) (AgentSettings, error) {
	entry, err := r.entry(ctx, ref)
	if err != nil {
		return AgentSettings{}, err
	}
	def := entry.Definition
	// The turns the agent service gives the agent: max_turns, or for a version stored before
	// it, one more than max_retries.
	turns := def.MaxTurns
	if turns <= 0 {
		turns = 1 + max(def.MaxRetries, 0)
	}
	if def.TimeoutSeconds <= 0 {
		return AgentSettings{}, invalidAgentError{ref: ref, text: fmt.Sprintf("agent %q has no positive timeout_seconds", ref)}
	}
	out := AgentSettings{
		Commands: def.Commands, DelegableSkills: def.DelegableSkills,
		Effort: def.Effort, Temperature: def.Temperature, Tools: def.Tools, MaxTurns: turns,
		TimeoutSeconds: def.TimeoutSeconds, SkillScriptTimeoutSeconds: def.SkillScriptTimeoutSeconds,
		PingPrompt: def.PingPrompt, PingIntervalSeconds: def.PingIntervalSeconds, PingMode: def.PingMode,
	}
	if len(def.Models) > 0 {
		out.Model = def.Models[0]
	}
	if out.Tools == nil {
		out.Tools = []string{}
	}
	if len(def.Skills) > 0 {
		out.Skills = make(map[string]string, len(def.Skills))
	}
	for _, ref := range def.Skills {
		name, version, ok := strings.Cut(ref, "@")
		if !ok || name == "" || version == "" {
			return AgentSettings{}, fmt.Errorf("skill %q is not pinned to a version", ref)
		}
		if err := r.skillExists(ctx, name, version); err != nil {
			return AgentSettings{}, err
		}
		out.Skills[name] = version
	}
	var baseline AgentSettings
	var original bool
	if pinnedPolicies != nil {
		baseline, original = pinnedPolicies.OriginalAgents[ref]
	}
	for _, policyID := range policyReferences(entry.SystemPrompt) {
		version := ""
		var policyErr error
		if pinnedPolicies == nil || pinnedPolicies.Candidate && !original {
			version, policyErr = r.policyVersion(ctx, policyID)
		} else {
			version = baseline.PolicyVersions[policyID]
			if version == "" {
				return AgentSettings{}, fmt.Errorf("recorded run has no exact version for policy %q", policyID)
			}
			policyErr = r.policyVersionExists(ctx, policyID, version)
		}
		if policyErr != nil {
			return AgentSettings{}, policyErr
		}
		if out.PolicyVersions == nil {
			out.PolicyVersions = map[string]string{}
		}
		out.PolicyVersions[policyID] = version
	}
	return out, nil
}

func (r agentRegistry) policyVersionExists(ctx context.Context, id, version string) (err error) {
	segments := strings.Split(id, "/")
	for i, segment := range segments {
		segments[i] = url.PathEscape(segment)
	}
	u := r.policyBase + "/policies/" + strings.Join(segments, "/") + "/" + url.PathEscape(version)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, http.NoBody)
	if err != nil {
		return err
	}
	req.Header.Set("X-Factory-Registry-Key", os.Getenv("FACTORY_REGISTRY_KEY"))
	resp, err := r.client.Do(req)
	if err != nil {
		return errors.New("the policy registry is not reachable")
	}
	defer func() { err = closeAfter(err, resp.Body) }()
	if resp.StatusCode == http.StatusNotFound {
		return fmt.Errorf("the policy registry does not know %q at %s", id, version)
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("the policy registry answered %s", resp.Status)
	}
	return nil
}

func policyReferences(prompt string) []string {
	const open = "{{policy::"
	seen := map[string]bool{}
	var out []string
	for offset := 0; ; {
		relative := strings.Index(prompt[offset:], open)
		if relative < 0 {
			return out
		}
		start := offset + relative + len(open)
		closeRelative := strings.Index(prompt[start:], "}}")
		if closeRelative < 0 {
			return out
		}
		id := prompt[start : start+closeRelative]
		if id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
		offset = start + closeRelative + 2
	}
}

func (r agentRegistry) policyVersion(ctx context.Context, id string) (version string, err error) {
	segments := strings.Split(id, "/")
	for i, segment := range segments {
		segments[i] = url.PathEscape(segment)
	}
	u := r.policyBase + "/policies/" + strings.Join(segments, "/") + "/latest"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, http.NoBody)
	if err != nil {
		return "", err
	}
	req.Header.Set("X-Factory-Registry-Key", os.Getenv("FACTORY_REGISTRY_KEY"))
	resp, err := r.client.Do(req)
	if err != nil {
		return "", errors.New("the policy registry is not reachable")
	}
	defer func() { err = closeAfter(err, resp.Body) }()
	if resp.StatusCode == http.StatusNotFound {
		return "", fmt.Errorf("the policy registry does not know %q", id)
	}
	if resp.StatusCode/100 != 2 {
		return "", fmt.Errorf("the policy registry answered %s", resp.Status)
	}
	var entry struct {
		Version string `json:"version"`
	}
	if json.NewDecoder(resp.Body).Decode(&entry) != nil || entry.Version == "" {
		return "", errors.New("the policy registry returned a policy version that cannot be read")
	}
	return entry.Version, nil
}

// unknownSkillVersionError marks a pinned skill version that cannot be loaded. A workflow must
// stop instead of retrying because retrying cannot repair an immutable missing version.
type unknownSkillVersionError struct{ ref string }

func (e unknownSkillVersionError) Error() string {
	return fmt.Sprintf("the skill registry does not know %q", e.ref)
}

// invalidAgentError marks an immutable agent version whose agent.json is missing required
// execution settings such as timeout_seconds.
type invalidAgentError struct{ ref, text string }

func (e invalidAgentError) Error() string { return e.text }

func (r agentRegistry) skillExists(ctx context.Context, name, version string) (err error) {
	segments := strings.Split(name, "/")
	for i, segment := range segments {
		segments[i] = url.PathEscape(segment)
	}
	u := r.skillBase + "/skills/" + strings.Join(segments, "/") + "/" + url.PathEscape(version)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, http.NoBody)
	if err != nil {
		return err
	}
	req.Header.Set("X-Factory-Registry-Key", os.Getenv("FACTORY_REGISTRY_KEY"))
	resp, err := r.client.Do(req)
	if err != nil {
		return errors.New("the skill registry is not reachable")
	}
	defer func() { err = closeAfter(err, resp.Body) }()
	if resp.StatusCode == http.StatusNotFound {
		return unknownSkillVersionError{ref: name + "@" + version}
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("the skill registry answered %s", resp.Status)
	}
	return nil
}

// storedStatus answers a run's status from runs/<run id>/metadata.json, for a finished run
// whose history is no longer kept. It reports false when the metadata has no outcome.
func (s *server) storedStatus(ctx context.Context, trace string) (RunStatus, bool) {
	data, err := s.blobs.Get(ctx, pipeline.ArtifactID(pipeline.RunPrefix(trace), "metadata.json"))
	if err != nil {
		return RunStatus{}, false
	}
	var meta struct {
		Started          time.Time       `json:"started"`
		Finished         time.Time       `json:"finished"`
		Status           string          `json:"status"`
		Error            string          `json:"error"`
		FailedStep       string          `json:"failed_step"`
		FailedAgent      string          `json:"failed_agent"`
		FailedTeamMember string          `json:"failed_team_member"`
		Workflow         WorkflowVersion `json:"workflow"`
	}
	if json.Unmarshal(data, &meta) != nil {
		return RunStatus{}, false
	}
	// The names are those the run history gives a finished run.
	status, ok := map[string]string{"completed": "Completed", "failed": "Failed", "cancelled": "Canceled", "blocked": "Blocked"}[meta.Status]
	if !ok {
		return RunStatus{}, false
	}
	st := RunStatus{
		TraceID: trace, Workflow: meta.Workflow.Name, Started: meta.Started, Finished: meta.Finished, Status: status, Error: meta.Error,
		FailedStep: meta.FailedStep, FailedAgent: meta.FailedAgent, FailedTeamMember: meta.FailedTeamMember,
	}
	st.DurationKnown = !meta.Started.IsZero() && !meta.Finished.IsZero()
	if st.DurationKnown {
		st.DurationMS = meta.Finished.Sub(meta.Started).Milliseconds()
	}
	return st, true
}
