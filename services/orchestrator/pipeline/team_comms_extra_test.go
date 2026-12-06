package pipeline

import "testing"

func TestOperationalLimitsYAMLAndTeamChannelHelpers(t *testing.T) {
	t.Parallel()
	valid := `
default_max_turns: 10
max_depth: 5
default_max_rejections: 2
default_turn_timeout: 60
max_nudges: 3
default_capacity: 4
default_input_timeout: 300
default_command_timeout: 30
max_command_timeout: 120
max_group_label: 32
default_step_timeout: 600
activity_timeout: 60
activity_max_attempts: 3
activity_timeout_buffer: 60
heartbeat_timeout: 30
team_turn_max_attempts: 1
`
	limits, err := ParseOperationalLimitsYAML([]byte(valid))
	if err != nil || limits.MaxTurns != 10 {
		t.Fatalf("ParseOperationalLimitsYAML=%+v err=%v", limits, err)
	}
	if _, err := ParseOperationalLimitsYAML([]byte("default_max_turns: 0\n")); err == nil {
		t.Fatal("expected error for incomplete YAML")
	}
	if _, err := ParseOperationalLimitsYAML([]byte(valid + "\n---\n")); err == nil {
		t.Fatal("expected multi-document error")
	}

	chBoth := &TeamChannel{ID: "dev", Members: []string{"alice", "bob"}}
	if got := ChannelDirection(chBoth, "alice"); got != "both" {
		t.Fatalf("ChannelDirection both=%q", got)
	}
	chSend := &TeamChannel{ID: "one", Members: []string{"alice", "bob"}, Senders: []string{"alice"}}
	if got := ChannelDirection(chSend, "bob"); got != "receive" {
		t.Fatalf("ChannelDirection receive=%q", got)
	}
	if got := ChannelDirection(chSend, "alice"); got != "send" {
		t.Fatalf("ChannelDirection send=%q", got)
	}
	formatted := FormatMemberChannels([]TeamChannel{*chBoth, *chSend}, "alice")
	if len(formatted) != 2 {
		t.Fatalf("FormatMemberChannels=%v", formatted)
	}
}
