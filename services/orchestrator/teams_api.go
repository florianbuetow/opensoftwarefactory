package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
)

import "opensoftwarefactory/orchestrator/pipeline"

func (s *server) teamComms() (pipeline.TeamComms, error) {
	if s.comms == nil {
		return nil, errors.New("team comms is not configured")
	}
	return s.comms, nil
}

func (s *server) readTeamManifest(ctx context.Context, team string) (pipeline.TeamManifest, error) {
	if !strings.HasPrefix(team, "teams/") || !pipeline.ValidID(team) {
		return pipeline.TeamManifest{}, errors.New("invalid team path")
	}
	data, err := s.blobs.Get(ctx, team+"/team.json")
	if errors.Is(err, pipeline.ErrNotFound) {
		return pipeline.TeamManifest{}, fmt.Errorf("team %q does not exist: %w", team, pipeline.ErrNotFound)
	}
	if err != nil {
		return pipeline.TeamManifest{}, err
	}
	var manifest pipeline.TeamManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return pipeline.TeamManifest{}, fmt.Errorf("invalid team manifest %q: %w", team, err)
	}
	return manifest, nil
}

func (s *server) teamIsFinished(ctx context.Context, team string) (bool, error) {
	_, err := s.blobs.Get(ctx, team+"/finished.json")
	if errors.Is(err, pipeline.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func teamHasMember(manifest *pipeline.TeamManifest, member string) bool {
	for _, m := range manifest.Members {
		if m.Name == member {
			return true
		}
	}
	return false
}

func findMemberChannel(manifest *pipeline.TeamManifest, member, channelID string) (pipeline.TeamChannel, error) {
	var own []pipeline.TeamChannel
	for _, ch := range manifest.Channels {
		for _, m := range ch.Members {
			if m == member {
				own = append(own, ch)
				if ch.ID == channelID {
					return ch, nil
				}
				break
			}
		}
	}
	return pipeline.TeamChannel{}, fmt.Errorf("%q is not a channel of %q: use one of %v", channelID, member, pipeline.FormatMemberChannels(own, member))
}

func findTeamChannel(manifest *pipeline.TeamManifest, channelID string) (pipeline.TeamChannel, bool) {
	for _, ch := range manifest.Channels {
		if ch.ID == channelID {
			return ch, true
		}
	}
	return pipeline.TeamChannel{}, false
}

func channelCanSend(ch *pipeline.TeamChannel, member string) bool {
	hasMember := false
	for _, m := range ch.Members {
		if m == member {
			hasMember = true
			break
		}
	}
	if !hasMember {
		return false
	}
	if len(ch.Senders) > 0 {
		for _, s := range ch.Senders {
			if s == member {
				return true
			}
		}
		return false
	}
	return ch.From == "" || ch.From == member
}

func (s *server) buildMemberChannels(ctx context.Context, comms pipeline.TeamComms, manifest *pipeline.TeamManifest, team, member string) ([]pipeline.ChannelStatus, error) {
	descriptions := make(map[string]string, len(manifest.Members))
	for _, m := range manifest.Members {
		descriptions[m.Name] = m.Description
	}
	descriptions[pipeline.WorkflowSender] = "The workflow that runs this team."
	var own []pipeline.TeamChannel
	for _, ch := range manifest.Channels {
		for _, m := range ch.Members {
			if m == member {
				own = append(own, ch)
				break
			}
		}
	}
	pending, err := comms.ChannelPending(ctx, manifest.TraceID, team, member, own)
	if err != nil {
		return nil, err
	}
	pendingMap := make(map[string]pipeline.TeamChannelSummary, len(pending))
	for _, p := range pending {
		pendingMap[p.Channel] = p
	}
	notified, err := comms.NotifiedSeqs(ctx, manifest.TraceID, team, member)
	if err != nil {
		return nil, err
	}
	out := make([]pipeline.ChannelStatus, 0, len(own))
	for _, ch := range own {
		pulled, numPending, _ := comms.ConsumerCursor(ctx, manifest.TraceID, team, member, ch.ID)
		with := ""
		desc := ""
		if len(ch.Members) == 2 {
			for _, m := range ch.Members {
				if m != member {
					with = m
					desc = descriptions[m]
					break
				}
			}
		}
		sum := pendingMap[ch.ID]
		out = append(out, pipeline.ChannelStatus{
			ID:          ch.ID,
			Members:     ch.Members,
			With:        with,
			Description: desc,
			Senders:     ch.Senders,
			Unread:      sum.Unread,
			Direction:   pipeline.ChannelDirection(&ch, member),
			CanSend:     channelCanSend(&ch, member),
			LatestSeq:   sum.LatestSeq,
			PulledSeq:   pulled,
			NotifiedSeq: notified[ch.ID],
			NumPending:  numPending,
		})
	}
	return out, nil
}

// getInternalTeamChannels handles GET /internal/teams/channels?team=...&member=... for tool-gateway.
func (s *server) getInternalTeamChannels(w http.ResponseWriter, r *http.Request) {
	team := r.URL.Query().Get("team")
	member := r.URL.Query().Get("member")
	manifest, err := s.readTeamManifest(r.Context(), team)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, pipeline.ErrNotFound) {
			status = http.StatusNotFound
		}
		s.fail(w, status, err)
		return
	}
	if member == "" || !teamHasMember(&manifest, member) {
		s.fail(w, http.StatusUnprocessableEntity, fmt.Errorf("%q is not a member of team %q", member, team))
		return
	}
	comms, err := s.teamComms()
	if err != nil {
		s.fail(w, http.StatusServiceUnavailable, err)
		return
	}
	channels, err := s.buildMemberChannels(r.Context(), comms, &manifest, team, member)
	if err != nil {
		s.fail(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"team": team, "member": member, "channels": channels})
}

