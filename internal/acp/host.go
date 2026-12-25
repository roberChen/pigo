// This file implements the ACP host assembly contract (spec-acp-osc §4.1): the
// options a server is built with, the HostRequest one session hands its factory,
// the HostFactory seam that turns a request into an agenthost.Host, and the
// optional queue-withdrawal capability the prompt dispatcher probes for.
//
// A pigo ACP session *is* one agenthost.Host. This package never assembles a
// provider, a tool set or a runtime loop itself; the factory does that (the
// production one lives in cmd/pigo/acpcmd.go and calls run.SetupEnvInContext +
// agenthost.NewContext), and tests inject their own. The one thing the contract
// insists on is cancellation: the factory receives the request context and must
// release everything it created before returning if that context is cancelled
// or any step fails (spec-acp-osc §4.1, R3-03/R3-04).
package acp

import (
	"context"
	"time"

	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/mcp"
	sessionstore "github.com/roberChen/pigo/internal/session"
)

// DefaultCloseGrace is the bounded wait a session/close (and the server
// shutdown) gives a host finalizer and its event pump when Options.CloseGrace
// is zero (spec-acp-osc §4.1, §3.4, §5).
const DefaultCloseGrace = 15 * time.Second

// Options configures one ACP server (spec-acp-osc §4.1).
type Options struct {
	// Version is the pigo build version reported in agentInfo.version (the
	// ldflags main.version, or "dev").
	Version string
	// Factory builds one agenthost.Host per ACP session. Required.
	Factory HostFactory
	// Store is the session store every host persists into. Nil opens the
	// default store ($PIGO_HOME/sessions) once and shares it across sessions.
	Store *sessionstore.Store
	// ReadOnly is --read-only: only the plan mode is offered and any attempt to
	// switch out of it is InvalidParams (spec §3.11).
	ReadOnly bool
	// PermissionTimeout bounds one session/request_permission wait. Zero uses
	// the ACP default (no timeout: the host receives -1); a negative value also
	// means no timeout; a positive value is an explicit cap.
	PermissionTimeout time.Duration
	// AskTimeout bounds one elicitation/create wait; same conventions as
	// PermissionTimeout.
	AskTimeout time.Duration
	// CloseGrace bounds session/close and Shutdown. Zero uses DefaultCloseGrace.
	CloseGrace time.Duration
}

// HostRequest is everything one ACP session asks the factory for (spec §4.1).
type HostRequest struct {
	// SessionID is the session the host must run under: for a new session the
	// id pre-allocated by session/new (so the id the client sees is the id the
	// transcript and a later resume use), for a resumed one the stored id.
	SessionID string
	// Resume selects ResumeID instead of SessionID (session/load and
	// session/resume pass true; session/new always passes false).
	Resume bool
	// Cwd is the absolute working directory the request named (cleaned, not
	// symlink-resolved).
	Cwd string
	// MCPServers are the client-supplied MCP servers, validated and converted to
	// the config shape run.WithMCPServers consumes. Empty for none.
	MCPServers []mcp.ServerConfig
	// ReadOnly is the initial deny-side-effects policy (--read-only or plan).
	ReadOnly bool
	// Approver is the session's permission adapter (session/request_permission).
	Approver agenthost.Approver
	// Prompter is the session's question adapter (elicitation/create).
	Prompter agenthost.Prompter
}

// HostFactory builds one session's host. It owns everything it creates until it
// returns a Host successfully; on error (or a cancelled ctx) it must have
// released what it created before returning (spec-acp-osc §4.1). A cancelled
// ctx is reported as the context error so session/new can answer -32800.
type HostFactory func(ctx context.Context, req HostRequest) (agenthost.Host, error)

// queueWithdrawer is the optional host capability the prompt dispatcher probes
// for when a NoQueue Submit unexpectedly reports SubmitQueued (spec-acp-osc
// §3.5 step 4, §4.1). It is deliberately NOT part of agenthost.Host — the local
// *agentHost implements it, a fake or remote host may not, and a host without
// it makes the dispatcher fail the prompt explicitly (-32603) rather than
// leaving a stray queue entry behind. The withdrawal is attempted immediately
// and never waited on: the host's steering/follow-up consumption of a queued
// prompt emits no new RunStarted, so waiting for one would hang.
type queueWithdrawer interface {
	WithdrawQueued(queueID uint64) bool
}

// effectiveCloseGrace resolves Options.CloseGrace, defaulting to 15s.
func (o Options) effectiveCloseGrace() time.Duration {
	if o.CloseGrace > 0 {
		return o.CloseGrace
	}
	return DefaultCloseGrace
}

// effectivePermissionTimeout resolves the permission wait as an agenthost.Spec
// value: the ACP default is no timeout, which the host spells as a negative
// value (spec-acp-osc §3.9, §4.3).
func (o Options) effectivePermissionTimeout() time.Duration {
	if o.PermissionTimeout == 0 {
		return -1
	}
	return o.PermissionTimeout
}

// effectiveAskTimeout resolves the question wait the same way.
func (o Options) effectiveAskTimeout() time.Duration {
	if o.AskTimeout == 0 {
		return -1
	}
	return o.AskTimeout
}
