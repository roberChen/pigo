// This file implements the compaction package's durable task anchor (P0-B, B4 +
// limited B2-lite): after a checkpoint replaces the summarized history, the
// active context must still contain the real user request the work is
// continuing. The cut-point move keeps the whole current turn when it fits the
// recent-token budget; otherwise a deep-copied carry-forward user message is
// inserted immediately after the checkpoint.
//
// The classification and deep-copy primitives live in agentcore so session
// resume and the runtime rebuild path share the exact same definition. The
// wrappers here keep the compaction package's established API.
package compaction

import "github.com/roberChen/pigo/internal/agentcore"

// AnchorableUser reports whether m can serve as the durable task anchor.
func AnchorableUser(m agentcore.Message) (agentcore.UserMessage, bool) {
	return agentcore.AnchorableUser(m)
}

// HasAnchorableUser reports whether msgs contains any anchorable user message.
func HasAnchorableUser(msgs []agentcore.Message) bool {
	return agentcore.HasAnchorableUser(msgs)
}

// LatestAnchorableUser returns the newest anchorable user message in msgs and
// its index, or ok=false when there is none.
func LatestAnchorableUser(msgs []agentcore.Message) (agentcore.UserMessage, int, bool) {
	return agentcore.LatestAnchorableUser(msgs)
}

// CarryForwardUser deep-copies a user message into the durable anchor form.
func CarryForwardUser(src agentcore.UserMessage) agentcore.UserMessage {
	return agentcore.CarryForwardUser(src)
}

// LegacyAnchorFromVerbatim builds a plain-text carry-forward from the newest
// verbatim request of a previous checkpoint.
func LegacyAnchorFromVerbatim(prev *agentcore.UserInstructionBlock) *agentcore.UserMessage {
	return agentcore.LegacyAnchorFromVerbatim(prev)
}
