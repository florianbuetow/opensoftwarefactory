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

type runLimits struct {
	DefaultLimit *int `yaml:"default_limit"`
	MaxLimit     *int `yaml:"max_limit"`
}

type measurementLimits struct {
	DefaultPageSize *int `yaml:"default_page_size"`
	MaxPageSize     *int `yaml:"max_page_size"`
}

type config struct {
	Runs         runLimits         `yaml:"runs"`
	Measurements measurementLimits `yaml:"measurements"`
}

type resolvedRunLimits struct {
	DefaultLimit int
	MaxLimit     int
}

type resolvedMeasurementLimits struct {
	DefaultPageSize int
	MaxPageSize     int
}

type resolvedConfig struct {
	Runs         resolvedRunLimits
	Measurements resolvedMeasurementLimits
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

func (c config) RunDefaultLimit() (int, error) {
	return requiredInt(c.Runs.DefaultLimit, "runs.default_limit")
}

func (c config) RunMaxLimit() (int, error) {
	return requiredInt(c.Runs.MaxLimit, "runs.max_limit")
}

func (c config) MeasurementDefaultPageSize() (int, error) {
	return requiredInt(c.Measurements.DefaultPageSize, "measurements.default_page_size")
}

func (c config) MeasurementMaxPageSize() (int, error) {
	return requiredInt(c.Measurements.MaxPageSize, "measurements.max_page_size")
}

func (c config) resolve() (resolvedConfig, error) {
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
	if runDefault <= 0 || runMax <= 0 || runDefault > runMax {
		return resolvedConfig{}, fmt.Errorf("runs limits must satisfy 1 <= default_limit <= max_limit")
	}
	if measurementDefault <= 0 || measurementMax <= 0 || measurementMax == math.MaxInt || measurementDefault > measurementMax {
		return resolvedConfig{}, fmt.Errorf("measurements limits must satisfy 1 <= default_page_size <= max_page_size")
	}
	return resolvedConfig{
		Runs:         resolvedRunLimits{DefaultLimit: runDefault, MaxLimit: runMax},
		Measurements: resolvedMeasurementLimits{DefaultPageSize: measurementDefault, MaxPageSize: measurementMax},
	}, nil
}
