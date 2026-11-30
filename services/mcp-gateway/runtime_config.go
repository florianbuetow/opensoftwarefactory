package main

import (
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"

	"go.yaml.in/yaml/v3"
)

type runtimeLimits struct {
	MaxStdioMessageBytes *int `yaml:"max_stdio_message_bytes"`
	MaxResponseBytes     *int `yaml:"max_response_bytes"`
}

type runtimeConfig struct {
	Limits runtimeLimits `yaml:"limits"`
}

type resolvedRuntimeConfig struct {
	MaxStdioMessageBytes int
	MaxResponseBytes     int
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

func (c runtimeConfig) MaxStdioMessageBytes() (int, error) {
	if c.Limits.MaxStdioMessageBytes == nil {
		return 0, fmt.Errorf("missing required configuration key limits.max_stdio_message_bytes")
	}
	return *c.Limits.MaxStdioMessageBytes, nil
}

func (c runtimeConfig) MaxResponseBytes() (int, error) {
	if c.Limits.MaxResponseBytes == nil {
		return 0, fmt.Errorf("missing required configuration key limits.max_response_bytes")
	}
	return *c.Limits.MaxResponseBytes, nil
}

func (c runtimeConfig) resolve() (resolvedRuntimeConfig, error) {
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
	return resolvedRuntimeConfig{MaxStdioMessageBytes: maxStdioMessageBytes, MaxResponseBytes: maxResponseBytes}, nil
}
