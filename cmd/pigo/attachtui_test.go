// This file tests the `pigo attach --tui` entry (attachtui.go,
// spec-host-standard-interface §7.2, TC-TUI-002): the flag surface, the usage
// errors that must fail before the host is touched, and the optional-capability
// contract the remote adapter has to satisfy for the TUI to receive rebuild
// snapshots and to arm its observer gate.
//
// The interactive path itself needs a terminal, so what is testable here is
// everything that happens before the alt screen: parsing, the terminal gate, and
// the type-level agreement between internal/hostremote and internal/cli/tui.
package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/cli/hostcmd"
	"github.com/roberChen/pigo/internal/hostremote"
)

// TestAttachTUIUsageErrors: a request that cannot be honoured fails with exit 2
// and a message that names the problem, without touching a host.
func TestAttachTUIUsageErrors(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"list", []string{"--tui", "--list"}, "--tui cannot be combined with --list"},
		{"list short", []string{"--tui", "-l"}, "--tui cannot be combined with --list"},
		{"too many args", []string{"--tui", "a", "b"}, "usage: pigo attach"},
		{"no terminal", []string{"--tui"}, "needs a terminal on stdout"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out, errOut bytes.Buffer
			// go test's stdout is a pipe, so the terminal gate is the refusal path
			// here whatever the host would have answered.
			if code := runAttach(tc.args, &out, &errOut); code != 2 {
				t.Fatalf("exit code = %d, want 2 (stderr: %s)", code, errOut.String())
			}
			if !strings.Contains(errOut.String(), tc.want) {
				t.Errorf("stderr = %q, want it to contain %q", errOut.String(), tc.want)
			}
		})
	}
}

// TestAttachHelpListsTUI: the flag is discoverable from the usage text, and the
// help output still exits cleanly.
func TestAttachHelpListsTUI(t *testing.T) {
	var out, errOut bytes.Buffer
	code := runAttach([]string{"--help"}, &out, &errOut)
	if code != 0 {
		t.Fatalf("--help exit code = %d, want 0", code)
	}
	if !strings.Contains(errOut.String(), "--tui") {
		t.Errorf("--help output does not mention --tui:\n%s", errOut.String())
	}
}

// TestAttachUsageLineNamesTUI: the usage line a caller sees on a bad invocation
// lists the flag, so a script can find it there too.
func TestAttachUsageLineNamesTUI(t *testing.T) {
	var out, errOut bytes.Buffer
	runAttach([]string{"a", "b"}, &out, &errOut)
	if !strings.Contains(errOut.String(), "[--tui]") {
		t.Errorf("usage line does not list --tui:\n%s", errOut.String())
	}
}

// TestRemoteHostSatisfiesTheTUIsOptionalCapabilities is the contract that makes
// the remote TUI work at all: the TUI looks for these two shapes on whatever
// host it is handed (internal/cli/tui/resync.go and readonly.go). They are
// unexported interfaces on the TUI side, so the only place that can assert them
// together is here, where both packages are in scope — a drift would otherwise
// only show up as a silently absent rebuild reader or observer gate.
func TestRemoteHostSatisfiesTheTUIsOptionalCapabilities(t *testing.T) {
	var h any = &hostremote.Host{}
	if _, ok := h.(interface {
		Rebuilds() <-chan agenthost.RebuildSnapshot
	}); !ok {
		t.Error("*hostremote.Host lost Rebuilds() <-chan agenthost.RebuildSnapshot: the TUI would stop repairing rebuilt sessions")
	}
	if _, ok := h.(interface{ ReadOnly() bool }); !ok {
		t.Error("*hostremote.Host lost ReadOnly() bool: the TUI would offer writes an observer can never make")
	}
}

// TestAttachOptionsStillCarryHTTPFlags is a guard on the seam the TUI entry
// shares with the line client: both build their connection from
// hostcmd.ClientOptions, so the transport flags keep meaning the same thing.
func TestAttachOptionsStillCarryHTTPFlags(t *testing.T) {
	opts := hostcmd.AttachOptions{Dir: "/tmp/x", HTTPURL: "http://127.0.0.1:9", TokenFile: "/tmp/x/http.token"}
	co := hostcmd.ClientOptions(opts)
	if co.Dir != opts.Dir || co.TokenFile != opts.TokenFile {
		t.Errorf("ClientOptions dropped the state dir or token file: %+v", co)
	}
	if co.URL != opts.HTTPURL {
		t.Errorf("ClientOptions URL = %q, want %q", co.URL, opts.HTTPURL)
	}
}
