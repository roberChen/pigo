package tui

// Tests for the operator-channel seam the remote TUI entry shares with the local
// one (channels.go, spec-host-standard-interface §7.2, TC-TUI-002, TC-TUI-008): a
// host adapter built with Prompter/Approver must reach the panels the model
// renders, and the model must read those panels from the same pair of channels.

import (
	"context"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
)

// TestOperatorChannelsFeedTheAskPanel drives an ask through the Prompter the
// remote adapter is built with and reads it back from the model's reader: that
// round trip is what puts a question panel on screen for a remote session.
func TestOperatorChannelsFeedTheAskPanel(t *testing.T) {
	channels := NewOperatorChannels()
	t.Setenv("PIGO_HOME", t.TempDir())
	m := NewModel(Options{}, &fakeHost{}, nil, channels.ask).withPermissionChannel(channels.perm)

	answered := make(chan error, 1)
	go func() {
		_, err := channels.Prompter().Ask(context.Background(), agentcore.AskRequest{
			Questions: []agentcore.AskQuestion{{Question: "which one?", Options: []string{"a", "b"}}},
		})
		answered <- err
	}()

	msg, ok := m.waitAsk()().(questionAskedMsg)
	if !ok {
		t.Fatal("waitAsk did not deliver the ask that Prompter.Ask sent")
	}
	if len(msg.questions) != 1 || msg.questions[0].Question != "which one?" {
		t.Fatalf("ask batch = %+v, want the question Prompter sent", msg.questions)
	}
	// Answer so the host-side call is not left parked on a discarded reply.
	msg.reply <- agentcore.AskResponse{Answers: []agentcore.AskAnswer{{Selected: []string{"a"}}}}
	select {
	case err := <-answered:
		if err != nil {
			t.Fatalf("Prompter.Ask: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Prompter.Ask never returned after the reply was sent")
	}
}

// TestOperatorChannelsFeedThePermissionPanel is the same contract for the
// permission gate: the Approver resolves from the answer the panel sends, and
// denies when the reply never comes (fail closed, permission.go).
func TestOperatorChannelsFeedThePermissionPanel(t *testing.T) {
	channels := NewOperatorChannels()
	t.Setenv("PIGO_HOME", t.TempDir())
	m := NewModel(Options{}, &fakeHost{}, nil, channels.ask).withPermissionChannel(channels.perm)

	decided := make(chan agenthost.PermissionDecision, 1)
	go func() {
		decision, err := channels.Approver().ApproveTool(context.Background(), agenthost.PermissionRequest{
			ToolName: "bash",
		})
		if err != nil {
			decision = agenthost.PermissionDecision{}
		}
		decided <- decision
	}()

	msg, ok := m.waitAsk()().(permissionAskedMsg)
	if !ok {
		t.Fatal("waitAsk did not deliver the permission request Approver sent")
	}
	if msg.req.ToolName != "bash" {
		t.Fatalf("permission request = %+v, want the bash call", msg.req)
	}
	msg.reply <- agenthost.PermissionDecision{Allow: true}
	select {
	case got := <-decided:
		if !got.Allow {
			t.Errorf("decision = %+v, want allow", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ApproveTool never returned after the reply was sent")
	}
}

// TestOperatorChannelsNilIsSafe: RunWithHost accepts nil channels (tests only),
// and a nil receiver must not panic while the adapter is being built.
func TestOperatorChannelsNilIsSafe(t *testing.T) {
	var c *OperatorChannels
	if c.Prompter() != nil {
		t.Error("nil OperatorChannels returned a Prompter")
	}
	if c.Approver() != nil {
		t.Error("nil OperatorChannels returned an Approver")
	}
}
