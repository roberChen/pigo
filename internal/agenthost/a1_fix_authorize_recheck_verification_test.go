package agenthost

// Independent post-fix verification for defect A1-TEST-D2: the permission gate
// must re-check its request context after the Approver returns, so a late allow
// (an answer that arrives once the wait was cancelled or timed out) can neither
// authorize a side-effect tool call nor stamp the session-wide alwaysApproved
// flag. Driven directly through authorizeToolCall — no run loop, no scheduling
// race, fully deterministic.
//
// Written by the independent test agent after the implementation's fix (the
// implementation's own regressions live in permission_late_allow_test.go).

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenttool"
)

// a1FixApprover is a scripted Approver. With waitForCtx it blocks until its
// context ends before answering — the "operator pressed allow as the run was
// cancelled" shape.
type a1FixApprover struct {
	mu         sync.Mutex
	decision   PermissionDecision
	err        error
	waitForCtx bool
	calls      int
	lastCtxErr error
}

func (a *a1FixApprover) ApproveTool(ctx context.Context, _ PermissionRequest) (PermissionDecision, error) {
	a.mu.Lock()
	a.calls++
	wait := a.waitForCtx
	a.mu.Unlock()
	if wait {
		<-ctx.Done()
	}
	a.mu.Lock()
	a.lastCtxErr = ctx.Err()
	dec, err := a.decision, a.err
	a.mu.Unlock()
	return dec, err
}

func (a *a1FixApprover) callCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.calls
}

func (a *a1FixApprover) set(dec PermissionDecision, err error, wait bool) {
	a.mu.Lock()
	a.decision, a.err, a.waitForCtx = dec, err, wait
	a.mu.Unlock()
}

// a1FixText flattens a blocking decision's content.
func a1FixText(dec *agentcore.BeforeToolCallDecision) string {
	if dec == nil || dec.Content == nil {
		return ""
	}
	return agentcore.ContentToText(*dec.Content)
}

// a1FixAlwaysApproved reads the session-wide grant under its lock.
func a1FixAlwaysApproved(h *agentHost) bool {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	return h.alwaysApproved
}

// a1FixCancelLater returns a context whose cancel fires after d (the run being
// cancelled while the permission prompt is on screen).
func a1FixCancelLater(t *testing.T, d time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() {
		time.Sleep(d)
		cancel()
	}()
	return ctx
}

// TestA1FixGateLateAllowIsRefusedForEveryExpiry pins the re-check: whatever made
// the gate's context expire (parent cancel, the gate's own timeout, a parent
// deadline, no-timeout mode with a cancel), a late {Allow:true} answer is a
// refusal, carries the guidance text, and never stamps alwaysApproved.
func TestA1FixGateLateAllowIsRefusedForEveryExpiry(t *testing.T) {
	type tc struct {
		name       string
		spec       func(*a1FixApprover) Spec
		ctx        func(*testing.T) context.Context
		wantSubstr string
	}
	cases := []tc{
		{
			name:       "parent cancelled while waiting",
			spec:       func(a *a1FixApprover) Spec { return Spec{Approver: a} },
			ctx:        func(t *testing.T) context.Context { return a1FixCancelLater(t, 10*time.Millisecond) },
			wantSubstr: "permission request was cancelled",
		},
		{
			name: "parent already cancelled before the gate ran",
			spec: func(a *a1FixApprover) Spec { return Spec{Approver: a} },
			ctx: func(t *testing.T) context.Context {
				ctx, cancel := context.WithCancel(context.Background())
				t.Cleanup(cancel)
				cancel()
				return ctx
			},
			wantSubstr: "permission request was cancelled",
		},
		{
			name:       "no-timeout mode with a cancel",
			spec:       func(a *a1FixApprover) Spec { return Spec{Approver: a, PermissionTimeout: -1} },
			ctx:        func(t *testing.T) context.Context { return a1FixCancelLater(t, 10*time.Millisecond) },
			wantSubstr: "permission request was cancelled",
		},
		{
			name:       "gate timeout expires first",
			spec:       func(a *a1FixApprover) Spec { return Spec{Approver: a, PermissionTimeout: 20 * time.Millisecond} },
			ctx:        func(*testing.T) context.Context { return context.Background() },
			wantSubstr: "permission request timed out",
		},
		{
			name: "parent deadline expires first",
			spec: func(a *a1FixApprover) Spec { return Spec{Approver: a} },
			ctx: func(t *testing.T) context.Context {
				ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(20*time.Millisecond))
				t.Cleanup(cancel)
				return ctx
			},
			wantSubstr: "permission request timed out",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			approver := &a1FixApprover{decision: PermissionDecision{Allow: true, Always: true}, waitForCtx: true}
			hh, cwd, _ := newPolicyHost(t, c.spec(approver))

			dec := hh.authorizeToolCall(c.ctx(t), gateCall("write"), &agenttool.WriteTool{Root: cwd})
			if dec == nil || !dec.Block {
				t.Fatalf("a late allow after the gate's context expired authorized the tool call: %+v", dec)
			}
			text := a1FixText(dec)
			if !strings.Contains(text, c.wantSubstr) {
				t.Errorf("block text = %q, want it to contain %q", text, c.wantSubstr)
			}
			if !strings.Contains(text, PermissionGuidanceText) {
				t.Errorf("block text = %q, want the actionable guidance %q", text, PermissionGuidanceText)
			}
			if approver.callCount() != 1 {
				t.Errorf("Approver calls = %d, want 1", approver.callCount())
			}
			if a1FixAlwaysApproved(hh) {
				t.Errorf("a cancelled always-allow stamped alwaysApproved; the session-wide grant must not come from a dead request")
			}
		})
	}
}

