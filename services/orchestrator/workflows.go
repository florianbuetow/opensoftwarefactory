package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

import "opensoftwarefactory/orchestrator/pipeline"

// workflowView is a workflow version as the API returns it: the definition and the list of
// stored versions of that workflow.
type workflowView struct {
	Versions []int `json:"versions"`
	pipeline.Definition
}

func (c Config) view(d *pipeline.Definition) workflowView {
	return workflowView{Definition: *d, Versions: c.versions(d.Name)}
}

// statusError is an error with the HTTP status it is answered with. Workflows names the
// workflows that stand in the way, for a conflict.
type statusError struct {
	err       error
	workflows []string
	status    int
}

func (e *statusError) Error() string { return e.err.Error() }

func refuse(status int, format string, args ...any) *statusError {
	return &statusError{status: status, err: fmt.Errorf(format, args...)}
}

// change applies edit to the stored workflows and stores the result. An invalid result is
// refused with 422 and nothing is stored. The change is not tied to the request, so a client
// that goes away does not leave it half stored.
func (s *server) change(edit func(c *Config) error) error {
	return s.workflows.update(context.Background(), func(c *Config) error {
		if err := edit(c); err != nil {
			return err
		}
		if err := c.validate(&s.limits); err != nil {
			return &statusError{status: http.StatusUnprocessableEntity, err: err}
		}
		return nil
	})
}

// failChange answers the error of a change.
func (s *server) failChange(w http.ResponseWriter, err error) {
	var refused *statusError
	if !errors.As(err, &refused) {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	body := map[string]any{"error": refused.Error()}
	if refused.workflows != nil {
		body["workflows"] = refused.workflows
	}
	writeJSON(w, refused.status, body)
}

// getWorkflows lists the newest version of every workflow.
func (s *server) getWorkflows(w http.ResponseWriter, _ *http.Request) {
	c, err := s.config()
	if err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	views := []workflowView{}
	newest := pipeline.Newest(c.Workflows)
	for i := range newest {
		views = append(views, c.view(&newest[i]))
	}
	writeJSON(w, http.StatusOK, map[string]any{"workflows": views, "editor_defaults": map[string]any{
		"max_group_label": s.limits.MaxGroupLabel, "max_turns": s.limits.MaxTurns, "max_rejections": s.limits.MaxRejections,
		"turn_timeout": s.limits.TurnTimeout.String(), "capacity": s.limits.DefaultCapacity, "input_timeout": s.limits.DefaultInputTimeout,
		"command_timeout": s.limits.DefaultCommandTimeout.String(), "max_command_timeout": s.limits.MaxCommandTimeout.String(),
	}})
}

// getWorkflowVersion returns one stored version of a workflow.
func (s *server) getWorkflowVersion(w http.ResponseWriter, r *http.Request) {
	c, err := s.config()
	if err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	version, err := strconv.Atoi(r.PathValue("version"))
	def, ok, resolveErr := s.findWorkflow(r.Context(), c, r.PathValue("name"), version)
	if err != nil || version < 1 || resolveErr != nil || !ok {
		s.fail(w, http.StatusNotFound, errors.New("unknown workflow version"))
		return
	}
	writeJSON(w, http.StatusOK, c.view(&def))
}

func descriptionHasLineBreaks(description string) bool {
	return strings.ContainsAny(description, "\r\n\v\f\u0085\u2028\u2029")
}

// patchWorkflowDescription updates only the description of one stored workflow version.
// Descriptions are version-specific, but editing one does not create a new workflow version.
func (s *server) patchWorkflowDescription(w http.ResponseWriter, r *http.Request) {
	version, err := strconv.Atoi(r.PathValue("version"))
	if err != nil || version < 1 {
		s.fail(w, http.StatusNotFound, errors.New("unknown workflow version"))
		return
	}
	var body struct {
		Description *string `json:"description"`
	}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, s.maxBodyBytes))
	d.DisallowUnknownFields()
	if err = d.Decode(&body); err != nil {
		s.fail(w, http.StatusBadRequest, err)
		return
	}
	if err = d.Decode(&struct{}{}); err != io.EOF {
		s.fail(w, http.StatusBadRequest, errors.New("request body must contain one JSON object"))
		return
	}
	if body.Description == nil {
		s.fail(w, http.StatusBadRequest, errors.New("description is required"))
		return
	}
	if descriptionHasLineBreaks(*body.Description) {
		s.fail(w, http.StatusBadRequest, errors.New("description must not contain line breaks"))
		return
	}

	var stored workflowView
	err = s.change(func(c *Config) error {
		for i := range c.Workflows {
			def := &c.Workflows[i]
			if def.Name == r.PathValue("name") && def.Version == version {
				def.Description = *body.Description
				stored = c.view(def)
				return nil
			}
		}
		return refuse(http.StatusNotFound, "unknown workflow version")
	})
	if err != nil {
		s.failChange(w, err)
		return
	}
	s.logger.Info("workflow description updated", "workflow", stored.Name, "version", stored.Version)
	writeJSON(w, http.StatusOK, stored)
}

