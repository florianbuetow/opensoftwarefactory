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

type runtimeLimits struct {
	MaxStdioMessageBytes *int   `yaml:"max_stdio_message_bytes"`
	MaxResponseBytes     *int   `yaml:"max_response_bytes"`
	MaxRequestBodyBytes  *int64 `yaml:"max_request_body_bytes"`
	MaxBlobBytes         *int64 `yaml:"max_blob_bytes"`
}

type runtimeTimeouts struct {
	ServerReadHeaderSeconds     *int     `yaml:"server_read_header_seconds"`
	ServerIdleSeconds           *int     `yaml:"server_idle_seconds"`
	ServerShutdownSeconds       *int     `yaml:"server_shutdown_seconds"`
	TelemetryShutdownSeconds    *int     `yaml:"telemetry_shutdown_seconds"`
	BlobstoreSeconds            *int     `yaml:"blobstore_seconds"`
	StartupWaitSeconds          *int     `yaml:"startup_wait_seconds"`
	StartupRetryIntervalSeconds *int     `yaml:"startup_retry_interval_seconds"`
	RequestSeconds              *int     `yaml:"request_seconds"`
	UpstreamControlSeconds      *int     `yaml:"upstream_control_seconds"`
	SessionCleanupSeconds       *int     `yaml:"session_cleanup_seconds"`
	StdioCancelSeconds          *float64 `yaml:"stdio_cancel_seconds"`
	StdioStopSeconds            *int     `yaml:"stdio_stop_seconds"`
}

type runtimeConfig struct {
	Limits   runtimeLimits   `yaml:"limits"`
	Timeouts runtimeTimeouts `yaml:"timeouts"`
}

type resolvedRuntimeConfig struct {
	MaxStdioMessageBytes     int
	MaxResponseBytes         int
	MaxRequestBodyBytes      int64
	MaxBlobBytes             int64
	ServerReadHeaderTimeout  time.Duration
	ServerIdleTimeout        time.Duration
	ServerShutdownTimeout    time.Duration
	TelemetryShutdownTimeout time.Duration
	BlobstoreTimeout         time.Duration
	StartupWaitTimeout       time.Duration
	StartupRetryInterval     time.Duration
	RequestTimeout           time.Duration
	UpstreamControlTimeout   time.Duration
	SessionCleanupTimeout    time.Duration
	StdioCancelTimeout       time.Duration
	StdioStopTimeout         time.Duration
}

