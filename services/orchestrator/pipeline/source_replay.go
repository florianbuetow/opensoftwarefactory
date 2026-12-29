package pipeline

import (
	"fmt"
	"strings"
)

// SourceKey uses the logical execution path so it survives a new Temporal run ID.
type SourceKey struct {
	Execution string `json:"execution"`
	PodAlias  string `json:"pod_alias"`
	Checkout  string `json:"checkout"`
}

// SourceOverride edits the named source while preserving all others.
type SourceOverride struct {
	SourceKey
	Repository   string `json:"repository,omitempty"`
	SourceBranch string `json:"source_branch,omitempty"`
	SourceCommit string `json:"source_commit,omitempty"`
}

// SourceMapping renames a logical source between pinned workflows.
type SourceMapping struct {
	From SourceKey `json:"from"`
	To   SourceKey `json:"to"`
}

// RecordedSource binds a starting commit to its provider identity.
type RecordedSource struct {
	SourceOverride
	Provider string `json:"provider,omitempty"`
	Instance string `json:"instance,omitempty"`
	RemoteID string `json:"remote_id,omitempty"`
}

// SourceKeys enumerates static source targets in graph order.
func SourceKeys(def *Definition, definitions []Definition, path string) []SourceKey {
	var keys []SourceKey
	for i := range def.Steps {
		s := &def.Steps[i]
		switch s.Service {
		case DevPodService:
			if s.Repository != "" {
				keys = append(keys, SourceKey{path, s.ID, "default"})
			}
			for j := range s.Checkouts {
				c := &s.Checkouts[j]
				keys = append(keys, SourceKey{path, s.ID, c.Alias})
			}
		case WorkflowService:
			if child, ok := FindDefinition(definitions, s.Workflow); ok {
				keys = append(keys, SourceKeys(&child, definitions, path+"/"+s.ID)...)
			}
		}
	}
	return keys
}

// Sources projects an execution manifest onto replay inputs.
func Sources(m *WorkspaceManifest, path string) []RecordedSource {
	var list []RecordedSource
	for i := range m.Pods {
		p := &m.Pods[i]
		execution := path
		if p.Execution != "" {
			execution = p.Execution
		}
		for j := range p.Checkouts {
			c := &p.Checkouts[j]
			list = append(list, RecordedSource{SourceOverride: SourceOverride{SourceKey: SourceKey{execution, p.Alias, c.Alias}, Repository: c.Repository, SourceBranch: c.SourceBranch, SourceCommit: c.SourceCommit}, Provider: c.Provider, Instance: c.Instance, RemoteID: c.RemoteID})
		}
	}
	return list
}

// ReplaySources matches unchanged keys by identity. Every old and new key must
// participate exactly once, including sources unaffected by a re-run edit.
func ReplaySources(recorded []RecordedSource, keys []SourceKey, mapping []SourceMapping, overrides []SourceOverride) ([]RecordedSource, error) {
	targets := map[SourceKey]bool{}
	for _, k := range keys {
		if targets[k] {
			return nil, fmt.Errorf("duplicate target %v", k)
		}
		targets[k] = true
	}
	rename := map[SourceKey]SourceKey{}
	for _, m := range mapping {
		if _, ok := rename[m.From]; ok || !targets[m.To] {
			return nil, fmt.Errorf("invalid source mapping %v", m)
		}
		rename[m.From] = m.To
	}
	result := map[SourceKey]RecordedSource{}
	for i := range recorded {
		source := recorded[i]
		key := source.SourceKey
		if to, ok := rename[key]; ok {
			delete(rename, key)
			key = to
		}
		if !targets[key] {
			return nil, fmt.Errorf("duplicate or unmapped source %v", key)
		}
		delete(targets, key)
		if source.Repository == "" || source.SourceBranch == "" || !commitHashPattern.MatchString(source.SourceCommit) || (len(source.SourceCommit) != 40 && len(source.SourceCommit) != 64) {
			return nil, fmt.Errorf("missing resolved source for %v", key)
		}
		source.SourceKey = key
		result[key] = source
	}
	if len(rename) > 0 || len(targets) > 0 {
		return nil, fmt.Errorf("source_mapping must match every recorded source and target exactly once")
	}
	changed := map[SourceKey]bool{}
	for _, o := range overrides {
		k := o.SourceKey
		source, ok := result[k]
		if !ok || changed[k] || o.Repository == "" && o.SourceBranch == "" && o.SourceCommit == "" {
			return nil, fmt.Errorf("invalid or duplicate source override %v", k)
		}
		changed[k] = true
		if o.Repository != "" && o.Repository != source.Repository {
			if !repositoryPattern.MatchString(o.Repository) {
				return nil, fmt.Errorf("invalid repository for %v", k)
			}
			source.Repository = o.Repository
			source.Provider, source.Instance, source.RemoteID = "", "", ""
		}
		if o.SourceBranch != "" {
			source.SourceBranch = o.SourceBranch
		}
		if o.SourceCommit != "" {
			if !strings.EqualFold(o.SourceCommit, "HEAD") && !commitHashPattern.MatchString(o.SourceCommit) {
				return nil, fmt.Errorf("invalid source commit for %v", k)
			}
			source.SourceCommit = o.SourceCommit
		}
		result[k] = source
	}
	out := make([]RecordedSource, 0, len(keys))
	for _, k := range keys {
		out = append(out, result[k])
	}
	return out, nil
}

func (in *Input) sourceInput(pod, checkout string) *Input {
	for i := range in.Sources {
		source := &in.Sources[i]
		if source.SourceKey == (SourceKey{in.executionPath(), pod, checkout}) {
			resolved := *in
			resolved.DevPodOverride = &DevPodOverride{Repository: source.Repository, SourceBranch: source.SourceBranch, SourceCommit: source.SourceCommit}
			return &resolved
		}
	}
	return in
}
