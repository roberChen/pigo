// Package hostremote adapts a v2 host connection to the front-end host contract
// (spec-host-standard-interface §7.2, TC-TUI-002..017).
//
// It implements agenthost.Host on top of a *hostclient.Client, so the TUI that
// drives a local agentHost can drive a remote session with the same code: the
// projections (Snapshot, SubAgentsSnapshot, ResumeHint, Commands) read a cache
// this package keeps synchronized, the sequenced event stream becomes the
// agenthost.Event channel the model already consumes, and the reverse requests
// (ask.request, permission.request) are answered through the same Prompter and
// Approver seams the local host uses.
//
// Layout:
//
//	doc.go      this package comment
//	host.go     Options, Open, the state cache and the agenthost.Host methods
//	events.go   the sequenced stream, the state cache refresh and the §6.3
//	            reconnect/rebuild (epoch change, sequence gap, truncation,
//	            resync.required, local queue overflow)
//	lease.go    the §4.6 lease retry: recognising a lost lease (1018, or the
//	            Forbidden that follows a renewer swap), re-hello + re-resume
//	            once, and the notice that makes the recovery visible
//	tools.go    AttachTool over tool.attach / tool.view / tool.input /
//	            tool.detach / tool.closed (§4.8)
//	reverse.go  ask.request / permission.request handlers and the wire-error
//	            mapping the TUI dispatches on
//
// What is local-only and therefore a no-op here: Skills() (the raw skill slice
// stays in the host process; the remote projection is ListSkills/SkillDetail),
// ClearSessionGrants() and SetDenySideEffects() (both are host-internal policy
// seams that never cross the wire, §3.3). HistorySnapshot() answers from the
// transcript this adapter already paged (on attach and on every full rebuild)
// rather than from a local store; the authoritative transcript is the history
// session.history returns, which is what Open, Resume and Rebuilds deliver.
//
// Dependency surface: hostclient, hostapi, hostwire, hostconvert, agenthost,
// agentcore, internal/runtime (only for the nil Skills() return the Host
// interface requires) and the standard library. It never imports the TUI, the
// run assembly or the manager, so a UI binary links this package instead of the
// host.
package hostremote
