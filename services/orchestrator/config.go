package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"
)

import "opensoftwarefactory/orchestrator/pipeline"

// Config is every stored version of every workflow. A seed file holds one as YAML or JSON.
type Config struct {
	Workflows []pipeline.Definition `yaml:"workflows" json:"workflows"`
}

// parseConfig reads the configuration. A workflow without a version is v1, and a workflow
// reference without a version is pinned to the newest version of the workflow it names.
func parseConfig(data []byte, limits *pipeline.OperationalLimits) (Config, error) {
	var c Config
	d := yaml.NewDecoder(bytes.NewReader(data))
	d.KnownFields(true)
	if err := d.Decode(&c); err != nil && err != io.EOF {
		return c, fmt.Errorf("invalid YAML configuration: %w", err)
	}
	var extra any
	if err := d.Decode(&extra); err != io.EOF {
		return c, fmt.Errorf("configuration must contain one YAML document")
	}
	for i := range c.Workflows {
		if c.Workflows[i].Version == 0 {
			c.Workflows[i].Version = 1
		}
	}
	pipeline.PinReferences(c.Workflows)
	return c, c.validate(limits)
}

// seedWorkflows adds bundled workflow names that are wholly absent from the stored
// workflows. Existing names, including all their versions, always win. Seed files are read
// in name order and must each contain a valid workflow configuration.
func seedWorkflows(ctx context.Context, store *workflowStore, seedDir string) (int, error) {
	if seedDir == "" {
		return 0, nil
	}
	entries, err := os.ReadDir(seedDir)
	if err != nil {
		return 0, fmt.Errorf("reading workflow seed directory: %w", err)
	}
	seeded := []pipeline.Definition{}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		extension := strings.ToLower(filepath.Ext(entry.Name()))
		if extension != ".json" && extension != ".yaml" && extension != ".yml" {
			continue
		}
		data, readErr := os.ReadFile(filepath.Clean(filepath.Join(seedDir, entry.Name())))
		if readErr != nil {
			return 0, fmt.Errorf("reading workflow seed %s: %w", entry.Name(), readErr)
		}
		config, parseErr := parseConfig(data, &store.limits)
		if parseErr != nil {
			return 0, fmt.Errorf("workflow seed %s: %w", entry.Name(), parseErr)
		}
		seeded = append(seeded, config.Workflows...)
	}

	added := 0
	err = store.update(ctx, func(stored *Config) error {
		existing := make(map[string]bool, len(stored.Workflows))
		for _, workflow := range stored.Workflows {
			existing[strings.ToLower(workflow.Name)] = true
		}
		for _, workflow := range seeded {
			if !existing[strings.ToLower(workflow.Name)] {
				stored.Workflows = append(stored.Workflows, workflow)
				added++
			}
		}
		if validateErr := stored.validate(&store.limits); validateErr != nil {
			return fmt.Errorf("merging workflow seeds: %w", validateErr)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return added, nil
}

// validate checks every stored version on its own, that no two workflows have names that
// differ only in case, that no version is stored twice, and the references between them.
func (c Config) validate(limits *pipeline.OperationalLimits) error {
	if err := limits.Validate(); err != nil {
		return err
	}
	names := map[string]string{}
	seen := map[string]bool{}
	for i := range c.Workflows {
		w := &c.Workflows[i]
		if err := pipeline.ValidateWithLimits(w, limits); err != nil {
			return err
		}
		if w.Version < 1 {
			return fmt.Errorf("workflow %q: version must be 1 or higher", w.Name)
		}
		key := strings.ToLower(w.Name)
		if known, ok := names[key]; ok && known != w.Name {
			return fmt.Errorf("duplicate workflow name %q", w.Name)
		}
		names[key] = w.Name
		ref := pipeline.WorkflowRef(w.Name, w.Version)
		if seen[ref] {
			return fmt.Errorf("duplicate workflow name %q: version %d is stored twice", w.Name, w.Version)
		}
		seen[ref] = true
	}
	return pipeline.ValidateSet(c.Workflows)
}

// find returns the newest version of the named workflow, or the given version when it is
// above 0.
func (c Config) find(name string, version int) (pipeline.Definition, bool) {
	if version < 0 || strings.Contains(name, "@") {
		return pipeline.Definition{}, false
	}
	return pipeline.FindDefinition(c.Workflows, pipeline.WorkflowRef(name, version))
}

// versions lists the stored versions of the named workflow in ascending order.
func (c Config) versions(name string) []int {
	versions := []int{}
	for _, w := range c.Workflows {
		if w.Name == name {
			versions = append(versions, w.Version)
		}
	}
	sort.Ints(versions)
	return versions
}
