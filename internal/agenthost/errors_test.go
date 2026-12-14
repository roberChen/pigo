package agenthost

// Tests for the host's sentinel errors (errors.go): each is matchable with
// errors.Is, they are all distinct, and ErrDetached is the same variable as
// agentcore.ErrDetached rather than a second error that happens to read alike.

import (
	"errors"
	"fmt"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
)

// TestP1_Errors pins the sentinel set and the one cross-package identity that
// has to hold: a tool matches agentcore.ErrDetached, a front-end matches
// agenthost.ErrDetached, and both must be the same value.
func TestP1_Errors(t *testing.T) {
	sentinels := []struct {
		name string
		err  error
	}{
		{"ErrBusy", ErrBusy},
		{"ErrClosed", ErrClosed},
		{"ErrCloseTimeout", ErrCloseTimeout},
		{"ErrNotACommand", ErrNotACommand},
		{"ErrUnsupported", ErrUnsupported},
		{"ErrAttached", ErrAttached},
		{"ErrNoSuchCall", ErrNoSuchCall},
	}
	if len(sentinels) != 7 {
		t.Fatalf("the host defines %d sentinels, want 7", len(sentinels))
	}

	t.Run("each sentinel is matchable", func(t *testing.T) {
		for _, tc := range sentinels {
			if tc.err == nil {
				t.Fatalf("%s is nil", tc.name)
			}
			if !errors.Is(tc.err, tc.err) {
				t.Fatalf("errors.Is(%s, %s) is false", tc.name, tc.name)
			}
			// A wrapped sentinel still matches: every call site returns it as
			// is, but a caller may wrap it with context.
			wrapped := fmt.Errorf("command failed: %w", tc.err)
			if !errors.Is(wrapped, tc.err) {
				t.Fatalf("errors.Is(wrapped %s, %s) is false", tc.name, tc.name)
			}
			if errors.Is(errors.New("something else"), tc.err) {
				t.Fatalf("an unrelated error matched %s", tc.name)
			}
			if tc.err.Error() == "" {
				t.Fatalf("%s has an empty message", tc.name)
			}
		}
	})

	t.Run("sentinels are distinct", func(t *testing.T) {
		seen := map[error]string{}
		for _, tc := range sentinels {
			if other, dup := seen[tc.err]; dup {
				t.Fatalf("%s and %s are the same error value", tc.name, other)
			}
			seen[tc.err] = tc.name
		}
		for _, tc := range sentinels {
			if errors.Is(tc.err, ErrDetached) || errors.Is(ErrDetached, tc.err) {
				t.Fatalf("%s collides with ErrDetached", tc.name)
			}
		}
	})

	t.Run("ErrDetached is agentcore's value", func(t *testing.T) {
		// Identity, not equality: a second errors.New with the same text would
		// make errors.Is fail for every tool that matches the agentcore value
		// from its own side.
		if ErrDetached != agentcore.ErrDetached {
			t.Fatal("agenthost.ErrDetached is not the same value as agentcore.ErrDetached")
		}
		if !errors.Is(ErrDetached, agentcore.ErrDetached) {
			t.Fatal("errors.Is(agenthost.ErrDetached, agentcore.ErrDetached) is false")
		}
		if !errors.Is(agentcore.ErrDetached, ErrDetached) {
			t.Fatal("errors.Is(agentcore.ErrDetached, agenthost.ErrDetached) is false")
		}
		if got, want := ErrDetached.Error(), "tool session detached"; got != want {
			t.Fatalf("ErrDetached = %q, want the agentcore message %q", got, want)
		}
	})
}
