// Package domain defines the core connector instance, event, tool, and capability contracts.
package domain

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"time"
)

// ErrNotFound reports a missing connector instance, secret, or cursor object.
var ErrNotFound = errors.New("not found")

// ErrPreconditionFailed reports a stale conditional revision on blobstore write.
var ErrPreconditionFailed = errors.New("precondition failed")

// InstanceIDPattern constrains connector instance IDs so they are safe for URLs, blobstore keys, and Secret names.
var InstanceIDPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// InstanceStatus tracks the last live health/sync status of a configured connector instance.
type InstanceStatus struct {
	CheckedAt    time.Time `json:"checked_at,omitempty"`
	LastSyncedAt time.Time `json:"last_synced_at,omitempty"`
	LastError    string    `json:"last_error,omitempty"`
	OK           bool      `json:"ok"`
}

// Instance represents one configured external integration connection stored in blobstore.
// Secrets are never serialized into Instance; they live in the matching Kubernetes Secret.
type Instance struct {
	ID            string          `json:"id"`
	Kind          string          `json:"kind"`
	Name          string          `json:"name"`
	Revision      string          `json:"revision,omitempty"`
	Config        json.RawMessage `json:"config"`
	LastStatus    InstanceStatus  `json:"last_status"`
	Enabled       bool            `json:"enabled"`
	IntakeEnabled bool            `json:"intake_enabled"`
}

// FieldSpec describes a UI-editable configuration or secret field for a provider.
type FieldSpec struct {
	Name        string `json:"name"`
	Label       string `json:"label"`
	Type        string `json:"type"`
	Placeholder string `json:"placeholder,omitempty"`
	Tip         string `json:"tip,omitempty"`
	Required    bool   `json:"required,omitempty"`
	Secret      bool   `json:"secret,omitempty"`
}

// ProviderMetadata advertises a connector kind's capabilities, event types, and UI schema.
type ProviderMetadata struct {
	Kind         string      `json:"kind"`
	DisplayName  string      `json:"display_name"`
	Mode         string      `json:"mode"`
	Description  string      `json:"description"`
	EventTypes   []string    `json:"event_types"`
	Allowlist    []string    `json:"allowlist"`
	Denylist     []string    `json:"denylist"`
	ConfigFields []FieldSpec `json:"config_fields"`
	SecretFields []FieldSpec `json:"secret_fields"`
}

// AuthMaterial holds the secret key/value pairs for one connector instance.
type AuthMaterial map[string]string

// Secrets returns all non-empty secret values for error and log scrubbing.
func (a AuthMaterial) Secrets() []string {
	out := make([]string, 0, len(a))
	for _, v := range a {
		if v != "" {
			out = append(out, v)
		}
	}
	return out
}

// ProbeResult summarizes the outcome of a live connection check.
type ProbeResult struct {
	BotID    string `json:"bot_id,omitempty"`
	Identity string `json:"identity,omitempty"`
	Detail   string `json:"detail,omitempty"`
	OK       bool   `json:"ok"`
}

// AuthProvider supplies validated credentials (refreshing OAuth tokens when needed).
type AuthProvider interface {
	Material(ctx context.Context) (AuthMaterial, error)
}

// ToolSpec describes one MCP tool exposed by a native provider.
type ToolSpec struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

// ToolHandler executes one curated MCP tool call.
type ToolHandler func(ctx context.Context, cfg json.RawMessage, auth AuthProvider, args json.RawMessage) (string, error)

// ToolSpecHandler pairs an MCP tool specification with its handler.
type ToolSpecHandler struct {
	Handler ToolHandler
	Spec    ToolSpec
}

// ToolSet provides table-driven MCP tool listing and dispatch with zero switch statements.
type ToolSet struct {
	byName  map[string]ToolHandler
	ordered []ToolSpec
}

// NewToolSet builds an immutable table-driven ToolSet from ordered tool definitions.
func NewToolSet(items ...ToolSpecHandler) *ToolSet {
	ts := &ToolSet{
		ordered: make([]ToolSpec, 0, len(items)),
		byName:  make(map[string]ToolHandler, len(items)),
	}
	for _, item := range items {
		ts.ordered = append(ts.ordered, item.Spec)
		ts.byName[item.Spec.Name] = item.Handler
	}
	return ts
}

// Tools returns the ordered tool definitions.
func (t *ToolSet) Tools() []ToolSpec {
	out := make([]ToolSpec, len(t.ordered))
	copy(out, t.ordered)
	return out
}

// Call dispatches tool execution by name.
func (t *ToolSet) Call(ctx context.Context, cfg json.RawMessage, auth AuthProvider, tool string, args json.RawMessage) (string, error) {
	h, ok := t.byName[tool]
	if !ok {
		return "", errors.New("unknown tool: " + tool)
	}
	return h(ctx, cfg, auth, args)
}

