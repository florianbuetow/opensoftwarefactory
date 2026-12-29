package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	pathpkg "path"
	"regexp"
	"strconv"
	"strings"
)

// devpodTools are the tools of the MCP service devpod, in the order the plan names them.
var devpodTools = []string{
	"list_files", "read_file", "write_file", "edit_file", "search", "run_command", "report_blocked",
	"push_branch", "create_pull_request", "update_pull_request", "get_pull_request", "comment_on_pull_request",
}

// toolInput is one tool call of an agent, as the tool gateway forwards it.
type toolInput struct {
	Tool      string                     `json:"tool"`
	Args      map[string]json.RawMessage `json:"args"`
	Agent     string                     `json:"agent"`
	Run       string                     `json:"run"`
	Operation string                     `json:"operation_id,omitempty"`
	Checkout  string                     `json:"checkout,omitempty"`
}

// The names of the tools the service treats in a way of their own.
const (
	toolRunCommand     = "run_command"
	toolRunSkillScript = "run_skill_script"
	toolEditFile       = "edit_file"
)

// A reference such as course/builder@v3; it is put into a shell command, so it is checked.
var agentRef = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/@-]{0,199}$`)

// text reads a string argument; a missing one is empty.
func (in *toolInput) text(key string) (string, error) {
	return rawText(in.Args, key)
}

func (in *toolInput) has(key string) bool {
	raw, ok := in.Args[key]
	return ok && string(raw) != jsonNull
}

// tool answers every call with 200: ok with the result, or not ok with a message for the
// agent that names what was refused, why, and what to do instead.
func (s *service) tool(w http.ResponseWriter, r *http.Request) {
	var in toolInput
	if err := s.readJSON(w, r, &in); err != nil {
		s.fail(w, 400, err)
		return
	}
	result, err := s.runTool(r.Context(), r.PathValue("id"), &in)
	if err != nil {
		s.log.Info("tool call refused or failed", "pod", r.PathValue("id"), "tool", in.Tool, "agent", in.Agent, "run", in.Run, "error", err)
		writeJSON(w, 200, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "result": result})
}

func (s *service) runTool(ctx context.Context, id string, in *toolInput) (any, error) {
	p, ok := s.pod(id)
	if !ok {
		return nil, errors.New("refused: the dev pod of this run does not exist any more. A dev pod is deleted when no agent used it for its idle time or when a person destroyed it. Nothing can be done in it; say so in your answer and stop")
	}
	if p.State != stateReady {
		return nil, errors.New("refused: the dev pod is still being created. Try again in a moment")
	}
	if in.Run == "" || !contains(s.heldBy(&p), in.Run) {
		return nil, fmt.Errorf("refused: run %q does not use this dev pod, so it may not call tools on it. A run can only work in the dev pod its own workflow created", in.Run)
	}
	selected, err := selectPodCheckout(&p, in.Checkout)
	if err != nil {
		return nil, err
	}
	p = selected
	in.Args, err = checkoutArgs(in.Args, p.Checkout)
	if err != nil {
		return nil, err
	}
	if !contains(devpodTools, in.Tool) {
		return nil, fmt.Errorf("refused: %q is not a dev pod tool. The tools are: %s", in.Tool, strings.Join(devpodTools, ", "))
	}
	s.active(ctx, id)
	defer s.active(ctx, id)
	if mutatingTool(in.Tool) {
		operation := strings.TrimSpace(in.Operation)
		reconcile := operation != ""
		if operation == "" {
			operation = in.Run + ":" + in.Agent + ":" + in.Tool
		}
		if reconcile {
			if receipt, found, receiptErr := s.mutationReceipt(id, operation); receiptErr != nil {
				return nil, receiptErr
			} else if found {
				return receipt, nil
			}
		}
		if err := s.beginMutation(ctx, id, operation); err != nil {
			return nil, err
		}
		result, executeErr := s.executeTool(ctx, &p, in)
		if executeErr == nil && reconcile {
			if receiptErr := s.recordMutationReceipt(ctx, id, operation, result); receiptErr != nil {
				return nil, receiptErr
			}
		}
		var unresolved unresolvedPublishError
		if !errors.As(executeErr, &unresolved) {
			s.endMutation(ctx, id, operation)
		}
		return result, executeErr
	}
	return s.executeTool(ctx, &p, in)
}

func (s *service) executeTool(ctx context.Context, p *devPod, in *toolInput) (any, error) {
	switch in.Tool {
	case "list_files", "read_file", "search":
		return s.op(ctx, p.ID, in.Tool, in.Args)
	case "write_file", toolEditFile:
		if err := checkWrite(p, in); err != nil {
			return nil, err
		}
		return s.op(ctx, p.ID, in.Tool, in.Args)
	case toolRunCommand:
		return s.agentCommand(ctx, p, in)
	case "report_blocked":
		return s.reportBlocked(ctx, p, in)
	}
	return s.gitTool(ctx, p, in)
}

func selectPodCheckout(p *devPod, alias string) (devPod, error) {
	alias = strings.TrimSpace(alias)
	if len(p.Checkouts) == 0 {
		if alias != "" && alias != checkoutDefault {
			return devPod{}, fmt.Errorf("refused: checkout %q does not exist in this dev pod", alias)
		}
		selected := p.copy()
		selected.Checkout = checkoutDefault
		return selected, nil
	}
	if alias == "" && len(p.Checkouts) == 1 {
		alias = p.Checkouts[0].Alias
	}
	if alias == "" {
		return devPod{}, errors.New("refused: checkout is required because this dev pod has multiple checkouts")
	}
	for i := range p.Checkouts {
		checkout := &p.Checkouts[i]
		if checkout.Alias != alias {
			continue
		}
		selected := p.copy()
		selected.Checkout = checkout.Alias
		selected.Repository, selected.SourceBranch, selected.SourceCommit = checkout.Repository, checkout.SourceBranch, checkout.SourceCommit
		selected.WorkBranch, selected.StartCommit, selected.ReadOnly = checkout.WorkBranch, checkout.StartCommit, checkout.ReadOnly
		selected.PullRequest, selected.Pushed = checkout.PullRequest, checkout.Pushed
		selected.Protected = append([]string(nil), checkout.Protected...)
		selected.Rules = append([]rule(nil), checkout.Rules...)
		return selected, nil
	}
	return devPod{}, fmt.Errorf("refused: checkout %q is not authorized in this dev pod", alias)
}

func checkoutArgs(args map[string]json.RawMessage, alias string) (map[string]json.RawMessage, error) {
	if alias == "" {
		return args, nil
	}
	out := make(map[string]json.RawMessage, len(args)+1)
	for key, value := range args {
		out[key] = value
	}
	if raw, ok := out["path"]; ok && alias != checkoutDefault {
		var path string
		if err := json.Unmarshal(raw, &path); err != nil {
			return nil, errors.New("refused: path must be text")
		}
		clean := pathpkg.Clean(path)
		if pathpkg.IsAbs(path) || clean == ".." || strings.HasPrefix(clean, "../") {
			return nil, errors.New("refused: path must stay inside the selected checkout")
		}
		out["path"] = json.RawMessage(strconv.Quote(clean))
	}
	out["checkout"] = json.RawMessage(strconv.Quote(alias))
	return out, nil
}

func mutatingTool(tool string) bool {
	switch tool {
	case "write_file", toolEditFile, toolRunCommand, "report_blocked", "push_branch", "create_pull_request", "update_pull_request", "comment_on_pull_request":
		return true
	default:
		return false
	}
}

func (s *service) mutationReceipt(id, operation string) (result any, found bool, err error) {
	p, ok := s.pod(id)
	if !ok || p.MutationReceipts == nil {
		return nil, false, nil
	}
	raw, found := p.MutationReceipts[operation]
	if !found {
		return nil, false, nil
	}
	if unmarshalErr := json.Unmarshal(raw, &result); unmarshalErr != nil {
		return nil, false, fmt.Errorf("recorded mutation %q is invalid: %w", operation, unmarshalErr)
	}
	return result, true, nil
}

func (s *service) recordMutationReceipt(ctx context.Context, id, operation string, result any) error {
	raw, err := json.Marshal(result)
	if err != nil {
		return fmt.Errorf("recording mutation %q result: %w", operation, err)
	}
	_, err = s.change(ctx, id, func(p *devPod) error {
		if p.MutationReceipts == nil {
			p.MutationReceipts = map[string]json.RawMessage{}
		}
		// A delayed retry must never become a second write after unrelated
		// operations. Receipts share the lifetime of their physical pod.
		p.MutationReceipts[operation] = raw
		if p.MutationOperation == operation {
			p.MutationOperation = ""
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("recording mutation %q result: %w", operation, err)
	}
	return nil
}

func (s *service) beginMutation(ctx context.Context, id, operation string) error {
	if p, ok := s.pod(id); ok && p.MutationOperation != "" {
		return fmt.Errorf("refused: dev pod %s has mutation %q with an unknown or in-flight outcome; reconcile it before %q", id, p.MutationOperation, operation)
	}
	s.mutationMu.Lock()
	if s.mutations == nil {
		s.mutations = map[string]string{}
	}
	if current, ok := s.mutations[id]; ok {
		s.mutationMu.Unlock()
		return fmt.Errorf("refused: dev pod %s already has mutation %q in flight; retry operation %q after it finishes", id, current, operation)
	}
	s.mutations[id] = operation
	s.mutationMu.Unlock()
	if _, ok := s.pod(id); ok {
		if _, err := s.change(ctx, id, func(p *devPod) error {
			if p.MutationOperation != "" {
				return fmt.Errorf("dev pod already records mutation %q", p.MutationOperation)
			}
			p.MutationOperation = operation
			return nil
		}); err != nil {
			s.mutationMu.Lock()
			delete(s.mutations, id)
			s.mutationMu.Unlock()
			return fmt.Errorf("recording mutation admission: %w", err)
		}
	}
	return nil
}

func (s *service) endMutation(ctx context.Context, id, operation string) {
	if _, ok := s.pod(id); ok {
		if _, err := s.change(ctx, id, func(p *devPod) error {
			if p.MutationOperation == operation {
				p.MutationOperation = ""
			}
			return nil
		}); err != nil {
			s.log.Warn("clearing mutation admission", "pod", id, "operation", operation, "error", err)
		}
	}
	s.mutationMu.Lock()
	defer s.mutationMu.Unlock()
	if s.mutations[id] == operation {
		delete(s.mutations, id)
	}
}

// active records agent activity; the pod's idle time starts again.
func (s *service) active(ctx context.Context, id string) {
	if _, err := s.change(ctx, id, func(p *devPod) error { p.LastActivity = s.now(); return nil }); err != nil {
		s.log.Warn("recording agent activity", "pod", id, "error", err)
	}
}

// checkWrite refuses a write to a protected path and a write a rule blocks.
func checkWrite(p *devPod, in *toolInput) error {
	rawPath, err := in.text("path")
	if err != nil {
		return err
	}
	if strings.TrimSpace(rawPath) == "" {
		return fmt.Errorf(`refused: %s needs a path. Pass the file's path relative to the workspace, for example "src/panel.py"`, in.Tool)
	}
	file := workspacePath(rawPath)
	protectedFile := file
	if p.Checkout != "" && p.Checkout != checkoutDefault {
		protectedFile = strings.TrimPrefix(file, p.Checkout+"/")
	}
	if pattern := protectedBy(p.Protected, protectedFile); pattern != "" {
		return fmt.Errorf("refused: %s on %q. The file is protected in this dev pod (protected: %q), so an agent may not change it. Leave it as it is and change other files. If the task cannot be done without changing it, call report_blocked with the reason", in.Tool, file, pattern)
	}
	contentKey := "content"
	if in.Tool == toolEditFile {
		contentKey = "new_text"
	}
	content, err := in.text(contentKey)
	if err != nil {
		return err
	}
	for _, rl := range p.Rules {
		if rl.applies(in.Tool, file, content) {
			return fmt.Errorf("refused: %s on %q was blocked by a rule of this dev pod. %s", in.Tool, file, rl.Message)
		}
	}
	return nil
}

