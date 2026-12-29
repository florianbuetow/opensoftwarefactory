package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"go.temporal.io/sdk/temporal"
)

// teamTurnMessage is an auto-delivered message passed in TeamTurnRequest for agents that
// receive messages automatically without calling pull_messages.
type teamTurnMessage struct {
	Channel string `json:"channel"`
	From    string `json:"from"`
	Text    string `json:"text"`
	Sent    string `json:"sent"`
	Seq     uint64 `json:"seq"`
}

// teamChannelSummary is a compact unpulled notification for agents using pull_messages.
type teamChannelSummary struct {
	Channel   string   `json:"channel"`
	Members   []string `json:"members"`
	Senders   []string `json:"senders,omitempty"`
	LatestSeq uint64   `json:"latest_seq"`
	Unread    int      `json:"unread"`
	CanSend   bool     `json:"can_send"`
}

// TeamTurnRequest is the input of the TeamTurn activity: one turn of one member of a team.
type TeamTurnRequest struct {
	Workflow                  string               `json:"workflow"`
	Skills                    map[string]string    `json:"skills,omitempty"`
	TraceID                   string               `json:"trace_id"`
	StepID                    string               `json:"step_id"`
	ExecutionID               string               `json:"execution_id,omitempty"`
	Team                      string               `json:"team"`
	Member                    string               `json:"member"`
	Agent                     string               `json:"agent"`
	DevPod                    string               `json:"dev_pod,omitempty"`
	Pods                      []WorkspacePod       `json:"pods,omitempty"`
	ManifestRef               string               `json:"manifest_ref,omitempty"`
	Ping                      string               `json:"ping,omitempty"`
	ShutdownMarker            string               `json:"shutdown_marker,omitempty"`
	Messages                  []teamTurnMessage    `json:"messages,omitempty"`
	Comms                     []teamChannelSummary `json:"comms,omitempty"`
	TimeoutSeconds            int                  `json:"timeout_seconds,omitempty"`
	SkillScriptTimeoutSeconds int                  `json:"skill_script_timeout_seconds,omitempty"`
	PullEnabled               bool                 `json:"pull_enabled,omitempty"`
}

// TeamTurnResult reports how many model calls the turn made; 0 when nothing was unread.
type TeamTurnResult struct {
	// Blocked is the reason the member gave with report_blocked in this turn; else empty.
	Blocked string `json:"blocked,omitempty"`
	// Warning records non-fatal turn termination reasons (such as hitting max_turns).
	Warning    string `json:"warning,omitempty"`
	ModelCalls int    `json:"model_calls"`
}

// teamFile is <team>/team.json, written by the orchestrator.
type teamFile struct {
	Lead    string `json:"lead"`
	Members []struct {
		Name        string `json:"name"`
		Kind        string `json:"kind"`
		Ref         string `json:"ref"`
		Description string `json:"description"`
	} `json:"members"`
	Channels []teamChannel `json:"channels"`
}

// teamChannel is a chat between two or more members. Senders lists the members that may send
// (empty means all members); From is kept for two-member one-way compatibility.
type teamChannel struct {
	ID      string   `json:"id"`
	From    string   `json:"from,omitempty"`
	Senders []string `json:"senders,omitempty"`
	Members []string `json:"members"`
}

// sends reports whether the member may send on the channel.
func (c *teamChannel) sends(member string) bool {
	has := false
	for _, m := range c.Members {
		if m == member {
			has = true
			break
		}
	}
	if !has {
		return false
	}
	if len(c.Senders) > 0 {
		for _, s := range c.Senders {
			if s == member {
				return true
			}
		}
		return false
	}
	return c.From == "" || c.From == member
}

type teamMessage struct {
	Text string `json:"text"`
	Sent string `json:"sent"`
	Seq  uint64 `json:"seq"`
}

