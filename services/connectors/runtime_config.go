package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"go.yaml.in/yaml/v3"
)

type rawEventViewerSettings struct {
	MaxRows  *int `yaml:"max_rows"`
	MaxBytes *int `yaml:"max_bytes"`
}

type rawDevPodSettings struct {
	WorkPort    *int `yaml:"work_port"`
	HelperPort  *int `yaml:"helper_port"`
	IdleMinutes *int `yaml:"idle_minutes"`
}

type connectorFileConfig struct {
	EventViewer rawEventViewerSettings `yaml:"event_viewer"`
	DevPod      rawDevPodSettings      `yaml:"devpod"`
}

type connectorRuntimeConfig struct {
	ViewerMaxRows     int
	ViewerMaxBytes    int
	WorkPort          int
	HelperPort        int
	DevPodIdleMinutes int
}

func loadConnectorConfig(path string) (_ connectorFileConfig, err error) {
	f, err := os.Open(filepath.Clean(path))
	if err != nil {
		return connectorFileConfig{}, err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	var c connectorFileConfig
	decoder := yaml.NewDecoder(f)
	decoder.KnownFields(true)
	if err := decoder.Decode(&c); err != nil {
		return connectorFileConfig{}, fmt.Errorf("invalid YAML configuration: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return connectorFileConfig{}, fmt.Errorf("configuration must contain one YAML document")
	}
	return c, nil
}

func requiredConnectorInt(value *int, key string) (int, error) {
	if value == nil {
		return 0, fmt.Errorf("missing required configuration key %s", key)
	}
	return *value, nil
}

func (c connectorFileConfig) ViewerMaxRows() (int, error) {
	return requiredConnectorInt(c.EventViewer.MaxRows, "event_viewer.max_rows")
}

func (c connectorFileConfig) ViewerMaxBytes() (int, error) {
	return requiredConnectorInt(c.EventViewer.MaxBytes, "event_viewer.max_bytes")
}

func (c connectorFileConfig) WorkPort() (int, error) {
	return requiredConnectorInt(c.DevPod.WorkPort, "devpod.work_port")
}

func (c connectorFileConfig) HelperPort() (int, error) {
	return requiredConnectorInt(c.DevPod.HelperPort, "devpod.helper_port")
}

func (c connectorFileConfig) DevPodIdleMinutes() (int, error) {
	return requiredConnectorInt(c.DevPod.IdleMinutes, "devpod.idle_minutes")
}

func (c connectorFileConfig) resolve() (connectorRuntimeConfig, error) {
	viewerMaxRows, err := c.ViewerMaxRows()
	if err != nil {
		return connectorRuntimeConfig{}, err
	}
	viewerMaxBytes, err := c.ViewerMaxBytes()
	if err != nil {
		return connectorRuntimeConfig{}, err
	}
	workPort, err := c.WorkPort()
	if err != nil {
		return connectorRuntimeConfig{}, err
	}
	helperPort, err := c.HelperPort()
	if err != nil {
		return connectorRuntimeConfig{}, err
	}
	idleMinutes, err := c.DevPodIdleMinutes()
	if err != nil {
		return connectorRuntimeConfig{}, err
	}
	if viewerMaxRows <= 0 {
		return connectorRuntimeConfig{}, fmt.Errorf("event_viewer.max_rows must be positive")
	}
	if viewerMaxBytes <= 0 {
		return connectorRuntimeConfig{}, fmt.Errorf("event_viewer.max_bytes must be positive")
	}
	if workPort < 1 || workPort > 65535 {
		return connectorRuntimeConfig{}, fmt.Errorf("devpod.work_port must be between 1 and 65535")
	}
	if helperPort < 1 || helperPort > 65535 {
		return connectorRuntimeConfig{}, fmt.Errorf("devpod.helper_port must be between 1 and 65535")
	}
	if workPort == helperPort {
		return connectorRuntimeConfig{}, fmt.Errorf("devpod.work_port and devpod.helper_port must differ")
	}
	if idleMinutes <= 0 {
		return connectorRuntimeConfig{}, fmt.Errorf("devpod.idle_minutes must be positive")
	}
	return connectorRuntimeConfig{
		ViewerMaxRows:     viewerMaxRows,
		ViewerMaxBytes:    viewerMaxBytes,
		WorkPort:          workPort,
		HelperPort:        helperPort,
		DevPodIdleMinutes: idleMinutes,
	}, nil
}