// agentCommand runs a command for an agent when the agent's allowed commands and the pod's
// rules let it.
func (s *service) agentCommand(ctx context.Context, p *devPod, in *toolInput) (any, error) {
	command, err := in.text("command")
	if err != nil {
		return nil, err
	}
	patterns, err := s.allowedCommands(ctx, in.Agent)
	if err != nil {
		return nil, fmt.Errorf("refused: the command %q was not run, because the allowed commands of the agent %q could not be read: %v. Try again; if it keeps failing, call report_blocked with the reason", command, in.Agent, err)
	}
	err = commandAllowed(patterns, command)
	if err != nil {
		return nil, err
	}
	for _, rl := range p.Rules {
		if rl.applies(toolRunCommand, "", command) {
			return nil, fmt.Errorf("refused: the command %q was blocked by a rule of this dev pod. %s", strings.TrimSpace(command), rl.Message)
		}
	}
	s.setAuthor(ctx, p, in.Agent)
	if p.Checkout != "" && p.Checkout != checkoutDefault {
		command = "cd /workspace/" + p.Checkout + " && " + command
	}
	args := map[string]any{"command": command}
	var timeout float64
	if json.Unmarshal(in.Args["timeout_seconds"], &timeout) == nil && timeout > 0 {
		args["timeout_seconds"] = int(min(timeout, 600))
	}
	return s.op(ctx, p.ID, toolRunCommand, args)
}

