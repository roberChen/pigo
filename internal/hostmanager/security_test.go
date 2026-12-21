// This file holds the remote-security contract tests (spec-host-standard-
// interface §5.4, §4.2, TC-SEC-001..004/012/013/016/020, TC-PERM-021/035): the
// cwd allowlist and its real-path comparison, the invoke command policy, the
// observer capability matrix and the runtime deny-side-effects switch.
package hostmanager

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
)

// TestHttpCwdAllowlistAndEscape is TC-SEC-012: the default allowlist is the
// host's startup directory, an explicit allowlist admits its real subtree only,
// symlinks and ".." are compared after resolution, resume re-validates the
// effective cwd and list filters out-of-allowlist sessions.
func TestHttpCwdAllowlistAndEscape(t *testing.T) {
	t.Run("default allowlist is the startup dir", func(t *testing.T) {
		f := newFixture(t)
		other := t.TempDir()
		lease := f.hello(f.m.NewHTTPPrincipal("conn-http", hostapi.RoleOwner))

		// The startup directory is allowed, an explicit other directory is not.
		if _, err := createWith(f, lease, hostapi.WireSessionCreateParams{Cwd: f.cwd}); err != nil {
			t.Fatalf("create in the startup dir: %v", err)
		}
		if _, err := createWith(f, lease, hostapi.WireSessionCreateParams{Cwd: other}); errCodeOf(t, err) != hostapi.ErrCodeForbidden {
			t.Fatalf("create outside the default allowlist: code = %d, want forbidden", errCodeOf(t, err))
		}
		// An empty cwd resolves to the startup dir, which is allowed.
		res, err := createWith(f, lease, hostapi.WireSessionCreateParams{})
		if err != nil {
			t.Fatalf("create with empty cwd: %v", err)
		}
		if got, want := res.Session.Cwd, resolvedCwd(t, f.cwd); got != want {
			t.Fatalf("empty cwd = %q, want the startup dir %q", got, want)
		}
		// ".." leaves the allowlist.
		if _, err := createWith(f, lease, hostapi.WireSessionCreateParams{Cwd: filepath.Join(f.cwd, "..")}); errCodeOf(t, err) != hostapi.ErrCodeForbidden {
			t.Fatalf("create with .. escaping the allowlist: code = %d, want forbidden", errCodeOf(t, err))
		}
		// A missing directory outside the allowlist is a permission error first:
		// the allowlist check precedes the existence check.
		if _, err := createWith(f, lease, hostapi.WireSessionCreateParams{Cwd: filepath.Join(other, "missing")}); errCodeOf(t, err) != hostapi.ErrCodeForbidden {
			t.Fatalf("create in a missing outside dir: code = %d, want forbidden", errCodeOf(t, err))
		}
		// A missing directory inside the allowlist is a parameter error.
		if _, err := createWith(f, lease, hostapi.WireSessionCreateParams{Cwd: filepath.Join(f.cwd, "missing")}); errCodeOf(t, err) != hostapi.CodeInvalidParams {
			t.Fatalf("create in a missing inside dir: code = %d, want invalid params", errCodeOf(t, err))
		}
	})

	t.Run("explicit allowlist and symlink escape", func(t *testing.T) {
		allowed := t.TempDir()
		outside := t.TempDir()
		sub := filepath.Join(allowed, "sub")
		if err := os.Mkdir(sub, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		escape := filepath.Join(allowed, "escape")
		if err := os.Symlink(outside, escape); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		f := newFixture(t, func(c *Config) { c.AllowedCwds = []string{allowed} })
		lease := f.hello(f.m.NewHTTPPrincipal("conn-http", hostapi.RoleOwner))

		if _, err := createWith(f, lease, hostapi.WireSessionCreateParams{Cwd: allowed}); err != nil {
			t.Fatalf("create in the allowed root: %v", err)
		}
		if _, err := createWith(f, lease, hostapi.WireSessionCreateParams{Cwd: sub}); err != nil {
			t.Fatalf("create in an allowed subdirectory: %v", err)
		}
		if _, err := createWith(f, lease, hostapi.WireSessionCreateParams{Cwd: escape}); errCodeOf(t, err) != hostapi.ErrCodeForbidden {
			t.Fatalf("create through a symlink leaving the allowlist: code = %d, want forbidden", errCodeOf(t, err))
		}
		if _, err := createWith(f, lease, hostapi.WireSessionCreateParams{Cwd: outside}); errCodeOf(t, err) != hostapi.ErrCodeForbidden {
			t.Fatalf("create outside the allowlist: code = %d, want forbidden", errCodeOf(t, err))
		}
		// The host's own startup dir is outside an explicit allowlist that does
		// not name it.
		if _, err := createWith(f, lease, hostapi.WireSessionCreateParams{}); errCodeOf(t, err) != hostapi.ErrCodeForbidden {
			t.Fatalf("create with empty cwd outside an explicit allowlist: code = %d, want forbidden", errCodeOf(t, err))
		}
		if _, err := createWith(f, lease, hostapi.WireSessionCreateParams{Cwd: filepath.Join(allowed, "sub", "..", "..", "elsewhere")}); errCodeOf(t, err) != hostapi.ErrCodeForbidden {
			t.Fatalf("create through a .. traversal: code = %d, want forbidden", errCodeOf(t, err))
		}
	})

	t.Run("resume and list re-validate the effective cwd", func(t *testing.T) {
		allowed := t.TempDir()
		outside := t.TempDir()
		f := newFixture(t, func(c *Config) { c.AllowedCwds = []string{allowed} })
		local := f.localLease()
		httpLease := f.hello(f.m.NewHTTPPrincipal("conn-http", hostapi.RoleOwner))

		// A local session outside the HTTP allowlist, left ownerless.
		foreign := f.create(local)
		foreignHost := f.factory.last()
		foreignHost.mutateSnapshot(func(s *agenthost.Snapshot) { s.Session.Cwd = outside })
		f.mustCall(local, hostapi.MethodClientDetach, hostapi.WireClientDetachParams{})

		// HTTP resume re-checks the session's real cwd and refuses.
		_, err := f.call(httpLease, hostapi.MethodSessionResume, hostapi.WireSessionResumeParams{
			SessionID: foreign.Session.ID, Mode: hostapi.ResumeModeOwner, Subscribe: ptrBool(false),
		})
		if got := errCodeOf(t, err); got != hostapi.ErrCodeForbidden {
			t.Fatalf("resume of an out-of-allowlist session: code = %d, want forbidden", got)
		}
		// list filters it out, while an allowed ownerless session stays visible.
		inside := f.create(local)
		insideHost := f.factory.last()
		insideHost.mutateSnapshot(func(s *agenthost.Snapshot) { s.Session.Cwd = allowed })
		f.mustCall(local, hostapi.MethodClientDetach, hostapi.WireClientDetachParams{})

		listRes := f.mustCall(httpLease, hostapi.MethodSessionList, hostapi.WireSessionListParams{}).(hostapi.WireListSessionsResult)
		gotIDs := make([]string, 0, len(listRes.Sessions))
		for _, s := range listRes.Sessions {
			gotIDs = append(gotIDs, s.ID)
		}
		if containsStr(gotIDs, foreign.Session.ID) {
			t.Fatalf("list exposed an out-of-allowlist session %s", foreign.Session.ID)
		}
		if !containsStr(gotIDs, inside.Session.ID) {
			t.Fatalf("list hid an allowed ownerless session %s: %v", inside.Session.ID, gotIDs)
		}
		// A persisted session outside the allowlist is filtered too; one inside
		// is listed.
		storedOut := writePersistedSessionAt(t, f, "stored-outside", outside, "m", "hi")
		storedIn := writePersistedSessionAt(t, f, "stored-inside", allowed, "m", "hi")
		listRes = f.mustCall(httpLease, hostapi.MethodSessionList, hostapi.WireSessionListParams{}).(hostapi.WireListSessionsResult)
		gotIDs = gotIDs[:0]
		for _, s := range listRes.Sessions {
			gotIDs = append(gotIDs, s.ID)
		}
		if containsStr(gotIDs, storedOut) {
			t.Fatalf("list exposed a persisted out-of-allowlist session %s", storedOut)
		}
		if !containsStr(gotIDs, storedIn) {
			t.Fatalf("list hid a persisted allowed session %s: %v", storedIn, gotIDs)
		}
	})

	t.Run("cwd is re-validated for observer, auto and repeat-owner resumes", func(t *testing.T) {
		allowed := t.TempDir()
		outside := t.TempDir()
		f := newFixture(t, func(c *Config) { c.AllowedCwds = []string{allowed} })
		local := f.localLease()
		httpOwner := f.hello(f.m.NewHTTPPrincipal("conn-http-own", hostapi.RoleOwner))
		httpObs := f.hello(f.m.NewHTTPPrincipal("conn-http-obs", hostapi.RoleObserver))

		// 1. An ownerless session outside the allowlist: an HTTP observer must be
		// refused before it is registered as an observer (§5.4: observer resume
		// re-validates too).
		foreign := f.create(local)
		f.factory.last().mutateSnapshot(func(s *agenthost.Snapshot) { s.Session.Cwd = outside })
		f.mustCall(local, hostapi.MethodClientDetach, hostapi.WireClientDetachParams{})
		_, err := f.call(httpObs, hostapi.MethodSessionResume, hostapi.WireSessionResumeParams{
			SessionID: foreign.Session.ID, Mode: hostapi.ResumeModeObserver, Subscribe: ptrBool(false),
		})
		if got := errCodeOf(t, err); got != hostapi.ErrCodeForbidden {
			t.Fatalf("observer resume of an out-of-allowlist session: code = %d, want forbidden", got)
		}
		s := liveSession(t, f, foreign.Session.ID)
		if containsStr(s.Observers(), httpObs) {
			t.Fatalf("a refused observer resume still registered the observer: %v", s.Observers())
		}

		// 2. An ownerless running session outside the allowlist: auto would pick
		// the observer role, but the cwd check comes first.
		running := f.create(local)
		runningHost := f.factory.last()
		runningHost.mutateSnapshot(func(s *agenthost.Snapshot) {
			s.Session.Cwd = outside
			s.Busy = true
			s.Running = true
			s.Operation = agenthost.OpPrompt
		})
		f.mustCall(local, hostapi.MethodClientDetach, hostapi.WireClientDetachParams{})
		_, err = f.call(httpOwner, hostapi.MethodSessionResume, hostapi.WireSessionResumeParams{
			SessionID: running.Session.ID, Mode: hostapi.ResumeModeAuto, Subscribe: ptrBool(false),
		})
		if got := errCodeOf(t, err); got != hostapi.ErrCodeForbidden {
			t.Fatalf("auto resume of an out-of-allowlist running session: code = %d, want forbidden", got)
		}
		if containsStr(liveSession(t, f, running.Session.ID).Observers(), httpOwner) {
			t.Fatal("the refused auto resume registered an observer")
		}

		// 3. A session the HTTP owner already owns whose effective cwd is outside
		// the allowlist: the idempotent repeat-owner resume is refused too (the
		// claim branch is not the only path that must check).
		createdOwned, err := createWith(f, httpOwner, hostapi.WireSessionCreateParams{Title: "owned", Cwd: allowed})
		if err != nil {
			t.Fatalf("HTTP owner create inside the allowlist: %v", err)
		}
		owned := createdOwned
		f.factory.last().mutateSnapshot(func(s *agenthost.Snapshot) { s.Session.Cwd = outside })
		for _, params := range []hostapi.WireSessionResumeParams{
			{SessionID: owned.Session.ID, Mode: hostapi.ResumeModeOwner, Subscribe: ptrBool(false)},
			{SessionID: owned.Session.ID, Mode: hostapi.ResumeModeAuto, Subscribe: ptrBool(false)},
			{SessionID: owned.Session.ID, Mode: hostapi.ResumeModeObserver, Subscribe: ptrBool(false)},
		} {
			_, err := f.call(httpOwner, hostapi.MethodSessionResume, params)
			if got := errCodeOf(t, err); got != hostapi.ErrCodeForbidden {
				t.Fatalf("repeat %s resume of an out-of-allowlist owned session: code = %d, want forbidden", params.Mode, got)
			}
		}
		if got := liveSession(t, f, owned.Session.ID).OwnerLease(); got != httpOwner {
			t.Fatalf("owner after the refused repeats = %q, want %q", got, httpOwner)
		}
	})
}

// TestInvokeWhitelistMatrix is TC-SEC-002/003 and the §4.2 invoke rule: the
// first whitespace-separated token is an exact allowlist match, arguments are
// ignored, an empty line is a parameter error, a missing capability answers
// ERR_UNAVAILABLE, a miss answers ERR_FORBIDDEN, /sh needs the allowlist AND the
// shell switch, /trust is never reachable remotely, and a frontend-only command
// answers ERR_UNSUPPORTED.
func TestInvokeWhitelistMatrix(t *testing.T) {
	allowed := t.TempDir()
	mk := func(t *testing.T, caps []string, mutate ...func(*Config)) (*fixture, string, string) {
		t.Helper()
		base := func(c *Config) {
			c.AllowedCwds = []string{allowed}
			c.InvokeAllow = []string{"/status"}
		}
		fns := append([]func(*Config){base}, mutate...)
		f := newFixture(t, fns...)
		lease := f.hello(f.m.NewHTTPPrincipal("conn-http", hostapi.RoleOwner, caps...))
		created, err := createWith(f, lease, hostapi.WireSessionCreateParams{Cwd: allowed})
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		f.factory.last().setInvokeOut(agenthost.Outcome{Text: "ok", Action: true})
		return f, lease, created.Session.ID
	}
	invoke := func(f *fixture, lease, id, line string) error {
		f.t.Helper()
		_, err := f.call(lease, hostapi.MethodSessionInvoke, hostapi.WireSessionInvokeParams{SessionID: id, Line: line})
		return err
	}

	invokeCap := []string{hostapi.CapInvoke}
	shellCap := []string{hostapi.CapInvoke, hostapi.CapShell}

	f, lease, id := mk(t, invokeCap)
	// A whitelisted token runs; its arguments are ignored.
	if err := invoke(f, lease, id, "/status"); err != nil {
		t.Fatalf("invoke /status: %v", err)
	}
	if err := invoke(f, lease, id, "/status now please"); err != nil {
		t.Fatalf("invoke /status with arguments: %v", err)
	}
	if err := invoke(f, lease, id, "   /status"); err != nil {
		t.Fatalf("invoke /status with leading spaces: %v", err)
	}
	// The match is exact on the first token.
	for _, line := range []string{"/statusx", "/STATUS", "/status/extra", "/sh ls", "/help"} {
		if err := invoke(f, lease, id, line); errCodeOf(t, err) != hostapi.ErrCodeForbidden {
			t.Fatalf("invoke %q: code = %d, want forbidden", line, errCodeOf(t, err))
		}
	}
	// An empty line (or only whitespace) is a parameter error.
	for _, line := range []string{"", "   "} {
		if err := invoke(f, lease, id, line); errCodeOf(t, err) != hostapi.CodeInvalidParams {
			t.Fatalf("invoke %q: code = %d, want invalid params", line, errCodeOf(t, err))
		}
	}
	// No invoke capability → ERR_UNAVAILABLE (not forbidden).
	plain := f.hello(f.m.NewHTTPPrincipal("conn-plain", hostapi.RoleOwner))
	if err := invoke(f, plain, id, "/status"); errCodeOf(t, err) != hostapi.ErrCodeUnavailable {
		t.Fatalf("invoke without the capability: code = %d, want unavailable", errCodeOf(t, err))
	}

	// /trust is never reachable remotely, even when it is named in the allowlist.
	f2, lease2, id2 := mk(t, invokeCap, func(c *Config) { c.InvokeAllow = []string{"/status", "/trust"} })
	if err := invoke(f2, lease2, id2, "/trust on"); errCodeOf(t, err) != hostapi.ErrCodeForbidden {
		t.Fatalf("invoke /trust with it allowlisted: code = %d, want forbidden", errCodeOf(t, err))
	}

	// /sh is a three-way AND: the allowlist entry, the --http-allow-shell switch
	// and the shell capability must all be present. The capability is the
	// token's shell grant (CapabilitiesInvoke + CapabilitiesShell), not merely
	// "the shell switch is on for this host" — §3.4/§4.2 give the token the
	// shell surface and §6.2 re-checks it at the router, so an invoke-only token
	// can never reach the line even when the host allows shell and /sh is
	// allowlisted. The stricter rule is deliberate; it is pinned by f6 below.
	f3, lease3, id3 := mk(t, shellCap, func(c *Config) { c.InvokeAllow = []string{"/sh"}; c.AllowShell = true })
	if err := invoke(f3, lease3, id3, "/sh echo hi"); err != nil {
		t.Fatalf("invoke /sh with the allowlist, the switch and the capability: %v", err)
	}
	// Allowlisted and capable, but the shell switch is off.
	f4, lease4, id4 := mk(t, shellCap, func(c *Config) { c.InvokeAllow = []string{"/sh"} })
	if err := invoke(f4, lease4, id4, "/sh echo hi"); errCodeOf(t, err) != hostapi.ErrCodeForbidden {
		t.Fatalf("invoke /sh without the shell switch: code = %d, want forbidden", errCodeOf(t, err))
	}
	// Switch on and allowlisted, but the token holds no shell capability.
	f6, lease6, id6 := mk(t, invokeCap, func(c *Config) { c.InvokeAllow = []string{"/sh"}; c.AllowShell = true })
	if err := invoke(f6, lease6, id6, "/sh echo hi"); errCodeOf(t, err) != hostapi.ErrCodeForbidden {
		t.Fatalf("invoke /sh without the shell capability: code = %d, want forbidden", errCodeOf(t, err))
	}
	// Switch on and capable, but /sh is not on the allowlist.
	f5, lease5, id5 := mk(t, shellCap, func(c *Config) { c.AllowShell = true; c.InvokeAllow = []string{"/status"} })
	if err := invoke(f5, lease5, id5, "/sh echo hi"); errCodeOf(t, err) != hostapi.ErrCodeForbidden {
		t.Fatalf("invoke /sh outside the allowlist: code = %d, want forbidden", errCodeOf(t, err))
	}

	// A bare token (no slash) still hits the slash-normalised allowlist entry, so
	// the gate lets it through and the host is the one that refuses it: the line
	// never runs as a command.
	f.factory.last().setInvokeErr(agenthost.ErrNotACommand)
	if err := invoke(f, lease, id, "status"); errCodeOf(t, err) != hostapi.ErrCodeNotACommand {
		t.Fatalf("bare token invite: code = %d, want %d", errCodeOf(t, err), hostapi.ErrCodeNotACommand)
	}

	// A frontend-only command surfaces as ERR_UNSUPPORTED from the host.
	f.factory.last().setInvokeErr(agenthost.ErrUnsupported)
	if err := invoke(f, lease, id, "/status"); errCodeOf(t, err) != hostapi.ErrCodeUnsupported {
		t.Fatalf("invoke of a frontend-only command: code = %d, want %d", errCodeOf(t, err), hostapi.ErrCodeUnsupported)
	}
	// A line the host does not know as a command surfaces as ERR_NOT_A_COMMAND.
	f.factory.last().setInvokeErr(agenthost.ErrNotACommand)
	if err := invoke(f, lease, id, "/status"); errCodeOf(t, err) != hostapi.ErrCodeNotACommand {
		t.Fatalf("invoke of an unknown command: code = %d, want %d", errCodeOf(t, err), hostapi.ErrCodeNotACommand)
	}

	// A local socket principal is unrestricted: any token is forwarded.
	fl := newFixture(t)
	local := fl.localLease()
	created := fl.create(local)
	fl.factory.last().setInvokeOut(agenthost.Outcome{Text: "ok", Action: true})
	for _, line := range []string{"/status", "/trust on", "/anything at all"} {
		if err := invoke(fl, local, created.Session.ID, line); err != nil {
			t.Fatalf("local invoke %q: %v", line, err)
		}
	}
}

// TestInvokeRequiresTheCapabilityEvenForALocalPrincipal pins m3: the invoke
// capability is checked before the local-socket exemption, so a narrowed local
// principal that lost CapInvoke answers ERR_UNAVAILABLE instead of invoking
// everything on its Local flag. A normal local principal (CapInvoke +
// InvokeAll) still invokes any command.
func TestInvokeRequiresTheCapabilityEvenForALocalPrincipal(t *testing.T) {
	f := newFixture(t)

	narrowed := f.m.NewLocalPrincipal("conn-narrowed")
	if !narrowed.Local {
		t.Fatal("test setup: NewLocalPrincipal did not build a local principal")
	}
	narrowed.Capabilities = removeCap(narrowed.Capabilities, hostapi.CapInvoke)
	if narrowed.CanInvoke() {
		t.Fatal("test setup: the narrowed principal still holds the invoke capability")
	}
	narrowLease := f.hello(narrowed)
	created := f.create(narrowLease)
	f.factory.last().setInvokeOut(agenthost.Outcome{Text: "ok", Action: true})

	_, err := f.call(narrowLease, hostapi.MethodSessionInvoke,
		hostapi.WireSessionInvokeParams{SessionID: created.Session.ID, Line: "/status"})
	if got := errCodeOf(t, err); got != hostapi.ErrCodeUnavailable {
		t.Fatalf("narrowed local principal invoke: code = %d, want unavailable (err %v)", got, err)
	}
	// Even a command that would be on a local allowlist is refused: the
	// capability gate comes first, not the Local flag.
	_, err = f.call(narrowLease, hostapi.MethodSessionInvoke,
		hostapi.WireSessionInvokeParams{SessionID: created.Session.ID, Line: "/anything at all"})
	if got := errCodeOf(t, err); got != hostapi.ErrCodeUnavailable {
		t.Fatalf("narrowed local principal invoke (other line): code = %d, want unavailable (err %v)", got, err)
	}

	// A normal local principal is unaffected: CapInvoke + InvokeAll still run
	// every command, /trust included.
	normal := f.localLease()
	normalCreated := f.create(normal)
	for _, line := range []string{"/status", "/trust on", "/anything at all"} {
		if _, err := f.call(normal, hostapi.MethodSessionInvoke,
			hostapi.WireSessionInvokeParams{SessionID: normalCreated.Session.ID, Line: line}); err != nil {
			t.Fatalf("normal local principal invoke %q: %v", line, err)
		}
	}
}

// TestObserverCapabilityMatrixAndHelloCaps is TC-SEC-001/004/013: an observer
// token is read-only, its hello announces history.page only when it may read
// history, and every write/owner method answers ERR_FORBIDDEN.
func TestObserverCapabilityMatrixAndHelloCaps(t *testing.T) {
	f := newFixture(t)
	owner := f.localLease()
	created := f.create(owner)
	id := created.Session.ID
	host := f.factory.last()
	host.setSubmit(agenthost.SubmitResult{State: agenthost.SubmitStarted, RunID: "r1"}, nil)
	emitView(host, agenthost.ViewChanged{
		History: agentcoreMessages("h1", "h2"), Complete: true, ViewRev: 2,
	})
	waitFor(t, func() bool { return hubHistoryLen(liveSession(t, f, id).hub) == 2 })

	plainP := f.m.NewHTTPPrincipal("conn-obs", hostapi.RoleObserver)
	plain := f.hello(plainP)
	withHistoryP := f.m.NewHTTPPrincipal("conn-obsh", hostapi.RoleObserver, hostapi.CapHistory)
	withHistory := f.hello(withHistoryP)

	// hello's lease-level capabilities: history.page only when history is readable.
	helloRes, err := f.m.Hello(plainP, hostapi.WireHelloParams{Version: hostapi.Version, LeaseID: plain})
	if err != nil {
		t.Fatalf("hello observer: %v", err)
	}
	if hostapi.HasCapability(helloRes.Capabilities, hostapi.CapHistoryPage) {
		t.Fatalf("observer without the history capability announces history.page: %v", helloRes.Capabilities)
	}
	if hostapi.HasCapability(helloRes.Capabilities, hostapi.CapInvoke) {
		t.Fatalf("observer announces invoke: %v", helloRes.Capabilities)
	}
	helloHist, err := f.m.Hello(withHistoryP, hostapi.WireHelloParams{Version: hostapi.Version, LeaseID: withHistory})
	if err != nil {
		t.Fatalf("hello history observer: %v", err)
	}
	if !hostapi.HasCapability(helloHist.Capabilities, hostapi.CapHistoryPage) {
		t.Fatalf("history-capable observer does not announce history.page: %v", helloHist.Capabilities)
	}
	ownerHello, err := f.m.Hello(f.m.NewHTTPPrincipal("conn-owner", hostapi.RoleOwner, hostapi.CapInvoke), hostapi.WireHelloParams{Version: hostapi.Version})
	if err != nil {
		t.Fatalf("hello owner: %v", err)
	}
	if !hostapi.HasCapability(ownerHello.Capabilities, hostapi.CapHistoryPage) ||
		!hostapi.HasCapability(ownerHello.Capabilities, hostapi.CapInvoke) {
		t.Fatalf("owner hello capabilities = %v, want history.page and invoke", ownerHello.Capabilities)
	}

	// Both observers may attach read-only.
	for _, l := range []string{plain, withHistory} {
		res := resumeResult(t, f, l, hostapi.WireSessionResumeParams{
			SessionID: id, Mode: hostapi.ResumeModeObserver, Subscribe: ptrBool(false),
		})
		if res.Role != hostapi.RoleObserver {
			t.Fatalf("observer resume role = %q", res.Role)
		}
	}
	if _, err := f.call(plain, hostapi.MethodSessionState, hostapi.WireSessionIDParams{SessionID: id}); err != nil {
		t.Fatalf("observer session.state: %v", err)
	}
	if _, err := f.call(plain, hostapi.MethodSessionList, hostapi.WireSessionListParams{}); err != nil {
		t.Fatalf("observer session.list: %v", err)
	}

	// Every write or owner-only method is forbidden for the observer.
	forbidden := []struct {
		method string
		params any
	}{
		{hostapi.MethodSessionCreate, hostapi.WireSessionCreateParams{}},
		{hostapi.MethodSessionPrompt, hostapi.WirePromptParams{SessionID: id, Text: "x", ClientPromptID: "p1"}},
		{hostapi.MethodSessionCancel, hostapi.WireSessionIDParams{SessionID: id}},
		{hostapi.MethodSessionClose, hostapi.WireSessionIDParams{SessionID: id}},
		{hostapi.MethodSessionInvoke, hostapi.WireSessionInvokeParams{SessionID: id, Line: "/status"}},
		{hostapi.MethodSessionSetModel, hostapi.WireSessionSetModelParams{SessionID: id, Model: "m"}},
		{hostapi.MethodSessionSetThinking, hostapi.WireSessionSetThinkingParams{SessionID: id, Thinking: hostapi.ThinkingHigh}},
		{hostapi.MethodSessionSetMCP, hostapi.WireSessionSetMCPParams{SessionID: id, Name: "n", On: true}},
		{hostapi.MethodSessionCompact, hostapi.WireSessionIDParams{SessionID: id}},
		{hostapi.MethodSessionRebuild, hostapi.WireSessionIDParams{SessionID: id}},
		{hostapi.MethodSessionReload, hostapi.WireSessionIDParams{SessionID: id}},
		{hostapi.MethodSessionView, hostapi.WireSessionIDParams{SessionID: id}},
		{hostapi.MethodSessionReport, hostapi.WireSessionReportParams{SessionID: id, Kind: hostapi.ReportKindStatus}},
		{hostapi.MethodSessionFetchModels, hostapi.WireSessionIDParams{SessionID: id}},
		{hostapi.MethodSessionComposePrompt, hostapi.WireComposePromptParams{SessionID: id, Prompt: "p"}},
		{hostapi.MethodSessionHistory, hostapi.WireSessionHistoryParams{SessionID: id}},
		{hostapi.MethodSessionResume, hostapi.WireSessionResumeParams{SessionID: id, Mode: hostapi.ResumeModeOwner, Subscribe: ptrBool(false)}},
		{hostapi.MethodHostShutdown, struct{}{}},
		{hostapi.MethodToolAttach, hostapi.WireToolAttachParams{CallID: "c1"}},
	}
	for _, c := range forbidden {
		_, err := f.call(plain, c.method, c.params)
		want := hostapi.ErrCodeForbidden
		if c.method == hostapi.MethodToolAttach {
			// tool.attach is a P7 capability: not granted answers ERR_UNAVAILABLE.
			want = hostapi.ErrCodeUnavailable
		}
		if got := errCodeOf(t, err); got != want {
			t.Fatalf("observer %s: code = %d, want %d", c.method, got, want)
		}
	}

	// The history-capable observer reads history, and still cannot view the idle
	// session view (owner only).
	if _, err := f.call(withHistory, hostapi.MethodSessionHistory, hostapi.WireSessionHistoryParams{SessionID: id}); err != nil {
		t.Fatalf("history-capable observer session.history: %v", err)
	}
	if _, err := f.call(withHistory, hostapi.MethodSessionView, hostapi.WireSessionIDParams{SessionID: id}); errCodeOf(t, err) != hostapi.ErrCodeForbidden {
		t.Fatalf("history-capable observer session.view: code = %d, want forbidden", errCodeOf(t, err))
	}
}

// TestDenySideEffectsRuntimeMatrix is TC-PERM-021/035 and TC-SEC-020's manager
// half: the deny switch follows the owner's transport at runtime — a local
// owner gets false, an HTTP owner and an ownerless session get the host flag,
// never false — and every create/resume/takeover sets it before returning,
// before the ownership flip is visible.
func TestDenySideEffectsRuntimeMatrix(t *testing.T) {
	allowed := t.TempDir()
	f := newFixture(t, func(c *Config) {
		c.AllowedCwds = []string{allowed}
		c.DenySideEffects = true
		c.Approve = true
	})

	// A local owner starts with false before create returns, even with the host
	// flag on, and Approve reaches the local Spec.
	local := f.localLease()
	f.create(local)
	localHost := f.factory.last()
	if trace := localHost.denyTrace(); len(trace) == 0 || trace[0] != false {
		t.Fatalf("local create deny trace = %v, want a leading false before create returned", trace)
	}
	if cfg := f.factory.lastConfig(); !cfg.Approve || cfg.DenySideEffects {
		t.Fatalf("local create config = %+v, want Approve=true DenySideEffects=false", cfg)
	}

	// An HTTP owner gets the flag, and its Spec never inherits --approve.
	httpLease := f.hello(f.m.NewHTTPPrincipal("conn-http", hostapi.RoleOwner))
	created, err := createWith(f, httpLease, hostapi.WireSessionCreateParams{Cwd: allowed})
	if err != nil {
		t.Fatalf("http create: %v", err)
	}
	httpHost := f.factory.last()
	if trace := httpHost.denyTrace(); len(trace) == 0 || trace[0] != true {
		t.Fatalf("http create deny trace = %v, want a leading true before create returned", trace)
	}
	if cfg := f.factory.lastConfig(); cfg.Approve || !cfg.DenySideEffects {
		t.Fatalf("http create config = %+v, want Approve=false DenySideEffects=true", cfg)
	}
	id := created.Session.ID
	s := liveSession(t, f, id)

	// Ordering on release: deny is flipped and grants are cleared while the
	// session is still seen as owned; it becomes ownerless only afterwards.
	var (
		ownerAtDeny   = "unset"
		ownerAtGrants = "unset"
	)
	httpHost.setOnDeny(func(bool) { ownerAtDeny = s.OwnerLease() })
	httpHost.setOnClearGrants(func() { ownerAtGrants = s.OwnerLease() })
	f.mustCall(httpLease, hostapi.MethodSessionDetach, hostapi.WireSessionDetachParams{SessionID: id})
	if ownerAtDeny != httpLease {
		t.Fatalf("owner visible during the deny flip = %q, want the owner %q (still owned until the flip ends)", ownerAtDeny, httpLease)
	}
	if ownerAtGrants != httpLease {
		t.Fatalf("owner visible during ClearSessionGrants = %q, want the owner %q", ownerAtGrants, httpLease)
	}
	if trace := httpHost.denyTrace(); trace[len(trace)-1] != true {
		t.Fatalf("deny trace on ownerless = %v, want the host flag true (never false)", trace)
	}
	if httpHost.grantsCleared() == 0 {
		t.Fatal("releasing the owner did not clear the session grants")
	}
	if s.OwnerLease() != "" {
		t.Fatalf("owner after detach = %q, want ownerless", s.OwnerLease())
	}

	// A local owner taking over the ownerless session flips the policy to false.
	takeover := resumeResult(t, f, local, hostapi.WireSessionResumeParams{
		SessionID: id, Mode: hostapi.ResumeModeOwner, Subscribe: ptrBool(false),
	})
	if takeover.Role != hostapi.RoleOwner {
		t.Fatalf("local takeover role = %q", takeover.Role)
	}
	if trace := httpHost.denyTrace(); trace[len(trace)-1] != false {
		t.Fatalf("deny trace after local takeover = %v, want trailing false", trace)
	}
	// A takeover clears the previous owner's grants too.
	before := httpHost.grantsCleared()

	// Handing the session back to an HTTP owner flips it to the flag again.
	f.mustCall(local, hostapi.MethodSessionDetach, hostapi.WireSessionDetachParams{SessionID: id})
	httpTakeover := resumeResult(t, f, httpLease, hostapi.WireSessionResumeParams{
		SessionID: id, Mode: hostapi.ResumeModeOwner, Subscribe: ptrBool(false),
	})
	if httpTakeover.Role != hostapi.RoleOwner {
		t.Fatalf("http takeover role = %q", httpTakeover.Role)
	}
	if trace := httpHost.denyTrace(); trace[len(trace)-1] != true {
		t.Fatalf("deny trace after http takeover = %v, want trailing true", trace)
	}
	if httpHost.grantsCleared() <= before {
		t.Fatalf("grants cleared on release+takeover = %d, want more than %d (both the detach and the takeover clear)", httpHost.grantsCleared(), before)
	}

	// A lease release (the socket-EOF path) is ownerless too: the flag stays on.
	f.m.ReleaseLease(httpLease)
	if trace := httpHost.denyTrace(); trace[len(trace)-1] != true {
		t.Fatalf("deny trace after lease release = %v, want the host flag true", trace)
	}
}

// TestPromptWirePathNeverUsesLocalImageParsing is TC-SEC-011/016: the wire
// prompt path never hands the prompt text to the host's local image parser —
// the manager builds structured Content from `text` itself — and a markdown
// image reference in `text` stays plain text.
func TestPromptWirePathNeverUsesLocalImageParsing(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	host := f.factory.last()
	host.setSubmit(agenthost.SubmitResult{State: agenthost.SubmitStarted, RunID: "r1"}, nil)

	// A text-only wire prompt: the manager must construct the single text block
	// so the host takes its structured path and never parses the text.
	if _, err := f.call(lease, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
		SessionID: created.Session.ID, ClientPromptID: "p-img",
		Text: "look ![x](/etc/passwd) and @image:/etc/shadow",
	}); err != nil {
		t.Fatalf("prompt: %v", err)
	}
	reqs := host.submitRequests()
	if len(reqs) != 1 {
		t.Fatalf("host saw %d submits, want 1", len(reqs))
	}
	req := reqs[0]
	if len(req.Content) == 0 {
		t.Fatalf("text-only wire prompt reached the host with an empty Content (%q as Raw): the host would parse local image paths on the wire path (TC-SEC-011/016)", req.Raw)
	}
	if len(req.Content) != 1 {
		t.Fatalf("text-only wire prompt content = %d blocks, want one text block", len(req.Content))
	}
	text, ok := req.Content[0].(agentcore.TextContent)
	if !ok {
		t.Fatalf("text-only wire prompt content[0] = %T, want a text block", req.Content[0])
	}
	if want := "look ![x](/etc/passwd) and @image:/etc/shadow"; text.Text != want {
		t.Fatalf("text block = %q, want the prompt text verbatim", text.Text)
	}
}