// teamMemberLog is <team>/members/<name>.json: the member's own history and how far it
// has read each of its channels. Only the agent service writes it.
type teamMemberLog struct {
	Member      string            `json:"member"`
	Agent       string            `json:"agent"`
	Model       string            `json:"model,omitempty"`
	Temperature *float64          `json:"temperature,omitempty"`
	Read        map[string]uint64 `json:"read"`
	Messages    []json.RawMessage `json:"messages"`
	// Events holds one entry per model call and per tool call of every turn and only grows.
	Events []TurnEvent `json:"events,omitempty"`
}

// turnBudgetError reports a turn that used all its model calls without a final answer.
type turnBudgetError struct{ text string }

func (e turnBudgetError) Error() string { return e.text }

// teamWorkflowMember is the reserved name of the orchestrator's side of the lead's task channel.
const teamWorkflowMember = "workflow"

func invalidTeamTurn(format string, args ...any) error {
	return temporal.NewNonRetryableApplicationError(fmt.Sprintf(format, args...), "InvalidTeamTurn", nil)
}

// otherSide returns the member on the other end of a channel.
func (c *teamChannel) otherSide(member string) (string, bool) {
	if len(c.Members) != 2 {
		return "", false
	}
	switch member {
	case c.Members[0]:
		return c.Members[1], true
	case c.Members[1]:
		return c.Members[0], true
	}
	return "", false
}

// memberChannels lists the channels of a member. The lead always has its channel to the
// workflow, where the task and gate rejections arrive, also when team.json does not list it.
func (t teamFile) memberChannels(member string) []teamChannel {
	out := make([]teamChannel, 0, len(t.Channels))
	hasWorkflow := false
	for _, c := range t.Channels {
		in := false
		for _, m := range c.Members {
			if m == member {
				in = true
				break
			}
		}
		if !in {
			continue
		}
		out = append(out, c)
		for _, m := range c.Members {
			if m == teamWorkflowMember {
				hasWorkflow = true
				break
			}
		}
	}
	if member == t.Lead && !hasWorkflow {
		out = append(out, teamChannel{ID: member + "--" + teamWorkflowMember, Members: []string{member, teamWorkflowMember}})
	}
	return out
}

func (t teamFile) description(member string) string {
	if member == teamWorkflowMember {
		return "The workflow that runs this team. It sends the task and, later, review rejections that the team must work in."
	}
	for _, m := range t.Members {
		if m.Name == member {
			return strings.Join(strings.Fields(m.Description), " ")
		}
	}
	return ""
}