func loadRuntimeConfig(path string) (_ runtimeConfig, err error) {
	f, err := os.Open(filepath.Clean(path))
	if err != nil {
		return runtimeConfig{}, err
	}
	defer func() { err = errors.Join(err, f.Close()) }()

	var c runtimeConfig
	decoder := yaml.NewDecoder(f)
	decoder.KnownFields(true)
	if err := decoder.Decode(&c); err != nil {
		return runtimeConfig{}, fmt.Errorf("invalid YAML configuration: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return runtimeConfig{}, fmt.Errorf("configuration must contain one YAML document")
	}
	return c, nil
}

func requiredPositiveInt[T ~int | ~int64](key string, v *T) (T, error) {
	if v == nil {
		return 0, fmt.Errorf("missing required configuration key %s", key)
	}
	if *v <= 0 {
		return 0, fmt.Errorf("%s must be positive", key)
	}
	return *v, nil
}

func requiredPositiveSeconds(key string, v *int) (time.Duration, error) {
	seconds, err := requiredPositiveInt(key, v)
	if err != nil {
		return 0, err
	}
	return time.Duration(seconds) * time.Second, nil
}

func requiredPositiveFloatSeconds(key string, v *float64) (time.Duration, error) {
	if v == nil {
		return 0, fmt.Errorf("missing required configuration key %s", key)
	}
	if math.IsNaN(*v) || math.IsInf(*v, 0) || *v <= 0 {
		return 0, fmt.Errorf("%s must be positive", key)
	}
	ns := *v * float64(time.Second)
	if ns > float64(math.MaxInt64) {
		return 0, fmt.Errorf("%s exceeds maximum duration", key)
	}
	d := time.Duration(ns)
	if d <= 0 {
		return 0, fmt.Errorf("%s must be positive", key)
	}
	return d, nil
}

func (c *runtimeConfig) MaxStdioMessageBytes() (int, error) {
	if c.Limits.MaxStdioMessageBytes == nil {
		return 0, fmt.Errorf("missing required configuration key limits.max_stdio_message_bytes")
	}
	return *c.Limits.MaxStdioMessageBytes, nil
}

func (c *runtimeConfig) MaxResponseBytes() (int, error) {
	if c.Limits.MaxResponseBytes == nil {
		return 0, fmt.Errorf("missing required configuration key limits.max_response_bytes")
	}
	return *c.Limits.MaxResponseBytes, nil
}

func (c *runtimeConfig) resolve() (resolvedRuntimeConfig, error) {
	maxStdioMessageBytes, err := c.MaxStdioMessageBytes()
	if err != nil {
		return resolvedRuntimeConfig{}, err
	}
	maxResponseBytes, err := c.MaxResponseBytes()
	if err != nil {
		return resolvedRuntimeConfig{}, err
	}
	if maxStdioMessageBytes <= 0 {
		return resolvedRuntimeConfig{}, fmt.Errorf("limits.max_stdio_message_bytes must be positive")
	}
	if maxResponseBytes <= 0 || maxResponseBytes == math.MaxInt {
		return resolvedRuntimeConfig{}, fmt.Errorf("limits.max_response_bytes must be between 1 and MaxInt-1")
	}
	r := resolvedRuntimeConfig{
		MaxStdioMessageBytes: maxStdioMessageBytes,
		MaxResponseBytes:     maxResponseBytes,
	}
	if r.MaxRequestBodyBytes, err = requiredPositiveInt("limits.max_request_body_bytes", c.Limits.MaxRequestBodyBytes); err != nil {
		return resolvedRuntimeConfig{}, err
	}
	if r.MaxBlobBytes, err = requiredPositiveInt("limits.max_blob_bytes", c.Limits.MaxBlobBytes); err != nil {
		return resolvedRuntimeConfig{}, err
	}
	if r.ServerReadHeaderTimeout, err = requiredPositiveSeconds("timeouts.server_read_header_seconds", c.Timeouts.ServerReadHeaderSeconds); err != nil {
		return resolvedRuntimeConfig{}, err
	}
	if r.ServerIdleTimeout, err = requiredPositiveSeconds("timeouts.server_idle_seconds", c.Timeouts.ServerIdleSeconds); err != nil {
		return resolvedRuntimeConfig{}, err
	}
	if r.ServerShutdownTimeout, err = requiredPositiveSeconds("timeouts.server_shutdown_seconds", c.Timeouts.ServerShutdownSeconds); err != nil {
		return resolvedRuntimeConfig{}, err
	}
	if r.TelemetryShutdownTimeout, err = requiredPositiveSeconds("timeouts.telemetry_shutdown_seconds", c.Timeouts.TelemetryShutdownSeconds); err != nil {
		return resolvedRuntimeConfig{}, err
	}
	if r.BlobstoreTimeout, err = requiredPositiveSeconds("timeouts.blobstore_seconds", c.Timeouts.BlobstoreSeconds); err != nil {
		return resolvedRuntimeConfig{}, err
	}
	if r.StartupWaitTimeout, err = requiredPositiveSeconds("timeouts.startup_wait_seconds", c.Timeouts.StartupWaitSeconds); err != nil {
		return resolvedRuntimeConfig{}, err
	}
	if r.StartupRetryInterval, err = requiredPositiveSeconds("timeouts.startup_retry_interval_seconds", c.Timeouts.StartupRetryIntervalSeconds); err != nil {
		return resolvedRuntimeConfig{}, err
	}
	if r.RequestTimeout, err = requiredPositiveSeconds("timeouts.request_seconds", c.Timeouts.RequestSeconds); err != nil {
		return resolvedRuntimeConfig{}, err
	}
	if r.UpstreamControlTimeout, err = requiredPositiveSeconds("timeouts.upstream_control_seconds", c.Timeouts.UpstreamControlSeconds); err != nil {
		return resolvedRuntimeConfig{}, err
	}
	if r.SessionCleanupTimeout, err = requiredPositiveSeconds("timeouts.session_cleanup_seconds", c.Timeouts.SessionCleanupSeconds); err != nil {
		return resolvedRuntimeConfig{}, err
	}
	if r.StdioCancelTimeout, err = requiredPositiveFloatSeconds("timeouts.stdio_cancel_seconds", c.Timeouts.StdioCancelSeconds); err != nil {
		return resolvedRuntimeConfig{}, err
	}
	if r.StdioStopTimeout, err = requiredPositiveSeconds("timeouts.stdio_stop_seconds", c.Timeouts.StdioStopSeconds); err != nil {
		return resolvedRuntimeConfig{}, err
	}
	return r, nil
}