// TestEmptyPromptIsRejected is TC-PROMPT-001's all-empty case and §4.9 item 5a:
// `text` and `content` must not both be empty.
func TestEmptyPromptIsRejected(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	host := f.factory.last()
	host.setSubmit(agenthost.SubmitResult{State: agenthost.SubmitStarted, RunID: "r1"}, nil)

	_, err := f.call(lease, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
		SessionID: created.Session.ID, ClientPromptID: "p-empty",
	})
	if got := errCodeOf(t, err); got != hostapi.CodeInvalidParams {
		t.Fatalf("prompt with empty text and empty content: code = %d, want %d", got, hostapi.CodeInvalidParams)
	}
	if reqs := host.submitRequests(); len(reqs) != 0 {
		t.Fatalf("an empty prompt reached the host (%d submits)", len(reqs))
	}
}

// TestTextAndContentDisplayDefault is TC-PROMPT-001's display rule: with both
// `text` and `content`, `text` is only the display/placeholder default and is
// not appended to the message content.
func TestTextAndContentDisplayDefault(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	host := f.factory.last()
	host.setSubmit(agenthost.SubmitResult{State: agenthost.SubmitStarted, RunID: "r1"}, nil)

	if _, err := f.call(lease, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
		SessionID: created.Session.ID, ClientPromptID: "p-both",
		Text:    "the display text",
		Content: hostapi.WireContentList{{Type: "text", Text: "the real content"}},
	}); err != nil {
		t.Fatalf("prompt: %v", err)
	}
	req := host.submitRequests()[0]
	if got := len(req.Content); got != 1 {
		t.Fatalf("content blocks = %d, want the single supplied block (text must not be appended)", got)
	}
	if tc, ok := req.Content[0].(agentcore.TextContent); !ok || tc.Text != "the real content" {
		t.Fatalf("content[0] = %#v, want the supplied block", req.Content[0])
	}
	// `display` is passed through untouched; when it is omitted the host falls
	// back to Raw, which the manager set to `text` (§4.9 item 5).
	if req.Display != "" || req.Raw != "the display text" {
		t.Fatalf("display/raw = %q/%q, want them empty/the text value so the host defaults display to text", req.Display, req.Raw)
	}

	// An explicit display wins.
	if _, err := f.call(lease, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
		SessionID: created.Session.ID, ClientPromptID: "p-display",
		Text: "t", Display: "shown", Content: hostapi.WireContentList{{Type: "text", Text: "body"}},
	}); err != nil {
		t.Fatalf("prompt: %v", err)
	}
	if got := host.submitRequests()[1].Display; got != "shown" {
		t.Fatalf("display = %q, want the supplied value", got)
	}

	// Without text, Raw is empty: the host then defaults the display to the
	// first text block's summary.
	if _, err := f.call(lease, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
		SessionID: created.Session.ID, ClientPromptID: "p-content",
		Content: hostapi.WireContentList{{Type: "text", Text: "only content"}},
	}); err != nil {
		t.Fatalf("prompt: %v", err)
	}
	req = host.submitRequests()[2]
	if req.Display != "" || req.Raw != "" {
		t.Fatalf("content-only display/raw = %q/%q, want both empty so the host uses the first text block summary", req.Display, req.Raw)
	}
}

