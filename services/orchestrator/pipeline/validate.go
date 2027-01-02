package pipeline

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

// namePattern matches workflow names and step IDs: letters, digits, and dashes. A word may be in
// capitals ("API-review" is shown as "API Review"); names differing only in case are duplicates.
var namePattern = regexp.MustCompile(`^` + nameSegmentExpr + `$`)

const nameSegmentExpr = `[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?`

// workflowNameExpr is a workflow name: a name in up to three groups, such as test/Sample-A,
// each segment as namePattern.
const workflowNameExpr = nameSegmentExpr + `(/` + nameSegmentExpr + `){0,3}`

var workflowNamePattern = regexp.MustCompile(`^` + workflowNameExpr + `$`)

// versionSegment is a path segment the blobstore uses for a version, as in workflows/<name>/v2.
var versionSegment = regexp.MustCompile(`^v\d+$`)

type visitState uint8

const (
	visitUnseen visitState = iota
	visitActive
	visitDone
)

// ValidWorkflowName reports whether name is a valid workflow name. No segment may look like
// a version, since the blobstore keeps the versions of a workflow under workflows/<name>/v<N>.
func ValidWorkflowName(name string) bool {
	if !workflowNamePattern.MatchString(name) {
		return false
	}
	for _, segment := range strings.Split(name, "/") {
		if versionSegment.MatchString(segment) {
			return false
		}
	}
	return true
}