// setAuthor makes the agent, with its version, the author of the commits it creates.
func (s *service) setAuthor(ctx context.Context, p *devPod, agent string) {
	if p.Repository == "" || agent == p.Author || !agentRef.MatchString(agent) {
		return
	}
	command := fmt.Sprintf("git config user.name '%s' && git config user.email '%s'", agent, authorEmail)
	if p.Checkout != "" && p.Checkout != checkoutDefault {
		command = "cd /workspace/" + p.Checkout + " && " + command
	}
	out, err := s.runCommand(ctx, p.ID, command, 30)
	if err != nil || out.ExitCode != 0 {
		s.log.Warn("setting the commit author", "pod", p.ID, "agent", agent, "error", err, "output", out.Stderr)
		return
	}
	if _, err = s.change(ctx, p.ID, func(p *devPod) error { p.Author = agent; return nil }); err != nil {
		s.log.Warn("recording the commit author", "pod", p.ID, "error", err)
	}
}

func (s *service) reportBlocked(ctx context.Context, p *devPod, in *toolInput) (any, error) {
	rawReason, err := in.text("reason")
	if err != nil {
		return nil, err
	}
	reason := strings.TrimSpace(rawReason)
	if reason == "" {
		return nil, errors.New("refused: report_blocked needs a reason. Say in one or two sentences what stops the work and what would be needed to continue")
	}
	_, err = s.change(ctx, p.ID, func(p *devPod) error {
		p.Blocked = append(p.Blocked, blockedReport{Run: in.Run, Agent: in.Agent, Reason: reason, Time: s.now()})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("the blocked report could not be recorded: %v. Call report_blocked again", err)
	}
	return "Recorded. The work ends here as blocked with your reason. Do not call any more tools.", nil
}