// TestSkillAndContentOrdering is TC-PROMPT-001: the manager passes the skill
// selection through as SubmitRequest.Skills and leaves the rendering to the
// host's structured branch (D15: skills are one leading text block there). The
// manager itself neither calls ComposePrompt nor touches the supplied content
// blocks: req.Content is exactly the two blocks the client sent, in order, and
// req.Raw stays `text` purely as the host's display fallback.
func TestSkillAndContentOrdering(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	host := f.factory.last()
	host.setSubmit(agenthost.SubmitResult{State: agenthost.SubmitStarted, RunID: "r1"}, nil)

	if _, err := f.call(lease, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
		SessionID: created.Session.ID, ClientPromptID: "p-skills",
		Text:    "display only",
		Skills:  []hostapi.WireSkillSelection{{Name: "s", Args: []string{"a", "b"}}},
		Content: hostapi.WireContentList{{Type: "text", Text: "first"}, {Type: "text", Text: "second"}},
	}); err != nil {
		t.Fatalf("prompt: %v", err)
	}
	req := host.submitRequests()[0]

	// The supplied content is the message, verbatim and in order: no skill frame
	// is spliced into it and the display-only text is not appended.
	if len(req.Content) != 2 {
		t.Fatalf("content blocks = %d, want exactly the 2 supplied blocks: %#v", len(req.Content), req.Content)
	}
	want := []string{"first", "second"}
	for i, w := range want {
		tc, ok := req.Content[i].(agentcore.TextContent)
		if !ok || tc.Text != w {
			t.Fatalf("content[%d] = %#v, want %q", i, req.Content[i], w)
		}
	}

	// The skill selection travels in req.Skills (the host renders the leading
	// skill block), with its arguments intact.
	if len(req.Skills) != 1 {
		t.Fatalf("req.Skills = %+v, want the one selected skill passed through", req.Skills)
	}
	if req.Skills[0].Name != "s" {
		t.Fatalf("req.Skills[0].Name = %q, want %q", req.Skills[0].Name, "s")
	}
	if got := strings.Join(req.Skills[0].Args, ","); got != "a,b" {
		t.Fatalf("req.Skills[0].Args = %q, want the caller's args [a b]", got)
	}

	// Raw keeps the prompt text for the host's display fallback; it is not a
	// content block.
	if req.Raw != "display only" {
		t.Fatalf("req.Raw = %q, want the caller's text", req.Raw)
	}
	// The manager never merges skill frames itself: ComposePrompt is the helper
	// that returns one stitched string, so calling it here would reintroduce the
	// duplicate-text bug.
	if n := host.composeCount(); n != 0 {
		t.Fatalf("the wire prompt path called ComposePrompt %d times, want 0 (skills are rendered by the host)", n)
	}
}

