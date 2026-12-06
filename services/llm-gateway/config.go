package main

import (
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

const (
	schemeHTTP  = "http"
	schemeHTTPS = "https"
	authNone    = "none"
	authBearer  = "bearer"
)

// Auth is how the gateway authenticates to one provider.
type Auth struct {
	Type     string `yaml:"type"`
	Token    string `yaml:"token"`
	Username string `yaml:"username"`
	Password string `yaml:"password"`
}

// Provider is one upstream model API and the public model names it serves.
type Provider struct {
	Models    map[string]string `yaml:"models"`
	Name      string            `yaml:"name"`
	BaseURL   string            `yaml:"base_url"`
	Auth      Auth              `yaml:"auth"`
	Streaming bool              `yaml:"streaming"`
}

type transportConfig struct {
	MaxIdleConns        *int  `yaml:"max_idle_conns"`
	MaxIdleConnsPerHost *int  `yaml:"max_idle_conns_per_host"`
	DisableCompression  *bool `yaml:"disable_compression"`
}

type serverConfig struct {
	ReadHeaderTimeoutSeconds *int `yaml:"read_header_timeout_seconds"`
	IdleTimeoutSeconds       *int `yaml:"idle_timeout_seconds"`
	ShutdownTimeoutSeconds   *int `yaml:"shutdown_timeout_seconds"`
}

type resolvedServerConfig struct {
	readHeaderTimeout time.Duration
	idleTimeout       time.Duration
	shutdownTimeout   time.Duration
}

type timeoutsConfig struct {
	EvidenceClientSeconds        *int `yaml:"evidence_client_seconds"`
	ModelListSeconds             *int `yaml:"model_list_seconds"`
	DiscoverySeconds             *int `yaml:"discovery_seconds"`
	SelectionWaitSeconds         *int `yaml:"selection_wait_seconds"`
	SelectionPollIntervalSeconds *int `yaml:"selection_poll_interval_seconds"`
	StartupReplaySeconds         *int `yaml:"startup_replay_seconds"`
	UsageDeliverySeconds         *int `yaml:"usage_delivery_seconds"`
	UsageReplayIntervalSeconds   *int `yaml:"usage_replay_interval_seconds"`
	UsageReplaySeconds           *int `yaml:"usage_replay_seconds"`
}

type resolvedTimeouts struct {
	evidenceClient        time.Duration
	modelList             time.Duration
	discovery             time.Duration
	selectionWait         time.Duration
	selectionPollInterval time.Duration
	startupReplay         time.Duration
	usageDelivery         time.Duration
	usageReplayInterval   time.Duration
	usageReplay           time.Duration
}

type limitsConfig struct {
	MaxRequestBodyBytes      *int64 `yaml:"max_request_body_bytes"`
	MaxListResponseBytes     *int64 `yaml:"max_list_response_bytes"`
	MaxProviderResponseBytes *int64 `yaml:"max_provider_response_bytes"`
	MaxEvidenceResponseBytes *int64 `yaml:"max_evidence_response_bytes"`
	MaxDrainBytes            *int64 `yaml:"max_drain_bytes"`
	MaxErrorSnippetBytes     *int64 `yaml:"max_error_snippet_bytes"`
}

type resolvedLimits struct {
	maxRequestBodyBytes      int64
	maxListResponseBytes     int64
	maxProviderResponseBytes int64
	maxEvidenceResponseBytes int64
	maxDrainBytes            int64
	maxErrorSnippetBytes     int64
}

// Config is the gateway configuration file.
type Config struct {
	Transport        transportConfig `yaml:"transport"`
	Server           serverConfig    `yaml:"server"`
	Timeouts         timeoutsConfig  `yaml:"timeouts"`
	Limits           limitsConfig    `yaml:"limits"`
	UsageReplayLimit *int            `yaml:"usage_replay_limit"`
	Providers        []Provider      `yaml:"providers"`
	LogLevel         string          `yaml:"log_level"`
	BlobstoreURL     string          `yaml:"blobstore_url"`
	EvaluationURL    string          `yaml:"evaluation_url"`
	Telemetry        TelemetryConfig `yaml:"telemetry"`
}
type route struct {
	provider *Provider
	model    string
}

func loadConfig(path string) (_ Config, err error) {
	c := Config{LogLevel: "DEBUG"}
	f, err := os.Open(filepath.Clean(path))
	if err != nil {
		return c, err
	}
	defer func() { err = closeAfter(err, f) }()
	d := yaml.NewDecoder(f)
	d.KnownFields(true)
	if err = d.Decode(&c); err != nil {
		return c, fmt.Errorf("invalid YAML configuration")
	}
	var extra any
	if err = d.Decode(&extra); err != io.EOF {
		return c, fmt.Errorf("configuration must contain one YAML document")
	}
	if _, err = c.GetUsageReplayLimit(); err != nil {
		return c, err
	}
	if _, err = c.GetMaxIdleConns(); err != nil {
		return c, err
	}
	if _, err = c.GetMaxIdleConnsPerHost(); err != nil {
		return c, err
	}
	if _, err = c.GetDisableCompression(); err != nil {
		return c, err
	}
	if _, err = c.Telemetry.GetQueueSize(); err != nil {
		return c, err
	}
	if _, err = c.Telemetry.GetBatchSize(); err != nil {
		return c, err
	}
	if _, err = c.Telemetry.GetShutdownTimeout(); err != nil {
		return c, err
	}
	if _, err = c.resolveServer(); err != nil {
		return c, err
	}
	if _, err = c.resolveTimeouts(); err != nil {
		return c, err
	}
	if _, err = c.resolveLimits(); err != nil {
		return c, err
	}
	_, err = routes(&c)
	return c, err
}

func routes(c *Config) (map[string]route, error) {
	out := make(map[string]route)
	names := make(map[string]bool)
	for name, endpoint := range map[string]string{"blobstore_url": c.BlobstoreURL, "evaluation_url": c.EvaluationURL} {
		if endpoint == "" {
			continue
		}
		u, err := url.Parse(endpoint)
		if err != nil || u.Host == "" || (u.Scheme != schemeHTTP && u.Scheme != schemeHTTPS) || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return nil, fmt.Errorf("%s must be an HTTP(S) URL without credentials, query or fragment", name)
		}
	}
	if len(c.Providers) == 0 {
		return nil, fmt.Errorf("at least one provider is required")
	}
	for i := range c.Providers {
		p := &c.Providers[i]
		if p.Name == "" || names[p.Name] || strings.HasPrefix(p.Name, ".") || strings.Contains(p.Name, "..") || strings.ContainsAny(p.Name, "/\\") {
			return nil, fmt.Errorf("provider names must be nonempty, unique, and a single path segment")
		}
		names[p.Name] = true
		u, err := url.Parse(p.BaseURL)
		if err != nil || u.Host == "" || (u.Scheme != schemeHTTP && u.Scheme != schemeHTTPS) || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return nil, fmt.Errorf("provider base_url must be an HTTP(S) URL without credentials, query or fragment")
		}
		p.BaseURL = strings.TrimRight(p.BaseURL, "/")
		switch p.Auth.Type {
		case authNone:
		case authBearer:
			if p.Auth.Token == "" || strings.ContainsAny(p.Auth.Token, "\r\n") {
				return nil, fmt.Errorf("bearer token is missing or invalid")
			}
		case "basic":
			if p.Auth.Username == "" || strings.Contains(p.Auth.Username, ":") {
				return nil, fmt.Errorf("basic username is missing or invalid")
			}
		default:
			return nil, fmt.Errorf("auth.type must be none, bearer or basic")
		}
		if len(p.Models) == 0 {
			return nil, fmt.Errorf("each provider requires model mappings")
		}
		for alias, model := range p.Models {
			if alias == "" || model == "" {
				return nil, fmt.Errorf("model names cannot be empty")
			}
			if _, ok := out[alias]; ok {
				return nil, fmt.Errorf("model aliases must be unique across providers")
			}
			out[alias] = route{p, model}
		}
	}
	return out, nil
}