type pullTeamRequest struct {
	Team    string `json:"team"`
	Member  string `json:"member"`
	Channel string `json:"channel"`
	Limit   int    `json:"limit"`
}

// postInternalTeamPull handles POST /internal/teams/pull for tool-gateway's pull_messages tool.
func (s *server) postInternalTeamPull(w http.ResponseWriter, r *http.Request) {
	var req pullTeamRequest
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, s.maxBodyBytes))
	d.DisallowUnknownFields()
	if err := d.Decode(&req); err != nil {
		s.fail(w, http.StatusBadRequest, err)
		return
	}
	manifest, err := s.readTeamManifest(r.Context(), req.Team)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, pipeline.ErrNotFound) {
			status = http.StatusNotFound
		}
		s.fail(w, status, err)
		return
	}
	if !teamHasMember(&manifest, req.Member) {
		s.fail(w, http.StatusUnprocessableEntity, fmt.Errorf("%q is not a member of team %q", req.Member, req.Team))
		return
	}
	if _, chErr := findMemberChannel(&manifest, req.Member, req.Channel); chErr != nil {
		s.fail(w, http.StatusUnprocessableEntity, chErr)
		return
	}
	limit := req.Limit
	if limit == 0 {
		limit = s.commsConfig.DefaultPullLimit
	}
	if limit < 1 || limit > s.commsConfig.MaxPullLimit {
		s.fail(w, http.StatusBadRequest, fmt.Errorf("limit must be between 1 and %d", s.commsConfig.MaxPullLimit))
		return
	}
	comms, err := s.teamComms()
	if err != nil {
		s.fail(w, http.StatusServiceUnavailable, err)
		return
	}
	msgs, remaining, err := comms.Pull(r.Context(), manifest.TraceID, req.Team, req.Member, req.Channel, limit)
	if err != nil {
		s.fail(w, http.StatusBadGateway, err)
		return
	}
	if msgs == nil {
		msgs = []pipeline.TeamCommsMessage{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"channel": req.Channel, "messages": msgs, "remaining": remaining})
}