// TestContentOnlyAndTextOnlyPromptsReachTheHostStructured is TC-SEC-016's
// "content 为空但 text 含路径" case for a content-only prompt too: every wire
// prompt reaches the host with structured Content, so the host's
// ui.BuildUserContent branch is never taken for either shape. A skill selection
// does not make an empty prompt valid: text and content must not both be empty
// (TC-PROMPT-001), even when skills are given, and the host is never called.
func TestContentOnlyAndTextOnlyPromptsReachTheHostStructured(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	host := f.factory.last()
	host.setSubmit(agenthost.SubmitResult{State: agenthost.SubmitStarted, RunID: "r1"}, nil)

	if _, err := f.call(lease, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
		SessionID: created.Session.ID, ClientPromptID: "p1",
		Text: "plain text with ![a](b) and @image:/etc/hosts",
	}); err != nil {
		t.Fatalf("text-only prompt: %v", err)
	}
	if _, err := f.call(lease, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
		SessionID: created.Session.ID, ClientPromptID: "p2",
		Content: hostapi.WireContentList{{Type: "text", Text: "![a](/etc/passwd)"}},
	}); err != nil {
		t.Fatalf("content-only prompt: %v", err)
	}
	for i, req := range host.submitRequests() {
		if len(req.Content) == 0 {
			t.Fatalf("submit %d reached the host with an empty Content (Raw=%q): the host would parse local image paths", i, req.Raw)
		}
	}

	// Skill-only (empty text, empty content): a skill selection annotates a
	// message, it is not one. The prompt is a parameter error and never reaches
	// the host.
	before := len(host.submitRequests())
	for _, tc := range []struct {
		name   string
		text   string
		skills []hostapi.WireSkillSelection
	}{
		{"whitespace text plus a skill", "   ", []hostapi.WireSkillSelection{{Name: "s"}}},
		{"no text plus a skill", "", []hostapi.WireSkillSelection{{Name: "s", Args: []string{"a"}}}},
		{"no text and no skill", "", nil},
	} {
		_, err := f.call(lease, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
			SessionID: created.Session.ID, ClientPromptID: "p-empty-" + tc.name,
			Text: tc.text, Skills: tc.skills,
		})
		if got := errCodeOf(t, err); got != hostapi.CodeInvalidParams {
			t.Fatalf("%s: code = %d, want %d (INVALID_PARAMS)", tc.name, got, hostapi.CodeInvalidParams)
		}
	}
	if got := len(host.submitRequests()); got != before {
		t.Fatalf("host saw %d submits for empty prompts, want it never called", got-before)
	}
}