// teamNote is appended to the system prompt on a member's first turn. It is explicit
// because small local models run team members.
func teamNote(team string, t teamFile, member string, channels []teamChannel, pullMode bool) string {
	isLead := member == t.Lead
	var b strings.Builder
	b.WriteString("\n\n## Team work\n")
	fmt.Fprintf(&b, "You are the team member `%s` in the team `%s`. ", member, team)
	if isLead {
		b.WriteString("You are the lead of this team.\n")
	} else {
		fmt.Fprintf(&b, "The lead of this team is `%s`.\n", t.Lead)
	}
	b.WriteString("Tool names may carry a prefix such as `factory__`. Use the tool whose name ends with the name given here.\n")

	b.WriteString("\n### Your channels\n")
	b.WriteString("These are all your channels:\n")
	workflowChannel := ""
	for _, c := range channels {
		if len(c.Members) == 2 {
			other, ok := c.otherSide(member)
			if !ok {
				continue
			}
			switch {
			case !c.sends(member):
				fmt.Fprintf(&b, "- channel `%s` <- receives from `%s` only; you cannot send on it.", c.ID, other)
			case c.From != "":
				fmt.Fprintf(&b, "- channel `%s` -> reaches `%s`; `%s` cannot answer on it.", c.ID, other, other)
			default:
				fmt.Fprintf(&b, "- channel `%s` -> reaches `%s`.", c.ID, other)
			}
			if d := t.description(other); d != "" {
				b.WriteString(" " + d)
			}
			b.WriteString("\n")
			if other == teamWorkflowMember {
				workflowChannel = c.ID
			}
			continue
		}
		var others []string
		for _, m := range c.Members {
			if m != member {
				others = append(others, "`"+m+"`")
			}
		}
		if c.sends(member) {
			fmt.Fprintf(&b, "- channel `%s` -> group channel with %s.\n", c.ID, strings.Join(others, ", "))
		} else {
			fmt.Fprintf(&b, "- channel `%s` <- read-only group channel with %s; you cannot send on it.\n", c.ID, strings.Join(others, ", "))
		}
	}
	b.WriteString("You can only talk to the members listed here.\n")

	b.WriteString("\n### Receiving messages\n")
	if pullMode {
		b.WriteString("New activity arrives as a `[Comms update]` notification naming the channels with unpulled messages. " +
			"Call `pull_messages(channel=...)` to fetch and acknowledge up to 10 messages from any channel you want to read.\n")
	} else {
		b.WriteString("Every incoming message is a user message that starts with the line `[Message from <name> on channel <channel id>]`. " +
			"The rest is the text that member sent you. Messages arrive on their own; do not wait or poll for them.\n")
	}

	b.WriteString("\n### Sending messages\n")
	b.WriteString("To answer or instruct a member, call the tool send_message with `channel` = the channel id from the list above and `text` = your message. " +
		"`channel` selects who receives the message. ")
	fmt.Fprintf(&b, "The arguments `team` and `member` of the team tools are filled in automatically: `team` is always `%s` and `member` is always your own name `%s`, never the recipient. ", team, member)
	if isLead {
		b.WriteString("Text you write without a tool call is delivered to nobody. Only send_message delivers a message. ")
	} else {
		b.WriteString("If you end your turn without calling send_message, your final answer is sent as your reply to the member who wrote to you last on a channel you can send on. ")
	}
	b.WriteString("In one turn you can send only one message per channel, so put everything the other member needs into it.\n")
	if workflowChannel != "" {
		fmt.Fprintf(&b, "Do not send messages on channel `%s`; `workflow` does not answer.\n", workflowChannel)
	}
	b.WriteString("If you have the tools list_channels and pull_messages, they show your channels and pull unpulled messages.\n")

	b.WriteString("\n### Shared files\n")
	fmt.Fprintf(&b, "All members share one set of files. Work with them using the tools list_session_files, read_session_file, "+
		"search_session_files and write_session_file. Their argument `session` is filled in automatically and is always `session` = `%s`. ", team)
	b.WriteString("Write code, tests and documents as files there, then tell the other member the file names in a message instead of pasting the content.\n")
	if isLead {
		b.WriteString("The inputs of the task are files there whose names start with `input-`.\n")
	}

	b.WriteString("\n### Ending your turn\n")
	b.WriteString("When you have done everything you can do right now, reply with one short sentence and no tool call. " +
		"That ends your turn.\n")
	b.WriteString("After you have sent your messages, end your turn. You are woken automatically when a reply arrives. Never send messages that only say you are waiting.\n")

	b.WriteString("\n### Finishing the team's work\n")
	if isLead {
		fmt.Fprintf(&b, "Only you can finish the team's work. When the work is complete, call the tool finish_team with "+
			"`files` = the list of the result file names and `summary` = a short summary of the result. "+
			"Every file you name must exist in the shared files. Until you call finish_team the team is not done.\n")
	} else {
		fmt.Fprintf(&b, "You cannot finish the team's work. Only the lead `%s` can. Report your result to the member who asked for it with send_message.\n", t.Lead)
	}
	return b.String()
}

// unreadTeamMessage is one message to deliver, with the channel it came on.
type unreadTeamMessage struct {
	channel string
	from    string
	teamMessage
	order int
}

// sentBefore orders messages by their `sent` time; unparsable times compare as text.
func sentBefore(a, b string) (before, equal bool) {
	ta, errA := time.Parse(time.RFC3339Nano, a)
	tb, errB := time.Parse(time.RFC3339Nano, b)
	if errA == nil && errB == nil {
		return ta.Before(tb), ta.Equal(tb)
	}
	return a < b, a == b
}