// TestA1FixLateAllowAlwaysDoesNotGrantSessionTrust checks the consequence of the
// flag rather than the flag itself: after a cancelled always-allow, the next
// side-effect call must still be asked about (and is denied here), i.e. the
// session was not silently trusted.
func TestA1FixLateAllowAlwaysDoesNotGrantSessionTrust(t *testing.T) {
	approver := &a1FixApprover{decision: PermissionDecision{Allow: true, Always: true}, waitForCtx: true}
	hh, cwd, _ := newPolicyHost(t, Spec{Approver: approver})
	ctx, cancel := context.WithCancel(context.Background())
	// Drive the wait from a goroutine: the gate's context only ends when the
	// run is cancelled, which we do from here.
	go func() {
		time.Sleep(10 * time.Millisecond)
		cancel()
	}()

	if dec := hh.authorizeToolCall(ctx, gateCall("write"), &agenttool.WriteTool{Root: cwd}); dec == nil || !dec.Block {
		t.Fatalf("the cancelled always-allow authorized the tool call: %+v", dec)
	}
	if a1FixAlwaysApproved(hh) {
		t.Fatalf("alwaysApproved was stamped by a cancelled request")
	}

	// The next call is a fresh, uncancelled one: it must be asked about again.
	approver.set(PermissionDecision{Allow: false}, nil, false)
	before := approver.callCount()
	dec := hh.authorizeToolCall(context.Background(), gateCall("write"), &agenttool.WriteTool{Root: cwd})
	if dec == nil || !dec.Block || !strings.Contains(a1FixText(dec), "denied by the operator") {
		t.Fatalf("follow-up call = %+v (%q), want a fresh prompt denied by the operator", dec, a1FixText(dec))
	}
	if approver.callCount() != before+1 {
		t.Errorf("Approver calls = %d, want %d: the follow-up call must be asked about", approver.callCount(), before+1)
	}
}

