package main

import (
	"context"
	"encoding/json"
	"errors"
)

import "opensoftwarefactory/orchestrator/pipeline"

// agentAssignedToStep verifies the requested agent against the exact workflow versions
// recorded before this run started. Agent presence elsewhere in the graph is insufficient.
func (s *server) agentAssignedToStep(ctx context.Context, trace, workflowRef, stepID, agent string) (bool, error) {
	raw, err := s.blobs.Get(ctx, pipeline.ArtifactID(pipeline.RunPrefix(trace), pipeline.MetadataFile))
	if err != nil {
		return false, err
	}
	var metadata struct {
		Finished  string            `json:"finished"`
		Workflow  WorkflowVersion   `json:"workflow"`
		Workflows []WorkflowVersion `json:"workflows"`
	}
	if unmarshalErr := json.Unmarshal(raw, &metadata); unmarshalErr != nil {
		return false, unmarshalErr
	}
	if metadata.Finished != "" {
		return false, nil
	}
	if s.workflows == nil {
		return false, errors.New("workflow store is unavailable")
	}
	c, err := s.config()
	if err != nil {
		return false, err
	}
	versions := append([]WorkflowVersion{metadata.Workflow}, metadata.Workflows...)
	requestedName, requestedVersion, ok := pipeline.ParseWorkflowRef(workflowRef)
	if !ok || requestedVersion < 1 {
		return false, nil
	}
	allowed := false
	for _, version := range versions {
		if version.Name == requestedName && version.Version == requestedVersion {
			allowed = true
		}
		def, found := c.find(version.Name, version.Version)
		if !found {
			return false, errors.New("recorded workflow version is unavailable")
		}
		for i := range def.Steps {
			step := &def.Steps[i]
			if step.Workflow == workflowRef {
				allowed = true
			}
			for _, candidate := range step.Workflows {
				if candidate == workflowRef {
					allowed = true
				}
			}
		}
	}
	if !allowed {
		return false, nil
	}
	def, ok := c.find(requestedName, requestedVersion)
	if !ok {
		return false, errors.New("assigned workflow version is unavailable")
	}
	for i := range def.Steps {
		step := &def.Steps[i]
		if step.ID != stepID {
			continue
		}
		if step.Agent == agent {
			return true, nil
		}
		for _, selectable := range step.Agents {
			if selectable == agent {
				return true, nil
			}
		}
		for _, member := range step.TeamMembers() {
			if member.Kind == pipeline.AgentMember && member.Ref == agent {
				return true, nil
			}
		}
	}
	return false, nil
}

func (s *server) stepUsesLegacyPod(workflowRef, stepID string) (bool, error) {
	name, version, ok := pipeline.ParseWorkflowRef(workflowRef)
	if !ok || version < 1 {
		return false, nil
	}
	c, err := s.config()
	if err != nil {
		return false, err
	}
	def, ok := c.find(name, version)
	if !ok {
		return false, errors.New("assigned workflow version is unavailable")
	}
	byID := make(map[string]*pipeline.Step, len(def.Steps))
	for i := range def.Steps {
		byID[def.Steps[i].ID] = &def.Steps[i]
	}
	seen := map[string]bool{}
	var uses func(string) bool
	uses = func(id string) bool {
		if seen[id] {
			return false
		}
		seen[id] = true
		step := byID[id]
		if step == nil {
			return false
		}
		for _, dependency := range step.DependsOn {
			if parent := byID[dependency]; parent != nil && (parent.Service == pipeline.DevPodService || uses(dependency)) {
				return true
			}
		}
		return false
	}
	return uses(stepID), nil
}

func (s *server) recordedWorkflowRef(ctx context.Context, trace, name string) string {
	raw, err := s.blobs.Get(ctx, pipeline.ArtifactID(pipeline.RunPrefix(trace), pipeline.MetadataFile))
	if err != nil {
		return ""
	}
	var metadata struct {
		Workflow  WorkflowVersion   `json:"workflow"`
		Workflows []WorkflowVersion `json:"workflows"`
	}
	if json.Unmarshal(raw, &metadata) != nil {
		return ""
	}
	for _, version := range append([]WorkflowVersion{metadata.Workflow}, metadata.Workflows...) {
		if version.Name == name {
			return pipeline.WorkflowRef(name, version.Version)
		}
	}
	if s.workflows == nil {
		return ""
	}
	c, err := s.config()
	if err != nil {
		return ""
	}
	for _, version := range append([]WorkflowVersion{metadata.Workflow}, metadata.Workflows...) {
		def, found := c.find(version.Name, version.Version)
		if !found {
			continue
		}
		for i := range def.Steps {
			refs := append([]string{def.Steps[i].Workflow}, def.Steps[i].Workflows...)
			for _, ref := range refs {
				candidateName, candidateVersion, valid := pipeline.ParseWorkflowRef(ref)
				if valid && candidateName == name && candidateVersion > 0 {
					return pipeline.WorkflowRef(name, candidateVersion)
				}
			}
		}
	}
	return ""
}
