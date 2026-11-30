package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"go.yaml.in/yaml/v3"
)

type registryConfig struct {
	MaxBodyBytes *int64 `yaml:"max_body_bytes"`
	MaxNameDepth *int   `yaml:"max_name_depth"`
}

type registryLimits struct {
	maxBodyBytes int64
	maxNameDepth int
}

func (c registryConfig) GetMaxBodyBytes() (int64, error) {
	if c.MaxBodyBytes == nil {
		return 0, errors.New("required configuration key max_body_bytes is missing")
	}
	if *c.MaxBodyBytes <= 0 {
		return 0, errors.New("max_body_bytes must be positive")
	}
	return *c.MaxBodyBytes, nil
}

func (c registryConfig) GetMaxNameDepth() (int, error) {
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
	return registryLimits{maxBodyBytes: bodyBytes, maxNameDepth: depth}, nil
}
