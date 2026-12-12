package main

import (
	"context"
	"crypto/subtle"
	"errors"
	"net/http"
	"slices"
	"strings"
)

import "opensoftwarefactory/orchestrator/pipeline"

// factoryCaller authenticates agent-originated management calls forwarded by tool-gateway.
// Requests without factory caller headers remain operator/service calls and follow their
// existing API authorization boundary.
func (s *server) factoryCaller(r *http.Request, allowedTools ...string) (*workerAssignment, error) {
	token := strings.TrimSpace(r.Header.Get("X-Factory-Caller"))
	presentedKey := strings.TrimSpace(r.Header.Get("X-Factory-Gateway-Key"))
	tool := strings.TrimSpace(r.Header.Get("X-Factory-Tool"))
	if token == "" && presentedKey == "" && tool == "" {
		return nil, nil
	}
	if token == "" || tool == "" || s.gatewayKey == "" || subtle.ConstantTimeCompare([]byte(presentedKey), []byte(s.gatewayKey)) != 1 {
		return nil, errors.New("invalid factory caller authority")
	}
	if !slices.Contains(allowedTools, tool) {
		return nil, errors.New("factory tool is not authorized for this operation")
	}
	s.assignmentMu.Lock()
	assignment, ok := s.assignments[token]
	s.assignmentMu.Unlock()
	if !ok || !slices.Contains(assignment.Settings.Tools, tool) {
		return nil, errors.New("factory caller assignment is inactive or lacks this tool")
	}
	return &assignment, nil
}

func (s *server) requireFactoryCaller(w http.ResponseWriter, r *http.Request, allowedTools ...string) (*workerAssignment, bool) {
	caller, err := s.factoryCaller(r, allowedTools...)
	if err != nil {
		s.fail(w, http.StatusForbidden, err)
		return nil, false
	}
	return caller, true
}

// callerMayRun verifies that an agent cannot author or launch a graph whose agents have
// Factory grants that the caller itself does not hold. Operator/service calls have no
// assignment and retain their existing authority.
func (s *server) callerMayRun(ctx context.Context, caller *workerAssignment, c Config, def *pipeline.Definition) error {
	if caller == nil {
		return nil
	}
	definitions := append([]pipeline.Definition{*def}, pipeline.NestedDefinitions(c.Workflows, def)...)
	for _, ref := range pipeline.AgentRefs(definitions...) {
		if s.agents == nil {
			return errors.New("agent authority resolver is unavailable")
		}
		settings, err := s.agents(ctx, ref)
		if err != nil {
			return err
		}
		if !caller.Settings.mayDelegate(&settings) {
			return errors.New("workflow delegates a tool, command or pinned skill outside the caller's authority")
		}
	}
	return nil
}

// Command patterns are compared literally. A grant for one skill revision
// does not implicitly include future versions or other skills in the group.
func (a *AgentSettings) mayDelegate(target *AgentSettings) bool {
	for _, tool := range target.Tools {
		if !slices.Contains(a.Tools, tool) {
			return false
		}
	}
	for _, command := range target.Commands {
		if !slices.Contains(a.Commands, command) {
			return false
		}
	}
	for name, version := range target.Skills {
		if a.Skills[name] != version && !slices.Contains(a.DelegableSkills, name+"@"+version) {
			return false
		}
	}
	for _, ref := range target.DelegableSkills {
		if !slices.Contains(a.DelegableSkills, ref) {
			return false
		}
	}
	return true
}