func requiredValue[T any](key string, value *T) (T, error) {
	if value == nil {
		var zero T
		return zero, fmt.Errorf("required configuration key %s is missing", key)
	}
	return *value, nil
}

func positiveInt(key string, value *int) (int, error) {
	n, err := requiredValue(key, value)
	if err == nil && n <= 0 {
		return 0, fmt.Errorf("%s must be positive", key)
	}
	return n, err
}

func positiveInt64(key string, value *int64) (int64, error) {
	n, err := requiredValue(key, value)
	if err == nil && n <= 0 {
		return 0, fmt.Errorf("%s must be positive", key)
	}
	return n, err
}

func positiveSeconds(key string, value *int) (time.Duration, error) {
	n, err := positiveInt(key, value)
	if err != nil {
		return 0, err
	}
	return time.Duration(n) * time.Second, nil
}

func (c *Config) resolveServer() (resolvedServerConfig, error) {
	readHeader, err := positiveSeconds("server.read_header_timeout_seconds", c.Server.ReadHeaderTimeoutSeconds)
	if err != nil {
		return resolvedServerConfig{}, err
	}
	idle, err := positiveSeconds("server.idle_timeout_seconds", c.Server.IdleTimeoutSeconds)
	if err != nil {
		return resolvedServerConfig{}, err
	}
	shutdown, err := positiveSeconds("server.shutdown_timeout_seconds", c.Server.ShutdownTimeoutSeconds)
	if err != nil {
		return resolvedServerConfig{}, err
	}
	return resolvedServerConfig{
		readHeaderTimeout: readHeader,
		idleTimeout:       idle,
		shutdownTimeout:   shutdown,
	}, nil
}