func validPoint(p pipeline.Point) bool {
	return !math.IsNaN(p.X) && !math.IsInf(p.X, 0) && !math.IsNaN(p.Y) && !math.IsInf(p.Y, 0)
}

// patchWorkflowPositions updates only canvas layout positions of one stored workflow version.
func (s *server) patchWorkflowPositions(w http.ResponseWriter, r *http.Request) {
	version, err := strconv.Atoi(r.PathValue("version"))
	if err != nil || version < 1 {
		s.fail(w, http.StatusNotFound, errors.New("unknown workflow version"))
		return
	}
	var body struct {
		Positions       map[string]pipeline.Point            `json:"positions,omitempty"`
		MemberPositions map[string]map[string]pipeline.Point `json:"member_positions,omitempty"`
	}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, s.maxBodyBytes))
	d.DisallowUnknownFields()
	if err = d.Decode(&body); err != nil {
		s.fail(w, http.StatusBadRequest, err)
		return
	}
	if err = d.Decode(&struct{}{}); err != io.EOF {
		s.fail(w, http.StatusBadRequest, errors.New("request body must contain one JSON object"))
		return
	}
	if body.Positions == nil && body.MemberPositions == nil {
		s.fail(w, http.StatusBadRequest, errors.New("positions or member_positions is required"))
		return
	}
	for id, pt := range body.Positions {
		if !validPoint(pt) {
			s.fail(w, http.StatusBadRequest, fmt.Errorf("invalid position for step %q", id))
			return
		}
	}
	for id, members := range body.MemberPositions {
		for name, pt := range members {
			if !validPoint(pt) {
				s.fail(w, http.StatusBadRequest, fmt.Errorf("invalid member position for %q in step %q", name, id))
				return
			}
		}
	}

	var stored workflowView
	err = s.change(func(c *Config) error {
		for i := range c.Workflows {
			def := &c.Workflows[i]
			if def.Name != r.PathValue("name") || def.Version != version {
				continue
			}
			byID := make(map[string]*pipeline.Step, len(def.Steps))
			for j := range def.Steps {
				byID[def.Steps[j].ID] = &def.Steps[j]
			}
			for id, pt := range body.Positions {
				step, ok := byID[id]
				if !ok {
					return refuse(http.StatusBadRequest, "unknown step %q", id)
				}
				p := pt
				step.Position = &p
			}
			for id, members := range body.MemberPositions {
				step, ok := byID[id]
				if !ok {
					return refuse(http.StatusBadRequest, "unknown step %q", id)
				}
				if step.Service != pipeline.TeamService {
					return refuse(http.StatusBadRequest, "step %q is not a team step", id)
				}
				if len(members) == 0 {
					step.MemberPositions = nil
				} else {
					copied := make(map[string]pipeline.Point, len(members))
					for k, v := range members {
						copied[k] = v
					}
					step.MemberPositions = copied
				}
			}
			stored = c.view(def)
			return nil
		}
		return refuse(http.StatusNotFound, "unknown workflow version")
	})
	if err != nil {
		s.failChange(w, err)
		return
	}
	s.logger.Info("workflow positions updated", "workflow", stored.Name, "version", stored.Version)
	writeJSON(w, http.StatusOK, stored)
}