// TestA1FixGateDecisionPathsUnchanged pins the four decision paths the re-check
// now sits in front of, so the fix cannot have moved any of them: an
// uncancelled allow passes, an uncancelled always-allow passes and stamps the
// session grant, a deny blocks with the operator text, and an Approver error
// keeps its own message.
func TestA1FixGateDecisionPathsUnchanged(t *testing.T) {
	t.Run("allow passes", func(t *testing.T) {
		approver := &a1FixApprover{decision: PermissionDecision{Allow: true}}
		hh, cwd, _ := newPolicyHost(t, Spec{Approver: approver})
		if dec := hh.authorizeToolCall(context.Background(), gateCall("write"), &agenttool.WriteTool{Root: cwd}); dec != nil {
			t.Fatalf("an uncancelled allow was blocked: %+v (%q)", dec, a1FixText(dec))
		}
		if a1FixAlwaysApproved(hh) {
			t.Errorf("allow_once stamped alwaysApproved")
		}
	})

	t.Run("always allow passes and grants the session", func(t *testing.T) {
		approver := &a1FixApprover{decision: PermissionDecision{Allow: true, Always: true}}
		hh, cwd, _ := newPolicyHost(t, Spec{Approver: approver})
		if dec := hh.authorizeToolCall(context.Background(), gateCall("write"), &agenttool.WriteTool{Root: cwd}); dec != nil {
			t.Fatalf("an uncancelled always-allow was blocked: %+v (%q)", dec, a1FixText(dec))
		}
		if !a1FixAlwaysApproved(hh) {
			t.Fatalf("alwaysApproved = false after an uncancelled always-allow")
		}
		// The session grant takes over: the next call is allowed without asking.
		if dec := hh.authorizeToolCall(context.Background(), gateCall("write"), &agenttool.WriteTool{Root: cwd}); dec != nil {
			t.Fatalf("the session grant did not authorize the next call: %+v (%q)", dec, a1FixText(dec))
		}
		if approver.callCount() != 1 {
			t.Errorf("Approver calls = %d, want 1 (the session grant must not re-ask)", approver.callCount())
		}
	})

	t.Run("deny blocks with the operator text", func(t *testing.T) {
		approver := &a1FixApprover{decision: PermissionDecision{Allow: false}}
		hh, cwd, _ := newPolicyHost(t, Spec{Approver: approver})
		dec := hh.authorizeToolCall(context.Background(), gateCall("write"), &agenttool.WriteTool{Root: cwd})
		if dec == nil || !dec.Block || !strings.Contains(a1FixText(dec), "permission denied by the operator") {
			t.Fatalf("deny decision = %+v (%q), want the operator-denied block", dec, a1FixText(dec))
		}
		if a1FixAlwaysApproved(hh) {
			t.Errorf("a deny stamped alwaysApproved")
		}
	})

	t.Run("approver error keeps its own message", func(t *testing.T) {
		sentinel := errors.New("approver exploded")
		approver := &a1FixApprover{err: sentinel}
		hh, cwd, _ := newPolicyHost(t, Spec{Approver: approver})
		dec := hh.authorizeToolCall(context.Background(), gateCall("write"), &agenttool.WriteTool{Root: cwd})
		if dec == nil || !dec.Block {
			t.Fatalf("an Approver error authorized the tool call: %+v", dec)
		}
		text := a1FixText(dec)
		if !strings.Contains(text, "permission request failed: approver exploded") {
			t.Errorf("block text = %q, want the Approver's own error message", text)
		}
	})

	t.Run("approver error on an expired context reports the expiry", func(t *testing.T) {
		// Precedence preserved: when the wait itself ended, the block names that
		// (and carries the guidance) rather than surfacing a transport error.
		approver := &a1FixApprover{err: errors.New("transport gone"), waitForCtx: true}
		hh, cwd, _ := newPolicyHost(t, Spec{Approver: approver})
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(10 * time.Millisecond)
			cancel()
		}()
		dec := hh.authorizeToolCall(ctx, gateCall("write"), &agenttool.WriteTool{Root: cwd})
		if dec == nil || !dec.Block {
			t.Fatalf("a cancelled Approver error authorized the tool call: %+v", dec)
		}
		text := a1FixText(dec)
		if !strings.Contains(text, "permission request was cancelled") || !strings.Contains(text, PermissionGuidanceText) {
			t.Errorf("block text = %q, want the cancellation text with guidance", text)
		}
	})
}

// TestA1FixGateStillAsksWhenApproverIgnoresCtx pins that the re-check only
// applies when the gate's context actually ended: an Approver that returns
// allow without ever looking at its context, on a live context, is honoured.
func TestA1FixGateStillAsksWhenApproverIgnoresCtx(t *testing.T) {
	approver := &a1FixApprover{decision: PermissionDecision{Allow: true}}
	hh, cwd, _ := newPolicyHost(t, Spec{Approver: approver, PermissionTimeout: 5 * time.Second})
	if dec := hh.authorizeToolCall(context.Background(), gateCall("write"), &agenttool.WriteTool{Root: cwd}); dec != nil {
		t.Fatalf("a live allow was blocked: %+v (%q)", dec, a1FixText(dec))
	}
	if approver.lastCtxErr != nil {
		t.Errorf("the Approver's context was already done when it ran: %v", approver.lastCtxErr)
	}
}
