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

type runLimits struct {
	DefaultLimit *int `yaml:"default_limit"`
	MaxLimit     *int `yaml:"max_limit"`
}

type measurementLimits struct {
	DefaultPageSize *int `yaml:"default_page_size"`
	MaxPageSize     *int `yaml:"max_page_size"`
}

type serverLimits struct {
	ReadHeaderTimeoutSeconds *int   `yaml:"read_header_timeout_seconds"`
	IdleTimeoutSeconds       *int   `yaml:"idle_timeout_seconds"`
	ShutdownTimeoutSeconds   *int   `yaml:"shutdown_timeout_seconds"`
	MaxBodyBytes             *int64 `yaml:"max_body_bytes"`
}

type backfillLimits struct {
	RetryIntervalSeconds *int   `yaml:"retry_interval_seconds"`
	HTTPTimeoutSeconds   *int   `yaml:"http_timeout_seconds"`
	MaxListBytes         *int64 `yaml:"max_list_bytes"`
	MaxBlobBytes         *int64 `yaml:"max_blob_bytes"`
}

type config struct {
	Runs           runLimits         `yaml:"runs"`
	Measurements   measurementLimits `yaml:"measurements"`
	Configurations measurementLimits `yaml:"configurations"`
	Server         serverLimits      `yaml:"server"`
	Backfill       backfillLimits    `yaml:"backfill"`
}

type resolvedRunLimits struct {
	DefaultLimit int
	MaxLimit     int
}

type resolvedMeasurementLimits struct {
	DefaultPageSize int
	MaxPageSize     int
}

type resolvedServerConfig struct {
	ReadHeaderTimeout time.Duration
	IdleTimeout       time.Duration
	ShutdownTimeout   time.Duration
	MaxBodyBytes      int64
}

type resolvedBackfillConfig struct {
	RetryInterval time.Duration
	HTTPTimeout   time.Duration
	MaxListBytes  int64
	MaxBlobBytes  int64
}

type resolvedConfig struct {
	Runs           resolvedRunLimits
	Measurements   resolvedMeasurementLimits
	Configurations resolvedMeasurementLimits
	Server         resolvedServerConfig
	Backfill       resolvedBackfillConfig
}

