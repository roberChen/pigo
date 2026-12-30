// This file implements the durable task anchor used after compaction: the
// classification of which user turns can anchor a compacted context, the deep
// copy that turns a real request into a carry-forward anchor, and the legacy
// fallback that derives an anchor from a previous checkpoint's verbatim ledger.
//
// The helpers live in agentcore so every layer that reads a message list — the
// compaction package, session resume, and the runtime rebuild path — shares one
// definition of "anchorable" instead of drifting apart.
package agentcore

import (
	"strings"
	"time"
)

// AnchorableUser reports whether m can serve as the durable task anchor. Only a
// real human user turn or an existing carry-forward qualifies: harness-injected
// synthetic turns (sub-agent reports, hook guidance, goal nudges) are not what
// the user asked for. A user message with no non-empty text or image block is
// not an anchor either.
func AnchorableUser(m Message) (UserMessage, bool) {
	u, ok := m.(UserMessage)
	if !ok {
		return UserMessage{}, false
	}
	if u.Origin != "" && u.Origin != UserMessageOriginCompactionCarryForward {
		return UserMessage{}, false
	}
	if !contentHasAnchorMaterial(u.Content) {
		return UserMessage{}, false
	}
	return u, true
}

// contentHasAnchorMaterial reports whether content carries at least one
// non-empty text block or image block.
func contentHasAnchorMaterial(content ContentList) bool {
	for _, c := range content {
		switch v := c.(type) {
		case TextContent:
			if strings.TrimSpace(v.Text) != "" {
				return true
			}
		case ImageContent:
			if v.Data != "" {
				return true
			}
		}
	}
	return false
}

// HasAnchorableUser reports whether msgs contains any anchorable user message.
func HasAnchorableUser(msgs []Message) bool {
	for _, m := range msgs {
		if _, ok := AnchorableUser(m); ok {
			return true
		}
	}
	return false
}

// LatestAnchorableUser returns the newest anchorable user message in msgs and
// its index, or ok=false when there is none.
func LatestAnchorableUser(msgs []Message) (UserMessage, int, bool) {
	for i := len(msgs) - 1; i >= 0; i-- {
		if u, ok := AnchorableUser(msgs[i]); ok {
			return u, i, true
		}
	}
	return UserMessage{}, -1, false
}

// CarryForwardUser deep-copies a user message into the durable anchor form. The
// copy shares no mutable slice with src (content list, tool-call argument bytes,
// or image data) and carries the carry-forward origin so it remains synthetic:
// it is not re-recorded in the verbatim instruction ledger or rendered as a new
// human prompt on replay.
func CarryForwardUser(src UserMessage) UserMessage {
	return UserMessage{
		RoleField: RoleUser,
		Content:   CloneContentList(src.Content),
		Timestamp: src.Timestamp,
		Origin:    UserMessageOriginCompactionCarryForward,
	}
}

// CloneContentList deep-copies a content list so the result shares no mutable
// slice with src.
func CloneContentList(src ContentList) ContentList {
	if src == nil {
		return nil
	}
	out := make(ContentList, len(src))
	for i, c := range src {
		out[i] = cloneContentBlock(c)
	}
	return out
}

// cloneContentBlock deep-copies one content block.
func cloneContentBlock(c Content) Content {
	switch v := c.(type) {
	case TextContent:
		return v
	case ThinkingContent:
		if v.Parts != nil {
			v.Parts = append([]ReasoningPart(nil), v.Parts...)
		}
		if v.SourceReplayScope != nil {
			scope := *v.SourceReplayScope
			v.SourceReplayScope = &scope
		}
		return v
	case ImageContent:
		return v
	case ToolCallContent:
		if v.Arguments != nil {
			args := make([]byte, len(v.Arguments))
			copy(args, v.Arguments)
			v.Arguments = args
		}
		return v
	default:
		return c
	}
}

// LegacyAnchorFromVerbatim builds a plain-text carry-forward from the newest
// verbatim request of a previous checkpoint. It covers old checkpoints that were
// written before anchors existed: their instruction ledger still records what
// the user asked, so the rebuilt context does not lose it.
func LegacyAnchorFromVerbatim(prev *UserInstructionBlock) *UserMessage {
	if prev == nil || len(prev.Verbatim) == 0 {
		return nil
	}
	text := strings.TrimSpace(prev.Verbatim[len(prev.Verbatim)-1])
	if text == "" {
		return nil
	}
	u := UserMessage{
		RoleField: RoleUser,
		Content:   ContentList{NewTextContent(text)},
		Timestamp: time.Now().UnixMilli(),
		Origin:    UserMessageOriginCompactionCarryForward,
	}
	return &u
}
