package main

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// devPodService is the MCP service whose tools work in the run's dev pod.
const devPodService = "devpod"

// blockedTool is the dev pod tool an agent calls to end its work as blocked.
const blockedTool = "report_blocked"

// noBlockedReason is the reason of a report_blocked call that gave none.
const noBlockedReason = "The agent reported that it is blocked and gave no reason."

// devPodIdentity names the arguments of every dev pod tool that the harness sets. The model
// neither sees nor chooses them.
var devPodIdentity = []string{"pod", "agent", "run", "operation"}

// devPodCalls is the harness's control over the dev pod tool calls of one turn.
type devPodCalls struct {
	publishFailures    map[string]string
	agent, run, reason string
	pods               []WorkspacePod
	legacy             bool
	blocked            bool
}

type devPodKey struct{}

// withDevPod notes the dev pod of the run (empty when it has none), the agent reference with
// its version and the run ID for the dev pod tool calls of a turn.
func withDevPod(ctx context.Context, pod, agent, run string) context.Context {
	var pods []WorkspacePod
	if pod = strings.TrimSpace(pod); pod != "" {
		pods = []WorkspacePod{{Alias: "default", PodID: pod, Access: "write", Checkouts: []WorkspaceCheckout{{Alias: "default", Path: "/workspace"}}}}
	}
	calls := &devPodCalls{pods: pods, agent: agent, run: run, legacy: true, publishFailures: map[string]string{}}
	return context.WithValue(ctx, devPodKey{}, calls)
}

func withDevPods(ctx context.Context, pods []WorkspacePod, agent, run string) context.Context {
	owned := make([]WorkspacePod, len(pods))
	copy(owned, pods)
	return context.WithValue(ctx, devPodKey{}, &devPodCalls{
		pods: owned, agent: agent, run: run,
		publishFailures: map[string]string{},
	})
}

func (d *devPodCalls) target(args map[string]any) (WorkspacePod, WorkspaceCheckout, string) {
	if d == nil || len(d.pods) == 0 {
		return WorkspacePod{}, WorkspaceCheckout{}, "this tool works in a dev pod, and this run has none. The workflow needs a devpod step before this step"
	}
	if !d.legacy {
		for _, name := range devPodIdentity {
			if _, present := args[name]; present {
				return WorkspacePod{}, WorkspaceCheckout{}, fmt.Sprintf("%s is set by the harness", name)
			}
		}
		for _, name := range []string{"pod_alias", "checkout"} {
			if arg, present := args[name]; present {
				value, ok := arg.(string)
				if !ok || strings.TrimSpace(value) == "" {
					return WorkspacePod{}, WorkspaceCheckout{}, fmt.Sprintf("%s must be a non-empty alias", name)
				}
			}
		}
	}
	alias, _ := args["pod_alias"].(string)
	alias = strings.TrimSpace(alias)
	if alias == "" {
		if len(d.pods) != 1 {
			return WorkspacePod{}, WorkspaceCheckout{}, "pod_alias is required because this step has multiple dev pods"
		}
		alias = d.pods[0].Alias
	}
	var pod *WorkspacePod
	for i := range d.pods {
		if d.pods[i].Alias == alias {
			pod = &d.pods[i]
			break
		}
	}
	if pod == nil {
		return WorkspacePod{}, WorkspaceCheckout{}, fmt.Sprintf("pod_alias %q is not authorized for this step", alias)
	}
	checkoutAlias, _ := args["checkout"].(string)
	checkoutAlias = strings.TrimSpace(checkoutAlias)
	checkouts := pod.Checkouts
	if len(checkouts) == 0 {
		checkouts = []WorkspaceCheckout{{Alias: "default", Path: "/workspace"}}
	}
	if checkoutAlias == "" {
		if len(checkouts) != 1 {
			return WorkspacePod{}, WorkspaceCheckout{}, "checkout is required because the selected dev pod has multiple checkouts"
		}
		checkoutAlias = checkouts[0].Alias
	}
	for i := range checkouts {
		checkout := &checkouts[i]
		if checkout.Alias == checkoutAlias {
			return *pod, *checkout, ""
		}
	}
	return WorkspacePod{}, WorkspaceCheckout{}, fmt.Sprintf("checkout %q is not authorized in pod %q", checkoutAlias, alias)
}

func devPodOf(ctx context.Context) *devPodCalls {
	d, _ := ctx.Value(devPodKey{}).(*devPodCalls)
	return d
}

func recordPublishResult(ctx context.Context, toolName, target string, failed bool, text string) {
	if toolName != "push_branch" && toolName != "create_pull_request" {
		return
	}
	d := devPodOf(ctx)
	if d == nil {
		return
	}
	if d.publishFailures == nil {
		d.publishFailures = map[string]string{}
	}
	key := toolName
	if target != "" {
		key += " " + target
	}
	if failed {
		d.publishFailures[key] = strings.TrimPrefix(strings.TrimSpace(text), "Error: ")
		return
	}
	delete(d.publishFailures, key)
}

