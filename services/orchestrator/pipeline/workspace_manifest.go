package pipeline

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"go.temporal.io/sdk/workflow"
)

const readAccess = "read"

// UsesWorkspaces identifies definitions that require scoped manifests.
func UsesWorkspaces(d *Definition) bool {
	count := 0
	for i := range d.Steps {
		s := &d.Steps[i]
		if s.Service == DevPodService {
			count++
		}
		if count > 1 || s.Pods != nil || s.MemberPods != nil || s.PodAlias != "" || s.Checkouts != nil {
			return true
		}
	}
	return false
}

// CanMutate reports whether the pinned agent can write through tools or scripts.
func CanMutate(tools []string, skills map[string]string) bool {
	if len(skills) > 0 {
		return true
	}
	for _, tool := range tools {
		switch tool {
		case "devpod/write_file", "devpod/edit_file", "devpod/run_command", "devpod/push_branch", "devpod/create_pull_request", "devpod/update_pull_request", "devpod/comment_on_pull_request":
			return true
		}
	}
	return false
}

// WorkspaceEnvelope preserves the original task and ordered upstream references.
type WorkspaceEnvelope struct {
	TaskRef     string   `json:"task_ref"`
	Inputs      []string `json:"inputs"`
	ManifestRef string   `json:"manifest_ref"`
	WorkspaceManifest
}

// WorkspaceRecord is the input to the durable manifest write activity.
type WorkspaceRecord struct {
	Ref      string             `json:"ref"`
	Envelope *WorkspaceEnvelope `json:"envelope,omitempty"`
	Children []string           `json:"children,omitempty"`
	Manifest WorkspaceManifest  `json:"manifest"`
}

func (a *Activities) putWorkspace(ctx context.Context, id string, value any, meta Meta) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	if a.Conditional == nil {
		return a.Store.Put(ctx, id, data, meta)
	}
	_, err = a.Conditional.PutIfAbsent(ctx, id, data, meta)
	if !errors.Is(err, ErrPreconditionFailed) {
		return err
	}
	current, _, err := a.Conditional.GetWithRevision(ctx, id)
	if err != nil {
		return err
	}
	if !bytes.Equal(data, current) {
		return fmt.Errorf("immutable workspace artifact %q has conflicting content", id)
	}
	return nil
}

// RecordWorkspaces persists the immutable projection before recipient dispatch.
func (a *Activities) RecordWorkspaces(ctx context.Context, r *WorkspaceRecord) error {
	manifest := r.Manifest
	meta := Meta{Creator: manifest.Creator, TraceID: manifest.TraceID}
	for _, ref := range r.Children {
		if !strings.HasPrefix(ref, RunPrefix(meta.TraceID)+"/") || !ValidID(ref) {
			return fmt.Errorf("invalid child manifest reference %q", ref)
		}
		raw, err := a.Store.Get(ctx, ref)
		if err != nil {
			return fmt.Errorf("reading child manifest %q: %w", ref, err)
		}
		var child WorkspaceManifest
		if unmarshalErr := json.Unmarshal(raw, &child); unmarshalErr != nil {
			return unmarshalErr
		}
		if child.SchemaVersion != 1 || child.TraceID != meta.TraceID || child.Creator != meta.Creator || child.Step != "" {
			return fmt.Errorf("invalid child manifest %q", ref)
		}
		manifest.Pods = append(manifest.Pods, child.Pods...)
	}
	if err := a.putWorkspace(ctx, r.Ref, manifest, meta); err != nil {
		return err
	}
	if r.Envelope != nil {
		return a.putWorkspace(ctx, r.Ref+".input", r.Envelope, meta)
	}
	return nil
}

func workspaceInputs(task string, items []Item, kinds map[string]string) []Item {
	out := []Item{}
	if task != "" {
		out = append(out, Item{Source: InputSource, Artifact: task, Round: 1})
	}
	for _, item := range items {
		if kinds[item.Source] != DevPodService && item.Artifact != task {
			out = append(out, item)
		}
	}
	return out
}

func scopedPods(pods []WorkspacePod, ids Aliases, write bool) []WorkspacePod {
	out := make([]WorkspacePod, 0, len(ids))
	for _, id := range ids {
		for _, p := range pods {
			if p.Alias == id {
				if !write {
					p.Access = readAccess
				}
				out = append(out, p)
				break
			}
		}
	}
	return out
}

func recordScope(ctx workflow.Context, ref string, m *WorkspaceManifest, task string, inputs []Item) error {
	envelope := WorkspaceEnvelope{WorkspaceManifest: *m, TaskRef: task, Inputs: []string{}, ManifestRef: ref}
	envelope.Pods = nil
	for _, item := range inputs {
		if item.Artifact != task {
			envelope.Inputs = append(envelope.Inputs, item.Artifact)
		}
	}
	return workflow.ExecuteActivity(ctx, "RecordWorkspaces", WorkspaceRecord{Ref: ref, Manifest: *m, Envelope: &envelope}).Get(ctx, nil)
}

func (in *Input) manifest(id string, g int, pods []WorkspacePod) *WorkspaceManifest {
	return &WorkspaceManifest{SchemaVersion: 1, TraceID: in.TraceID, Creator: "orchestrator", Execution: in.ExecutionID, Step: id, Generation: g + 1, Pods: pods}
}

func (p *DevPod) workspace() WorkspacePod {
	access := "write"
	if p.ReadOnly {
		access = readAccess
	}
	cs := slices.Clone(p.Checkouts)
	if cs == nil {
		cs = []Checkout{}
	}
	return WorkspacePod{Alias: p.Alias, PodID: p.ID, Access: access, Checkouts: cs}
}

func (in *Input) executionPath() string {
	return "root" + strings.TrimPrefix(in.Prefix, RunPrefix(in.TraceID))
}

func (in *Input) resolveCheckouts(s *Step) ([]Checkout, error) {
	cs := slices.Clone(s.Checkouts)
	for i := range cs {
		c := &cs[i]
		step := c.step()
		resolved, err := resolveDevPodStep(&step, in.sourceInput(s.ID, c.Alias))
		if err != nil {
			return nil, fmt.Errorf("checkout %q: %w", c.Alias, err)
		}
		cs[i].Repository, cs[i].SourceBranch, cs[i].SourceCommit, cs[i].WorkBranch = resolved.Repository, resolved.SourceBranch, resolved.SourceCommit, resolved.WorkBranch
	}
	return cs, nil
}
