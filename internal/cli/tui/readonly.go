package tui

// This file implements the observer gate of a remote session
// (spec-host-standard-interface §5.4, TC-TUI-015). A host grants an attachment
// either the owner role or the observer role; an observer may watch the session
// and read its state, but the host refuses every write — prompt, cancel, close,
// session set*, invoke, tool.attach. Offering those anyway would turn each key
// press into a round trip that ends in ERR_FORBIDDEN, so the front-end does not
// offer them: it says the session is watch-only, keeps the composer inert on
// submit and leaves the host as the authority that refuses anything else.
//
// The gate is an optional host capability, like historyRebuildHost: the local
// host and every test host do not implement it, so nothing about the local TUI
// changes. internal/hostremote implements it from the role its attach reply
// carried, and follows that role across a session switch.

// readOnlyHost is the optional capability a host exposes when its attachment can
// be watch-only. ReadOnly reports the role the host granted for the session the
// front-end is on now.
type readOnlyHost interface {
	ReadOnly() bool
}

// readOnly reports whether the attached host holds the observer role. A nil host
// (the pure-rendering test model) is never read-only.
func (m Model) readOnly() bool {
	if m.h == nil {
		return false
	}
	ro, ok := m.h.(readOnlyHost)
	return ok && ro.ReadOnly()
}

// readOnlyNotice is the system line a watch-only session opens with. It names
// both halves of the contract: what the operator can still do (watch) and what
// the host will refuse (anything that writes).
const readOnlyNotice = "observer: this session is read-only — watching is allowed, prompts, cancel and session changes are refused by the host"

// readOnlyRefusal is the inline reply to a prompt or submit attempt in a
// watch-only session. It echoes the notice's reason and points at the one action
// that still works.
const readOnlyRefusal = "read-only observer: this session does not accept prompts (quit and reattach as the owner to take part)"

// noteReadOnlyRefusal records the refusal and re-flows. Every write the model can
// start on its own calls it before touching the host, so an observer never sees
// an error round trip for a key press the host was always going to refuse.
func (m *Model) noteReadOnlyRefusal() {
	m.transcript.addSystem(readOnlyRefusal)
	m.relayout()
}
