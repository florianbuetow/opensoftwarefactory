package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

type (
	assignmentKey struct{}
	assignment    struct{ token string }
)

// The worker keeps the capability in request context, never in model messages,
// Temporal arguments, artifacts, URLs or external MCP requests.
func withAssignment(ctx context.Context) context.Context {
	return context.WithValue(ctx, assignmentKey{}, &assignment{})
}

func withWorkspace(ctx context.Context, workspace, member string) context.Context {
	identity, _ := ctx.Value(correlationKey{}).(correlation)
	identity.workspace, identity.member = workspace, member
	return context.WithValue(ctx, correlationKey{}, identity)
}

func setAssignment(req *http.Request) {
	if identity, ok := req.Context().Value(correlationKey{}).(correlation); ok {
		req.Header.Set("X-Workflow-Ref", identity.workflow)
		req.Header.Set("X-Factory-Member", identity.member)
		req.Header.Set("X-Factory-Workspace", identity.workspace)
		req.Header.Set("X-Factory-Pod", identity.pod)
		req.Header.Set("X-Factory-Manifest-Ref", identity.manifestRef)
	}
	setCorrelationHeaders(req)
	if a, ok := req.Context().Value(assignmentKey{}).(*assignment); ok && a.token != "" {
		req.Header.Set("Authorization", "Bearer "+a.token)
	}
}

func (s *Service) releaseAssignment(ctx context.Context) error {
	a, ok := ctx.Value(assignmentKey{}).(*assignment)
	if !ok || a.token == "" {
		return nil
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.Settings.MCPCleanupTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(cleanup, http.MethodDelete, strings.TrimRight(s.ToolGatewayURL, "/")+"/internal/runtime", http.NoBody)
	if err != nil {
		return err
	}
	setAssignment(req)
	resp, err := s.HTTP.Do(req)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusNoContent {
		err = fmt.Errorf("closing assignment: %s", resp.Status)
	}
	return errors.Join(err, resp.Body.Close())
}
