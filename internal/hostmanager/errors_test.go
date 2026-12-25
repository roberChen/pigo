package hostmanager

// Wire-code mapping for the configuration errors SetModel and SetThinking now
// return as real errors (spec-acp-osc §3.11, §4.1, §8.1): a model id the host
// cannot resolve and a thinking level outside the enum are the caller's mistake,
// so they must answer invalid-params rather than collapse into the generic
// internal error.

import (
	"errors"
	"fmt"
	"testing"

	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
)

func TestHostErrorMapsConfigurationSentinels(t *testing.T) {
	cases := []struct {
		name string
		err  error
		code int
	}{
		{"unresolvable model", agenthost.ErrModelUnresolvable, hostapi.CodeInvalidParams},
		{"unresolvable model wrapped", fmt.Errorf("set model: %w", agenthost.ErrModelUnresolvable), hostapi.CodeInvalidParams},
		{"invalid thinking", agenthost.ErrInvalidThinking, hostapi.CodeInvalidParams},
		{"invalid thinking wrapped", fmt.Errorf("set thinking: %w", agenthost.ErrInvalidThinking), hostapi.CodeInvalidParams},
		// The busy/closed guards still win: a busy session answers busy even when
		// the value it was handed would also be invalid.
		{"busy wins", errors.Join(agenthost.ErrBusy, agenthost.ErrModelUnresolvable), hostapi.ErrCodeBusy},
		{"closed wins", errors.Join(agenthost.ErrClosed, agenthost.ErrInvalidThinking), hostapi.ErrCodeClosed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := hostError(tc.err)
			var we *hostapi.WireError
			if !errors.As(got, &we) {
				t.Fatalf("hostError(%v) = %v, want a *hostapi.WireError", tc.err, got)
			}
			if we.Code != tc.code {
				t.Fatalf("hostError(%v) code = %d, want %d", tc.err, we.Code, tc.code)
			}
			if we.Message == "" {
				t.Fatalf("hostError(%v) has an empty message", tc.err)
			}
		})
	}
}