func (s *Service) teamGetJSON(ctx context.Context, id string, v any) error {
	data, err := s.Store.Get(ctx, id)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, v); err != nil {
		return fmt.Errorf("reading %q: %w", id, err)
	}
	return nil
}

// TeamTurn runs one turn of one team member: it appends the member's unread channel
// messages to the member's stored history, runs the model and tool loop, and stores the
// grown history together with the advanced read markers.
func (s *Service) TeamTurn(ctx context.Context, req *TeamTurnRequest) (result TeamTurnResult, retErr error) {
	if req == nil {
		return result, invalidTeamTurn("team turn request is missing")
	}
	stopHB := startHeartbeat(ctx, "running", s.Settings.HeartbeatInterval)
	defer stopHB()
	if !segmentPattern.MatchString(req.TraceID) {
		return result, invalidTeamTurn("trace_id is missing or invalid")
	}
	if !validID(req.StepID) {
		return result, invalidTeamTurn("step_id is missing or invalid")
	}
	if !strings.HasPrefix(req.Team, "teams/") || !validID(req.Team) {
		return result, invalidTeamTurn("team must be a path starting with %q", "teams/")
	}
	if !segmentPattern.MatchString(req.Member) || req.Member == teamWorkflowMember {
		return result, invalidTeamTurn("member is missing or invalid")
	}
	name, version, err := parseRef(req.Agent)
	if err != nil {
		return result, invalidTeamTurn("%s", err.Error())
	}
	ref := name + "@" + version
	memberID := req.Team + "/members/" + req.Member + ".json"
	if !validID(memberID) {
		return result, invalidTeamTurn("team is too long")
	}

	ctx, span := otel.Tracer("opensoftwarefactory/agent").Start(ctx, "agent.team_turn",
		trace.WithAttributes(attribute.String("factory.trace_id", req.TraceID), attribute.String("factory.step", req.StepID),
			attribute.String("factory.agent", ref), attribute.String("factory.team", req.Team), attribute.String("factory.team_member", req.Member)))
	defer span.End()
	ctx = withCorrelation(ctx, &StepRequest{TraceID: req.TraceID, Workflow: req.Workflow, ExecutionID: req.ExecutionID, DevPod: req.DevPod, Pods: req.Pods, ManifestRef: req.ManifestRef, StepID: req.StepID, Agent: ref, OutputArtifact: memberID}, ref, attemptOf(ctx))
	pods := req.Pods
	log := s.Logger.With("trace_id", req.TraceID, "step", req.StepID, "agent", ref, "team", req.Team, "member", req.Member)
	started := time.Now()
	delivered := 0
	defer func() {
		if retErr != nil {
			span.RecordError(retErr)
			span.SetStatus(codes.Error, errorCategory(retErr))
			log.Error("team turn failed", "error", retErr, "delivered", delivered, "model_calls", result.ModelCalls)
			return
		}
		span.SetStatus(codes.Ok, statusCompleted)
		log.Info("team turn completed", "delivered", delivered, "model_calls", result.ModelCalls, "processing_time_ms", time.Since(started).Milliseconds())
	}()

	defer lockChat(memberID)()

	var team teamFile
	if teamErr := s.teamGetJSON(ctx, req.Team+"/team.json", &team); teamErr != nil {
		return result, fmt.Errorf("reading team %q: %w", req.Team, teamErr)
	}
	known := false
	for _, m := range team.Members {
		known = known || m.Name == req.Member
	}
	if !known {
		return result, invalidTeamTurn("member %q is not in team %q", req.Member, req.Team)
	}
	channels := team.memberChannels(req.Member)

	history := teamMemberLog{Member: req.Member, Agent: ref}
	var missing notFoundError
	switch historyErr := s.teamGetJSON(ctx, memberID, &history); {
	case errors.As(historyErr, &missing):
	case historyErr != nil:
		return result, fmt.Errorf("reading member history %q: %w", memberID, historyErr)
	case history.Agent != ref:
		return result, invalidTeamTurn("member %q of team %q already belongs to agent %s", req.Member, req.Team, history.Agent)
	}
	if history.Read == nil {
		history.Read = map[string]uint64{}
	}

	// Collect messages delivered in this turn from orchestrator (auto-deliver mode) plus any
	// compact Comms notifications (pull_messages mode) or scheduled ping trigger.
	channelOrder := make(map[string]int, len(channels))
	for i, c := range channels {
		channelOrder[c.ID] = i
	}
	unread := make([]unreadTeamMessage, 0, len(req.Messages))
	for _, m := range req.Messages {
		if m.Seq <= history.Read[m.Channel] {
			continue
		}
		unread = append(unread, unreadTeamMessage{
			channel:     m.Channel,
			from:        m.From,
			order:       channelOrder[m.Channel],
			teamMessage: teamMessage{Text: m.Text, Sent: m.Sent, Seq: m.Seq},
		})
	}
	hasPing := strings.TrimSpace(req.Ping) != ""
	if len(unread) == 0 && len(req.Comms) == 0 && !hasPing {
		return result, nil
	}
	sort.SliceStable(unread, func(i, j int) bool {
		a, b := unread[i], unread[j]
		if before, equal := sentBefore(a.Sent, b.Sent); !equal {
			return before
		}
		if a.order != b.order {
			return a.order < b.order
		}
		return a.Seq < b.Seq
	})

	ctx = withWorkspace(ctx, req.Team, req.Member)
	ctx = withAssignment(ctx)
	defer func() {
		if releaseErr := s.releaseAssignment(ctx); releaseErr != nil {
			retErr = errors.Join(retErr, releaseErr)
		}
	}()
	prompt, def, err := s.loadAgent(ctx, name, version)
	if err != nil {
		return result, err
	}
	turnCtx, cancelTimeout := withAgentTimeout(ctx, ref, req.TimeoutSeconds, def.TimeoutSeconds)
	defer cancelTimeout()
	history.Model, history.Temperature = def.Models[0], def.Temperature
	turn := chatLog{Messages: history.Messages, Events: history.Events}
	firstTurn := len(turn.Messages) == 0
	if firstTurn {
		if prompt, _, err = s.compilePrompt(ctx, prompt); err != nil {
			return result, err
		}
		skillNote, _, skillErr := s.loadSkillNote(ctx, req.Skills)
		if skillErr != nil {
			return result, skillErr
		}
		prompt += skillNote
		pullMode := req.PullEnabled || hasTool(def.Tools, teamPullTool)
		if addErr := turn.add(map[string]string{"role": roleSystem, "content": prompt + teamNote(req.Team, team, req.Member, channels, pullMode)}); addErr != nil {
			return result, addErr
		}
	}
	addedUserMsg := false
	for i, m := range unread {
		content := fmt.Sprintf("[Message from %s on channel %s]\n%s", m.from, m.channel, m.Text)
		if i == 0 && firstTurn && (len(pods) > 0 || strings.TrimSpace(req.DevPod) != "") {
			if len(pods) > 0 {
				content += devPodsNote(def.Commands, pods)
			} else {
				content += devPodNote(def.Commands)
			}
		}
		if addErr := turn.add(map[string]string{"role": roleUser, "content": content}); addErr != nil {
			return result, addErr
		}
		history.Read[m.channel] = max(history.Read[m.channel], m.Seq)
		addedUserMsg = true
	}
	if len(req.Comms) > 0 {
		var cb strings.Builder
		cb.WriteString("[Comms update]\nUnpulled messages are waiting. Call `pull_messages` to inspect what you need:")
		for _, c := range req.Comms {
			senders := strings.Join(c.Senders, ", ")
			fmt.Fprintf(&cb, "\n- channel `%s` (%d unread, from: %s)", c.Channel, c.Unread, senders)
		}
		if !addedUserMsg && firstTurn && (len(pods) > 0 || strings.TrimSpace(req.DevPod) != "") {
			if len(pods) > 0 {
				cb.WriteString(devPodsNote(def.Commands, pods))
			} else {
				cb.WriteString(devPodNote(def.Commands))
			}
		}
		if addErr := turn.add(map[string]string{"role": roleUser, "content": cb.String()}); addErr != nil {
			return result, addErr
		}
		addedUserMsg = true
	}
	if hasPing {
		content := "[Scheduled ping]\n" + strings.TrimSpace(req.Ping)
		if !addedUserMsg && firstTurn && (len(pods) > 0 || strings.TrimSpace(req.DevPod) != "") {
			if len(pods) > 0 {
				content += devPodsNote(def.Commands, pods)
			} else {
				content += devPodNote(def.Commands)
			}
		}
		if addErr := turn.add(map[string]string{"role": roleUser, "content": content}); addErr != nil {
			return result, addErr
		}
	}
	delivered = len(unread)
	if delivered == 0 && len(req.Comms) > 0 {
		delivered = len(req.Comms)
	}
	before := len(turn.Messages)
	// From here on the history is stored whatever happens, so no message is delivered twice.
	defer func() {
		history.Messages, history.Events = turn.Messages, turn.Events
		result.ModelCalls = 0
		for _, raw := range turn.Messages[before:] {
			var m struct {
				Role string `json:"role"`
			}
			if json.Unmarshal(raw, &m) == nil && m.Role != roleTool {
				result.ModelCalls++
			}
		}
		if saveErr := s.saveTeamMember(ctx, memberID, &history, Meta{Creator: "agent:" + ref, TraceID: req.TraceID}); saveErr != nil {
			log.Error("persisting member history failed", "error", saveErr)
			if retErr == nil {
				retErr = saveErr
			}
		}
	}()

	// The markers are stored before the model runs, so the team tools report the delivered
	// messages as read during the turn.
	history.Messages = turn.Messages
	if saveErr := s.saveTeamMember(ctx, memberID, &history, Meta{Creator: "agent:" + ref, TraceID: req.TraceID}); saveErr != nil {
		return result, saveErr
	}

	if len(pods) == 0 {
		turnCtx = withDevPod(turnCtx, req.DevPod, ref, req.TraceID)
	} else {
		turnCtx = withDevPods(turnCtx, pods, ref, req.TraceID)
	}
	turnCtx = withTeamTurnTools(turnCtx, req.Team, req.Member, s.Settings.TeamRefusedSendsLimit)
	turnCtx = withSkills(turnCtx, req.Skills, req.SkillScriptTimeoutSeconds)
	turnCtx = withShutdownMarkers(turnCtx, req.ShutdownMarker, req.Team+"/shutdown.json", stepShutdownMarker(req.TraceID, req.StepID))
	reply, err := s.chatTurn(turnCtx, ref, &def, &turn, log)
	if reason, ok := blockedReason(turnCtx); ok {
		result.Blocked = reason
	}
	var budget turnBudgetError
	var stopped turnStoppedError
	switch {
	case errors.As(err, &stopped):
		log.Warn("team turn ended by the harness", "detail", err.Error())
		result.Warning = err.Error()
		reply = ""
	case errors.As(err, &budget):
		// The turn ends here; what the member sent so far is delivered and the team goes on.
		log.Warn("team turn used its model-call budget", "detail", err.Error())
		result.Warning = err.Error()
		reply = lastAssistantText(turn.Messages[before:])
	case err != nil:
		return result, agentActivityError(turnCtx, err)
	}
	if req.Member != team.Lead {
		// A member's last answer is its reply.
		// Only a message that came on a channel the member may send on can be answered.
		var answerable []unreadTeamMessage
		for _, m := range unread {
			for _, c := range channels {
				if c.ID == m.channel && c.sends(req.Member) {
					answerable = append(answerable, m)
				}
			}
		}
		if err := s.sendFinalAnswer(turnCtx, req, &def, answerable, turn.Messages[before:], reply, log); err != nil {
			return result, agentActivityError(turnCtx, err)
		}
	}
	if pubErr := unresolvedPublishError(turnCtx); pubErr != nil {
		return result, agentActivityError(turnCtx, pubErr)
	}
	return result, nil
}

