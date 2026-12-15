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

type rawBlobLimits struct {
	MaxObjectBytes        *int64 `yaml:"max_object_bytes"`
	MaxHeaderValueBytes   *int   `yaml:"max_header_value_bytes"`
	MaxBatchItems         *int   `yaml:"max_batch_items"`
	MaxBatchRequestBytes  *int64 `yaml:"max_batch_request_bytes"`
	MaxBatchResponseBytes *int64 `yaml:"max_batch_response_bytes"`
}

type rawBlobServer struct {
	ReadHeaderTimeoutSeconds        *int `yaml:"read_header_timeout_seconds"`
	IdleTimeoutSeconds              *int `yaml:"idle_timeout_seconds"`
	ShutdownTimeoutSeconds          *int `yaml:"shutdown_timeout_seconds"`
	TelemetryShutdownTimeoutSeconds *int `yaml:"telemetry_shutdown_timeout_seconds"`
}

type blobConfig struct {
	Limits rawBlobLimits `yaml:"limits"`
	Server rawBlobServer `yaml:"server"`
}

type blobLimits struct {
	MaxObjectBytes        int64
	MaxHeaderValueBytes   int
	MaxBatchItems         int
	MaxBatchRequestBytes  int64
	MaxBatchResponseBytes int64
}

type blobServerConfig struct {
	ReadHeaderTimeout        time.Duration
	IdleTimeout              time.Duration
	ShutdownTimeout          time.Duration
	TelemetryShutdownTimeout time.Duration
}

type resolvedBlobConfig struct {
	Limits blobLimits
	Server blobServerConfig
}

func loadBlobConfig(path string) (_ blobConfig, err error) {
	f, err := os.Open(filepath.Clean(path))
	if err != nil {
		return blobConfig{}, err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	var c blobConfig
	decoder := yaml.NewDecoder(f)
	decoder.KnownFields(true)
	if err := decoder.Decode(&c); err != nil {
		return blobConfig{}, fmt.Errorf("invalid YAML configuration: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return blobConfig{}, fmt.Errorf("configuration must contain one YAML document")
	}
	return c, nil
}

func (c blobConfig) MaxObjectBytes() (int64, error) {
	if c.Limits.MaxObjectBytes == nil {
		return 0, fmt.Errorf("missing required configuration key limits.max_object_bytes")
	}
	return *c.Limits.MaxObjectBytes, nil
}

func (c blobConfig) MaxHeaderValueBytes() (int, error) {
	if c.Limits.MaxHeaderValueBytes == nil {
		return 0, fmt.Errorf("missing required configuration key limits.max_header_value_bytes")
	}
	return *c.Limits.MaxHeaderValueBytes, nil
}

func requiredPositiveInt(v *int, key string) (int, error) {
	if v == nil {
		return 0, fmt.Errorf("missing required configuration key %s", key)
	}
	if *v <= 0 {
		return 0, fmt.Errorf("%s must be positive", key)
	}
	return *v, nil
}

func requiredPositiveInt64(v *int64, key string) (int64, error) {
	if v == nil {
		return 0, fmt.Errorf("missing required configuration key %s", key)
	}
	if *v <= 0 || *v == math.MaxInt64 {
		return 0, fmt.Errorf("%s must be between 1 and MaxInt64-1", key)
	}
	return *v, nil
}

func requiredSeconds(v *int, key string) (time.Duration, error) {
	if v == nil {
		return 0, fmt.Errorf("missing required configuration key %s", key)
	}
	if *v <= 0 {
		return 0, fmt.Errorf("%s must be positive", key)
	}
	return time.Duration(*v) * time.Second, nil
}

func (c blobConfig) resolve() (resolvedBlobConfig, error) {
	maxObjectBytes, err := c.MaxObjectBytes()
	if err != nil {
		return resolvedBlobConfig{}, err
	}
	maxHeaderValueBytes, err := c.MaxHeaderValueBytes()
	if err != nil {
		return resolvedBlobConfig{}, err
	}
	if maxObjectBytes <= 0 || maxObjectBytes == math.MaxInt64 {
		return resolvedBlobConfig{}, fmt.Errorf("limits.max_object_bytes must be between 1 and MaxInt64-1")
	}
	if maxHeaderValueBytes <= 0 {
		return resolvedBlobConfig{}, fmt.Errorf("limits.max_header_value_bytes must be positive")
	}
	maxBatchItems, err := requiredPositiveInt(c.Limits.MaxBatchItems, "limits.max_batch_items")
	if err != nil {
		return resolvedBlobConfig{}, err
	}
	maxBatchRequestBytes, err := requiredPositiveInt64(c.Limits.MaxBatchRequestBytes, "limits.max_batch_request_bytes")
	if err != nil {
		return resolvedBlobConfig{}, err
	}
	maxBatchResponseBytes, err := requiredPositiveInt64(c.Limits.MaxBatchResponseBytes, "limits.max_batch_response_bytes")
	if err != nil {
		return resolvedBlobConfig{}, err
	}
	readHeaderTimeout, err := requiredSeconds(c.Server.ReadHeaderTimeoutSeconds, "server.read_header_timeout_seconds")
	if err != nil {
		return resolvedBlobConfig{}, err
	}
	idleTimeout, err := requiredSeconds(c.Server.IdleTimeoutSeconds, "server.idle_timeout_seconds")
	if err != nil {
		return resolvedBlobConfig{}, err
	}
	shutdownTimeout, err := requiredSeconds(c.Server.ShutdownTimeoutSeconds, "server.shutdown_timeout_seconds")
	if err != nil {
		return resolvedBlobConfig{}, err
	}
	telemetryShutdownTimeout, err := requiredSeconds(c.Server.TelemetryShutdownTimeoutSeconds, "server.telemetry_shutdown_timeout_seconds")
	if err != nil {
		return resolvedBlobConfig{}, err
	}
	return resolvedBlobConfig{
		Limits: blobLimits{
			MaxObjectBytes:        maxObjectBytes,
			MaxHeaderValueBytes:   maxHeaderValueBytes,
			MaxBatchItems:         maxBatchItems,
			MaxBatchRequestBytes:  maxBatchRequestBytes,
			MaxBatchResponseBytes: maxBatchResponseBytes,
		},
		Server: blobServerConfig{
			ReadHeaderTimeout:        readHeaderTimeout,
			IdleTimeout:              idleTimeout,
			ShutdownTimeout:          shutdownTimeout,
			TelemetryShutdownTimeout: telemetryShutdownTimeout,
		},
	}, nil
}
