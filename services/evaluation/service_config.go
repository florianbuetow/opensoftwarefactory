package main

import (
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"time"

	"go.yaml.in/yaml/v3"
)

type limitConfig struct {
	Default *int `yaml:"default_limit"`
	Maximum *int `yaml:"max_limit"`
}

type artifactPreviewConfig struct {
	MaxBytes *int64 `yaml:"max_bytes"`
}

type evidenceConfig struct {
	Default              *int `yaml:"default_limit"`
	Maximum              *int `yaml:"max_limit"`
	WindowPaddingSeconds *int `yaml:"window_padding_seconds"`
}

type seriesConfig struct {
	MaxHourBuckets *int `yaml:"max_hour_buckets"`
}

type projectionConfig struct {
	SnapshotChunkSize   *int `yaml:"snapshot_chunk_size"`
	PollIntervalSeconds *int `yaml:"poll_interval_seconds"`
}

type httpConfig struct {
	ReadHeaderTimeoutSeconds        *int   `yaml:"read_header_timeout_seconds"`
	IdleTimeoutSeconds              *int   `yaml:"idle_timeout_seconds"`
	ShutdownTimeoutSeconds          *int   `yaml:"shutdown_timeout_seconds"`
	TelemetryShutdownTimeoutSeconds *int   `yaml:"telemetry_shutdown_timeout_seconds"`
	ClientTimeoutSeconds            *int   `yaml:"client_timeout_seconds"`
	SQLDBTimeoutSeconds             *int   `yaml:"sqldb_timeout_seconds"`
	MaxSetBodyBytes                 *int64 `yaml:"max_set_body_bytes"`
	MaxRequestBodyBytes             *int64 `yaml:"max_request_body_bytes"`
	MaxBlobBytes                    *int64 `yaml:"max_blob_bytes"`
	MaxJSONResponseBytes            *int64 `yaml:"max_json_response_bytes"`
	MaxOpenObserveResponseBytes     *int64 `yaml:"max_openobserve_response_bytes"`
	MaxOrchestratorResponseBytes    *int64 `yaml:"max_orchestrator_response_bytes"`
	MaxErrorBodyBytes               *int64 `yaml:"max_error_body_bytes"`
}

type serviceConfig struct {
	Runs            limitConfig           `yaml:"runs"`
	Measurements    limitConfig           `yaml:"measurements"`
	ArtifactPreview artifactPreviewConfig `yaml:"artifact_preview"`
	Evidence        evidenceConfig        `yaml:"evidence"`
	Series          seriesConfig          `yaml:"series"`
	Projection      projectionConfig      `yaml:"projection"`
	HTTP            httpConfig            `yaml:"http"`
}

type serviceSettings struct {
	RunDefaultLimit              int
	RunMaxLimit                  int
	MeasurementDefaultLimit      int
	MeasurementMaxLimit          int
	ArtifactPreviewMaxBytes      int64
	EvidenceDefaultLimit         int
	EvidenceMaxLimit             int
	EvidenceWindowPadding        time.Duration
	SeriesMaxHourBuckets         int
	SnapshotChunkSize            int
	ProjectionPollInterval       time.Duration
	HTTPReadHeaderTimeout        time.Duration
	HTTPIdleTimeout              time.Duration
	HTTPShutdownTimeout          time.Duration
	TelemetryShutdownTimeout     time.Duration
	HTTPClientTimeout            time.Duration
	SQLDBTimeout                 time.Duration
	SetMaxBodyBytes              int64
	MaxRequestBodyBytes          int64
	MaxBlobBytes                 int64
	MaxJSONResponseBytes         int64
	MaxOpenObserveResponseBytes  int64
	MaxOrchestratorResponseBytes int64
	MaxErrorBodyBytes            int64
}