// TestWirePromptSkillsReachTheHostWithoutDuplicatingText is the regression test
// for the earlier bug where the manager called ComposePrompt and stitched its
// single-string result back into Content: with `skills` + `text` (no content)
// the message must be exactly one text block, and with `skills` + `text` +
// `content` the message must be exactly the content blocks (`text` is display
// only). In both shapes the skill selection is carried in req.Skills and the
// manager never calls ComposePrompt.
func TestWirePromptSkillsReachTheHostWithoutDuplicatingText(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	host := f.factory.last()
	host.setSubmit(agenthost.SubmitResult{State: agenthost.SubmitStarted, RunID: "r1"}, nil)

	// skills + text, no content: text becomes the one content block.
	if _, err := f.call(lease, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
		SessionID: created.Session.ID, ClientPromptID: "p-skill-text",
		Text:   "review my change",
		Skills: []hostapi.WireSkillSelection{{Name: "review", Args: []string{"diff"}}},
	}); err != nil {
		t.Fatalf("skills+text prompt: %v", err)
	}
	req := host.submitRequests()[0]
	if len(req.Content) != 1 {
		t.Fatalf("skills+text: content blocks = %d, want 1 (text must not be duplicated): %#v", len(req.Content), req.Content)
	}
	if tc, ok := req.Content[0].(agentcore.TextContent); !ok || tc.Text != "review my change" {
		t.Fatalf("skills+text: content[0] = %#v, want the prompt text once", req.Content[0])
	}
	if len(req.Skills) != 1 || req.Skills[0].Name != "review" || len(req.Skills[0].Args) != 1 || req.Skills[0].Args[0] != "diff" {
		t.Fatalf("skills+text: req.Skills = %+v, want the selection passed through", req.Skills)
	}
	if req.Raw != "review my change" {
		t.Fatalf("skills+text: req.Raw = %q, want the display text", req.Raw)
	}

	// skills + text + content: content is the message, text is display only.
	if _, err := f.call(lease, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
		SessionID: created.Session.ID, ClientPromptID: "p-skill-text-content",
		Text:    "summary for the transcript",
		Skills:  []hostapi.WireSkillSelection{{Name: "review"}},
		Content: hostapi.WireContentList{{Type: "text", Text: "the real message"}},
	}); err != nil {
		t.Fatalf("skills+text+content prompt: %v", err)
	}
	req = host.submitRequests()[1]
	if len(req.Content) != 1 {
		t.Fatalf("skills+text+content: content blocks = %d, want exactly the content block: %#v", len(req.Content), req.Content)
	}
	if tc, ok := req.Content[0].(agentcore.TextContent); !ok || tc.Text != "the real message" {
		t.Fatalf("skills+text+content: content[0] = %#v, want the supplied content block (text is display only)", req.Content[0])
	}
	if len(req.Skills) != 1 || req.Skills[0].Name != "review" {
		t.Fatalf("skills+text+content: req.Skills = %+v, want the selection passed through", req.Skills)
	}
	if req.Raw != "summary for the transcript" {
		t.Fatalf("skills+text+content: req.Raw = %q, want the display text", req.Raw)
	}

	if n := host.composeCount(); n != 0 {
		t.Fatalf("the wire prompt path called ComposePrompt %d times, want 0", n)
	}
}