func parseWorkflowVersionPreconditions(q url.Values) (createOnly bool, baseVersion int, err error) {
	if raw := q.Get("create"); raw != "" {
		switch raw {
		case "true":
			createOnly = true
		case "false":
		default:
			return false, 0, errors.New("create must be true or false")
		}
	}
	if raw := q.Get("base_version"); raw != "" {
		if createOnly {
			return false, 0, errors.New("create and base_version cannot be used together")
		}
		v, convErr := strconv.Atoi(raw)
		if convErr != nil || v < 1 {
			return false, 0, errors.New("base_version must be a positive integer")
		}
		baseVersion = v
	}
	return createOnly, baseVersion, nil
}

// postWorkflowVersion stores the body as the next version of the workflow in the path. The
// orchestrator sets the name, version, time, and creator; the body's values are ignored.
func (s *server) postWorkflowVersion(w http.ResponseWriter, r *http.Request) {
	caller, authorized := s.requireFactoryCaller(w, r, "factory/workflow_create", "factory/workflow_update")
	if !authorized {
		return
	}
	createOnly, baseVersion, err := parseWorkflowVersionPreconditions(r.URL.Query())
	if err != nil {
		s.fail(w, http.StatusBadRequest, err)
		return
	}
	var body workflowView
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, s.maxBodyBytes))
	d.DisallowUnknownFields()
	if err = d.Decode(&body); err != nil {
		s.fail(w, http.StatusBadRequest, err)
		return
	}
	def := body.Definition
	if descriptionHasLineBreaks(def.Description) {
		s.fail(w, http.StatusBadRequest, errors.New("description must not contain line breaks"))
		return
	}
	def.Name = r.PathValue("name")
	def.Created = time.Now().UTC().Format(time.RFC3339)
	def.CreatedBy = strings.TrimSpace(r.Header.Get("X-Creator"))
	if caller != nil {
		candidate, configErr := s.config()
		if configErr != nil {
			s.fail(w, http.StatusInternalServerError, configErr)
			return
		}
		candidate.Workflows = append(candidate.Workflows, def)
		pipeline.PinReferences(candidate.Workflows)
		candidateDef := candidate.Workflows[len(candidate.Workflows)-1]
		if authorityErr := s.callerMayRun(r.Context(), caller, candidate, &candidateDef); authorityErr != nil {
			s.fail(w, http.StatusForbidden, authorityErr)
			return
		}
	}
	if err = s.validateWorkspaceWriters(r.Context(), &def); err != nil {
		s.fail(w, http.StatusUnprocessableEntity, err)
		return
	}
	if s.functions != nil {
		for _, fnRef := range pipeline.FunctionRefs(def) {
			fSettings, fnErr := s.functions(r.Context(), fnRef)
			if fnErr != nil {
				s.fail(w, http.StatusUnprocessableEntity, fmt.Errorf("workflow %q: function %q is not available: %w", def.Name, fnRef, fnErr))
				return
			}
			if fSettings.ProtocolVersion != 0 && fSettings.ProtocolVersion != 1 {
				s.fail(w, http.StatusUnprocessableEntity, fmt.Errorf("workflow %q: function %q uses unsupported ABI version %d", def.Name, fnRef, fSettings.ProtocolVersion))
				return
			}
		}
	}
	var stored workflowView
	err = s.change(func(c *Config) error {
		newest, exists := c.find(def.Name, 0)
		switch {
		case createOnly:
			for _, other := range c.Workflows {
				if strings.EqualFold(other.Name, def.Name) {
					return refuse(http.StatusConflict, "workflow %q already exists", other.Name)
				}
			}
			def.Version = 1
		case baseVersion > 0:
			if !exists {
				return refuse(http.StatusNotFound, "unknown workflow %q", def.Name)
			}
			if newest.Version != baseVersion {
				return refuse(http.StatusConflict, "workflow %q is at version %d, not %d", def.Name, newest.Version, baseVersion)
			}
			def.Version = newest.Version + 1
		default:
			def.Version = 1
			if exists {
				def.Version = newest.Version + 1
			}
		}
		c.Workflows = append(c.Workflows, def)
		// A reference without a version names the newest version at the time of saving.
		pipeline.PinReferences(c.Workflows)
		stored = c.view(&c.Workflows[len(c.Workflows)-1])
		return nil
	})
	if err != nil {
		s.failChange(w, err)
		return
	}
	if s.sqldbURL != "" {
		if indexErr := s.syncConfigVersion(r.Context(), &stored.Definition); indexErr != nil {
			s.fail(w, http.StatusBadGateway, fmt.Errorf("indexing workflow version: %w", indexErr))
			return
		}
		if c, snapshotErr := s.config(); snapshotErr != nil {
			s.fail(w, http.StatusInternalServerError, snapshotErr)
			return
		} else if syncErr := s.syncConfigReferences(r.Context(), configReference{Kind: "workflow", Name: stored.Name, Version: fmt.Sprintf("v%d", stored.Version)}, workflowConfigReferences(c, &stored.Definition)); syncErr != nil {
			s.fail(w, http.StatusBadGateway, fmt.Errorf("indexing workflow references: %w", syncErr))
			return
		}
		coverageID := fmt.Sprintf("workflow-reference-coverage/%s/v%d.json", stored.Name, stored.Version)
		if coverageErr := s.blobs.Put(r.Context(), coverageID, []byte(`{"complete":true}`), pipeline.Meta{Creator: teamCommsCreator}); coverageErr != nil {
			s.fail(w, http.StatusBadGateway, coverageErr)
			return
		}
	}
	s.logger.Info("workflow version saved", "workflow", stored.Name, "version", stored.Version)
	writeJSON(w, http.StatusCreated, stored)
}

