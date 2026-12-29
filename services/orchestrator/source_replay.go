package main

import (
	"fmt"
	"net/http"
)

import "opensoftwarefactory/orchestrator/pipeline"

func (s *server) replaySources(r *http.Request, c Config, trace string, original *RunRecord, legacy *pipeline.DevPod, target *pipeline.Definition, request *replayRequest) ([]pipeline.RecordedSource, error) {
	if request.Repository != "" || request.SourceBranch != "" || request.Commit != "" {
		return nil, fmt.Errorf("use source_overrides for individual checkouts")
	}
	old, ok, err := s.findWorkflow(r.Context(), c, original.Workflow, original.WorkflowVersion)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("recorded workflow version is unavailable")
	}
	oldKeys := pipeline.SourceKeys(&old, c.Workflows, "root")
	var sources []pipeline.RecordedSource
	if len(oldKeys) == 1 && legacy != nil && !pipeline.UsesWorkspaces(&old) {
		sources = []pipeline.RecordedSource{{SourceOverride: pipeline.SourceOverride{SourceKey: oldKeys[0], Repository: legacy.Repository, SourceBranch: legacy.SourceBranch, SourceCommit: legacy.SourceCommit}}}
	} else {
		var manifest pipeline.WorkspaceManifest
		if readErr := s.readRunJSON(r, trace, "workspaces.json", &manifest); readErr != nil {
			return nil, fmt.Errorf("reading recorded sources: %w", readErr)
		}
		if manifest.TraceID != trace || manifest.Creator != "orchestrator" || manifest.SchemaVersion != 1 || manifest.Step != "" {
			return nil, fmt.Errorf("invalid run workspace manifest")
		}
		sources = pipeline.Sources(&manifest, "root")
	}
	if _, err = pipeline.ReplaySources(sources, oldKeys, nil, nil); err != nil {
		return nil, err
	}
	return pipeline.ReplaySources(sources, pipeline.SourceKeys(target, c.Workflows, "root"), request.SourceMapping, request.SourceOverrides)
}