// TestInlineImageMimeAndPathForms is TC-PROMPT-002's validation half: an image
// block must carry inline base64 data and a supported mime type, local path
// forms and non-base64 payloads are refused with INVALID_PARAMS (never echoing
// the offending value), unknown block types are refused, aliases such as
// image/jpg are accepted and normalized, and an oversized count or size is
// ERR_PAYLOAD_TOO_LARGE — checked before the per-block format so an over-budget
// request is never answered with a format complaint.
func TestInlineImageMimeAndPathForms(t *testing.T) {
	// Format cases run against the default envelope so only the block format is
	// under test; the envelope cases use a tight budget of their own below.
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	host := f.factory.last()
	host.setSubmit(agenthost.SubmitResult{State: agenthost.SubmitStarted, RunID: "r1"}, nil)

	cases := []struct {
		name    string
		content hostapi.WireContentList
		want    int
		// secret, when set, must not appear in the error message.
		secret string
	}{
		{"image without data", hostapi.WireContentList{{Type: "image", MimeType: "image/png"}}, hostapi.CodeInvalidParams, ""},
		{"image without mime", hostapi.WireContentList{{Type: "image", ImageData: "AAAA"}}, hostapi.CodeInvalidParams, ""},
		{"image with a path-shaped field", hostapi.WireContentList{{Type: "image", MimeType: "image/png", ImageData: "/etc/passwd"}}, hostapi.CodeInvalidParams, "/etc/passwd"},
		{"image with a file URL", hostapi.WireContentList{{Type: "image", MimeType: "image/png", ImageData: "file:///etc/passwd"}}, hostapi.CodeInvalidParams, "file:///etc/passwd"},
		{"image with an http URL", hostapi.WireContentList{{Type: "image", MimeType: "image/png", ImageData: "https://example.com/a.png"}}, hostapi.CodeInvalidParams, "example.com"},
		{"image with malformed base64", hostapi.WireContentList{{Type: "image", MimeType: "image/png", ImageData: "AAAA*not-base64*"}}, hostapi.CodeInvalidParams, "not-base64"},
		{"image with a padded-wrong base64 tail", hostapi.WireContentList{{Type: "image", MimeType: "image/png", ImageData: "A==="}}, hostapi.CodeInvalidParams, ""},
		{"image with a truncated base64 payload", hostapi.WireContentList{{Type: "image", MimeType: "image/png", ImageData: "abc"}}, hostapi.CodeInvalidParams, ""},
		{"image with a base64url payload", hostapi.WireContentList{{Type: "image", MimeType: "image/png", ImageData: "ab-_"}}, hostapi.CodeInvalidParams, ""},
		{"unsupported image mime", hostapi.WireContentList{{Type: "image", MimeType: "image/bmp", ImageData: "AAAA"}}, hostapi.CodeInvalidParams, "image/bmp"},
		{"non-image mime", hostapi.WireContentList{{Type: "image", MimeType: "application/pdf", ImageData: "AAAA"}}, hostapi.CodeInvalidParams, "application/pdf"},
		{"svg is not an inline raster", hostapi.WireContentList{{Type: "image", MimeType: "image/svg+xml", ImageData: "AAAA"}}, hostapi.CodeInvalidParams, "svg"},
		{"unknown block type", hostapi.WireContentList{{Type: "audio", Text: "x"}}, hostapi.CodeInvalidParams, ""},
		{"text blocks are free-form", hostapi.WireContentList{{Type: "text", Text: "![x](/etc/passwd)"}}, 0, ""},
	}
	for i, tc := range cases {
		before := len(host.submitRequests())
		_, err := f.call(lease, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
			SessionID: created.Session.ID, ClientPromptID: "p-img-" + tc.name, Content: tc.content, Text: tc.name,
		})
		if tc.want == 0 {
			if err != nil {
				t.Fatalf("%s: unexpected error %v", tc.name, err)
			}
			if got := len(host.submitRequests()); got != before+1 {
				t.Fatalf("%s: host saw %d new submits, want 1", tc.name, got-before)
			}
			continue
		}
		if got := errCodeOf(t, err); got != tc.want {
			t.Fatalf("%s (#%d): code = %d, want %d", tc.name, i, got, tc.want)
		}
		if got := len(host.submitRequests()); got != before {
			t.Fatalf("%s: a rejected prompt reached the host", tc.name)
		}
		if tc.secret != "" && err != nil && strings.Contains(err.Error(), tc.secret) {
			t.Fatalf("%s: the error message echoed the offending value %q: %v", tc.name, tc.secret, err)
		}
	}

	// A valid inline image reaches the host as an image block with its data
	// intact, after the text block.
	before := len(host.submitRequests())
	if _, err := f.call(lease, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
		SessionID: created.Session.ID, ClientPromptID: "p-inline",
		Content: hostapi.WireContentList{
			{Type: "text", Text: "look"},
			{Type: "image", ImageData: "QUJD", MimeType: "image/png"},
		},
	}); err != nil {
		t.Fatalf("inline image prompt: %v", err)
	}
	req := host.submitRequests()[before]
	if len(req.Content) != 2 {
		t.Fatalf("content blocks = %d, want text then image", len(req.Content))
	}
	img, ok := req.Content[1].(agentcore.ImageContent)
	if !ok || img.Data != "QUJD" || img.MimeType != "image/png" {
		t.Fatalf("image block = %#v, want the inline data and mime", req.Content[1])
	}

	// MIME aliases and parameterized types are accepted and normalized to the
	// registered name the provider adapters put on the wire.
	mimeCases := []struct{ given, want string }{
		{"image/jpg", "image/jpeg"},
		{"IMAGE/JPG", "image/jpeg"},
		{"image/pjpeg", "image/jpeg"},
		{"image/jpeg; charset=binary", "image/jpeg"},
		{"image/x-png", "image/png"},
		{"image/webp", "image/webp"},
		{"image/x-webp", "image/webp"},
		{"image/gif", "image/gif"},
		{"image/PNG", "image/png"},
	}
	for i, tc := range mimeCases {
		n := len(host.submitRequests())
		_, err := f.call(lease, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
			SessionID: created.Session.ID, ClientPromptID: "p-mime-" + tc.given,
			Text: "m" + tc.given,
			Content: hostapi.WireContentList{
				{Type: "image", ImageData: "QUJD", MimeType: tc.given},
			},
		})
		if err != nil {
			t.Fatalf("mime %q: unexpected error %v", tc.given, err)
		}
		req := host.submitRequests()[n]
		img, ok := req.Content[0].(agentcore.ImageContent)
		if !ok {
			t.Fatalf("mime %q: content[0] = %#v, want an image block", tc.given, req.Content[0])
		}
		if img.MimeType != tc.want {
			t.Fatalf("mime %q (#%d) normalized to %q, want %q", tc.given, i, img.MimeType, tc.want)
		}
		if img.Data != "QUJD" {
			t.Fatalf("mime %q: image data = %q, want the inline base64 payload", tc.given, img.Data)
		}
	}

	// The envelope limits (count, then total bytes) are checked before the
	// per-block format, so an over-budget request is ERR_PAYLOAD_TOO_LARGE even
	// when every block is also malformed.
	limits := hostapi.DefaultLimits()
	limits.MaxInlineImages = 2
	limits.MaxInlineImageBytes = 16
	env := newFixture(t, func(c *Config) { c.Limits = limits })
	envLease := env.localLease()
	envCreated := env.create(envLease)
	envHost := env.factory.last()
	envHost.setSubmit(agenthost.SubmitResult{State: agenthost.SubmitStarted, RunID: "r1"}, nil)

	envCases := []struct {
		name    string
		content hostapi.WireContentList
		want    int
	}{
		{"too many valid images", hostapi.WireContentList{
			{Type: "image", ImageData: "AA", MimeType: "image/png"},
			{Type: "image", ImageData: "AA", MimeType: "image/png"},
			{Type: "image", ImageData: "AA", MimeType: "image/png"},
		}, hostapi.ErrCodePayloadTooLarge},
		{"too many malformed images", hostapi.WireContentList{
			{Type: "image", ImageData: "/etc/passwd", MimeType: "image/bmp"},
			{Type: "image", ImageData: "/etc/passwd", MimeType: "image/bmp"},
			{Type: "image", ImageData: "/etc/passwd", MimeType: "image/bmp"},
		}, hostapi.ErrCodePayloadTooLarge},
		{"total image bytes over budget", hostapi.WireContentList{
			{Type: "image", ImageData: strings.Repeat("A", 20), MimeType: "image/png"},
		}, hostapi.ErrCodePayloadTooLarge},
		{"byte budget with an unsupported mime", hostapi.WireContentList{
			{Type: "image", ImageData: strings.Repeat("A", 20), MimeType: "application/pdf"},
		}, hostapi.ErrCodePayloadTooLarge},
		{"at both budgets", hostapi.WireContentList{
			{Type: "image", ImageData: strings.Repeat("A", 8), MimeType: "image/png"},
			{Type: "image", ImageData: strings.Repeat("A", 8), MimeType: "image/jpg"},
		}, 0},
		{"over the byte budget by one", hostapi.WireContentList{
			{Type: "image", ImageData: strings.Repeat("A", 16) + "AA", MimeType: "image/png"},
		}, hostapi.ErrCodePayloadTooLarge},
	}
	for _, tc := range envCases {
		n := len(envHost.submitRequests())
		_, err := env.call(envLease, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
			SessionID: envCreated.Session.ID, ClientPromptID: "p-env-" + tc.name,
			Text: tc.name, Content: tc.content,
		})
		if tc.want == 0 {
			if err != nil {
				t.Fatalf("%s: unexpected error %v", tc.name, err)
			}
			if got := len(envHost.submitRequests()); got != n+1 {
				t.Fatalf("%s: host saw %d new submits, want 1", tc.name, got-n)
			}
			continue
		}
		if got := errCodeOf(t, err); got != tc.want {
			t.Fatalf("%s: code = %d, want %d", tc.name, got, tc.want)
		}
		if got := len(envHost.submitRequests()); got != n {
			t.Fatalf("%s: an over-budget prompt reached the host", tc.name)
		}
	}
}

