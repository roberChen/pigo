// This file implements the per-session owner attachment signal the remote host
// path hands to agenthost.Spec.OwnerAttached/OwnerWake
// (tasks/spec-subagent-dispatch-reliability.md §3.5). The manager owns the
// channel: every ownership transition (create/resume claim, detach, lease
// release/expiry) updates the flag and broadcasts by closing the current wake
// channel and installing a fresh one. The host watcher captures the channel
// before checking the flag, so a transition racing the check cannot be missed.
package hostmanager

import "sync"

// ownerWatch is one session's owner-attachment broadcast. Its zero value is
// unusable; build it with newOwnerWatch.
type ownerWatch struct {
	mu       sync.Mutex
	attached bool
	wake     chan struct{}
}

// newOwnerWatch builds a watch with the given initial attachment state. A
// session assembled for its owner starts attached so the host watcher sees a
// consistent owner from the first check; a transition to detached broadcasts.
func newOwnerWatch(initial bool) *ownerWatch {
	return &ownerWatch{attached: initial, wake: make(chan struct{})}
}

// Attached reports whether the session currently has an attached owner.
func (w *ownerWatch) Attached() bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.attached
}

// Wake returns the current broadcast channel. It is closed and replaced when
// the attachment state changes; callers must capture it before re-checking
// Attached (the capture-then-check broadcast pattern).
func (w *ownerWatch) Wake() <-chan struct{} {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.wake
}

// Set updates the attachment state and broadcasts when it changed. It reports
// whether a broadcast happened.
func (w *ownerWatch) Set(attached bool) bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.attached == attached {
		return false
	}
	w.attached = attached
	close(w.wake)
	w.wake = make(chan struct{})
	return true
}
