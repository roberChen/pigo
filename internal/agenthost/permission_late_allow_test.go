package agenthost

// Regression tests for defect A1-TEST-D2 (fail-closed permission gate): a late
// allow that arrives after the gate's request context was cancelled or timed out
// must not authorize a side-effect tool call, and must not stamp
// alwaysApproved. The gate re-checks reqCtx.Err() unconditionally as soon as the
// Approver returns, so the tests drive authorizeToolCall directly (no run loop,
// no scheduling race) with an Approver that answers {Allow:true}, nil after its
// context is already gone.

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenttool"
)

// allowOnCancelledCtxApprover waits for its context to end and then returns a
// late allow: the shape a TUI produces when the operator presses "allow" in the
// same instant the run is cancelled, or when a buffered answer is delivered
// after the cancel.
type allowOnCancelledCtxApprover struct {
	always bool
	calls  int
}

func (a *allowOnCancelledCtxApprover) ApproveTool(ctx context.Context, _ PermissionRequest) (PermissionDecision, error) {
	a.calls++
	<-ctx.Done()
	return PermissionDecision{Allow: true, Always: a.always}, nil
}

// allowImmediatelyApprover answers allow without ever consulting its context
// (the control case: an uncancelled request must still be authorized).
type allowImmediatelyApprover struct {
	always bool
	calls  int
}

func (a *allowImmediatelyApprover) ApproveTool(context.Context, PermissionRequest) (PermissionDecision, error) {
	a.calls++
	return PermissionDecision{Allow: true, Always: a.always}, nil
}

func TestP2_LateAllowAfterCancelDoesNotAuthorize(t *testing.T) {
	t.Run("cancelled ctx plus late allow blocks", func(t *testing.T) {
		approver := &allowOnCancelledCtxApprover{}
		hh, _, _ := newPolicyHost(t, Spec{Approver: approver})
		ctx, cancel := context.WithCancel(context.Background())
		cancel() // the gate derives reqCtx from an already-cancelled parent

		dec := hh.authorizeToolCall(ctx, gateCall("write"), &agenttool.WriteTool{Root: t.TempDir()})
		if approver.calls != 1 {
			t.Fatalf("Approver calls = %d, want 1", approver.calls)
		}
		if dec == nil || !dec.Block {
			t.Fatalf("a late allow after cancel authorized the tool call: %+v", dec)
		}
		msg := decisionText(dec)
		if !strings.Contains(msg, "cancelled") {
			t.Errorf("block text = %q, want it to name the cancellation", msg)
		}
		if !strings.Contains(msg, PermissionGuidanceText) {
			t.Errorf("block text = %q, want the permission guidance tail", msg)
		}
	})

	t.Run("late always-allow does not stamp alwaysApproved", func(t *testing.T) {
		approver := &allowOnCancelledCtxApprover{always: true}
		hh, _, _ := newPolicyHost(t, Spec{Approver: approver})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		dec := hh.authorizeToolCall(ctx, gateCall("write"), &agenttool.WriteTool{Root: t.TempDir()})
		if dec == nil || !dec.Block {
			t.Fatalf("a late always-allow after cancel authorized the tool call: %+v", dec)
		}
		hh.stateMu.Lock()
		always := hh.alwaysApproved
		hh.stateMu.Unlock()
		if always {
			t.Errorf("alwaysApproved was stamped by a cancelled permission request")
		}
		// The gate must also refuse the next call: nothing was granted.
		approver.always = false
		if dec := hh.authorizeToolCall(ctx, gateCall("write"), &agenttool.WriteTool{Root: t.TempDir()}); dec == nil || !dec.Block {
			t.Fatalf("a later call was authorized after the cancelled allow: %+v", dec)
		}
	})

	t.Run("timed-out ctx plus late allow blocks with the timeout text", func(t *testing.T) {
		approver := &allowOnCancelledCtxApprover{}
		hh, _, _ := newPolicyHost(t, Spec{Approver: approver, PermissionTimeout: 20 * time.Millisecond})

		dec := hh.authorizeToolCall(context.Background(), gateCall("write"), &agenttool.WriteTool{Root: t.TempDir()})
		if dec == nil || !dec.Block {
			t.Fatalf("a late allow after the permission timeout authorized the tool call: %+v", dec)
		}
		msg := decisionText(dec)
		if !strings.Contains(msg, "timed out") {
			t.Errorf("block text = %q, want the timeout wording", msg)
		}
		if !strings.Contains(msg, PermissionGuidanceText) {
			t.Errorf("block text = %q, want the permission guidance tail", msg)
		}
	})

	t.Run("control: an uncancelled allow still authorizes", func(t *testing.T) {
		approver := &allowImmediatelyApprover{}
		hh, _, _ := newPolicyHost(t, Spec{Approver: approver})
		if dec := hh.authorizeToolCall(context.Background(), gateCall("write"), &agenttool.WriteTool{Root: t.TempDir()}); dec != nil {
			t.Fatalf("an ordinary allow was blocked: %+v", dec)
		}
		if approver.calls != 1 {
			t.Errorf("Approver calls = %d, want 1", approver.calls)
		}
	})

	t.Run("control: an uncancelled always-allow still stamps alwaysApproved", func(t *testing.T) {
		approver := &allowImmediatelyApprover{always: true}
		hh, _, _ := newPolicyHost(t, Spec{Approver: approver})
		if dec := hh.authorizeToolCall(context.Background(), gateCall("write"), &agenttool.WriteTool{Root: t.TempDir()}); dec != nil {
			t.Fatalf("an ordinary always-allow was blocked: %+v", dec)
		}
		hh.stateMu.Lock()
		always := hh.alwaysApproved
		hh.stateMu.Unlock()
		if !always {
			t.Errorf("alwaysApproved was not stamped by an uncancelled always-allow")
		}
	})

	t.Run("approver error on an uncancelled ctx keeps its own message", func(t *testing.T) {
		approver := &trustApprover{err: context.Canceled}
		hh, _, _ := newPolicyHost(t, Spec{Approver: approver})
		// The ctx is alive: the Approver's own error is reported as a failure,
		// not rewritten into the cancellation wording.
		dec := hh.authorizeToolCall(context.Background(), gateCall("write"), &agenttool.WriteTool{Root: t.TempDir()})
		if dec == nil || !dec.Block {
			t.Fatalf("an Approver error authorized the tool call: %+v", dec)
		}
		if msg := decisionText(dec); !strings.Contains(msg, "permission request failed") {
			t.Errorf("block text = %q, want the Approver error wording", msg)
		}
	})
}

// decisionText returns the model-visible text of a blocking decision.
func decisionText(dec *agentcore.BeforeToolCallDecision) string {
	if dec == nil || dec.Content == nil {
		return ""
	}
	return agentcore.ContentToText(*dec.Content)
}