// agentRefPattern matches a pinned agent reference such as intake@v3 or, for an
// agent in a folder, translation/en-2-de@v1.
var agentRefPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(/[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?){0,3}@v[1-9][0-9]*$`)

// DescriptionHasLineBreaks checks workflow and step descriptions for line separators.
func DescriptionHasLineBreaks(description string) bool {
	return strings.ContainsAny(description, "\r\n\v\f\u0085\u2028\u2029")
}

// Validate checks a definition: valid unique names, known dependencies,
// an acyclic graph, and the fields each kind of step requires. Any step may
// depend on an interactive step, as on a gate: its output artifact is the
// session file the person chose.
func Validate(d *Definition) error {
	return validate(d, nil, nil)
}

// ValidateWithLimits checks a definition against the service's complete operational settings.
// Stored and newly edited workflows use this form so command limits cannot diverge from YAML.
func ValidateWithLimits(d *Definition, limits *OperationalLimits) error {
	if limits == nil {
		return fmt.Errorf("operational limits are required")
	}
	if err := limits.Validate(); err != nil {
		return err
	}
	return validate(d, limits, nil)
}

func validate(d *Definition, limits *OperationalLimits, inherited []WorkspacePod) error {
	if !ValidWorkflowName(d.Name) {
		return fmt.Errorf("workflow name %q must be letters, digits, and dashes, in up to three groups separated by /", d.Name)
	}
	if len(d.Steps) == 0 {
		return fmt.Errorf("workflow %q needs at least one step", d.Name)
	}
	if err := validateGroups(d, valueOrZero(limits).MaxGroupLabel); err != nil {
		return err
	}
	steps := map[string]*Step{}
	seen := map[string]bool{}
	for i := range d.Steps {
		s := &d.Steps[i]
		if !namePattern.MatchString(s.ID) || strings.EqualFold(s.ID, InputSource) {
			return fmt.Errorf("workflow %q: step id %q must be letters, digits, and dashes and not %q", d.Name, s.ID, InputSource)
		}
		if seen[strings.ToLower(s.ID)] {
			return fmt.Errorf("workflow %q: duplicate step id %q", d.Name, s.ID)
		}
		if s.Service == "" {
			return fmt.Errorf("workflow %q: step %q needs a service", d.Name, s.ID)
		}
		if DescriptionHasLineBreaks(s.Description) || utf8.RuneCountInString(s.Description) > 64 {
			return fmt.Errorf("workflow %q: step %q description must be a single line of at most 64 characters", d.Name, s.ID)
		}
		if s.MaxAttempts < 0 {
			return fmt.Errorf("workflow %q: step %q max_attempts must not be negative", d.Name, s.ID)
		}
		if s.StopOnExit && s.Service != DevPodService {
			return fmt.Errorf("workflow %q: step %q sets stop_on_exit, which is only allowed on devpod steps", d.Name, s.ID)
		}
		if _, err := s.StartToCloseWithLimits(new(valueOrZero(limits))); err != nil {
			return fmt.Errorf("workflow %q: %w", d.Name, err)
		}
		switch s.Service {
		case AgentService:
			if !agentRefPattern.MatchString(s.Agent) {
				return fmt.Errorf("workflow %q: step %q needs an agent such as intake@v1", d.Name, s.ID)
			}
			if s.Timeout != "" {
				return fmt.Errorf("workflow %q: agent step %q sets timeout, which is configured on the agent definition", d.Name, s.ID)
			}
		case InteractiveService:
			// "files" and "chats" are the folders of a session, so a session of that name
			// would overlap another session's folders.
			if strings.EqualFold(s.ID, "files") || strings.EqualFold(s.ID, "chats") {
				return fmt.Errorf("workflow %q: interactive step id %q is reserved; choose another id", d.Name, s.ID)
			}
			if !agentRefPattern.MatchString(s.Agent) {
				return fmt.Errorf("workflow %q: interactive step %q needs a main agent such as intake@v1", d.Name, s.ID)
			}
			for _, agent := range s.Agents {
				if !agentRefPattern.MatchString(agent) {
					return fmt.Errorf("workflow %q: interactive step %q lists %q, which is not an agent such as intake@v1", d.Name, s.ID, agent)
				}
			}
		case RouteService:
			if len(s.DependsOn) != 1 {
				return fmt.Errorf("workflow %q: route step %q needs exactly one dependency that holds the route", d.Name, s.ID)
			}
		case WorkflowService:
			if !workflowRefPattern.MatchString(s.Workflow) {
				return fmt.Errorf("workflow %q: workflow step %q needs the workflow it runs, such as build@v1", d.Name, s.ID)
			}
		case TeamService:
			if err := validateTeam(d.Name, s); err != nil {
				return err
			}
		case MergeService, BatchService:
			if err := validateNode(d.Name, s); err != nil {
				return err
			}
		case DevPodService:
			if err := validateDevPod(d.Name, s); err != nil {
				return err
			}
		case FunctionService:
			if err := validateFunction(d.Name, s); err != nil {
				return err
			}
		case CommandService:
			if strings.TrimSpace(s.Command) == "" {
				return fmt.Errorf("workflow %q: command step %q needs the command it runs", d.Name, s.ID)
			}
			if limits != nil {
				timeout, err := s.StartToCloseWithLimits(limits)
				if err != nil {
					return err
				}
				if timeout > limits.MaxCommandTimeout {
					return fmt.Errorf("workflow %q: command step %q timeout must not be longer than %s", d.Name, s.ID, limits.MaxCommandTimeout)
				}
			}
		}
		if s.Service != DevPodService && (s.Repository != "" || s.SourceBranch != "" || s.SourceCommit != "" || s.WorkBranch != "" || s.Name != "" || len(s.Protected) > 0 || len(s.Rules) > 0 || s.TimeoutSeconds != 0 || s.TimeoutMode != "" || s.ReadOnly || s.StopOnExit) {
			return fmt.Errorf("workflow %q: step %q sets repository, source_branch, source_commit, work_branch, name, protected, rules, timeout_seconds, timeout_mode, read_only, or stop_on_exit, which only a devpod step can have", d.Name, s.ID)
		}
		if s.Service != TeamService && (s.Human || s.EntryChannel != "") {
			return fmt.Errorf("workflow %q: step %q sets human or entry_channel, which only a team step can have", d.Name, s.ID)
		}
		if s.Service != CommandService && (s.Command != "" || s.AllowFailure || s.RunInput) {
			return fmt.Errorf("workflow %q: step %q sets command, allow_failure, or run_input, which only a command step can have", d.Name, s.ID)
		}
		if s.Service != FunctionService && (s.Function != "" || len(s.Params) > 0 || len(s.Files) > 0) {
			return fmt.Errorf("workflow %q: step %q sets function, params, or files, which only a function step can have", d.Name, s.ID)
		}
		if s.MaxRejections != 0 && ((s.Service != GateService && s.Service != CommandService) || s.OnReject == "") {
			return fmt.Errorf("workflow %q: step %q sets max_rejections, which only a gate step with on_reject or a command step with on_reject can have", d.Name, s.ID)
		}
		if s.MaxRejections < 0 {
			return fmt.Errorf("workflow %q: step %q max_rejections must be a positive whole number", d.Name, s.ID)
		}
		if !s.IsNode() && (s.Capacity != 0 || s.Size != 0 || s.InputTimeout != 0) {
			return fmt.Errorf("workflow %q: step %q sets capacity, size, or input_timeout, which only a merge or batch step can have", d.Name, s.ID)
		}
		if s.OnReject != "" && s.Service != GateService && s.Service != CommandService {
			return fmt.Errorf("workflow %q: step %q sets on_reject, which only a gate step or command step can have", d.Name, s.ID)
		}
		steps[s.ID] = s
		seen[strings.ToLower(s.ID)] = true
	}
	for i := range d.Steps {
		s := &d.Steps[i]
		for _, dep := range s.DependsOn {
			target, ok := steps[dep]
			if !ok {
				return fmt.Errorf("workflow %q: step %q depends on unknown step %q", d.Name, s.ID, dep)
			}
			if target.Service == RouteService {
				return fmt.Errorf("workflow %q: step %q cannot depend on route step %q", d.Name, s.ID, dep)
			}
			if s.Service == RouteService && target.IsNode() {
				return fmt.Errorf("workflow %q: route step %q cannot depend on %s step %q", d.Name, s.ID, target.Service, dep)
			}
		}
	}
	state := map[string]visitState{}
	var visit func(id string) error
	visit = func(id string) error {
		switch state[id] {
		case visitUnseen:
		case visitActive:
			return fmt.Errorf("workflow %q: dependency cycle through step %q", d.Name, id)
		case visitDone:
			return nil
		}
		state[id] = visitActive
		for _, dep := range steps[id].DependsOn {
			if err := visit(dep); err != nil {
				return err
			}
		}
		state[id] = visitDone
		return nil
	}
	for i := range d.Steps {
		if err := visit(d.Steps[i].ID); err != nil {
			return err
		}
	}
	if _, err := workspaceBindings(d, inherited, nil); err != nil {
		return err
	}
	for i := range d.Steps {
		s := &d.Steps[i]
		if s.OnReject == "" {
			continue
		}
		target, ok := steps[s.OnReject]
		if s.Service == CommandService {
			if s.AllowFailure {
				return fmt.Errorf("workflow %q: command %q cannot combine allow_failure with on_reject", d.Name, s.ID)
			}
			if !ok || target.Service != AgentService || !contains(s.DependsOn, target.ID) {
				return fmt.Errorf("workflow %q: command %q on_reject must name a direct agent dependency", d.Name, s.ID)
			}
			for j := range d.Steps {
				other := &d.Steps[j]
				if other.ID != s.ID && contains(other.DependsOn, target.ID) {
					return fmt.Errorf("workflow %q: command %q cannot send work back to %q because %q also depends on it", d.Name, s.ID, target.ID, other.ID)
				}
			}
			continue
		}
		if !ok || !target.takesRejections() || s.OnReject == s.ID || !dependents(d, s.OnReject)[s.ID] {
			return fmt.Errorf("workflow %q: gate %q on_reject must name an agent, interactive, team, or workflow step the gate depends on, not %q", d.Name, s.ID, s.OnReject)
		}
		for _, id := range between(d, s.OnReject, s.ID) {
			if kind := steps[id].Service; kind == DevPodService || kind == DevPodStopService {
				return fmt.Errorf("workflow %q: gate %q on_reject names %q, but the %s step %q lies between them and cannot run again",
					d.Name, s.ID, s.OnReject, kind, id)
			}
		}
		// A rejection runs the steps after a team again. A merge or batch among them would
		// receive their results a second time.
		if target.Service == TeamService {
			after := dependents(d, s.OnReject)
			for j := range d.Steps {
				other := &d.Steps[j]
				if after[other.ID] && other.IsNode() {
					return fmt.Errorf("workflow %q: gate %q on_reject names team %q, which has the %s step %q after it; the gate and its team must both come after it or before it",
						d.Name, s.ID, s.OnReject, other.Service, other.ID)
				}
			}
			continue
		}
		// For another target only the steps between it and the gate run again. A merge or
		// batch between them, or one that collects their results, would receive a result twice.
		again := map[string]bool{}
		for _, id := range between(d, s.OnReject, s.ID) {
			again[id] = true
		}
		for j := range d.Steps {
			other := &d.Steps[j]
			if !other.IsNode() {
				continue
			}
			collects := again[other.ID]
			for _, dep := range other.DependsOn {
				collects = collects || again[dep]
			}
			if collects {
				return fmt.Errorf("workflow %q: gate %q on_reject names %q, but the %s step %q lies between them or collects a step that runs again; the gate and its target must both come after it or before it",
					d.Name, s.ID, s.OnReject, other.Service, other.ID)
			}
		}
	}
	return nil
}

func valueOrZero(limits *OperationalLimits) OperationalLimits {
	if limits == nil {
		return OperationalLimits{}
	}
	return *limits
}

// takesRejections reports whether a gate may send its rejections back to the step.
func (s *Step) takesRejections() bool {
	switch s.Service {
	case AgentService, InteractiveService, TeamService, WorkflowService:
		return true
	}
	return false
}

// between returns the target of a back edge and every step on a path from it to the gate,
// without the gate, in definition order. These steps run again after a rejection.
func between(d *Definition, target, gate string) []string {
	after := dependents(d, target)
	before := map[string]bool{gate: true}
	for changed := true; changed; {
		changed = false
		for i := range d.Steps {
			s := &d.Steps[i]
			if !before[s.ID] {
				continue
			}
			for _, dep := range s.DependsOn {
				if !before[dep] {
					before[dep], changed = true, true
				}
			}
		}
	}
	var steps []string
	for i := range d.Steps {
		if id := d.Steps[i].ID; id != gate && after[id] && before[id] {
			steps = append(steps, id)
		}
	}
	return steps
}

var (
	repositoryPattern = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9._-]{0,98}[A-Za-z0-9])?$`)
	branchPattern     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,199}$`)
	commitHashPattern = regexp.MustCompile(`^[0-9a-fA-F]{7,64}$`)
)

// validateGroups checks the labelled parts of a graph: each has a one-line label of at
// most the configured number of characters and names at least one node, every one a node of the
// workflow and named once. A node may be in several groups.
func validateGroups(d *Definition, maxLabel int) error {
	ids := map[string]bool{}
	for i := range d.Steps {
		ids[d.Steps[i].ID] = true
	}
	for i := range d.Groups {
		b := &d.Groups[i]
		label := strings.TrimSpace(b.Label)
		if label == "" || label != b.Label || strings.ContainsAny(label, "\r\n\t") || maxLabel > 0 && len([]rune(label)) > maxLabel {
			return fmt.Errorf("workflow %q: group %d needs a label of one line and at most %d characters, without spaces around it", d.Name, i+1, maxLabel)
		}
		if len(b.Nodes) == 0 {
			return fmt.Errorf("workflow %q: group %q needs at least one node", d.Name, b.Label)
		}
		seen := map[string]bool{}
		for _, id := range b.Nodes {
			if !ids[id] {
				return fmt.Errorf("workflow %q: group %q names the unknown node %q", d.Name, b.Label, id)
			}
			if seen[id] {
				return fmt.Errorf("workflow %q: group %q names the node %q twice", d.Name, b.Label, id)
			}
			seen[id] = true
		}
	}
	return nil
}

func expandSampleEventTemplates(v string) string {
	return strings.NewReplacer(
		"{event.source_branch}", "main",
		"{event.head_branch}", "feature",
		"{event.base_branch}", "main",
		"{event.pr_number}", "42",
		"{event.head_sha}", "0123456",
	).Replace(v)
}

// ValidateDevPodOverride checks run-start overrides for a workflow's devpod step.
func ValidateDevPodOverride(def *Definition, ov *DevPodOverride) error {
	if ov.Empty() {
		return nil
	}
	var devpod *Step
	for i := range def.Steps {
		if def.Steps[i].Service == DevPodService {
			if devpod != nil || len(def.Steps[i].Checkouts) > 0 {
				return fmt.Errorf("workflow %q requires keyed source_overrides", def.Name)
			}
			devpod = &def.Steps[i]
		}
	}
	if devpod == nil {
		return fmt.Errorf("workflow %q has no devpod step to override", def.Name)
	}
	repo := strings.TrimSpace(ov.Repository)
	branch := strings.TrimSpace(ov.SourceBranch)
	commit := strings.TrimSpace(ov.SourceCommit)
	if repo != "" && !repositoryPattern.MatchString(repo) {
		return fmt.Errorf("repository %q must be letters, digits, dots, dashes, and underscores", repo)
	}
	if branch != "" && !branchPattern.MatchString(branch) {
		return fmt.Errorf("source_branch %q is not a valid branch name", branch)
	}
	if commit != "" && !strings.EqualFold(commit, "HEAD") && !commitHashPattern.MatchString(commit) {
		return fmt.Errorf("source_commit %q must be a 7-64 character hexadecimal commit hash or HEAD", commit)
	}
	effectiveRepo := repo
	if effectiveRepo == "" {
		effectiveRepo = devpod.Repository
	}
	if effectiveRepo == "" {
		return errors.New("source_branch and source_commit overrides require a repository")
	}
	effectiveBranch := branch
	if effectiveBranch == "" {
		effectiveBranch = devpod.SourceBranch
	}
	if effectiveBranch == "" {
		return errors.New("repository override requires a source_branch")
	}
	return nil
}

// validateDevPod checks a devpod step: an optional repository with its source and work branches,
// and well-formed name, protected paths, and rules.
func validateDevPod(workflow string, s *Step) error {
	if s.Repository == "" {
		if s.SourceBranch != "" || s.SourceCommit != "" || s.WorkBranch != "" || s.ReadOnly {
			return fmt.Errorf("workflow %q: devpod step %q sets source_branch, source_commit, work_branch, or read_only without a repository", workflow, s.ID)
		}
	} else {
		if s.Repository != "{event.repository}" && !repositoryPattern.MatchString(s.Repository) {
			return fmt.Errorf("workflow %q: devpod step %q needs the repository it clones, such as claims-build or {event.repository}", workflow, s.ID)
		}
		if !branchPattern.MatchString(expandSampleEventTemplates(s.SourceBranch)) {
			return fmt.Errorf("workflow %q: devpod step %q needs a source_branch such as main or {event.source_branch}", workflow, s.ID)
		}
		if s.SourceCommit != "" && !strings.EqualFold(s.SourceCommit, "HEAD") && !commitHashPattern.MatchString(expandSampleEventTemplates(s.SourceCommit)) {
			return fmt.Errorf("workflow %q: devpod step %q: source_commit %q must be a 7-64 character hexadecimal commit hash or HEAD", workflow, s.ID, s.SourceCommit)
		}
		if s.ReadOnly && s.WorkBranch == "" {
			// Read-only pods default work_branch to source_branch when omitted.
		} else {
			sampleWork := expandSampleEventTemplates(WorkBranchName(s.WorkBranch, "00000000-0000-7000-8000-000000000000"))
			if !branchPattern.MatchString(sampleWork) {
				return fmt.Errorf("workflow %q: devpod step %q needs a work_branch such as agent/change-%s", workflow, s.ID, TraceIDPlaceholder)
			}
		}
		if !s.ReadOnly && s.WorkBranch == s.SourceBranch {
			return fmt.Errorf("workflow %q: devpod step %q: the work_branch must differ from the source_branch %q", workflow, s.ID, s.SourceBranch)
		}
	}
	if s.Name != "" && !repositoryPattern.MatchString(s.Name) {
		return fmt.Errorf("workflow %q: devpod step %q: name %q must be letters, digits, dots, dashes, and underscores", workflow, s.ID, s.Name)
	}
	if s.Agent != "" || len(s.Agents) > 0 || s.Question != "" || s.Activity != "" || s.Workflow != "" || len(s.Workflows) > 0 || len(s.Channels) > 0 || s.Human || s.EntryChannel != "" || s.MaxTurns != 0 {
		return fmt.Errorf("workflow %q: devpod step %q takes only repository, source_branch, source_commit, work_branch, read_only, stop_on_exit, name, protected, rules, timeout_seconds, timeout_mode, depends_on, timeout, and max_attempts", workflow, s.ID)
	}
	if s.TimeoutSeconds < 0 {
		return fmt.Errorf("workflow %q: devpod step %q: timeout_seconds must be 1 or more", workflow, s.ID)
	}
	if s.TimeoutMode != "" && s.TimeoutMode != "after_start" && s.TimeoutMode != "since_last_usage" {
		return fmt.Errorf("workflow %q: devpod step %q: timeout_mode must be \"after_start\" or \"since_last_usage\"", workflow, s.ID)
	}
	for _, path := range s.Protected {
		if strings.TrimSpace(path) == "" {
			return fmt.Errorf("workflow %q: devpod step %q has an empty protected path", workflow, s.ID)
		}
	}
	for i, rule := range s.Rules {
		switch rule.Tool {
		case "write_file", "edit_file", "run_command":
		default:
			return fmt.Errorf("workflow %q: devpod step %q rule %d: tool must be write_file, edit_file, or run_command, not %q", workflow, s.ID, i+1, rule.Tool)
		}
		if strings.TrimSpace(rule.Message) == "" {
			return fmt.Errorf("workflow %q: devpod step %q rule %d needs a message that names the rule, the reason, and the fix", workflow, s.ID, i+1)
		}
		if _, err := regexp.Compile(rule.Matches); err != nil {
			return fmt.Errorf("workflow %q: devpod step %q rule %d: matches is not a regular expression: %v", workflow, s.ID, i+1, err)
		}
	}
	return nil
}

// validateNode checks a merge or batch step: at least one source, positive numbers, size on
// a batch only, capacity on a merge only, and none of the fields of other kinds of step.
func validateNode(workflow string, s *Step) error {
	if len(s.DependsOn) == 0 {
		return fmt.Errorf("workflow %q: %s step %q needs at least one source in depends_on", workflow, s.Service, s.ID)
	}
	if s.Agent != "" || len(s.Agents) > 0 || s.Question != "" || s.Timeout != "" || s.Activity != "" || s.Workflow != "" ||
		len(s.Workflows) > 0 || len(s.Channels) > 0 || s.Human || s.EntryChannel != "" || s.StopOnExit || s.MaxTurns != 0 || len(s.MemberPositions) > 0 || s.OnReject != "" || s.MaxAttempts != 0 {
		return fmt.Errorf("workflow %q: %s step %q takes only depends_on, capacity or size, and input_timeout", workflow, s.Service, s.ID)
	}
	if s.InputTimeout < 0 {
		return fmt.Errorf("workflow %q: %s step %q input_timeout must be a positive whole number of seconds", workflow, s.Service, s.ID)
	}
	if s.Service == BatchService {
		if s.Capacity != 0 {
			return fmt.Errorf("workflow %q: batch step %q sets capacity, which only a merge step can have", workflow, s.ID)
		}
		if s.Size < 1 {
			return fmt.Errorf("workflow %q: batch step %q needs a size of 1 or more", workflow, s.ID)
		}
		return nil
	}
	if s.Size != 0 {
		return fmt.Errorf("workflow %q: merge step %q sets size, which only a batch step can have", workflow, s.ID)
	}
	if s.Capacity < 0 {
		return fmt.Errorf("workflow %q: merge step %q capacity must be a positive whole number", workflow, s.ID)
	}
	return nil
}

// validateTeam checks a team step: a lead agent, members with unique names that are not the
// reserved "workflow", and useful channels between two different members. Workflow members
// reply to the channel that invoked them; neither can initiate a workflow-to-workflow channel.
func validateTeam(workflow string, s *Step) error {
	if !agentRefPattern.MatchString(s.Agent) {
		return fmt.Errorf("workflow %q: team step %q needs a lead agent such as lead@v1", workflow, s.ID)
	}
	for _, agent := range s.Agents {
		if !agentRefPattern.MatchString(agent) {
			return fmt.Errorf("workflow %q: team step %q lists %q, which is not an agent such as coder@v1", workflow, s.ID, agent)
		}
	}
	for _, name := range s.Workflows {
		if !workflowRefPattern.MatchString(name) {
			return fmt.Errorf("workflow %q: team step %q lists %q, which is not a workflow such as docs@v1", workflow, s.ID, name)
		}
	}
	if s.MaxTurns < 0 {
		return fmt.Errorf("workflow %q: team step %q max_turns must not be negative", workflow, s.ID)
	}
	names := map[string]bool{}
	exact := map[string]string{}
	kinds := map[string]string{}
	for _, m := range s.TeamMembers() {
		key := strings.ToLower(m.Name)
		if key == WorkflowSender {
			return fmt.Errorf("workflow %q: team step %q has a member named %q, which is reserved", workflow, s.ID, m.Name)
		}
		if key == HumanMember && m.Kind != HumanMember {
			return fmt.Errorf("workflow %q: team step %q has a member named %q, which is reserved for human: true", workflow, s.ID, m.Name)
		}
		if names[key] {
			return fmt.Errorf("workflow %q: team step %q has two members named %q", workflow, s.ID, m.Name)
		}
		names[key] = true
		exact[key] = m.Name
		kinds[key] = m.Kind
	}
	channels := map[string]bool{}
	for _, spec := range s.Channels {
		if tag := spec.TupleTag(); tag != "" {
			return fmt.Errorf("workflow %q: team step %q: the third entry of a channel is %q (only the first member sends) or left out, not %q", workflow, s.ID, OneWay, tag)
		}
		if len(spec.Members) < 2 {
			return fmt.Errorf("workflow %q: team step %q: a channel connects two different members", workflow, s.ID)
		}
		seenInChannel := map[string]bool{}
		allWorkflow := true
		for _, name := range spec.Members {
			member, known := exact[strings.ToLower(name)]
			if !known {
				return fmt.Errorf("workflow %q: team step %q has a channel to %q, which is not a member", workflow, s.ID, name)
			}
			if member != name {
				return fmt.Errorf("workflow %q: team step %q has a channel to %q, but the member is named %q", workflow, s.ID, name, member)
			}
			if seenInChannel[member] {
				if len(spec.Members) == 2 {
					return fmt.Errorf("workflow %q: team step %q: a channel connects two different members", workflow, s.ID)
				}
				return fmt.Errorf("workflow %q: team step %q: channel lists member %q twice", workflow, s.ID, member)
			}
			seenInChannel[member] = true
			if kinds[strings.ToLower(member)] != WorkflowMember {
				allWorkflow = false
			}
		}
		if allWorkflow {
			if len(spec.Members) == 2 {
				return fmt.Errorf("workflow %q: team step %q: a channel cannot connect workflow members %q and %q", workflow, s.ID, spec.Members[0], spec.Members[1])
			}
			return fmt.Errorf("workflow %q: team step %q: a channel cannot connect only workflow members", workflow, s.ID)
		}
		for _, sender := range spec.Senders {
			if !seenInChannel[sender] {
				return fmt.Errorf("workflow %q: team step %q: channel sender %q is not a member of that channel", workflow, s.ID, sender)
			}
		}
		id := spec.ID
		if id == "" {
			if len(spec.Members) > 2 {
				return fmt.Errorf("workflow %q: team step %q: a group channel with more than two members requires an id", workflow, s.ID)
			}
			id = ChannelID(spec.Members[0], spec.Members[1])
		} else if !namePattern.MatchString(id) {
			return fmt.Errorf("workflow %q: team step %q: invalid channel id %q", workflow, s.ID, id)
		}
		if channels[id] {
			if len(spec.Members) == 2 && spec.ID == "" {
				return fmt.Errorf("workflow %q: team step %q lists the channel between %q and %q twice", workflow, s.ID, spec.Members[0], spec.Members[1])
			}
			return fmt.Errorf("workflow %q: team step %q lists channel %q twice", workflow, s.ID, id)
		}
		channels[id] = true
	}
	if s.EntryChannel != "" {
		var found *TeamChannel
		for _, ch := range s.TeamChannels() {
			if ch.ID == s.EntryChannel {
				c := ch
				found = &c
				break
			}
		}
		if found == nil {
			return fmt.Errorf("workflow %q: team step %q entry_channel %q is not a declared channel", workflow, s.ID, s.EntryChannel)
		}
		if s.Human && !contains(found.Members, HumanMember) {
			return fmt.Errorf("workflow %q: team step %q entry_channel %q must include %q when human is enabled", workflow, s.ID, s.EntryChannel, HumanMember)
		}
	}
	return nil
}

// nestedWorkflows returns the workflow references a definition runs through workflow steps
// and team workflow members, each with the step that names it.
func nestedWorkflows(d *Definition) [][2]string {
	var refs [][2]string
	for i := range d.Steps {
		s := &d.Steps[i]
		switch s.Service {
		case WorkflowService:
			refs = append(refs, [2]string{s.ID, s.Workflow})
		case TeamService:
			for _, name := range s.Workflows {
				refs = append(refs, [2]string{s.ID, name})
			}
		}
	}
	return refs
}

// ValidateSet checks the stored workflow versions together. It follows the workflow
// references of the newest version of every workflow: every referenced version exists and
// has exactly one final step, whose artifact is its output, and no version reaches itself
// through workflow steps or team workflow members. A bare reference names the newest version.
func ValidateSet(definitions []Definition) error {
	state := map[string]visitState{}
	var path []string
	var visit func(d *Definition) error
	visit = func(d *Definition) error {
		key := WorkflowRef(d.Name, DefinitionVersion(d))
		switch state[key] {
		case visitUnseen:
		case visitActive:
			start := 0
			for i, n := range path {
				if n == key {
					start = i
				}
			}
			cycle := append(append([]string{}, path[start:]...), key)
			return fmt.Errorf("workflow %q reaches itself through nested workflows: %s", d.Name, strings.Join(cycle, " -> "))
		case visitDone:
			return nil
		}
		state[key] = visitActive
		path = append(path, key)
		for _, ref := range nestedWorkflows(d) {
			nested, ok := FindDefinition(definitions, ref[1])
			if !ok {
				return fmt.Errorf("workflow %q: step %q names unknown workflow %q", d.Name, ref[0], ref[1])
			}
			if final := FinalSteps(&nested); len(final) != 1 {
				return fmt.Errorf("workflow %q runs inside workflow %q (step %q) and needs exactly one final step, but has %d (%s)",
					nested.Name, d.Name, ref[0], len(final), strings.Join(final, ", "))
			}
			if err := validateChildBindings(d, &nested, ref); err != nil {
				return err
			}
			if err := visit(&nested); err != nil {
				return err
			}
		}
		path = path[:len(path)-1]
		state[key] = visitDone
		return nil
	}
	newest := Newest(definitions)
	for i := range newest {
		if err := visit(&newest[i]); err != nil {
			return err
		}
	}
	return nil
}

func validateFunction(workflowName string, s *Step) error {
	if !agentRefPattern.MatchString(s.Function) {
		return fmt.Errorf("workflow %q: function step %q needs a pinned function such as reports/summarize@v1", workflowName, s.ID)
	}
	if s.Agent != "" || len(s.Agents) > 0 || s.Question != "" || s.Workflow != "" || len(s.Workflows) > 0 || len(s.Channels) > 0 {
		return fmt.Errorf("workflow %q: function step %q sets fields that do not belong to a function step", workflowName, s.ID)
	}
	depSet := map[string]bool{}
	for _, dep := range s.DependsOn {
		depSet[dep] = true
	}
	seenNames := map[string]bool{}
	for _, fb := range s.Files {
		name := strings.TrimSpace(fb.Name)
		if name == "" {
			return fmt.Errorf("workflow %q: function step %q has a file binding with an empty name", workflowName, s.ID)
		}
		if seenNames[name] {
			return fmt.Errorf("workflow %q: function step %q has duplicate file binding %q", workflowName, s.ID, name)
		}
		seenNames[name] = true
		from := strings.TrimSpace(fb.From)
		if from == "" {
			return fmt.Errorf("workflow %q: function step %q file binding %q needs a source step", workflowName, s.ID, name)
		}
		if len(s.DependsOn) == 0 {
			if from != InputSource {
				return fmt.Errorf("workflow %q: function step %q file binding %q references %q, which is not a direct input source", workflowName, s.ID, name, from)
			}
		} else if !depSet[from] {
			return fmt.Errorf("workflow %q: function step %q file binding %q references %q, which is not in depends_on", workflowName, s.ID, name, from)
		}
		if err := validateJSONPointer(fb.Pointer); err != nil {
			return fmt.Errorf("workflow %q: function step %q file binding %q: %w", workflowName, s.ID, name, err)
		}
	}
	return nil
}

func validateJSONPointer(ptr string) error {
	if ptr == "" {
		return fmt.Errorf("JSON pointer must not be empty")
	}
	if !strings.HasPrefix(ptr, "/") {
		return fmt.Errorf("JSON pointer %q must start with '/'", ptr)
	}
	for i := 0; i < len(ptr); i++ {
		if ptr[i] == '~' {
			if i+1 >= len(ptr) || (ptr[i+1] != '0' && ptr[i+1] != '1') {
				return fmt.Errorf("JSON pointer %q contains an invalid escape sequence", ptr)
			}
			i++
		}
	}
	return nil
}
