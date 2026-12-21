package tui

import (
	"github.com/roberChen/pigo/internal/agenthost"
)

// This file exposes the TUI's operator-channel plumbing to a remote entry
// (spec-host-standard-interface §7.2, TC-TUI-002): `pigo attach --tui` builds a
// remote host adapter (internal/hostremote) that answers the host's reverse
// requests (ask.request, permission.request) through the same Prompter/Approver
// seams the local host uses, and the TUI has to read those requests from the
// same panels.
//
// OperatorChannels owns the long-lived ask and permission channels one TUI run
// reads from and hands out both ends: the Prompter/Approver a host (or remote
// adapter) calls, and the channels RunWithHost feeds into the model. It is the
// same pair Run creates for the local host, so the panels behave identically on
// both paths.
type OperatorChannels struct {
	ask  chan agenthost.AskMsg
	perm chan agenthost.PermissionMsg
}

// NewOperatorChannels builds the long-lived ask and permission channels one TUI
// run reads from. Both are buffered so a burst of requests never blocks the
// host's reverse-request handler, and they are never closed: the front-end owns
// them for the process's lifetime (the model's reader chain ends on Close, not
// on a channel close).
func NewOperatorChannels() *OperatorChannels {
	return &OperatorChannels{
		ask:  make(chan agenthost.AskMsg, askChanCap),
		perm: make(chan agenthost.PermissionMsg, permissionChanCap),
	}
}

// Prompter returns the host-side Prompter that feeds the ask channel: the local
// path hands it to agenthost.New, the remote entry hands it to
// hostremote.Options. A nil receiver yields nil so a caller can treat "no
// operator plumbing" uniformly.
func (c *OperatorChannels) Prompter() agenthost.Prompter {
	if c == nil {
		return nil
	}
	return channelPrompter{ch: c.ask}
}

// Approver returns the host-side Approver that feeds the permission channel. It
// is the fail-closed panel of permission.go: no answer, an expired context or a
// gone connection all deny.
func (c *OperatorChannels) Approver() agenthost.Approver {
	if c == nil {
		return nil
	}
	return channelApprover{ch: c.perm}
}