// renameWorkflow renames every version of a workflow and rewrites the references to it in
// every stored version of every workflow. This is the one change to stored versions.
func (s *server) renameWorkflow(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name string `json:"name"`
	}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, s.maxBodyBytes))
	d.DisallowUnknownFields()
	if err := d.Decode(&body); err != nil {
		s.fail(w, http.StatusBadRequest, err)
		return
	}
	old, renamed := r.PathValue("name"), body.Name
	before, configErr := s.config()
	if configErr != nil {
		s.fail(w, http.StatusInternalServerError, configErr)
		return
	}
	if _, exists := before.find(old, 0); !exists {
		s.fail(w, http.StatusNotFound, errors.New("unknown workflow"))
		return
	}
	if err := s.workflows.storeAlias(r.Context(), old, renamed); err != nil {
		s.fail(w, http.StatusServiceUnavailable, err)
		return
	}
	var stored workflowView
	err := s.change(func(c *Config) error {
		candidate, ok := c.find(old, 0)
		if !ok {
			return refuse(http.StatusNotFound, "unknown workflow")
		}
		// The stored versions are valid, so this checks the new name.
		candidate.Name = renamed
		if err := pipeline.ValidateWithLimits(&candidate, &s.workflows.limits); err != nil {
			return &statusError{status: http.StatusUnprocessableEntity, err: err}
		}
		for _, other := range c.Workflows {
			if other.Name != old && strings.EqualFold(other.Name, renamed) {
				return refuse(http.StatusConflict, "a workflow named %q exists", other.Name)
			}
		}
		rename := func(ref string) string {
			if name, version, parsed := pipeline.ParseWorkflowRef(ref); parsed && name == old {
				return pipeline.WorkflowRef(renamed, version)
			}
			return ref
		}
		for i := range c.Workflows {
			def := &c.Workflows[i]
			if def.Name == old {
				def.Name = renamed
			}
			for j := range def.Steps {
				step := &def.Steps[j]
				step.Workflow = rename(step.Workflow)
				member := false
				for k, ref := range step.Workflows {
					step.Workflows[k] = rename(ref)
					member = member || step.Workflows[k] != ref
				}
				if !member {
					continue
				}
				// The workflow is a team member under the last segment of its name, which
				// channels and positions use; moving it to another group leaves that alone.
				from, to := pipeline.MemberName(old), pipeline.MemberName(renamed)
				if from == to {
					continue
				}
				for ci := range step.Channels {
					ch := &step.Channels[ci]
					for k := range ch.Members {
						if ch.Members[k] == from {
							ch.Members[k] = to
						}
					}
					for k := range ch.Senders {
						if ch.Senders[k] == from {
							ch.Senders[k] = to
						}
					}
				}
				if position, hasPos := step.MemberPositions[from]; hasPos {
					delete(step.MemberPositions, from)
					step.MemberPositions[to] = position
				}
			}
		}
		newest, ok := c.find(renamed, 0)
		if !ok {
			return refuse(http.StatusInternalServerError, "renamed workflow %q disappeared", renamed)
		}
		stored = c.view(&newest)
		return nil
	})
	if err != nil {
		s.failChange(w, err)
		return
	}
	if s.sqldbURL != "" {
		indexed, indexErr := s.config()
		if indexErr != nil {
			s.fail(w, http.StatusInternalServerError, indexErr)
			return
		}
		for i := range indexed.Workflows {
			def := &indexed.Workflows[i]
			if indexErr = s.syncConfigVersion(r.Context(), def); indexErr != nil {
				s.fail(w, http.StatusBadGateway, indexErr)
				return
			}
			if indexErr = s.syncConfigReferences(r.Context(), configReference{Kind: configurationWorkflowKind, Name: def.Name, Version: fmt.Sprintf("v%d", pipeline.DefinitionVersion(def))}, workflowConfigReferences(indexed, def)); indexErr != nil {
				s.fail(w, http.StatusBadGateway, indexErr)
				return
			}
		}
	}
	if s.scheduler != nil {
		if schedErr := s.scheduler.renameWorkflow(r.Context(), old, renamed); schedErr != nil {
			s.logger.Warn("updating schedules after workflow rename failed", "from", old, "to", renamed, "error", schedErr)
		}
	}
	s.logger.Info("workflow renamed", "from", old, "to", renamed)
	writeJSON(w, http.StatusOK, stored)
}