// TestCrossPrincipalIsolation is TC-SEC-007: two owner tokens are two
// principals. Each owns its own sessions, cannot see or control the other's,
// neither's detach disturbs the other, and an ownerless or persisted session is
// visible and claimable by either (which is what makes hand-over possible).
func TestCrossPrincipalIsolation(t *testing.T) {
	f := newFixture(t)
	aLease := f.hello(f.m.NewHTTPPrincipal("conn-a", hostapi.RoleOwner))
	bLease := f.hello(f.m.NewHTTPPrincipal("conn-b", hostapi.RoleOwner))

	aCreated := f.create(aLease)
	aHost := f.factory.last()
	aSub, _ := f.m.Subscription(aCreated.SubscriptionID)
	bCreated := f.create(bLease)
	bHost := f.factory.last()
	bSub, _ := f.m.Subscription(bCreated.SubscriptionID)
	aHost.setSubmit(agenthost.SubmitResult{State: agenthost.SubmitStarted, RunID: "ra"}, nil)
	bHost.setSubmit(agenthost.SubmitResult{State: agenthost.SubmitStarted, RunID: "rb"}, nil)

	if _, err := f.call(aLease, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
		SessionID: aCreated.Session.ID, Text: "a's prompt", ClientPromptID: "pa",
	}); err != nil {
		t.Fatalf("a prompt: %v", err)
	}
	if _, err := f.call(bLease, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
		SessionID: bCreated.Session.ID, Text: "b's prompt", ClientPromptID: "pb",
	}); err != nil {
		t.Fatalf("b prompt: %v", err)
	}

	ids := func(lease string) []string {
		t.Helper()
		res := f.mustCall(lease, hostapi.MethodSessionList, hostapi.WireSessionListParams{}).(hostapi.WireListSessionsResult)
		out := make([]string, 0, len(res.Sessions))
		for _, s := range res.Sessions {
			out = append(out, s.ID)
		}
		return out
	}
	if got := ids(aLease); len(got) != 1 || got[0] != aCreated.Session.ID {
		t.Fatalf("a's list = %v, want only its own session", got)
	}
	if got := ids(bLease); len(got) != 1 || got[0] != bCreated.Session.ID {
		t.Fatalf("b's list = %v, want only its own session", got)
	}

	// Reads of the other's session are not-found; writes are forbidden.
	if _, err := f.call(aLease, hostapi.MethodSessionState, hostapi.WireSessionIDParams{SessionID: bCreated.Session.ID}); errCodeOf(t, err) != hostapi.ErrCodeNotFound {
		t.Fatalf("a reads b's state: code = %d, want not found", errCodeOf(t, err))
	}
	for _, c := range []struct {
		method string
		params any
	}{
		{hostapi.MethodSessionPrompt, hostapi.WirePromptParams{SessionID: bCreated.Session.ID, Text: "x", ClientPromptID: "px"}},
		{hostapi.MethodSessionCancel, hostapi.WireSessionIDParams{SessionID: bCreated.Session.ID}},
		{hostapi.MethodSessionClose, hostapi.WireSessionIDParams{SessionID: bCreated.Session.ID}},
	} {
		if _, err := f.call(aLease, c.method, c.params); errCodeOf(t, err) != hostapi.ErrCodeForbidden {
			t.Fatalf("a %s on b's session: code = %d, want forbidden", c.method, errCodeOf(t, err))
		}
	}
	if s := liveSession(t, f, bCreated.Session.ID); s.OwnerLease() != bLease {
		t.Fatalf("b's ownership after a's attempts = %q, want %q", s.OwnerLease(), bLease)
	}

	// Events stay with their own session's subscription.
	emitAndWait(t, f, bCreated.Session.ID, bHost, agenthost.TextDelta{RunID: "rb", Delta: "b only"})
	if fr := nextFrame(t, bSub); fr.Event.SessionID != bCreated.Session.ID {
		t.Fatalf("b's frame session = %q, want its own", fr.Event.SessionID)
	}
	// a's subscription saw nothing of b's stream (its own last frame is still
	// from its own run; a nextFrame with a short deadline would block).
	waitFor(t, func() bool { return len(f.m.SessionIDs()) == 2 })

	// Detaching a does not touch b.
	aRes := f.mustCall(aLease, hostapi.MethodClientDetach, hostapi.WireClientDetachParams{}).(hostapi.WireDetachResult)
	if aRes.Detached != 1 || aRes.Watching != 0 {
		t.Fatalf("a client.detach = %+v, want detached:1 watching:0", aRes)
	}
	if s := liveSession(t, f, bCreated.Session.ID); s.OwnerLease() != bLease {
		t.Fatalf("b's ownership after a detached = %q, want %q", s.OwnerLease(), bLease)
	}
	if _, err := f.call(bLease, hostapi.MethodSessionState, hostapi.WireSessionIDParams{SessionID: bCreated.Session.ID}); err != nil {
		t.Fatalf("b state after a detached: %v", err)
	}

	// a's now ownerless session is visible to b and claimable by b's owner token.
	if got := ids(bLease); len(got) != 2 {
		t.Fatalf("b's list after a detached = %v, want its own plus the ownerless one", got)
	}
	claimed := resumeResult(t, f, bLease, hostapi.WireSessionResumeParams{
		SessionID: aCreated.Session.ID, Mode: hostapi.ResumeModeOwner, Subscribe: ptrBool(true),
	})
	if claimed.Role != hostapi.RoleOwner {
		t.Fatalf("b's takeover role = %q, want owner", claimed.Role)
	}
	// a's old subscription was ended when it detached; a's lease is still valid
	// and can create again, unaware of b's claim.
	if tail := drainUntilEnd(t, aSub); len(tail) == 0 || tail[len(tail)-1].Event.Type != hostapi.EventTypeResyncRequired {
		t.Fatalf("a's subscription after detach = %v, want resync.required", eventTypes(tail))
	}
	if _, err := createWith(f, aLease, hostapi.WireSessionCreateParams{}); err != nil {
		t.Fatalf("a create after b claimed its old session: %v", err)
	}
}