// getTeamChannels handles GET /api/teams/channels?team=... for the UI and operators.
func (s *server) getTeamChannels(w http.ResponseWriter, r *http.Request) {
	team := r.URL.Query().Get("team")
	member := r.URL.Query().Get("member")
	manifest, err := s.readTeamManifest(r.Context(), team)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, pipeline.ErrNotFound) {
			status = http.StatusNotFound
		}
		s.fail(w, status, err)
		return
	}
	comms, err := s.teamComms()
	if err != nil {
		s.fail(w, http.StatusServiceUnavailable, err)
		return
	}
	if member != "" {
		if !teamHasMember(&manifest, member) {
			s.fail(w, http.StatusUnprocessableEntity, fmt.Errorf("%q is not a member of team %q", member, team))
			return
		}
		channels, chErr := s.buildMemberChannels(r.Context(), comms, &manifest, team, member)
		if chErr != nil {
			s.fail(w, http.StatusBadGateway, chErr)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"team": team, "member": member, "channels": channels})
		return
	}

	finished, err := s.teamIsFinished(r.Context(), team)
	if err != nil {
		s.fail(w, http.StatusBadGateway, err)
		return
	}
	humanPending := map[string]int{}
	var humanOwn []pipeline.TeamChannel
	for _, ch := range manifest.Channels {
		for _, m := range ch.Members {
			if m == pipeline.HumanMember {
				humanOwn = append(humanOwn, ch)
				break
			}
		}
	}
	if len(humanOwn) > 0 {
		if summaries, pendErr := comms.ChannelPending(r.Context(), manifest.TraceID, team, pipeline.HumanMember, humanOwn); pendErr == nil {
			for _, sum := range summaries {
				humanPending[sum.Channel] = sum.Unread
			}
		}
	}
	views := make([]pipeline.ChannelStatus, 0, len(manifest.Channels))
	for _, ch := range manifest.Channels {
		_, latestSeq, _ := comms.ListMessages(r.Context(), manifest.TraceID, team, ch.ID, 0, 0)
		var pulled, numPending uint64
		hasHuman := false
		for _, m := range ch.Members {
			if m == pipeline.HumanMember {
				hasHuman = true
				pulled, numPending, _ = comms.ConsumerCursor(r.Context(), manifest.TraceID, team, pipeline.HumanMember, ch.ID)
				break
			}
		}
		if !hasHuman && len(ch.Members) > 0 {
			for _, m := range ch.Members {
				if m != pipeline.WorkflowSender {
					pulled, numPending, _ = comms.ConsumerCursor(r.Context(), manifest.TraceID, team, m, ch.ID)
					break
				}
			}
		}
		canSend := hasHuman && !finished && channelCanSend(&ch, pipeline.HumanMember)
		views = append(views, pipeline.ChannelStatus{
			ID:         ch.ID,
			Members:    ch.Members,
			Senders:    ch.Senders,
			Unread:     humanPending[ch.ID],
			CanSend:    canSend,
			LatestSeq:  latestSeq,
			PulledSeq:  pulled,
			NumPending: numPending,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"team":          team,
		"trace_id":      manifest.TraceID,
		"step_id":       manifest.StepID,
		"lead":          manifest.Lead,
		"human":         manifest.Human,
		"entry_channel": manifest.EntryChannel,
		"finished":      finished,
		"members":       manifest.Members,
		"channels":      views,
	})
}

