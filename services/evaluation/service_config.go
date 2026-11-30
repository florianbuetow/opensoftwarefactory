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

type limitConfig struct {
	Default *int `yaml:"default_limit"`
	Maximum *int `yaml:"max_limit"`
}

type artifactPreviewConfig struct {
	MaxBytes *int64 `yaml:"max_bytes"`
}

type evidenceConfig struct {
	Default *int `yaml:"default_limit"`
	Maximum *int `yaml:"max_limit"`
}

type seriesConfig struct {
	MaxHourBuckets *int `yaml:"max_hour_buckets"`
}

type projectionConfig struct {
	SnapshotChunkSize *int `yaml:"snapshot_chunk_size"`
}

type serviceConfig struct {
	Runs            limitConfig           `yaml:"runs"`
	Measurements    limitConfig           `yaml:"measurements"`
	ArtifactPreview artifactPreviewConfig `yaml:"artifact_preview"`
	Evidence        evidenceConfig        `yaml:"evidence"`
	Series          seriesConfig          `yaml:"series"`
	Projection      projectionConfig      `yaml:"projection"`
}

type serviceSettings struct {
	RunDefaultLimit         int
	RunMaxLimit             int
	MeasurementDefaultLimit int
	MeasurementMaxLimit     int
	ArtifactPreviewMaxBytes int64
	EvidenceDefaultLimit    int
	EvidenceMaxLimit        int
	SeriesMaxHourBuckets    int
	SnapshotChunkSize       int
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

func (c serviceConfig) runDefaultLimit() (int, error) {
	return requiredPositive("runs.default_limit", c.Runs.Default)
}

func (c serviceConfig) runMaxLimit() (int, error) {
	return requiredPositive("runs.max_limit", c.Runs.Maximum)
}

func (c serviceConfig) measurementDefaultLimit() (int, error) {
	return requiredPositive("measurements.default_limit", c.Measurements.Default)
}

func (c serviceConfig) measurementMaxLimit() (int, error) {
	return requiredPositive("measurements.max_limit", c.Measurements.Maximum)
}

func (c serviceConfig) artifactPreviewMaxBytes() (int64, error) {
	value, err := requiredPositive("artifact_preview.max_bytes", c.ArtifactPreview.MaxBytes)
	if err != nil {
		return 0, err
	}
	if value == math.MaxInt64 {
		return 0, errors.New("artifact_preview.max_bytes must leave room for overflow detection")
	}
	return value, nil
}

func (c serviceConfig) evidenceDefaultLimit() (int, error) {
	return requiredPositive("evidence.default_limit", c.Evidence.Default)
}

func (c serviceConfig) evidenceMaxLimit() (int, error) {
	return requiredPositive("evidence.max_limit", c.Evidence.Maximum)
}

func (c serviceConfig) seriesMaxHourBuckets() (int, error) {
	return requiredPositive("series.max_hour_buckets", c.Series.MaxHourBuckets)
}

func (c serviceConfig) snapshotChunkSize() (int, error) {
	return requiredPositive("projection.snapshot_chunk_size", c.Projection.SnapshotChunkSize)
}

func (c serviceConfig) settings() (serviceSettings, error) {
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
	if settings.SeriesMaxHourBuckets, err = c.seriesMaxHourBuckets(); err != nil {
		return serviceSettings{}, err
	}
	if settings.SnapshotChunkSize, err = c.snapshotChunkSize(); err != nil {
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
