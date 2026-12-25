// This file tests the cancellable half of session creation (spec-acp-osc §4.1):
// NewSessionContext bounds the prelude run with the caller's context, reports a
// cancellation as the context's error rather than as a broken prelude, and never
// leaks the shell it created.
package config

import (
	"context"
	"errors"
	"testing"
	"time"
)

// TestNewSessionContextCancelledBeforeStart pins the cheapest case: a cancelled
// context yields its error and no session (so no shell was created).
func TestNewSessionContextCancelledBeforeStart(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	sess, err := NewSessionContext(ctx, t.TempDir(), nil)
	if sess != nil {
		sess.Shell.Close()
		t.Fatal("NewSessionContext returned a session for a cancelled context")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("NewSessionContext error = %v, want context.Canceled", err)
	}
}

// TestNewSessionContextDeadlineExceeded pins that a caller deadline is reported
// as such (not as a shell failure).
func TestNewSessionContextDeadlineExceeded(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel()
	time.Sleep(time.Millisecond) // let the deadline pass
	sess, err := NewSessionContext(ctx, t.TempDir(), nil)
	if sess != nil {
		sess.Shell.Close()
		t.Fatal("NewSessionContext returned a session for an expired deadline")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("NewSessionContext error = %v, want context.DeadlineExceeded", err)
	}
}

// TestNewSessionContextCancelDuringPreludeIsNotAPreludeFailure pins the error
// classification: when the caller's context is cancelled while the prelude is
// sourcing, the shell's Run reports 130 (the interrupt status), which must be
// reported as the context's error — never as "sourcing the pigorc prelude failed".
// The prelude is fast, so the cancellation is fired concurrently and both
// outcomes are legal; what is asserted is that a failure is always the context's.
func TestNewSessionContextCancelDuringPreludeIsNotAPreludeFailure(t *testing.T) {
	for i := 0; i < 5; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(time.Microsecond * 200)
			cancel()
		}()
		sess, err := NewSessionContext(ctx, t.TempDir(), nil)
		cancel()
		if err == nil {
			// The prelude finished before the cancellation: a usable session.
			if sess == nil || sess.Shell == nil {
				t.Fatal("NewSessionContext returned neither a session nor an error")
			}
			sess.Shell.Close()
			continue
		}
		if sess != nil {
			sess.Shell.Close()
			t.Fatalf("NewSessionContext returned both a session and an error: %v", err)
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("NewSessionContext error = %v, want context.Canceled (a cancelled prelude must not read as a broken prelude)", err)
		}
	}
}

// TestLoadPreludeHonoursContext pins loadPrelude directly: a cancelled context
// stops before the shell is touched at all, and a live context still loads the
// DSL.
func TestLoadPreludeHonoursContext(t *testing.T) {
	sess, err := NewSession(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Shell.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := sess.loadPrelude(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("loadPrelude(cancelled) = %v, want context.Canceled", err)
	}
	// The real prelude still works on a live context.
	if err := sess.loadPrelude(context.Background()); err != nil {
		t.Fatalf("loadPrelude: %v", err)
	}
}