func (s *server) findWorkflow(ctx context.Context, c Config, name string, version int) (pipeline.Definition, bool, error) {
	if def, ok := c.find(name, version); ok {
		return def, true, nil
	}
	resolved, err := s.workflows.resolveAlias(ctx, name)
	if err != nil {
		return pipeline.Definition{}, false, err
	}
	def, ok := c.find(resolved, version)
	return def, ok, nil
}

// deleteWorkflow removes every version of a workflow. It refuses while the newest version of
// another workflow runs it, directly or through the versions it pins.
func (s *server) deleteWorkflow(w http.ResponseWriter, r *http.Request) {
	if _, authorized := s.requireFactoryCaller(w, r, "factory/workflow_delete"); !authorized {
		return
	}
	name := r.PathValue("name")
	var versionsToDelete []int
	retirementID := ""
	retirementVersions := []configReference{}
	if s.sqldbURL != "" {
		c, configErr := s.config()
		if configErr != nil {
			s.fail(w, http.StatusInternalServerError, configErr)
			return
		}
		versionsToDelete = c.versions(name)
		namesToCheck, originsErr := s.workflows.origins(r.Context(), name)
		if originsErr != nil {
			s.fail(w, http.StatusServiceUnavailable, originsErr)
			return
		}
		namesToCheck = append(namesToCheck, name)
		for _, version := range versionsToDelete {
			coverageID := fmt.Sprintf("workflow-reference-coverage/%s/v%d.json", name, version)
			if _, coverageErr := s.blobs.Get(r.Context(), coverageID); coverageErr != nil {
				s.fail(w, http.StatusServiceUnavailable, fmt.Errorf("workflow reference coverage is incomplete for %s v%d", name, version))
				return
			}
			for _, indexedName := range namesToCheck {
				retirementVersions = append(retirementVersions, configReference{Kind: configurationWorkflowKind, Name: indexedName, Version: fmt.Sprintf("v%d", version)})
			}
		}
		retirementID, configErr = newRunID()
		if configErr != nil {
			s.fail(w, http.StatusInternalServerError, configErr)
			return
		}
		status, prepareErr := s.configRetirement(r.Context(), "prepare", retirementID, retirementVersions)
		if prepareErr != nil {
			if status == http.StatusConflict {
				s.fail(w, http.StatusConflict, prepareErr)
			} else {
				s.fail(w, http.StatusServiceUnavailable, prepareErr)
			}
			return
		}
	}
	err := s.change(func(c *Config) error {
		if _, ok := c.find(name, 0); !ok {
			return refuse(http.StatusNotFound, "unknown workflow")
		}
		users := []string{}
		heads := pipeline.Newest(c.Workflows)
		for i := range heads {
			newest := &heads[i]
			if newest.Name == name {
				continue
			}
			for _, nested := range pipeline.NestedDefinitions(c.Workflows, newest) {
				if nested.Name == name {
					users = append(users, newest.Name)
					break
				}
			}
		}
		if len(users) > 0 {
			sort.Strings(users)
			conflict := refuse(http.StatusConflict, "workflow %q is used by: %s", name, strings.Join(users, ", "))
			conflict.workflows = users
			return conflict
		}
		kept := c.Workflows[:0]
		for _, def := range c.Workflows {
			if def.Name != name {
				kept = append(kept, def)
			}
		}
		c.Workflows = kept
		return nil
	})
	if err != nil {
		if retirementID != "" {
			if _, abortErr := s.configRetirement(context.WithoutCancel(r.Context()), "abort", retirementID, retirementVersions); abortErr != nil && s.logger != nil {
				s.logger.Error("aborting workflow retirement failed", "retirement_id", retirementID, "error", abortErr)
			}
		}
		s.failChange(w, err)
		return
	}
	if retirementID != "" {
		if _, commitErr := s.configRetirement(context.WithoutCancel(r.Context()), "commit", retirementID, retirementVersions); commitErr != nil {
			s.fail(w, http.StatusBadGateway, commitErr)
			return
		}
	}
	s.logger.Info("workflow deleted", "workflow", name)
	w.WriteHeader(http.StatusNoContent)
}

// Validate the same pinned grants for a preview and a saved workflow. An
// interactive step may select any of its pinned agents during the session.
func (s *server) validateWorkspaceWriters(ctx context.Context, def *pipeline.Definition) error {
	hasPod := false
	for i := range def.Steps {
		if def.Steps[i].Service == pipeline.DevPodService {
			hasPod = true
			break
		}
	}
	if !hasPod {
		return nil
	}
	writers := map[string]bool{}
	if s.agents != nil {
		for _, ref := range pipeline.AgentRefs(*def) {
			settings, err := s.agents(ctx, ref)
			if err != nil {
				return err
			}
			writers[ref] = pipeline.CanMutate(settings.Tools, settings.Skills)
		}
	}
	return pipeline.ValidateWriters(def, func(ref string) bool { return writers[ref] })
}