// MCPUpstream describes a target external/in-cluster streamable-http MCP server and injected headers.
type MCPUpstream struct {
	URL     string
	Headers map[string]string
	Secrets []string
}

// EventActor identifies who triggered an inbound integration event.
type EventActor struct {
	ID    string   `json:"id,omitempty"`
	Name  string   `json:"name,omitempty"`
	Roles []string `json:"roles,omitempty"`
	IsBot bool     `json:"is_bot,omitempty"`
}

// EventTarget identifies where an inbound event occurred for workflow callback routing.
type EventTarget struct {
	Workspace string `json:"team_or_workspace,omitempty"`
	Project   string `json:"project_or_space,omitempty"`
	Channel   string `json:"channel_or_chat,omitempty"`
	ThreadID  string `json:"thread_id,omitempty"`
	ItemID    string `json:"issue_key_or_page_id,omitempty"`
	URL       string `json:"url,omitempty"`
}

// NormalizedEvent is the canonical event envelope published to INTEGRATION_EVENTS.
type NormalizedEvent struct {
	OccurredAt    time.Time       `json:"occurred_at"`
	Target        EventTarget     `json:"target"`
	EventID       string          `json:"event_id"`
	Kind          string          `json:"kind"`
	InstanceID    string          `json:"instance_id"`
	EventType     string          `json:"event_type"`
	Title         string          `json:"title,omitempty"`
	Body          string          `json:"body,omitempty"`
	Instruction   string          `json:"instruction,omitempty"`
	State         string          `json:"state,omitempty"`
	Labels        []string        `json:"labels,omitempty"`
	Raw           json.RawMessage `json:"raw,omitempty"`
	Actor         EventActor      `json:"actor"`
	SchemaVersion int             `json:"schema_version"`
}

// SyncCursor persists pull-based ingestion progress per instance in blobstore.
type SyncCursor struct {
	Cursor    time.Time         `json:"cursor"`
	UpdatedAt time.Time         `json:"updated_at"`
	ETags     map[string]string `json:"etags,omitempty"`
	LastID    string            `json:"last_id,omitempty"`
	Offset    int64             `json:"offset,omitempty"`
}

// Provider is the minimal contract every connector kind implements.
type Provider interface {
	Kind() string
	Metadata() ProviderMetadata
	ValidateConfig(raw json.RawMessage, auth AuthMaterial) (json.RawMessage, error)
	TestConnection(ctx context.Context, cfg json.RawMessage, auth AuthMaterial) (ProbeResult, error)
}

// MCPProxyTarget is implemented by providers proxied to an upstream streamable-http MCP server.
type MCPProxyTarget interface {
	MCPTarget(ctx context.Context, cfg json.RawMessage, auth AuthProvider) (MCPUpstream, error)
}

// NativeToolProvider is implemented by providers serving curated MCP tools directly.
type NativeToolProvider interface {
	Tools() []ToolSpec
	CallTool(ctx context.Context, cfg json.RawMessage, auth AuthProvider, tool string, args json.RawMessage) (string, error)
}

// Poller is implemented by pull-based providers (Linear, Jira, Confluence, Telegram fallback/poll).
type Poller interface {
	Poll(ctx context.Context, inst *Instance, auth AuthProvider, cursor *SyncCursor) ([]*NormalizedEvent, *SyncCursor, error)
}

// StreamRunner is implemented by persistent-connection providers (Slack Socket Mode, Discord Gateway, Telegram getUpdates, Twitch EventSub WS).
type StreamRunner interface {
	RunStream(ctx context.Context, inst *Instance, auth AuthProvider, emit func(context.Context, *NormalizedEvent) error) error
}

// WebhookParser is implemented by providers supporting inbound HTTP webhooks.
type WebhookParser interface {
	ParseWebhook(ctx context.Context, inst *Instance, auth AuthMaterial, headers map[string]string, body []byte) ([]*NormalizedEvent, error)
}

// BlobStore abstracts atomic key-based instance and cursor persistence.
type BlobStore interface {
	GetWithRevision(ctx context.Context, id string) (data []byte, revision string, err error)
	PutIfAbsent(ctx context.Context, id string, data []byte, creator string) (revision string, err error)
	PutIfMatch(ctx context.Context, id string, data []byte, creator, revision string) (newRevision string, err error)
	PutJSON(ctx context.Context, id string, value any, creator string) error
	List(ctx context.Context, prefix string) ([]string, error)
	Delete(ctx context.Context, id string) error
}

// SecretStore abstracts Kubernetes Secret storage for per-instance credentials.
type SecretStore interface {
	ApplySecret(ctx context.Context, name string, labels, data map[string]string) error
	Secret(ctx context.Context, name string) (map[string]string, error)
	DeleteSecret(ctx context.Context, name string) error
}

// EventPublisher publishes normalized inbound events to JetStream.
type EventPublisher interface {
	Publish(ctx context.Context, ev *NormalizedEvent) error
}