// getTeamMessages handles GET /api/teams/messages?team=...&channel=...&after=...
func (s *server) getTeamMessages(w http.ResponseWriter, r *http.Request) {
	team := r.URL.Query().Get("team")
	channel := r.URL.Query().Get("channel")
	afterRaw := r.URL.Query().Get("after")
	var afterSeq uint64
	if afterRaw != "" {
		parsed, err := strconv.ParseUint(afterRaw, 10, 64)
		if err != nil {
			s.fail(w, http.StatusBadRequest, errors.New("after must be a non-negative integer"))
			return
		}
		afterSeq = parsed
	}
	manifest, err := s.readTeamManifest(r.Context(), team)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, pipeline.ErrNotFound) {
			status = http.StatusNotFound
		}
		s.fail(w, status, err)
		return
	}
	if _, ok := findTeamChannel(&manifest, channel); !ok {
		s.fail(w, http.StatusNotFound, fmt.Errorf("channel %q not found in team %q", channel, team))
		return
	}
	comms, err := s.teamComms()
	if err != nil {
		s.fail(w, http.StatusServiceUnavailable, err)
		return
	}
	msgs, latestSeq, err := comms.ListMessages(r.Context(), manifest.TraceID, team, channel, afterSeq, 0)
	if err != nil {
		s.fail(w, http.StatusBadGateway, err)
		return
	}
	if len(msgs) == 0 && afterSeq == 0 {
		// Finished teams archive their channel transcripts into Blobstore.
		if snapData, snapErr := s.blobs.Get(r.Context(), team+"/channels/"+channel+".json"); snapErr == nil {
			var snap struct {
				Messages []pipeline.TeamCommsMessage `json:"messages"`
			}
			if json.Unmarshal(snapData, &snap) == nil && len(snap.Messages) > 0 {
				msgs = snap.Messages
				latestSeq = msgs[len(msgs)-1].Seq
			}
		}
	}
	if msgs == nil {
		msgs = []pipeline.TeamCommsMessage{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"team": team, "channel": channel, "messages": msgs, "latest_seq": latestSeq})
}

type postTeamMessageBody struct {
	Team    string `json:"team"`
	Channel string `json:"channel"`
	From    string `json:"from"`
	Text    string `json:"text"`
}

// postTeamMessage handles POST /api/teams/messages for both UI human messages and tool-gateway send_message.
func (s *server) postTeamMessage(w http.ResponseWriter, r *http.Request) {
	var req postTeamMessageBody
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, s.maxBodyBytes))
	d.DisallowUnknownFields()
	if err := d.Decode(&req); err != nil {
		s.fail(w, http.StatusBadRequest, err)
		return
	}
	if strings.TrimSpace(req.From) == "" {
		req.From = pipeline.HumanMember
	}
	manifest, err := s.readTeamManifest(r.Context(), req.Team)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, pipeline.ErrNotFound) {
			status = http.StatusNotFound
		}
		s.fail(w, status, err)
		return
	}
	if finished, finErr := s.teamIsFinished(r.Context(), req.Team); finErr != nil {
		s.fail(w, http.StatusBadGateway, finErr)
		return
	} else if finished {
		s.fail(w, http.StatusConflict, fmt.Errorf("team %q is already finished", req.Team))
		return
	}
	if !teamHasMember(&manifest, req.From) {
		s.fail(w, http.StatusUnprocessableEntity, fmt.Errorf("%q is not a member of team %q", req.From, req.Team))
		return
	}
	ch, err := findMemberChannel(&manifest, req.From, req.Channel)
	if err != nil {
		s.fail(w, http.StatusUnprocessableEntity, err)
		return
	}
	if !channelCanSend(&ch, req.From) {
		s.fail(w, http.StatusUnprocessableEntity, fmt.Errorf("channel %q does not allow %q to send messages", req.Channel, req.From))
		return
	}
	if strings.TrimSpace(req.Text) == "" {
		s.fail(w, http.StatusBadRequest, errors.New("text is empty: pass the complete message as text"))
		return
	}
	if len(req.Text) > s.commsConfig.MaxMessageBytes {
		s.fail(w, http.StatusBadRequest, fmt.Errorf("text has %d characters, the limit is %d", len(req.Text), s.commsConfig.MaxMessageBytes))
		return
	}
	comms, err := s.teamComms()
	if err != nil {
		s.fail(w, http.StatusServiceUnavailable, err)
		return
	}
	msg, err := comms.Publish(r.Context(), manifest.TraceID, req.Team, req.Channel, req.From, req.Text, true, 0)
	if err != nil {
		s.fail(w, http.StatusBadGateway, err)
		return
	}
	s.wakeRunningTeam(r.Context(), req.Team)
	var recipients []string
	for _, m := range ch.Members {
		if m != req.From {
			recipients = append(recipients, m)
		}
	}
	to := ""
	if len(recipients) == 1 {
		to = recipients[0]
	} else if len(recipients) > 1 {
		to = strings.Join(recipients, ",")
	}
	writeJSON(w, http.StatusOK, map[string]any{"channel": req.Channel, "seq": msg.Seq, "to": to, "recipients": recipients, "sent": msg.Sent})
}