func (s *Service) saveTeamMember(ctx context.Context, memberID string, history *teamMemberLog, meta Meta) error {
	data, err := json.MarshalIndent(history, "", "  ")
	if err != nil {
		return err
	}
	// A canceled or timed-out turn is still stored.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.Settings.ChatSaveTimeout)
	defer cancel()
	if err := s.Store.Put(ctx, memberID, data, meta); err != nil {
		return fmt.Errorf("writing member history %q: %w", memberID, err)
	}
	return nil
}

const (
	teamSendTool = "send_message"
	teamPullTool = "pull_messages"
)

func hasTool(tools []string, name string) bool {
	for _, ref := range tools {
		if tool, err := parseConfiguredTool(ref); err == nil && tool.name == name {
			return true
		}
	}
	return false
}

// turnMessage is the part of a stored message the harness inspects after a turn.
type turnMessage struct {
	Role       string     `json:"role"`
	Content    *string    `json:"content"`
	ToolCallID string     `json:"tool_call_id"`
	ToolCalls  []toolCall `json:"tool_calls"`
}

func isSendTool(alias string) bool {
	return alias == teamSendTool || strings.HasSuffix(alias, "__"+teamSendTool)
}

// lastAssistantText returns the last non-empty text the model wrote in a turn.
func lastAssistantText(messages []json.RawMessage) string {
	for i := len(messages) - 1; i >= 0; i-- {
		var m turnMessage
		if json.Unmarshal(messages[i], &m) == nil && m.Role == roleAssistant && m.Content != nil && strings.TrimSpace(*m.Content) != "" {
			return *m.Content
		}
	}
	return ""
}

