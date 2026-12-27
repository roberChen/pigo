package btw

// This file implements the /btw side-thread replay regression for the compaction
// continuity spec: replaySideHistory skips a carry-forward anchor because the
// original request is already part of the copied background.

import (
	"bytes"
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
)

func TestReplaySideHistorySkipsCarryForwardAnchor(t *testing.T) {
	side := &agentcore.AgentContext{Messages: agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Origin: agentcore.UserMessageOriginCompactionCarryForward,
			Content: agentcore.ContentList{agentcore.NewTextContent("ANCHORED_REQUEST")}},
		agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewTextContent("side answer")}},
	}}
	var out bytes.Buffer
	replaySideHistory(&out, side, 0)
	got := out.String()
	if strings.Contains(got, "ANCHORED_REQUEST") {
		t.Fatalf("carry-forward anchor replayed as a side-thread prompt:\n%s", got)
	}
	if !strings.Contains(got, "side answer") {
		t.Fatalf("assistant answer missing from side replay:\n%s", got)
	}
}