func unresolvedPublishError(ctx context.Context) error {
	d := devPodOf(ctx)
	if d == nil || len(d.publishFailures) == 0 {
		return nil
	}
	failures := make([]string, 0, len(d.publishFailures))
	for key, message := range d.publishFailures {
		failures = append(failures, key+": "+message)
	}
	sort.Strings(failures)
	return fmt.Errorf("%s", strings.Join(failures, "; "))
}

// blockedReason returns the reason of a report_blocked call that succeeded in this turn.
func blockedReason(ctx context.Context) (string, bool) {
	if d := devPodOf(ctx); d != nil && d.blocked {
		return d.reason, true
	}
	return "", false
}

// trimDevPodSchema removes the arguments the harness sets from the parameter schema the model
// is shown. A schema it cannot read is returned unchanged.
func trimDevPodSchema(raw json.RawMessage) json.RawMessage {
	return hideToolArguments(raw, devPodIdentity)
}

func hideToolArguments(raw json.RawMessage, names []string) json.RawMessage {
	var schema map[string]json.RawMessage
	if err := json.Unmarshal(raw, &schema); err != nil || schema == nil {
		return raw
	}
	hidden := map[string]bool{}
	for _, name := range names {
		hidden[name] = true
	}
	var props map[string]json.RawMessage
	if json.Unmarshal(schema["properties"], &props) == nil && props != nil {
		for name := range hidden {
			delete(props, name)
		}
		if data, err := json.Marshal(props); err == nil {
			schema["properties"] = data
		}
	}
	var required []string
	if _, ok := schema["required"]; ok && json.Unmarshal(schema["required"], &required) == nil {
		kept := []string{}
		for _, name := range required {
			if !hidden[name] {
				kept = append(kept, name)
			}
		}
		if len(kept) == 0 {
			delete(schema, "required")
		} else if data, err := json.Marshal(kept); err == nil {
			schema["required"] = data
		}
	}
	data, err := json.Marshal(schema)
	if err != nil {
		return raw
	}
	return data
}

// devPodNote tells the agent how to work in the dev pod. It is short and explicit because
// small local models run the agents.
func devPodNote(commands []string) string {
	return devPodsNote(commands, nil)
}

func devPodsNote(commands []string, pods []WorkspacePod) string {
	var b strings.Builder
	b.WriteString("\n\n## Dev pod\n")
	if len(pods) == 0 {
		b.WriteString("You work in the project folder of a Git repository, on its own work branch.\n")
	} else {
		b.WriteString("You work in the authorized development workspaces listed below.\n")
	}
	for _, pod := range pods {
		fmt.Fprintf(&b, "- Pod `%s` (%s):", pod.Alias, pod.Access)
		if len(pod.Checkouts) == 0 {
			b.WriteString(" /workspace (no Git checkout). Use file tools here with this pod_alias.\n")
			continue
		}
		for i := range pod.Checkouts {
			checkout := &pod.Checkouts[i]
			if i > 0 {
				b.WriteString(",")
			}
			mode := "write"
			if checkout.ReadOnly || pod.Access == "read" {
				mode = "read only"
			}
			fmt.Fprintf(&b, " `%s` at %s (%s, %s)", checkout.Alias, checkout.Path, checkout.Repository, mode)
			if checkout.SourceCommit != "" {
				fmt.Fprintf(&b, " source %s %s %s %s@%s work branch %s", checkout.Provider, checkout.Instance, checkout.RemoteID, checkout.SourceBranch, checkout.SourceCommit, checkout.WorkBranch)
			}
		}
		b.WriteByte('\n')
	}
	b.WriteString("- Use the tools to list, read, search, write and edit files and to run commands. Tool names may carry a prefix such as `devpod__`.\n")
	if len(pods) == 0 {
		b.WriteString("- All paths are relative to the project folder.\n")
	} else {
		b.WriteString("- Select pod_alias when more than one pod is listed and checkout when that pod has multiple checkouts. Paths are relative to the selected checkout.\n")
	}
	var allowed []string
	canAdd, canCommit := false, false
	for _, c := range commands {
		if c = strings.TrimSpace(c); c != "" {
			allowed = append(allowed, "`"+c+"`")
			canAdd = canAdd || c == "git add *" || c == "*"
			canCommit = canCommit || c == "git commit *" || c == "*"
		}
	}
	if len(allowed) == 0 {
		b.WriteString("- You are not allowed to run any command.\n")
	} else {
		fmt.Fprintf(&b, "- You can only run these commands (`*` stands for any text): %s. Every other command is refused.\n", strings.Join(allowed, ", "))
	}
	if canAdd && canCommit {
		b.WriteString("- Commit your work with the command tool: first `git add <files>`, then `git commit -m \"<what you changed>\"`.\n")
	}
	b.WriteString("- Never try to push or to switch branches.\n")
	b.WriteString("- If you cannot go on, call the tool report_blocked with the reason.")
	return b.String()
}