func loadConfig(path string) (_ config, err error) {
	f, err := os.Open(filepath.Clean(path))
	if err != nil {
		return config{}, err
	}
	defer func() { err = errors.Join(err, f.Close()) }()

	var c config
	decoder := yaml.NewDecoder(f)
	decoder.KnownFields(true)
	if err := decoder.Decode(&c); err != nil {
		return config{}, fmt.Errorf("invalid YAML configuration: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return config{}, fmt.Errorf("configuration must contain one YAML document")
	}
	return c, nil
}

func requiredInt(value *int, key string) (int, error) {
	if value == nil {
		return 0, fmt.Errorf("missing required configuration key %s", key)
	}
	return *value, nil
}

func (c *config) RunDefaultLimit() (int, error) {
	return requiredInt(c.Runs.DefaultLimit, "runs.default_limit")
}

func (c *config) RunMaxLimit() (int, error) {
	return requiredInt(c.Runs.MaxLimit, "runs.max_limit")
}

func (c *config) MeasurementDefaultPageSize() (int, error) {
	return requiredInt(c.Measurements.DefaultPageSize, "measurements.default_page_size")
}

func (c *config) MeasurementMaxPageSize() (int, error) {
	return requiredInt(c.Measurements.MaxPageSize, "measurements.max_page_size")
}

func requiredSeconds(value *int, key string) (time.Duration, error) {
	if value == nil {
		return 0, fmt.Errorf("missing required configuration key %s", key)
	}
	if *value <= 0 {
		return 0, fmt.Errorf("%s must be positive", key)
	}
	return time.Duration(*value) * time.Second, nil
}

func requiredPositiveInt64(value *int64, key string) (int64, error) {
	if value == nil {
		return 0, fmt.Errorf("missing required configuration key %s", key)
	}
	if *value <= 0 {
		return 0, fmt.Errorf("%s must be positive", key)
	}
	return *value, nil
}

func (c *config) resolve() (resolvedConfig, error) {
	runDefault, err := c.RunDefaultLimit()
	if err != nil {
		return resolvedConfig{}, err
	}
	runMax, err := c.RunMaxLimit()
	if err != nil {
		return resolvedConfig{}, err
	}
	measurementDefault, err := c.MeasurementDefaultPageSize()
	if err != nil {
		return resolvedConfig{}, err
	}
	measurementMax, err := c.MeasurementMaxPageSize()
	if err != nil {
		return resolvedConfig{}, err
	}
	configurationDefault, err := requiredInt(c.Configurations.DefaultPageSize, "configurations.default_page_size")
	if err != nil {
		return resolvedConfig{}, err
	}
	configurationMax, err := requiredInt(c.Configurations.MaxPageSize, "configurations.max_page_size")
	if err != nil {
		return resolvedConfig{}, err
	}
	if runDefault <= 0 || runMax <= 0 || runDefault > runMax {
		return resolvedConfig{}, fmt.Errorf("runs limits must satisfy 1 <= default_limit <= max_limit")
	}
	if measurementDefault <= 0 || measurementMax <= 0 || measurementMax == math.MaxInt || measurementDefault > measurementMax {
		return resolvedConfig{}, fmt.Errorf("measurements limits must satisfy 1 <= default_page_size <= max_page_size")
	}
	if configurationDefault <= 0 || configurationMax <= 0 || configurationMax == math.MaxInt || configurationDefault > configurationMax {
		return resolvedConfig{}, fmt.Errorf("configurations limits must satisfy 1 <= default_page_size <= max_page_size")
	}
	readHeaderTimeout, err := requiredSeconds(c.Server.ReadHeaderTimeoutSeconds, "server.read_header_timeout_seconds")
	if err != nil {
		return resolvedConfig{}, err
	}
	idleTimeout, err := requiredSeconds(c.Server.IdleTimeoutSeconds, "server.idle_timeout_seconds")
	if err != nil {
		return resolvedConfig{}, err
	}
	shutdownTimeout, err := requiredSeconds(c.Server.ShutdownTimeoutSeconds, "server.shutdown_timeout_seconds")
	if err != nil {
		return resolvedConfig{}, err
	}
	maxBodyBytes, err := requiredPositiveInt64(c.Server.MaxBodyBytes, "server.max_body_bytes")
	if err != nil {
		return resolvedConfig{}, err
	}
	retryInterval, err := requiredSeconds(c.Backfill.RetryIntervalSeconds, "backfill.retry_interval_seconds")
	if err != nil {
		return resolvedConfig{}, err
	}
	httpTimeout, err := requiredSeconds(c.Backfill.HTTPTimeoutSeconds, "backfill.http_timeout_seconds")
	if err != nil {
		return resolvedConfig{}, err
	}
	maxListBytes, err := requiredPositiveInt64(c.Backfill.MaxListBytes, "backfill.max_list_bytes")
	if err != nil {
		return resolvedConfig{}, err
	}
	maxBlobBytes, err := requiredPositiveInt64(c.Backfill.MaxBlobBytes, "backfill.max_blob_bytes")
	if err != nil {
		return resolvedConfig{}, err
	}
	return resolvedConfig{
		Runs:           resolvedRunLimits{DefaultLimit: runDefault, MaxLimit: runMax},
		Measurements:   resolvedMeasurementLimits{DefaultPageSize: measurementDefault, MaxPageSize: measurementMax},
		Configurations: resolvedMeasurementLimits{DefaultPageSize: configurationDefault, MaxPageSize: configurationMax},
		Server: resolvedServerConfig{
			ReadHeaderTimeout: readHeaderTimeout,
			IdleTimeout:       idleTimeout,
			ShutdownTimeout:   shutdownTimeout,
			MaxBodyBytes:      maxBodyBytes,
		},
		Backfill: resolvedBackfillConfig{
			RetryInterval: retryInterval,
			HTTPTimeout:   httpTimeout,
			MaxListBytes:  maxListBytes,
			MaxBlobBytes:  maxBlobBytes,
		},
	}, nil
}