// TestHostStatusIsFrozenAndLeakFree is TC-SEC-005's manager half: host.status
// answers the same frozen summary for any authenticated principal (observer
// included), counts the live sessions, carries no token, lease or capability
// detail, and neither creates nor renews a lease.
func TestHostStatusIsFrozenAndLeakFree(t *testing.T) {
	f := newFixture(t)
	owner := f.localLease()
	f.create(owner)

	observerLease := f.hello(f.m.NewHTTPPrincipal("conn-obs", hostapi.RoleObserver))
	status := f.mustCall(observerLease, hostapi.MethodHostStatus, struct{}{}).(hostapi.WireHostStatus)
	if status.Sessions != 1 {
		t.Fatalf("host.status sessions = %d, want 1", status.Sessions)
	}
	// The projection carries no credential or lease material.
	raw, err := json.Marshal(status)
	if err != nil {
		t.Fatalf("marshal host.status: %v", err)
	}
	for _, banned := range []string{"token", "lease", "capabilit", "apiKey", "api_key", "secret"} {
		if strings.Contains(strings.ToLower(string(raw)), strings.ToLower(banned)) {
			t.Fatalf("host.status leaks %q: %s", banned, raw)
		}
	}
	// hello and host.status agree on the frozen host metadata.
	helloRes, err := f.m.Hello(f.m.NewHTTPPrincipal("conn-obs2", hostapi.RoleObserver), hostapi.WireHelloParams{Version: hostapi.Version})
	if err != nil {
		t.Fatalf("hello: %v", err)
	}
	if helloRes.PID != status.PID || !helloRes.StartedAt.Equal(status.StartedAt) {
		t.Fatalf("hello/status disagree: hello %d/%v status %d/%v", helloRes.PID, helloRes.StartedAt, status.PID, status.StartedAt)
	}

	// host.status does not slide the calling lease: with the sweep disabled the
	// lease still expires on schedule.
	limits := hostapi.DefaultLimits()
	limits.LeaseTTLMs = 500
	limits.SubTTLMs = 1_000_000
	g := newFixture(t, func(c *Config) {
		c.Limits = limits
		c.SweepInterval = time.Hour
	})
	lease := g.hello(g.m.NewHTTPPrincipal("conn-http", hostapi.RoleOwner))
	before, ok := g.m.lease(lease)
	if !ok {
		t.Fatal("lease missing")
	}
	seenBefore := before.LastActivity()
	g.clock.Advance(250 * time.Millisecond)
	g.mustCall(lease, hostapi.MethodHostStatus, struct{}{})
	after, _ := g.m.lease(lease)
	if !after.LastActivity().Equal(seenBefore) {
		t.Fatalf("host.status moved the lease's lastActivity from %v to %v", seenBefore, after.LastActivity())
	}
	g.clock.Advance(300 * time.Millisecond)
	if _, err := g.call(lease, hostapi.MethodSessionList, hostapi.WireSessionListParams{}); errCodeOf(t, err) != hostapi.ErrCodeLeaseExpired {
		t.Fatalf("lease after advancing past the TTL: code = %d, want lease expired (host.status must not renew)", errCodeOf(t, err))
	}
}