// sentMessage reports whether a send_message call of the turn succeeded.
func sentMessage(messages []json.RawMessage) bool {
	sends := map[string]bool{}
	for _, raw := range messages {
		var m turnMessage
		if json.Unmarshal(raw, &m) != nil {
			continue
		}
		for _, tc := range m.ToolCalls {
			if isSendTool(tc.Function.Name) {
				sends[tc.ID] = true
			}
		}
		if m.Role == roleTool && sends[m.ToolCallID] && (m.Content == nil || !strings.HasPrefix(*m.Content, "Error:")) {
			return true
		}
	}
	return false
}

// sendFinalAnswer sends a member's final answer as its reply when the member did not send
// a message itself: on the channel of the most recently delivered message, through the
// send_message tool of the gateway, as a tool call of the model would.
func (s *Service) sendFinalAnswer(ctx context.Context, req *TeamTurnRequest, def *Definition, delivered []unreadTeamMessage, turn []json.RawMessage, answer string, log *slog.Logger) error {
	if strings.TrimSpace(answer) == "" || sentMessage(turn) {
		return nil
	}
	channel := ""
	for i := len(delivered) - 1; i >= 0 && channel == ""; i-- {
		if delivered[i].from != teamWorkflowMember {
			channel = delivered[i].channel
		}
	}
	if channel == "" {
		return nil
	}
	toolRef := ""
	for _, ref := range def.Tools {
		if tool, err := parseConfiguredTool(ref); err == nil && tool.name == teamSendTool {
			toolRef = ref
			break
		}
	}
	if toolRef == "" {
		return fmt.Errorf("member %q ended its turn without sending a message, and its final answer cannot be sent as its reply: agent %s has no tool %s", req.Member, req.Agent, teamSendTool)
	}
	eventCtx, event, eventTrace := eventSpan(ctx, &RunEvent{Kind: kindToolCall, Started: time.Now().UTC()}, "agent.tool_call",
		attribute.String("gen_ai.tool.name", toolRef), attribute.Bool("factory.team_auto_reply", true))
	fail := func(err error) error {
		finishEventSpan(&event, eventTrace, statusFailed, categorizedError{categoryMCPGateway, err.Error()})
		return err
	}
	_, routes, err := s.discoverTools(eventCtx, []string{toolRef})
	if err != nil {
		return fail(err)
	}
	defer closeToolRoutes(routes, log)
	if len(routes) == 0 {
		return fail(fmt.Errorf("member %q ended its turn without sending a message, and its final answer cannot be sent as its reply: tool %s is not available", req.Member, toolRef))
	}
	args, err := json.Marshal(map[string]string{"team": req.Team, "member": req.Member, "channel": channel, "text": answer})
	if err != nil {
		return fail(err)
	}
	for _, route := range routes {
		text, isError, err := route.client.callTool(eventCtx, route.name, args)
		if err != nil {
			return fail(fmt.Errorf("sending the final answer of member %q as its reply: %w", req.Member, err))
		}
		if isError {
			return fail(fmt.Errorf("sending the final answer of member %q as its reply: %s", req.Member, text))
		}
	}
	finishEventSpan(&event, eventTrace, statusCompleted, nil)
	log.Info("final answer sent as the member's reply", "channel", channel)
	return nil
}

