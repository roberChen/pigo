// This file tests `pigo serve status` / `stop` against a host that is not a v2
// host (spec-host-standard-interface §4.2, §5.5; TC-COMPAT-006): a live v1
// daemon shares the state file and token with v2, so the state-file fallback
// used to misdiagnose a healthy (if outdated) host as crashed and advise
// deleting its files. The shim here is a real listener on the host's endpoint
// that answers hello the way a v1 host does (-32602, connection kept open), so
// what is asserted is the CLI's own output and exit code.
package hostcmd

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostpath"
)

// startLegacyHostShim runs a scripted host that answers hello the way a v1
// daemon does — -32602 for the version it does not know, connection left open —
// and writes the token and state file a live v1 host keeps, so the old fallback
// would have taken the stale-state branch.
func startLegacyHostShim(t *testing.T) (string, *scriptedHost) {
	t.Helper()
	h, dir := startScriptedHost(t)
	h.onHello(func(c *scriptedConn, f scriptedFrame) {
		c.respondError(f.ID, hostapi.NewError(hostapi.CodeInvalidParams, "unsupported protocol version 2"))
	})
	if err := hostpath.WriteState(dir, hostpath.State{
		PID:       4242,
		Version:   1,
		StartedAt: time.Now().UTC(),
		Socket:    hostpath.SocketPath(dir),
	}); err != nil {
		t.Fatalf("write v1 state file: %v", err)
	}
	return dir, h
}

// TestServeStatusReportsLegacyV1Host pins TC-COMPAT-006 for `serve status`: the
// live v1 host is named as such with the restart/upgrade hint, the command
// exits 1, and neither the stale-host diagnosis nor the remove-<dir> advice is
// printed. The hint is the only actionable answer; deleting a live host's state
// files is actively harmful advice.
func TestServeStatusReportsLegacyV1Host(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	dir, h := startLegacyHostShim(t)

	var out, errOut bytes.Buffer
	code := Run([]string{"status"}, ServeOptions{Dir: dir}, &out, &errOut)
	if code != 1 {
		t.Fatalf("status exit = %d, want 1 (stdout=%q stderr=%q)", code, out.String(), errOut.String())
	}
	for _, want := range []string{
		"host speaks protocol v1",
		"restart pigo serve or upgrade pigo",
	} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("status output = %q, want it to contain %q", out.String(), want)
		}
	}
	for _, banned := range []string{"is not responding", "probably exited without cleaning up", "remove "} {
		if strings.Contains(out.String(), banned) {
			t.Fatalf("status output = %q, must not contain the stale-host advice %q", out.String(), banned)
		}
	}
	if errOut.Len() != 0 {
		t.Fatalf("status wrote to stderr: %q", errOut.String())
	}
	// TC-COMPAT-002: the client stopped after hello — no v2 method was sent to
	// the v1 host, so nothing was half-executed.
	if got := h.methodsSeen(); len(got) != 1 || got[0] != hostapi.MethodHello {
		t.Fatalf("v1 host received %v, want only hello", got)
	}
}

// TestServeStopReportsLegacyV1Host pins the same contract for `serve stop`: the
// v1 host is reported on stderr with the hint and exit 1, never as "no running
// host" (which would suggest there is nothing to restart).
func TestServeStopReportsLegacyV1Host(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	dir, h := startLegacyHostShim(t)

	var out, errOut bytes.Buffer
	code := Run([]string{"stop"}, ServeOptions{Dir: dir}, &out, &errOut)
	if code != 1 {
		t.Fatalf("stop exit = %d, want 1 (stdout=%q stderr=%q)", code, out.String(), errOut.String())
	}
	for _, want := range []string{
		"host speaks protocol v1",
		"restart pigo serve or upgrade pigo",
	} {
		if !strings.Contains(errOut.String(), want) {
			t.Fatalf("stop stderr = %q, want it to contain %q", errOut.String(), want)
		}
	}
	if strings.Contains(errOut.String(), "no running host") {
		t.Fatalf("stop stderr = %q, must not claim no host is running", errOut.String())
	}
	if out.Len() != 0 {
		t.Fatalf("stop wrote to stdout: %q", out.String())
	}
	if got := h.methodsSeen(); len(got) != 1 || got[0] != hostapi.MethodHello {
		t.Fatalf("v1 host received %v, want only hello", got)
	}
}

// TestServeCommandsSurfaceOtherConnectErrors pins the third branch: a host
// that answers hello with a real wire error (here unauthorized) is neither a v1
// host nor absent, so the error itself is surfaced instead of a stale-host or
// no-running-host diagnosis.
func TestServeCommandsSurfaceOtherConnectErrors(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())

	t.Run("status", func(t *testing.T) {
		badDir := dirWithUnauthorizedHello(t)
		var out, errOut bytes.Buffer
		if code := Run([]string{"status"}, ServeOptions{Dir: badDir}, &out, &errOut); code != 1 {
			t.Fatalf("status exit = %d, want 1 (stdout=%q stderr=%q)", code, out.String(), errOut.String())
		}
		if !strings.Contains(out.String(), "bad token") {
			t.Fatalf("status output = %q, want the host's own refusal", out.String())
		}
		for _, banned := range []string{"is not responding", "remove ", "protocol v1"} {
			if strings.Contains(out.String(), banned) {
				t.Fatalf("status output = %q, mislabels the refusal with %q", out.String(), banned)
			}
		}
	})

	t.Run("stop", func(t *testing.T) {
		badDir := dirWithUnauthorizedHello(t)
		var out, errOut bytes.Buffer
		if code := Run([]string{"stop"}, ServeOptions{Dir: badDir}, &out, &errOut); code != 1 {
			t.Fatalf("stop exit = %d, want 1 (stdout=%q stderr=%q)", code, out.String(), errOut.String())
		}
		if !strings.Contains(errOut.String(), "bad token") {
			t.Fatalf("stop stderr = %q, want the host's own refusal", errOut.String())
		}
		if strings.Contains(errOut.String(), "no running host") {
			t.Fatalf("stop stderr = %q, must not claim no host is running", errOut.String())
		}
		if out.Len() != 0 {
			t.Fatalf("stop wrote to stdout: %q", out.String())
		}
	})
}

// dirWithUnauthorizedHello builds a state directory holding a v2-shaped state
// file and a scripted host whose hello answers ERR_UNAUTHORIZED.
func dirWithUnauthorizedHello(t *testing.T) string {
	t.Helper()
	h, dir := startScriptedHost(t)
	h.onHello(func(c *scriptedConn, f scriptedFrame) {
		c.respondError(f.ID, hostapi.NewError(hostapi.ErrCodeUnauthorized, "bad token"))
	})
	if err := hostpath.WriteState(dir, hostpath.State{
		PID: 5151, Version: 2, StartedAt: time.Now().UTC(), Socket: hostpath.SocketPath(dir),
	}); err != nil {
		t.Fatalf("write state: %v", err)
	}
	return dir
}
