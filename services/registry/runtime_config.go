package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"go.yaml.in/yaml/v3"
)

type registryConfig struct {
	MaxBodyBytes                    *int64 `yaml:"max_body_bytes"`
	MaxNameDepth                    *int   `yaml:"max_name_depth"`
	ReadHeaderTimeoutSeconds        *int   `yaml:"read_header_timeout_seconds"`
	IdleTimeoutSeconds              *int   `yaml:"idle_timeout_seconds"`
	ShutdownTimeoutSeconds          *int   `yaml:"shutdown_timeout_seconds"`
	TelemetryShutdownTimeoutSeconds *int   `yaml:"telemetry_shutdown_timeout_seconds"`
	SeedTimeoutSeconds              *int   `yaml:"seed_timeout_seconds"`
	SeedRetryIntervalSeconds        *int   `yaml:"seed_retry_interval_seconds"`
	StatusFetchTimeoutSeconds       *int   `yaml:"status_fetch_timeout_seconds"`
	StatusFetchMaxBytes             *int64 `yaml:"status_fetch_max_bytes"`
}

type registryLimits struct {
	maxBodyBytes             int64
	maxNameDepth             int
	readHeaderTimeout        time.Duration
	idleTimeout              time.Duration
	shutdownTimeout          time.Duration
	telemetryShutdownTimeout time.Duration
	seedTimeout              time.Duration
	seedRetryInterval        time.Duration
	statusFetchTimeout       time.Duration
	statusFetchMaxBytes      int64
}

func requiredPositiveInt64(v *int64, key string) (int64, error) {
	if v == nil {
		return 0, fmt.Errorf("required configuration key %s is missing", key)
	}
	if *v <= 0 {
		return 0, fmt.Errorf("%s must be positive", key)
	}
	return *v, nil
}

func requiredPositiveSeconds(v *int, key string) (time.Duration, error) {
	if v == nil {
		return 0, fmt.Errorf("required configuration key %s is missing", key)
	}
	if *v <= 0 {
		return 0, fmt.Errorf("%s must be positive", key)
	}
	return time.Duration(*v) * time.Second, nil
}

func (c *registryConfig) GetMaxBodyBytes() (int64, error) {
	return requiredPositiveInt64(c.MaxBodyBytes, "max_body_bytes")
}

func (c *registryConfig) GetMaxNameDepth() (int, error) {
	if c.MaxNameDepth == nil {
		return 0, errors.New("required configuration key max_name_depth is missing")
	}
	if *c.MaxNameDepth <= 0 {
		return 0, errors.New("max_name_depth must be positive")
	}
	return *c.MaxNameDepth, nil
}

func loadRegistryConfig(path string) (_ registryLimits, err error) {
	f, err := os.Open(filepath.Clean(path))
	if err != nil {
		return registryLimits{}, err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	d := yaml.NewDecoder(f)
	d.KnownFields(true)
	var c registryConfig
	if decodeErr := d.Decode(&c); decodeErr != nil && !errors.Is(decodeErr, io.EOF) {
		return registryLimits{}, fmt.Errorf("reading registry configuration: %w", decodeErr)
	}
	var extra any
	if extraErr := d.Decode(&extra); extraErr != io.EOF {
		return registryLimits{}, errors.New("expected one YAML document in registry configuration")
	}
	bodyBytes, err := c.GetMaxBodyBytes()
	if err != nil {
		return registryLimits{}, err
	}
	depth, err := c.GetMaxNameDepth()
	if err != nil {
		return registryLimits{}, err
	}
	readHeaderTimeout, err := requiredPositiveSeconds(c.ReadHeaderTimeoutSeconds, "read_header_timeout_seconds")
	if err != nil {
		return registryLimits{}, err
	}
	idleTimeout, err := requiredPositiveSeconds(c.IdleTimeoutSeconds, "idle_timeout_seconds")
	if err != nil {
		return registryLimits{}, err
	}
	shutdownTimeout, err := requiredPositiveSeconds(c.ShutdownTimeoutSeconds, "shutdown_timeout_seconds")
	if err != nil {
		return registryLimits{}, err
	}
	telemetryShutdownTimeout, err := requiredPositiveSeconds(c.TelemetryShutdownTimeoutSeconds, "telemetry_shutdown_timeout_seconds")
	if err != nil {
		return registryLimits{}, err
	}
	seedTimeout, err := requiredPositiveSeconds(c.SeedTimeoutSeconds, "seed_timeout_seconds")
	if err != nil {
		return registryLimits{}, err
	}
	seedRetryInterval, err := requiredPositiveSeconds(c.SeedRetryIntervalSeconds, "seed_retry_interval_seconds")
	if err != nil {
		return registryLimits{}, err
	}
	statusFetchTimeout, err := requiredPositiveSeconds(c.StatusFetchTimeoutSeconds, "status_fetch_timeout_seconds")
	if err != nil {
		return registryLimits{}, err
	}
	statusFetchMaxBytes, err := requiredPositiveInt64(c.StatusFetchMaxBytes, "status_fetch_max_bytes")
	if err != nil {
		return registryLimits{}, err
	}
	return registryLimits{
		maxBodyBytes:             bodyBytes,
		maxNameDepth:             depth,
		readHeaderTimeout:        readHeaderTimeout,
		idleTimeout:              idleTimeout,
		shutdownTimeout:          shutdownTimeout,
		telemetryShutdownTimeout: telemetryShutdownTimeout,
		seedTimeout:              seedTimeout,
		seedRetryInterval:        seedRetryInterval,
		statusFetchTimeout:       statusFetchTimeout,
		statusFetchMaxBytes:      statusFetchMaxBytes,
	}, nil
}