func (s *server) wakeRunningTeam(ctx context.Context, team string) {
	teams, err := s.runner.Teams(ctx)
	if err != nil {
		return
	}
	for i := range teams {
		t := &teams[i]
		if t.Team == team {
			if sigErr := s.runner.SignalTeamMessage(ctx, t.WorkflowID); sigErr != nil {
				s.logger.Warn("signaling team workflow failed", "team", team, "workflow_id", t.WorkflowID, "error", sigErr)
			}
			return
		}
	}
}

type teamAckBody struct {
	Team    string `json:"team"`
	Member  string `json:"member"`
	Channel string `json:"channel"`
	Seq     uint64 `json:"seq"`
}

// postTeamAck handles POST /api/teams/ack to acknowledge JetStream messages (used by Human › Chats).
func (s *server) postTeamAck(w http.ResponseWriter, r *http.Request) {
	var req teamAckBody
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, s.maxBodyBytes))
	d.DisallowUnknownFields()
	if err := d.Decode(&req); err != nil {
		s.fail(w, http.StatusBadRequest, err)
		return
	}
	if strings.TrimSpace(req.Member) == "" {
		req.Member = pipeline.HumanMember
	}
	manifest, err := s.readTeamManifest(r.Context(), req.Team)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, pipeline.ErrNotFound) {
			status = http.StatusNotFound
		}
		s.fail(w, status, err)
		return
	}
	if !teamHasMember(&manifest, req.Member) {
		s.fail(w, http.StatusUnprocessableEntity, fmt.Errorf("%q is not a member of team %q", req.Member, req.Team))
		return
	}
	if _, chErr := findMemberChannel(&manifest, req.Member, req.Channel); chErr != nil {
		s.fail(w, http.StatusUnprocessableEntity, chErr)
		return
	}
	comms, err := s.teamComms()
	if err != nil {
		s.fail(w, http.StatusServiceUnavailable, err)
		return
	}
	acked, err := comms.Ack(r.Context(), manifest.TraceID, req.Team, req.Member, req.Channel, req.Seq)
	if err != nil {
		s.fail(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"team": req.Team, "member": req.Member, "channel": req.Channel, "pulled_seq": acked})
}

type humanChatView struct {
	WorkflowID string                   `json:"workflow_id"`
	TraceID    string                   `json:"trace_id"`
	Workflow   string                   `json:"workflow"`
	Step       string                   `json:"step"`
	Team       string                   `json:"team"`
	Lead       string                   `json:"lead"`
	Channels   []pipeline.ChannelStatus `json:"channels"`
	Pass       int                      `json:"pass,omitempty"`
	Unread     int                      `json:"unread"`
	Human      bool                     `json:"human"`
}

