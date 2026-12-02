package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"go.yaml.in/yaml/v3"
)

const (
	// HumanMember is the reserved team member name representing a human participant.
	HumanMember = "human"
	// TeamMessageSignal wakes a waiting Team workflow immediately when a team message is posted.
	TeamMessageSignal = "team-message"
	// ShutdownSignal requests a cooperative or forced stop of a running pipeline, step, or team.
	ShutdownSignal = "shutdown"
	// ShutdownCooperative requests a clean stop after in-flight turns finish.
	ShutdownCooperative = "cooperative"
	// ShutdownForced cancels running work immediately without running downstream steps.
	ShutdownForced = "forced"
)

// ShutdownRequest is sent on ShutdownSignal to stop a run, step, or team.
type ShutdownRequest struct {
	Step        string `json:"step,omitempty"`
	Mode        string `json:"mode"`
	RequestedBy string `json:"requested_by,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

// ChannelSpec configures one channel on a team step. It accepts either the legacy 2/3-element
// string array (["lead", "coder"] or ["lead", "docs", "one-way"]) or a structured object
// ({id, members, senders}) for group and restricted channels.
type ChannelSpec struct {
	ID       string `yaml:"id,omitempty" json:"id,omitempty"`
	tupleTag string
	Members  []string `yaml:"members" json:"members"`
	Senders  []string `yaml:"senders,omitempty" json:"senders,omitempty"`
}

// isLegacyTuple reports whether c should serialize as the legacy ["a", "b"] / ["a", "b", "one-way"]
// form so existing workflow snapshots keep byte-for-byte stable JSON hashes.
func (c *ChannelSpec) isLegacyTuple() bool {
	if c.ID != "" || c.tupleTag != "" || len(c.Members) != 2 {
		return false
	}
	if len(c.Senders) == 0 {
		return true
	}
	return len(c.Senders) == 1 && c.Senders[0] == c.Members[0]
}

// UnmarshalJSON decodes either a legacy string tuple or a ChannelSpec object.
func (c *ChannelSpec) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if strings.HasPrefix(trimmed, "[") {
		var pair []string
		if err := json.Unmarshal(data, &pair); err != nil {
			return err
		}
		*c = ChannelSpecFromTuple(pair)
		return nil
	}
	type rawSpec struct {
		ID      string   `json:"id,omitempty"`
		Members []string `json:"members"`
		Senders []string `json:"senders,omitempty"`
	}
	var raw rawSpec
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*c = ChannelSpec{ID: raw.ID, Members: raw.Members, Senders: raw.Senders}
	return nil
}

// MarshalJSON encodes legacy pairwise unnamed channels as string arrays and structured channels as objects.
//
//nolint:gocritic // hugeParam: value receiver required for encoding/json value marshaling of Step.Channels elements.
func (c ChannelSpec) MarshalJSON() ([]byte, error) {
	if c.isLegacyTuple() {
		if len(c.Senders) == 1 {
			return json.Marshal([]string{c.Members[0], c.Members[1], OneWay})
		}
		return json.Marshal(c.Members)
	}
	type rawSpec struct {
		ID      string   `json:"id,omitempty"`
		Members []string `json:"members"`
		Senders []string `json:"senders,omitempty"`
	}
	return json.Marshal(rawSpec{ID: c.ID, Members: c.Members, Senders: c.Senders})
}

// UnmarshalYAML decodes either a legacy YAML sequence or a ChannelSpec mapping.
func (c *ChannelSpec) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind == yaml.SequenceNode {
		var pair []string
		if err := value.Decode(&pair); err != nil {
			return err
		}
		*c = ChannelSpecFromTuple(pair)
		return nil
	}
	type rawSpec struct {
		ID      string   `yaml:"id,omitempty"`
		Members []string `yaml:"members"`
		Senders []string `yaml:"senders,omitempty"`
	}
	var raw rawSpec
	if err := value.Decode(&raw); err != nil {
		return err
	}
	*c = ChannelSpec{ID: raw.ID, Members: raw.Members, Senders: raw.Senders}
	return nil
}

// MarshalYAML encodes legacy pairwise unnamed channels as YAML sequences and structured channels as mappings.
//
//nolint:gocritic // hugeParam: value receiver required for yaml.v3 value marshaling of Step.Channels elements.
func (c ChannelSpec) MarshalYAML() (any, error) {
	if c.isLegacyTuple() {
		if len(c.Senders) == 1 {
			return []string{c.Members[0], c.Members[1], OneWay}, nil
		}
		return c.Members, nil
	}
	type rawSpec struct {
		ID      string   `yaml:"id,omitempty"`
		Members []string `yaml:"members"`
		Senders []string `yaml:"senders,omitempty"`
	}
	return rawSpec{ID: c.ID, Members: c.Members, Senders: c.Senders}, nil
}

// ChannelSpecFromTuple converts a legacy 2- or 3-element channel tuple into a ChannelSpec.
func ChannelSpecFromTuple(pair []string) ChannelSpec {
	if len(pair) < 2 {
		return ChannelSpec{Members: append([]string(nil), pair...)}
	}
	if len(pair) > 3 {
		return ChannelSpec{Members: append([]string(nil), pair...)}
	}
	spec := ChannelSpec{Members: []string{pair[0], pair[1]}}
	if len(pair) == 3 {
		if pair[2] == OneWay {
			spec.Senders = []string{pair[0]}
		} else {
			spec.tupleTag = pair[2]
		}
	}
	return spec
}

// TeamCommsMessage is one message published to a team channel via JetStream (or MemComms).
type TeamCommsMessage struct {
	Channel  string   `json:"channel"`
	From     string   `json:"from"`
	Text     string   `json:"text"`
	Sent     string   `json:"sent"`
	Mentions []string `json:"mentions,omitempty"`
	Seq      uint64   `json:"seq"`
}

// TeamTurnMessage is an auto-delivered message carried inside TeamTurnRequest for agents
// that do not manage their own pulls via pull_messages.
type TeamTurnMessage struct {
	Channel string `json:"channel"`
	From    string `json:"from"`
	Text    string `json:"text"`
	Sent    string `json:"sent"`
	Seq     uint64 `json:"seq"`
}

// TeamChannelSummary describes pending unread activity on one channel for a wake/turn notification.
type TeamChannelSummary struct {
	Channel   string   `json:"channel"`
	Members   []string `json:"members"`
	Senders   []string `json:"senders,omitempty"`
	LatestSeq uint64   `json:"latest_seq"`
	Unread    int      `json:"unread"`
	CanSend   bool     `json:"can_send"`
}

// ChannelStatus describes one channel from a specific member's point of view.
type ChannelStatus struct {
	ID          string   `json:"id"`
	With        string   `json:"with,omitempty"`
	Description string   `json:"description,omitempty"`
	Direction   string   `json:"direction"`
	Members     []string `json:"members"`
	Senders     []string `json:"senders,omitempty"`
	LatestSeq   uint64   `json:"latest_seq,omitempty"`
	PulledSeq   uint64   `json:"pulled_seq,omitempty"`
	NotifiedSeq uint64   `json:"notified_seq,omitempty"`
	NumPending  uint64   `json:"num_pending,omitempty"`
	Unread      int      `json:"unread"`
	CanSend     bool     `json:"can_send"`
}

// TeamComms abstracts pub/sub messaging and per-member pull/notification cursors for teams.
type TeamComms interface {
	EnsureTeam(ctx context.Context, traceID, team string, channels []TeamChannel) error
	Publish(ctx context.Context, traceID, team, channel, from, text string, repeat bool, afterSeq uint64) (TeamCommsMessage, error)
	ChannelPending(ctx context.Context, traceID, team, member string, channels []TeamChannel) ([]TeamChannelSummary, error)
	Pull(ctx context.Context, traceID, team, member, channel string, limit int) ([]TeamCommsMessage, int, error)
	Ack(ctx context.Context, traceID, team, member, channel string, seq uint64) (uint64, error)
	MarkNotified(ctx context.Context, traceID, team, member string, seqs map[string]uint64) error
	NotifiedSeqs(ctx context.Context, traceID, team, member string) (map[string]uint64, error)
	ListMessages(ctx context.Context, traceID, team, channel string, afterSeq uint64, limit int) ([]TeamCommsMessage, uint64, error)
	ConsumerCursor(ctx context.Context, traceID, team, member, channel string) (pulledSeq, numPending uint64, err error)
}

// ExtractMentions finds @member tokens in text matching known channel members (excluding sender).
func ExtractMentions(text string, members []string, sender string) []string {
	if text == "" || len(members) == 0 {
		return nil
	}
	var out []string
	seen := map[string]bool{}
	for _, m := range members {
		if m == sender || m == "" || seen[m] {
			continue
		}
		if strings.Contains(text, "@"+m) {
			seen[m] = true
			out = append(out, m)
		}
	}
	sort.Strings(out)
	return out
}

// MemComms is an in-memory TeamComms implementation with JetStream-equivalent stream sequences,
// per-member durable pull cursors, and separate notification markers for tests.
type MemComms struct {
	streams  map[string][]TeamCommsMessage           // "<team>/<channel>" -> ordered messages
	pulled   map[string]map[string]map[string]uint64 // team -> member -> channel -> seq
	notified map[string]map[string]map[string]uint64 // team -> member -> channel -> seq
	nextSeq  uint64
	mu       sync.Mutex
}

// NewMemComms initializes an in-memory TeamComms backend for unit tests.
func NewMemComms() *MemComms {
	return &MemComms{
		streams:  map[string][]TeamCommsMessage{},
		pulled:   map[string]map[string]map[string]uint64{},
		notified: map[string]map[string]map[string]uint64{},
	}
}

// EnsureTeam registers channels for a team (no-op for MemComms).
func (m *MemComms) EnsureTeam(_ context.Context, _, _ string, _ []TeamChannel) error {
	return nil
}

// Publish appends a message onto a team channel stream.
func (m *MemComms) Publish(_ context.Context, _, team, channel, from, text string, repeat bool, afterSeq uint64) (TeamCommsMessage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := team + "/" + channel
	list := m.streams[key]
	if n := len(list); n > 0 && !repeat {
		last := list[n-1]
		if last.From == from && last.Text == text && last.Seq > afterSeq {
			return last, nil
		}
	}
	m.nextSeq++
	msg := TeamCommsMessage{
		Seq:     m.nextSeq,
		Channel: channel,
		From:    from,
		Text:    text,
		Sent:    time.Now().UTC().Format(sentLayout),
	}
	m.streams[key] = append(list, msg)
	return msg, nil
}

func (m *MemComms) cursorLocked(store map[string]map[string]map[string]uint64, team, member, channel string) uint64 {
	if t := store[team]; t != nil {
		if mem := t[member]; mem != nil {
			return mem[channel]
		}
	}
	return 0
}

func (m *MemComms) setCursorLocked(store map[string]map[string]map[string]uint64, team, member, channel string, seq uint64) {
	t := store[team]
	if t == nil {
		t = map[string]map[string]uint64{}
		store[team] = t
	}
	mem := t[member]
	if mem == nil {
		mem = map[string]uint64{}
		t[member] = mem
	}
	if seq > mem[channel] {
		mem[channel] = seq
	}
}

// ChannelPending summarizes pending unpulled messages per channel for a member.
func (m *MemComms) ChannelPending(_ context.Context, _, team, member string, channels []TeamChannel) ([]TeamChannelSummary, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var summaries []TeamChannelSummary
	for _, c := range channels {
		if !contains(c.Members, member) {
			continue
		}
		pulled := m.cursorLocked(m.pulled, team, member, c.ID)
		msgs := m.streams[team+"/"+c.ID]
		unread := 0
		var latest uint64
		senderSet := map[string]bool{}
		var senders []string
		for _, msg := range msgs {
			if msg.Seq > pulled && msg.From != member {
				unread++
				if msg.Seq > latest {
					latest = msg.Seq
				}
				if !senderSet[msg.From] {
					senderSet[msg.From] = true
					senders = append(senders, msg.From)
				}
			}
		}
		if unread > 0 {
			summaries = append(summaries, TeamChannelSummary{
				Channel:   c.ID,
				Members:   append([]string(nil), c.Members...),
				CanSend:   c.sends(member),
				Unread:    unread,
				LatestSeq: latest,
				Senders:   senders,
			})
		}
	}
	return summaries, nil
}

// Pull retrieves and advances member's pull cursor on a channel.
func (m *MemComms) Pull(_ context.Context, _, team, member, channel string, limit int) ([]TeamCommsMessage, int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	pulled := m.cursorLocked(m.pulled, team, member, channel)
	msgs := m.streams[team+"/"+channel]
	out := make([]TeamCommsMessage, 0, len(msgs))
	newCursor := pulled
	remaining := 0
	for _, msg := range msgs {
		if msg.Seq <= pulled {
			continue
		}
		if msg.From == member {
			if len(out) == 0 || (limit > 0 && len(out) < limit) {
				if msg.Seq > newCursor {
					newCursor = msg.Seq
				}
			}
			continue
		}
		if limit > 0 && len(out) >= limit {
			remaining++
			continue
		}
		out = append(out, msg)
		if msg.Seq > newCursor {
			newCursor = msg.Seq
		}
	}
	if newCursor > pulled {
		m.setCursorLocked(m.pulled, team, member, channel, newCursor)
	}
	return out, remaining, nil
}

// Ack advances both pulled and notified cursors for member on channel.
func (m *MemComms) Ack(_ context.Context, _, team, member, channel string, seq uint64) (uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	msgs := m.streams[team+"/"+channel]
	target := seq
	if target == 0 && len(msgs) > 0 {
		target = msgs[len(msgs)-1].Seq
	}
	m.setCursorLocked(m.pulled, team, member, channel, target)
	m.setCursorLocked(m.notified, team, member, channel, target)
	return m.cursorLocked(m.pulled, team, member, channel), nil
}

// MarkNotified records the highest notified stream sequence per channel without acknowledging messages.
func (m *MemComms) MarkNotified(_ context.Context, _, team, member string, seqs map[string]uint64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for ch, seq := range seqs {
		m.setCursorLocked(m.notified, team, member, ch, seq)
	}
	return nil
}

// NotifiedSeqs returns stored notified sequence markers for a member.
func (m *MemComms) NotifiedSeqs(_ context.Context, _, team, member string) (map[string]uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]uint64{}
	if t := m.notified[team]; t != nil {
		for k, v := range t[member] {
			out[k] = v
		}
	}
	return out, nil
}

// ListMessages lists ordered messages on a channel after afterSeq.
func (m *MemComms) ListMessages(_ context.Context, _, team, channel string, afterSeq uint64, limit int) ([]TeamCommsMessage, uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	msgs := m.streams[team+"/"+channel]
	var out []TeamCommsMessage
	var latest uint64
	for _, msg := range msgs {
		if msg.Seq > latest {
			latest = msg.Seq
		}
		if msg.Seq > afterSeq {
			if limit <= 0 || len(out) < limit {
				out = append(out, msg)
			}
		}
	}
	return out, latest, nil
}

// ConsumerCursor reports a member's pulled sequence and pending message count on a channel.
func (m *MemComms) ConsumerCursor(_ context.Context, _, team, member, channel string) (pulledSeq, numPending uint64, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	pulled := m.cursorLocked(m.pulled, team, member, channel)
	var pending uint64
	for _, msg := range m.streams[team+"/"+channel] {
		if msg.Seq > pulled && msg.From != member {
			pending++
		}
	}
	return pulled, pending, nil
}

// TupleTag returns an invalid legacy tuple modifier if present (for validation errors).
func (c *ChannelSpec) TupleTag() string { return c.tupleTag }

// ChannelDirection returns "both", "send", or "receive" for member on channel.
func ChannelDirection(c *TeamChannel, member string) string {
	send := c.sends(member)
	othersSend := false
	for _, m := range c.Members {
		if m != member && c.sends(m) {
			othersSend = true
			break
		}
	}
	switch {
	case send && othersSend:
		return "both"
	case send:
		return "send"
	default:
		return "receive"
	}
}

// FormatMemberChannels formats the available channel IDs of a member for error reporting.
func FormatMemberChannels(channels []TeamChannel, member string) []string {
	var ids []string
	for _, c := range channels {
		if contains(c.Members, member) {
			ids = append(ids, fmt.Sprintf("%q", c.ID))
		}
	}
	return ids
}
