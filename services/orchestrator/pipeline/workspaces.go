package pipeline

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

type (
	// Aliases preserves an explicitly empty ordered grant across JSON round trips.
	Aliases []string
	// MemberBindings selects a subset by resolved member name.
	MemberBindings map[string]Aliases
	// Selector names a single pod or checkout.
	Selector string
	// CheckoutList preserves the declared checkout order.
	CheckoutList []Checkout
)

func decodeSelection(b []byte, target any) error {
	if string(b) == "null" {
		return errors.New("null workspace selector")
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	return dec.Decode(target)
}

// UnmarshalJSON rejects null, which is not an omitted selection.
func (a *Aliases) UnmarshalJSON(b []byte) error { return decodeSelection(b, (*[]string)(a)) }

// UnmarshalJSON rejects null, which is not an omitted selection.
func (m *MemberBindings) UnmarshalJSON(b []byte) error {
	return decodeSelection(b, (*map[string]Aliases)(m))
}

// UnmarshalJSON rejects null, which is not an omitted selection.
func (c *CheckoutList) UnmarshalJSON(b []byte) error { return decodeSelection(b, (*[]Checkout)(c)) }

// UnmarshalJSON rejects null, which is not an omitted selection.
func (s *Selector) UnmarshalJSON(b []byte) error {
	if err := decodeSelection(b, (*string)(s)); err != nil {
		return err
	}
	if *s == "" {
		return errors.New("empty workspace selector")
	}
	return nil
}

// Checkout describes one repository in a shared pod or a resolved manifest.
type Checkout struct {
	Alias        string   `json:"alias" yaml:"alias"`
	Repository   string   `json:"repository" yaml:"repository"`
	SourceBranch string   `json:"source_branch" yaml:"source_branch"`
	SourceCommit string   `json:"source_commit,omitempty" yaml:"source_commit,omitempty"`
	WorkBranch   string   `json:"work_branch,omitempty" yaml:"work_branch,omitempty"`
	Path         string   `json:"path,omitempty" yaml:"-"`
	Provider     string   `json:"provider,omitempty" yaml:"-"`
	Instance     string   `json:"instance,omitempty" yaml:"-"`
	RemoteID     string   `json:"remote_id,omitempty" yaml:"-"`
	RulesRef     string   `json:"rules_ref,omitempty" yaml:"-"`
	StartCommit  string   `json:"start_commit,omitempty" yaml:"-"`
	Protected    []string `json:"protected,omitempty" yaml:"protected,omitempty"`
	Rules        []Rule   `json:"rules,omitempty" yaml:"rules,omitempty"`
	ReadOnly     bool     `json:"read_only,omitempty" yaml:"read_only,omitempty"`
}

// WorkspacePod binds a logical name to a physical pod and its effective access.
type WorkspacePod struct {
	Execution string     `json:"execution,omitempty"`
	Alias     string     `json:"alias"`
	PodID     string     `json:"pod_id"`
	Access    string     `json:"access"`
	Checkouts []Checkout `json:"checkouts"`
}

// WorkspaceManifest is a complete ordered snapshot for one run or recipient.
type WorkspaceManifest struct {
	TraceID       string         `json:"trace_id"`
	Creator       string         `json:"creator"`
	Execution     string         `json:"execution"`
	Step          string         `json:"step"`
	Member        string         `json:"member,omitempty"`
	Pods          []WorkspacePod `json:"pods"`
	SchemaVersion int            `json:"schema_version"`
	Generation    int            `json:"generation"`
}

func (c *Checkout) step() Step {
	return Step{ID: c.Alias, Service: DevPodService, Repository: c.Repository, SourceBranch: c.SourceBranch, SourceCommit: c.SourceCommit, WorkBranch: c.WorkBranch, ReadOnly: c.ReadOnly, Protected: c.Protected, Rules: c.Rules}
}

func checkCheckouts(d *Definition, s *Step) error {
	if s.Checkouts == nil {
		return nil
	}
	if s.Service != DevPodService || len(s.Checkouts) == 0 || s.Repository != "" || s.SourceBranch != "" || s.SourceCommit != "" || s.WorkBranch != "" || s.ReadOnly || len(s.Protected) > 0 || len(s.Rules) > 0 {
		return errors.New("checkouts require a devpod without scalar source fields")
	}
	seen := map[string]bool{}
	for i := range s.Checkouts {
		c := &s.Checkouts[i]
		k := strings.ToLower(c.Alias)
		if !namePattern.MatchString(c.Alias) || k == "default" || seen[k] || c.Repository == "" || c.Path != "" || c.StartCommit != "" || c.Provider != "" || c.Instance != "" || c.RemoteID != "" || c.RulesRef != "" {
			return fmt.Errorf("invalid or duplicate checkout %q", c.Alias)
		}
		seen[k] = true
		child := c.step()
		if err := validateDevPod(d.Name, &child); err != nil {
			return err
		}
	}
	return nil
}

func subset(selected, available Aliases) error {
	for i, id := range selected {
		if slices.Contains(selected[:i], id) {
			return fmt.Errorf("duplicate pod %q", id)
		}
		if !slices.Contains(available, id) {
			return fmt.Errorf("pod %q is not an available ancestor", id)
		}
	}
	return nil
}

func stepSelection(s *Step, candidates Aliases, sources map[string][]Checkout) (Aliases, error) {
	if s.Service != TeamService && s.MemberPods != nil {
		return nil, errors.New("member_pods requires a team")
	}
	if s.Service == CommandService || s.Service == DevPodStopService {
		if s.Pods != nil {
			return nil, errors.New("use pod_alias instead of pods")
		}
		if len(candidates) == 0 {
			return nil, errors.New("must depend on the devpod step")
		}
		target := string(s.PodAlias)
		if target == "" {
			if len(candidates) != 1 {
				return nil, errors.New("requires an explicit pod_alias")
			}
			target = candidates[0]
		}
		if err := subset(Aliases{target}, candidates); err != nil {
			return nil, err
		}
		if s.Service == DevPodStopService {
			if s.Checkout != "" {
				return nil, errors.New("stop targets a whole pod")
			}
		} else if cs := sources[target]; s.Checkout != "" || len(cs) > 1 {
			if !slices.ContainsFunc(cs, func(c Checkout) bool { return c.Alias == string(s.Checkout) }) {
				return nil, fmt.Errorf("requires a valid checkout on %q", target)
			}
		}
		return Aliases{target}, nil
	}
	if s.PodAlias != "" || s.Checkout != "" {
		return nil, errors.New("pod_alias and checkout require a command or stop")
	}
	switch s.Service {
	case AgentService, InteractiveService, TeamService, WorkflowService, RouteService:
	default:
		if s.Pods != nil {
			return nil, errors.New("cannot select pods")
		}
		return nil, nil
	}
	selected := s.Pods
	if selected == nil {
		if len(candidates) > 1 {
			return nil, errors.New("requires explicit pods when multiple devpods are available")
		}
		selected = candidates
	}
	if err := subset(selected, candidates); err != nil {
		return nil, err
	}
	if s.Service == TeamService && (len(selected) > 1 || s.MemberPods != nil) {
		count := 0
		for _, m := range s.TeamMembers() {
			if m.Kind == HumanMember {
				continue
			}
			list, ok := s.MemberPods[m.Name]
			if !ok || list == nil {
				return nil, fmt.Errorf("missing member_pods for %q", m.Name)
			}
			if err := subset(list, selected); err != nil {
				return nil, fmt.Errorf("member %q: %w", m.Name, err)
			}
			count++
		}
		if count != len(s.MemberPods) {
			return nil, errors.New("unknown member in member_pods")
		}
	}
	return selected, nil
}

// workspaceBindings resolves by graph ancestry, independently of completion order.
func workspaceBindings(d *Definition, inherited []WorkspacePod, writes func(string) bool) (map[string]Aliases, error) {
	bindings := map[string]Aliases{}
	sources := map[string][]Checkout{}
	borrowed := make(Aliases, 0, len(inherited))
	for _, p := range inherited {
		borrowed = append(borrowed, p.Alias)
		sources[p.Alias] = p.Checkouts
	}
	downstream := map[string]map[string]bool{}
	for i := range d.Steps {
		s := &d.Steps[i]
		if err := checkCheckouts(d, s); err != nil {
			return nil, fmt.Errorf("step %q: %w", s.ID, err)
		}
		if s.Service == DevPodService {
			if slices.Contains(borrowed, s.ID) {
				return nil, fmt.Errorf("step %q shadows an inherited pod", s.ID)
			}
			sources[s.ID] = s.Checkouts
			downstream[s.ID] = dependents(d, s.ID)
		}
	}
	writers := map[string]Aliases{}
	for i := range d.Steps {
		s := &d.Steps[i]
		available := slices.Clone(borrowed)
		for j := range d.Steps {
			other := &d.Steps[j]
			if s.Service == DevPodService && other.IsNode() && dependents(d, other.ID)[s.ID] {
				return nil, fmt.Errorf("workflow %q: devpod step %q cannot come after the %s step %q", d.Name, s.ID, other.Service, other.ID)
			}
			if other.ID != s.ID && downstream[other.ID][s.ID] {
				available = append(available, other.ID)
			}
		}
		// A legacy child after an explicit stop starts without the released
		// workspace. Explicit references to a stopped alias still fail subset checks.
		for j := range d.Steps {
			stop := &d.Steps[j]
			if stop.Service != DevPodStopService || s.ID == stop.ID || !dependents(d, stop.ID)[s.ID] {
				continue
			}
			available = slices.DeleteFunc(available, func(id string) bool {
				return downstream[id][stop.ID] && (stop.PodAlias == "" || string(stop.PodAlias) == id)
			})
		}
		ids, err := stepSelection(s, available, sources)
		if err != nil {
			return nil, fmt.Errorf("workflow %q: %s step %q: %w", d.Name, s.Service, s.ID, err)
		}
		bindings[s.ID] = ids
		for _, id := range ids {
			if s.Service == DevPodStopService && slices.Contains(borrowed, id) {
				return nil, fmt.Errorf("step %q cannot stop borrowed pod %q", s.ID, id)
			}
			if writes == nil {
				continue
			}
			writesPod := false
			switch s.Service {
			case CommandService:
				writesPod = true
			case AgentService, InteractiveService:
				for _, ref := range s.SessionAgents() {
					if writes(ref) {
						writesPod = true
					}
				}
			case TeamService:
				for _, m := range s.TeamMembers() {
					if m.Kind == AgentMember && writes(m.Ref) && (s.MemberPods == nil || slices.Contains(s.MemberPods[m.Name], id)) {
						writesPod = true
					}
				}
			}
			if writesPod {
				writers[s.ID] = append(writers[s.ID], id)
			}
		}
	}
	for i := range d.Steps {
		s := &d.Steps[i]
		if s.Service != DevPodStopService && len(writers[s.ID]) == 0 {
			continue
		}
		for _, id := range bindings[s.ID] {
			for j := range d.Steps {
				other := &d.Steps[j]
				if i == j || !slices.Contains(bindings[other.ID], id) || dependents(d, other.ID)[s.ID] {
					continue
				}
				if s.Service == DevPodStopService {
					return nil, fmt.Errorf("stop step %q must follow consumer %q of %q", s.ID, other.ID, id)
				}
				if slices.Contains(writers[s.ID], id) && !dependents(d, s.ID)[other.ID] {
					return nil, fmt.Errorf("step %q must order access to pod %q with %q", s.ID, id, other.ID)
				}
			}
		}
	}
	return bindings, nil
}

// ValidateWriters rejects conflicting access inferred from pinned grants.
func ValidateWriters(d *Definition, writes func(string) bool) error {
	_, err := workspaceBindings(d, nil, writes)
	return err
}

// Validate child aliases against their caller before scheduling child activities.
func validateChildBindings(parent, child *Definition, ref [2]string) error {
	bindings, err := workspaceBindings(parent, nil, nil)
	if err != nil {
		return err
	}
	ids := bindings[ref[0]]
	for i := range parent.Steps {
		s := &parent.Steps[i]
		if s.ID == ref[0] && s.MemberPods != nil {
			ids = s.MemberPods[MemberName(ref[1])]
		}
	}
	var inherited []WorkspacePod
	for _, id := range ids {
		for i := range parent.Steps {
			if parent.Steps[i].ID == id {
				inherited = append(inherited, WorkspacePod{Alias: id, Checkouts: parent.Steps[i].Checkouts})
			}
		}
	}
	if _, err = workspaceBindings(child, inherited, nil); err != nil {
		return fmt.Errorf("workflow %q step %q: %w", parent.Name, ref[0], err)
	}
	return nil
}