// turnStoppedError reports a turn the harness ended because the member kept sending
// messages on a channel it had already used in the turn.
type turnStoppedError struct{ text string }

func (e turnStoppedError) Error() string { return e.text }

// teamTurnTools is the harness's control over the tool calls of one team turn.
type teamTurnTools struct {
	sent              map[string]bool // channels the member sent a message on in this turn
	team, member      string
	refused           int
	refusedSendsLimit int
}

type teamTurnToolsKey struct{}

func withTeamTurnTools(ctx context.Context, team, member string, refusedSendsLimit int) context.Context {
	return context.WithValue(ctx, teamTurnToolsKey{}, &teamTurnTools{team: team, member: member, sent: map[string]bool{}, refusedSendsLimit: refusedSendsLimit})
}

// teamTurnStopped returns the error that ends a team turn early; nil outside a team turn.
func teamTurnStopped(ctx context.Context) error {
	if t, ok := ctx.Value(teamTurnToolsKey{}).(*teamTurnTools); ok && t.refused >= t.refusedSendsLimit {
		return turnStoppedError{fmt.Sprintf("member %q sent %d more messages on channels it had already used in this turn", t.member, t.refused)}
	}
	return nil
}

// runTurnTool is runTool for a turn. In a team turn the harness, which knows who is
// running, sets the identity arguments of the team and session file tools whatever the
// model passed, and forwards at most one send_message per channel.
func (s *Service) runTurnTool(ctx context.Context, routes map[string]toolRoute, tc toolCall) (text string, failed bool, err error) {
	t, ok := ctx.Value(teamTurnToolsKey{}).(*teamTurnTools)
	route, known := routes[tc.Function.Name]
	if !ok || !known {
		return s.runTool(ctx, routes, tc)
	}
	var identity map[string]string
	switch route.name {
	case "list_channels", teamSendTool, teamPullTool, "finish_team":
		identity = map[string]string{"team": t.team, "member": t.member}
	case "list_session_files", "read_session_file", "search_session_files", "write_session_file":
		identity = map[string]string{"session": t.team}
	default:
		return s.runTool(ctx, routes, tc)
	}
	args := map[string]any{}
	if strings.TrimSpace(tc.Function.Arguments) != "" {
		if parseErr := json.Unmarshal([]byte(tc.Function.Arguments), &args); parseErr != nil || args == nil {
			return s.runTool(ctx, routes, tc) // reports the invalid arguments to the model
		}
	}
	for k, v := range identity {
		args[k] = v
	}
	channel := ""
	if route.name == teamSendTool {
		channel, _ = args["channel"].(string)
		if t.sent[channel] {
			t.refused++
			return fmt.Sprintf("Error: you already sent a message on channel %s in this turn. End your turn now by answering without a tool call; you are woken when a reply arrives.", channel), true, nil
		}
	}
	data, err := json.Marshal(args)
	if err != nil {
		return "", false, err
	}
	// The stored tool call stays as the model wrote it; only the forwarded copy changes.
	tc.Function.Arguments = string(data)
	text, failed, err = s.runTool(ctx, routes, tc)
	if route.name == teamSendTool && err == nil && !failed {
		t.sent[channel] = true
	}
	return text, failed, err
}