func loadServiceConfig(path string) (_ serviceConfig, err error) {
	file, err := os.Open(filepath.Clean(path))
	if err != nil {
		return serviceConfig{}, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	var config serviceConfig
	decoder := yaml.NewDecoder(file)
	decoder.KnownFields(true)
	if err := decoder.Decode(&config); err != nil && err != io.EOF {
		return serviceConfig{}, fmt.Errorf("invalid YAML service configuration: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return serviceConfig{}, errors.New("service configuration must contain one YAML document")
	}
	if _, err := config.settings(); err != nil {
		return serviceConfig{}, err
	}
	return config, nil
}

func requiredPositive[T ~int | ~int64](path string, value *T) (T, error) {
	if value == nil {
		return 0, fmt.Errorf("%s is required", path)
	}
	if *value <= 0 {
		return 0, fmt.Errorf("%s must be greater than zero", path)
	}
	return *value, nil
}

func requiredPositiveSeconds(path string, value *int) (time.Duration, error) {
	seconds, err := requiredPositive(path, value)
	if err != nil {
		return 0, err
	}
	return time.Duration(seconds) * time.Second, nil
}

func (c *serviceConfig) runDefaultLimit() (int, error) {
	return requiredPositive("runs.default_limit", c.Runs.Default)
}

func (c *serviceConfig) runMaxLimit() (int, error) {
	return requiredPositive("runs.max_limit", c.Runs.Maximum)
}

func (c *serviceConfig) measurementDefaultLimit() (int, error) {
	return requiredPositive("measurements.default_limit", c.Measurements.Default)
}

func (c *serviceConfig) measurementMaxLimit() (int, error) {
	return requiredPositive("measurements.max_limit", c.Measurements.Maximum)
}

func (c *serviceConfig) artifactPreviewMaxBytes() (int64, error) {
	value, err := requiredPositive("artifact_preview.max_bytes", c.ArtifactPreview.MaxBytes)
	if err != nil {
		return 0, err
	}
	if value == math.MaxInt64 {
		return 0, errors.New("artifact_preview.max_bytes must leave room for overflow detection")
	}
	return value, nil
}

func (c *serviceConfig) evidenceDefaultLimit() (int, error) {
	return requiredPositive("evidence.default_limit", c.Evidence.Default)
}

func (c *serviceConfig) evidenceMaxLimit() (int, error) {
	return requiredPositive("evidence.max_limit", c.Evidence.Maximum)
}

func (c *serviceConfig) evidenceWindowPadding() (time.Duration, error) {
	return requiredPositiveSeconds("evidence.window_padding_seconds", c.Evidence.WindowPaddingSeconds)
}

func (c *serviceConfig) seriesMaxHourBuckets() (int, error) {
	return requiredPositive("series.max_hour_buckets", c.Series.MaxHourBuckets)
}

func (c *serviceConfig) snapshotChunkSize() (int, error) {
	return requiredPositive("projection.snapshot_chunk_size", c.Projection.SnapshotChunkSize)
}

func (c *serviceConfig) projectionPollInterval() (time.Duration, error) {
	return requiredPositiveSeconds("projection.poll_interval_seconds", c.Projection.PollIntervalSeconds)
}

func (c *serviceConfig) httpReadHeaderTimeout() (time.Duration, error) {
	return requiredPositiveSeconds("http.read_header_timeout_seconds", c.HTTP.ReadHeaderTimeoutSeconds)
}

func (c *serviceConfig) httpIdleTimeout() (time.Duration, error) {
	return requiredPositiveSeconds("http.idle_timeout_seconds", c.HTTP.IdleTimeoutSeconds)
}

func (c *serviceConfig) httpShutdownTimeout() (time.Duration, error) {
	return requiredPositiveSeconds("http.shutdown_timeout_seconds", c.HTTP.ShutdownTimeoutSeconds)
}

func (c *serviceConfig) telemetryShutdownTimeout() (time.Duration, error) {
	return requiredPositiveSeconds("http.telemetry_shutdown_timeout_seconds", c.HTTP.TelemetryShutdownTimeoutSeconds)
}

func (c *serviceConfig) httpClientTimeout() (time.Duration, error) {
	return requiredPositiveSeconds("http.client_timeout_seconds", c.HTTP.ClientTimeoutSeconds)
}

func (c *serviceConfig) sqldbTimeout() (time.Duration, error) {
	return requiredPositiveSeconds("http.sqldb_timeout_seconds", c.HTTP.SQLDBTimeoutSeconds)
}

func (c *serviceConfig) maxSetBodyBytes() (int64, error) {
	return requiredPositive("http.max_set_body_bytes", c.HTTP.MaxSetBodyBytes)
}

func (c *serviceConfig) maxRequestBodyBytes() (int64, error) {
	return requiredPositive("http.max_request_body_bytes", c.HTTP.MaxRequestBodyBytes)
}

func (c *serviceConfig) maxBlobBytes() (int64, error) {
	return requiredPositive("http.max_blob_bytes", c.HTTP.MaxBlobBytes)
}

func (c *serviceConfig) maxJSONResponseBytes() (int64, error) {
	return requiredPositive("http.max_json_response_bytes", c.HTTP.MaxJSONResponseBytes)
}

func (c *serviceConfig) maxOpenObserveResponseBytes() (int64, error) {
	return requiredPositive("http.max_openobserve_response_bytes", c.HTTP.MaxOpenObserveResponseBytes)
}

func (c *serviceConfig) maxOrchestratorResponseBytes() (int64, error) {
	return requiredPositive("http.max_orchestrator_response_bytes", c.HTTP.MaxOrchestratorResponseBytes)
}

func (c *serviceConfig) maxErrorBodyBytes() (int64, error) {
	return requiredPositive("http.max_error_body_bytes", c.HTTP.MaxErrorBodyBytes)
}

func (c *serviceConfig) settings() (serviceSettings, error) {
	var settings serviceSettings
	var err error
	if settings.RunDefaultLimit, err = c.runDefaultLimit(); err != nil {
		return serviceSettings{}, err
	}
	if settings.RunMaxLimit, err = c.runMaxLimit(); err != nil {
		return serviceSettings{}, err
	}
	if settings.MeasurementDefaultLimit, err = c.measurementDefaultLimit(); err != nil {
		return serviceSettings{}, err
	}
	if settings.MeasurementMaxLimit, err = c.measurementMaxLimit(); err != nil {
		return serviceSettings{}, err
	}
	if settings.ArtifactPreviewMaxBytes, err = c.artifactPreviewMaxBytes(); err != nil {
		return serviceSettings{}, err
	}
	if settings.EvidenceDefaultLimit, err = c.evidenceDefaultLimit(); err != nil {
		return serviceSettings{}, err
	}
	if settings.EvidenceMaxLimit, err = c.evidenceMaxLimit(); err != nil {
		return serviceSettings{}, err
	}
	if settings.EvidenceWindowPadding, err = c.evidenceWindowPadding(); err != nil {
		return serviceSettings{}, err
	}
	if settings.SeriesMaxHourBuckets, err = c.seriesMaxHourBuckets(); err != nil {
		return serviceSettings{}, err
	}
	if settings.SnapshotChunkSize, err = c.snapshotChunkSize(); err != nil {
		return serviceSettings{}, err
	}
	if settings.ProjectionPollInterval, err = c.projectionPollInterval(); err != nil {
		return serviceSettings{}, err
	}
	if settings.HTTPReadHeaderTimeout, err = c.httpReadHeaderTimeout(); err != nil {
		return serviceSettings{}, err
	}
	if settings.HTTPIdleTimeout, err = c.httpIdleTimeout(); err != nil {
		return serviceSettings{}, err
	}
	if settings.HTTPShutdownTimeout, err = c.httpShutdownTimeout(); err != nil {
		return serviceSettings{}, err
	}
	if settings.TelemetryShutdownTimeout, err = c.telemetryShutdownTimeout(); err != nil {
		return serviceSettings{}, err
	}
	if settings.HTTPClientTimeout, err = c.httpClientTimeout(); err != nil {
		return serviceSettings{}, err
	}
	if settings.SQLDBTimeout, err = c.sqldbTimeout(); err != nil {
		return serviceSettings{}, err
	}
	if settings.SetMaxBodyBytes, err = c.maxSetBodyBytes(); err != nil {
		return serviceSettings{}, err
	}
	if settings.MaxRequestBodyBytes, err = c.maxRequestBodyBytes(); err != nil {
		return serviceSettings{}, err
	}
	if settings.MaxBlobBytes, err = c.maxBlobBytes(); err != nil {
		return serviceSettings{}, err
	}
	if settings.MaxJSONResponseBytes, err = c.maxJSONResponseBytes(); err != nil {
		return serviceSettings{}, err
	}
	if settings.MaxOpenObserveResponseBytes, err = c.maxOpenObserveResponseBytes(); err != nil {
		return serviceSettings{}, err
	}
	if settings.MaxOrchestratorResponseBytes, err = c.maxOrchestratorResponseBytes(); err != nil {
		return serviceSettings{}, err
	}
	if settings.MaxErrorBodyBytes, err = c.maxErrorBodyBytes(); err != nil {
		return serviceSettings{}, err
	}
	if settings.RunDefaultLimit > settings.RunMaxLimit {
		return serviceSettings{}, errors.New("runs.default_limit must not exceed runs.max_limit")
	}
	if settings.MeasurementDefaultLimit > settings.MeasurementMaxLimit {
		return serviceSettings{}, errors.New("measurements.default_limit must not exceed measurements.max_limit")
	}
	if settings.EvidenceDefaultLimit > settings.EvidenceMaxLimit {
		return serviceSettings{}, errors.New("evidence.default_limit must not exceed evidence.max_limit")
	}
	return settings, nil
}