// getChats handles GET /api/chats: active team conversations accessible to Human, with JetStream unread totals.
func (s *server) getChats(w http.ResponseWriter, r *http.Request) {
	teams, err := s.runner.Teams(r.Context())
	if err != nil {
		s.fail(w, http.StatusBadGateway, err)
		return
	}
	comms, err := s.teamComms()
	if err != nil {
		s.fail(w, http.StatusServiceUnavailable, err)
		return
	}
	chats := make([]humanChatView, 0, len(teams))
	unreadTotal := 0
	for i := range teams {
		t := &teams[i]
		manifest, manErr := s.readTeamManifest(r.Context(), t.Team)
		if manErr != nil {
			continue
		}
		if !manifest.Human {
			continue
		}
		channels, chErr := s.buildMemberChannels(r.Context(), comms, &manifest, t.Team, pipeline.HumanMember)
		if chErr != nil {
			s.fail(w, http.StatusBadGateway, chErr)
			return
		}
		teamUnread := 0
		for i := range channels {
			teamUnread += channels[i].Unread
		}
		unreadTotal += teamUnread
		chats = append(chats, humanChatView{
			WorkflowID: t.WorkflowID,
			TraceID:    t.TraceID,
			Workflow:   t.Workflow,
			Step:       t.Step,
			Team:       t.Team,
			Pass:       t.Pass,
			Lead:       manifest.Lead,
			Human:      manifest.Human,
			Unread:     teamUnread,
			Channels:   channels,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"unread_total": unreadTotal, "chats": chats})
}

type shutdownBody struct {
	Mode        string `json:"mode"`
	RequestedBy string `json:"requested_by"`
	Reason      string `json:"reason"`
}

func (s *server) shutdownRun(w http.ResponseWriter, r *http.Request) {
	s.handleShutdown(w, r, "")
}

func (s *server) shutdownStep(w http.ResponseWriter, r *http.Request) {
	step := strings.TrimSpace(r.PathValue("step"))
	if step == "" || !pipeline.ValidID(step) {
		s.fail(w, http.StatusBadRequest, errors.New("step id must be a valid identifier"))
		return
	}
	s.handleShutdown(w, r, step)
}

func (s *server) handleShutdown(w http.ResponseWriter, r *http.Request, step string) {
	trace := r.PathValue("trace")
	if !isTraceID(trace) {
		s.fail(w, http.StatusBadRequest, errors.New("trace id must be 32 lowercase hex characters"))
		return
	}
	var body shutdownBody
	if r.Body != nil {
		d := json.NewDecoder(http.MaxBytesReader(w, r.Body, s.maxBodyBytes))
		d.DisallowUnknownFields()
		if err := d.Decode(&body); err != nil && err.Error() != "EOF" {
			s.fail(w, http.StatusBadRequest, err)
			return
		}
	}
	mode := strings.TrimSpace(body.Mode)
	if mode == "" {
		mode = pipeline.ShutdownCooperative
	}
	if mode != pipeline.ShutdownCooperative && mode != pipeline.ShutdownForced {
		s.fail(w, http.StatusBadRequest, fmt.Errorf("mode must be %q or %q", pipeline.ShutdownCooperative, pipeline.ShutdownForced))
		return
	}
	requestedBy := strings.TrimSpace(body.RequestedBy)
	if requestedBy == "" {
		requestedBy = strings.TrimSpace(r.Header.Get("X-Creator"))
	}
	if requestedBy == "" {
		requestedBy = pipeline.HumanMember
	}
	req := pipeline.ShutdownRequest{
		Step:        step,
		Mode:        mode,
		RequestedBy: requestedBy,
		Reason:      strings.TrimSpace(body.Reason),
	}
	if mode == pipeline.ShutdownCooperative && s.blobs != nil {
		payload, err := json.MarshalIndent(req, "", "  ")
		if err != nil {
			s.fail(w, http.StatusInternalServerError, err)
			return
		}
		meta := pipeline.Meta{Creator: requestedBy, TraceID: trace}
		prefix := pipeline.RunPrefix(trace)
		if step == "" {
			if err := s.blobs.Put(r.Context(), pipeline.ArtifactID(prefix, "shutdown.json"), payload, meta); err != nil {
				s.fail(w, http.StatusBadGateway, err)
				return
			}
		} else {
			if err := s.blobs.Put(r.Context(), pipeline.ArtifactID(prefix, "steps/"+step+"/shutdown.json"), payload, meta); err != nil {
				s.fail(w, http.StatusBadGateway, err)
				return
			}
			if err := s.blobs.Put(r.Context(), pipeline.TeamPath(prefix, step)+"/shutdown.json", payload, meta); err != nil {
				s.fail(w, http.StatusBadGateway, err)
				return
			}
		}
	}
	if err := s.runner.SignalShutdown(r.Context(), trace, req); err != nil {
		if errors.Is(err, errRunNotFound) {
			s.fail(w, http.StatusNotFound, err)
			return
		}
		s.fail(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "trace_id": trace, "step": step, "mode": mode})
}
