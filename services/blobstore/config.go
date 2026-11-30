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

type rawBlobLimits struct {
	MaxObjectBytes      *int64 `yaml:"max_object_bytes"`
	MaxHeaderValueBytes *int   `yaml:"max_header_value_bytes"`
}

type blobConfig struct {
	Limits rawBlobLimits `yaml:"limits"`
}

type blobLimits struct {
	MaxObjectBytes      int64
	MaxHeaderValueBytes int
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

func (c blobConfig) resolve() (blobLimits, error) {
	maxObjectBytes, err := c.MaxObjectBytes()
	if err != nil {
		return blobLimits{}, err
	}
	maxHeaderValueBytes, err := c.MaxHeaderValueBytes()
	if err != nil {
		return blobLimits{}, err
	}
	if maxObjectBytes <= 0 || maxObjectBytes == math.MaxInt64 {
		return blobLimits{}, fmt.Errorf("limits.max_object_bytes must be between 1 and MaxInt64-1")
	}
	if maxHeaderValueBytes <= 0 {
		return blobLimits{}, fmt.Errorf("limits.max_header_value_bytes must be positive")
	}
	return blobLimits{MaxObjectBytes: maxObjectBytes, MaxHeaderValueBytes: maxHeaderValueBytes}, nil
}