func (c *Config) resolveTimeouts() (resolvedTimeouts, error) {
	var out resolvedTimeouts
	for _, spec := range []struct {
		ptr *int
		dst *time.Duration
		key string
	}{
		{c.Timeouts.EvidenceClientSeconds, &out.evidenceClient, "timeouts.evidence_client_seconds"},
		{c.Timeouts.ModelListSeconds, &out.modelList, "timeouts.model_list_seconds"},
		{c.Timeouts.DiscoverySeconds, &out.discovery, "timeouts.discovery_seconds"},
		{c.Timeouts.SelectionWaitSeconds, &out.selectionWait, "timeouts.selection_wait_seconds"},
		{c.Timeouts.SelectionPollIntervalSeconds, &out.selectionPollInterval, "timeouts.selection_poll_interval_seconds"},
		{c.Timeouts.StartupReplaySeconds, &out.startupReplay, "timeouts.startup_replay_seconds"},
		{c.Timeouts.UsageDeliverySeconds, &out.usageDelivery, "timeouts.usage_delivery_seconds"},
		{c.Timeouts.UsageReplayIntervalSeconds, &out.usageReplayInterval, "timeouts.usage_replay_interval_seconds"},
		{c.Timeouts.UsageReplaySeconds, &out.usageReplay, "timeouts.usage_replay_seconds"},
	} {
		d, err := positiveSeconds(spec.key, spec.ptr)
		if err != nil {
			return resolvedTimeouts{}, err
		}
		*spec.dst = d
	}
	return out, nil
}

func (c *Config) resolveLimits() (resolvedLimits, error) {
	var out resolvedLimits
	for _, spec := range []struct {
		ptr *int64
		dst *int64
		key string
	}{
		{c.Limits.MaxRequestBodyBytes, &out.maxRequestBodyBytes, "limits.max_request_body_bytes"},
		{c.Limits.MaxListResponseBytes, &out.maxListResponseBytes, "limits.max_list_response_bytes"},
		{c.Limits.MaxProviderResponseBytes, &out.maxProviderResponseBytes, "limits.max_provider_response_bytes"},
		{c.Limits.MaxEvidenceResponseBytes, &out.maxEvidenceResponseBytes, "limits.max_evidence_response_bytes"},
		{c.Limits.MaxDrainBytes, &out.maxDrainBytes, "limits.max_drain_bytes"},
		{c.Limits.MaxErrorSnippetBytes, &out.maxErrorSnippetBytes, "limits.max_error_snippet_bytes"},
	} {
		v, err := positiveInt64(spec.key, spec.ptr)
		if err != nil {
			return resolvedLimits{}, err
		}
		*spec.dst = v
	}
	return out, nil
}

// GetUsageReplayLimit returns the configured usage replay batch limit.
func (c *Config) GetUsageReplayLimit() (int, error) {
	return positiveInt("usage_replay_limit", c.UsageReplayLimit)
}

// GetMaxIdleConns returns the configured maximum idle HTTP connections.
func (c *Config) GetMaxIdleConns() (int, error) {
	return positiveInt("transport.max_idle_conns", c.Transport.MaxIdleConns)
}

// GetMaxIdleConnsPerHost returns the configured maximum idle HTTP connections per host.
func (c *Config) GetMaxIdleConnsPerHost() (int, error) {
	return positiveInt("transport.max_idle_conns_per_host", c.Transport.MaxIdleConnsPerHost)
}

// GetDisableCompression returns whether HTTP transport compression is disabled.
func (c *Config) GetDisableCompression() (bool, error) {
	return requiredValue("transport.disable_compression", c.Transport.DisableCompression)
}
