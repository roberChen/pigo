package agenthost

// Tests for the session-level trust policy lifecycle (spec-host-standard-interface
// §3.3 item 3, TC-PERM-033): ClearSessionGrants, SetDenySideEffects, the /trust
// on|off|once transitions, switchSession clearing the grants before wiring the new
// hooks, dropping the old hooks' pending one-shot reminders, the off-stateMu
// rebuild, and the host-injected reloader hook trust.

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenttool"
	"github.com/roberChen/pigo/internal/runtime"
	"github.com/roberChen/pigo/internal/trust"
)

// policyEnv isolates PIGO_HOME, creates a fresh cwd and a private trust store.
func policyEnv(t *testing.T) (string, *trust.Manager) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("PIGO_HOME", home)
	mgr, err := trust.NewManager(filepath.Join(home, "trust.json"))
	if err != nil {
		t.Fatalf("trust.NewManager: %v", err)
	}
	return t.TempDir(), mgr
}

// newPolicyHost assembles a host rooted at a fresh temp directory with its own
// temp trust manager, so no test reads or writes the developer's trust state.
func newPolicyHost(t *testing.T, spec Spec) (*agentHost, string, *trust.Manager) {
	t.Helper()
	cwd, mgr := policyEnv(t)
	return startPolicyHost(t, spec, cwd, mgr), cwd, mgr
}

// startPolicyHost builds one host on cwd/mgr with the test's model/provider
// defaults filled in.
func startPolicyHost(t *testing.T, spec Spec, cwd string, mgr *trust.Manager) *agentHost {
	t.Helper()
	spec.Model = "policy-test"
	spec.ProviderName = "policy-test"
	if spec.Provider == nil {
		spec.Provider = &textReplyProvider{text: "ok"}
	}
	spec.Cwd = cwd
	spec.Trust = mgr
	h, err := New(spec, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	return h.(*agentHost)
}

// writeProjectHooks writes cwd/.pigo/config.json with the given hook specs. The
// project layer is merged only when the directory is trusted (FR-14).
func writeProjectHooks(t *testing.T, cwd string, specs ...hookSpec) {
	t.Helper()
	byEvent := map[string][]any{}
	for _, s := range specs {
		entry := map[string]any{
			"hooks": []any{map[string]any{"type": "command", "command": s.command}},
		}
		if s.matcher != "" {
			entry["matcher"] = s.matcher
		}
		byEvent[s.event] = append(byEvent[s.event], entry)
	}
	doc, err := json.Marshal(map[string]any{"hooks": byEvent})
	if err != nil {
		t.Fatalf("marshal project hook config: %v", err)
	}
	dir := filepath.Join(cwd, ".pigo")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir project config: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), doc, 0o600); err != nil {
		t.Fatalf("write project hook config: %v", err)
	}
}

// writeProjectTemplate writes cwd/.pigo/prompts/proj.md, a project-tier prompt
// template that is part of the command catalog only while trusted.
func writeProjectTemplate(t *testing.T, cwd string) {
	t.Helper()
	dir := filepath.Join(cwd, ".pigo", "prompts")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir project prompts: %v", err)
	}
	body := "---\ndescription: project template\n---\nproject body: $ARGUMENTS\n"
	if err := os.WriteFile(filepath.Join(dir, "proj.md"), []byte(body), 0o644); err != nil {
		t.Fatalf("write project template: %v", err)
	}
}

// trustApprover is a scripted Approver: it records calls and returns a fixed
// decision. Its mutex makes it safe for the gate's goroutine.
type trustApprover struct {
	mu       sync.Mutex
	calls    int
	decision PermissionDecision
	err      error
}

func (a *trustApprover) ApproveTool(context.Context, PermissionRequest) (PermissionDecision, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls++
	return a.decision, a.err
}

func (a *trustApprover) callCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.calls
}

// reminderTexts flattens a ReminderRegistry's current messages to plain text.
func reminderTexts(ctx context.Context, rem *runtime.ReminderRegistry) []string {
	var out []string
	for _, m := range rem.Messages(ctx, nil) {
		if um, ok := m.(agentcore.UserMessage); ok {
			out = append(out, agentcore.ContentToText(um.Content))
		}
	}
	return out
}

// containsAny reports whether any element of list contains needle.
func containsAny(list []string, needle string) bool {
	for _, s := range list {
		if strings.Contains(s, needle) {
			return true
		}
	}
	return false
}

// TestP2_TrustCommandLifecycle covers the /trust on|off|once transitions through
// the host's Invoke path: each updates the host-owned session flags, trusts only
// the current session for "once", never touches the shared manager's session
// map, and rebuilds the hook layer and command catalog.
func TestP2_TrustCommandLifecycle(t *testing.T) {
	t.Run("/trust once grants the session only and rebuilds hooks and catalog", func(t *testing.T) {
		cwd, mgr := policyEnv(t)
		writeProjectHooks(t, cwd, hookSpec{
			event:   "SessionStart",
			command: `printf '{"additionalContext":"PROJECT-ONCE-CONTEXT"}'`,
		})
		writeProjectTemplate(t, cwd)
		hh := startPolicyHost(t, Spec{}, cwd, mgr)
		if hh.hooksTrusted() {
			t.Fatal("an untrusted cwd must not be trusted before /trust once")
		}
		if _, ok := lookupCatalog(hh, "proj"); ok {
			t.Fatal("project template must not be in the catalog while untrusted")
		}
		if _, err := hh.Invoke(context.Background(), "/trust once"); err != nil {
			t.Fatalf("Invoke(/trust once): %v", err)
		}
		snap := hh.Snapshot().Trust
		if !snap.SessionTrusted {
			t.Error("Snapshot.Trust.SessionTrusted = false, want true after /trust once")
		}
		if snap.AlwaysApproved {
			t.Error("Snapshot.Trust.AlwaysApproved = true, want false after /trust once")
		}
		if !hh.hooksTrusted() {
			t.Error("hooksTrusted() = false, want true after /trust once")
		}
		if got := mgr.NearestTrustDecision(cwd); got.Decision == trust.Trusted {
			t.Errorf("persisted decision = %v, /trust once must not persist", got.Decision)
		}
		if mgr.IsTrusted(cwd) {
			t.Error("shared trust.Manager session map was touched: /trust once is host-owned")
		}
		if _, ok := lookupCatalog(hh, "proj"); !ok {
			t.Error("project template missing from the catalog after /trust once rebuild")
		}
	})

	t.Run("/trust on persists trusted, clears session grants and rebuilds", func(t *testing.T) {
		hh, cwd, mgr := newPolicyHost(t, Spec{Approve: true})
		if !hh.hooksTrusted() {
			t.Fatal("Approve=true should seed sessionTrusted")
		}
		if _, err := hh.Invoke(context.Background(), "/trust on"); err != nil {
			t.Fatalf("Invoke(/trust on): %v", err)
		}
		if got := mgr.NearestTrustDecision(cwd).Decision; got != trust.Trusted {
			t.Errorf("persisted decision = %v, want Trusted", got)
		}
		snap := hh.Snapshot().Trust
		if snap.SessionTrusted || snap.AlwaysApproved {
			t.Errorf("session grants survived /trust on: %+v", snap)
		}
		if !hh.hooksTrusted() {
			t.Error("hooksTrusted() = false after /trust on persisted Trusted")
		}
	})

	t.Run("/trust off persists untrusted, clears session grants and rebuilds", func(t *testing.T) {
		hh, cwd, mgr := newPolicyHost(t, Spec{Approve: true})
		if !hh.hooksTrusted() {
			t.Fatal("Approve=true should seed sessionTrusted")
		}
		if _, err := hh.Invoke(context.Background(), "/trust off"); err != nil {
			t.Fatalf("Invoke(/trust off): %v", err)
		}
		if got := mgr.NearestTrustDecision(cwd).Decision; got != trust.Untrusted {
			t.Errorf("persisted decision = %v, want Untrusted", got)
		}
		snap := hh.Snapshot().Trust
		if snap.SessionTrusted || snap.AlwaysApproved {
			t.Errorf("session grants survived /trust off: %+v", snap)
		}
		if hh.hooksTrusted() {
			t.Error("hooksTrusted() = true after /trust off")
		}
	})
}

// TestP2_ClearSessionGrantsRebuildsPolicy covers ClearSessionGrants: it clears
// both grants, drops the old hooks' pending one-shot reminder while keeping todo
// providers, removes the project tier from the catalog, publishes the snapshot and
// does not replace the binding or move the revision. The rebuild's PolicyRebuild
// barrier proves stateMu is released during the disk walk.
func TestP2_ClearSessionGrantsRebuildsPolicy(t *testing.T) {
	approver := &trustApprover{decision: PermissionDecision{Allow: true, Always: true}}
	cwd, mgr := policyEnv(t)
	writeProjectHooks(t, cwd, hookSpec{
		event:   "SessionStart",
		command: `printf '{"additionalContext":"OLD-HOOK-CONTEXT"}'`,
	})
	writeProjectTemplate(t, cwd)

	var hh *agentHost
	barrierFired := make(chan struct{}, 1)
	todos := agenttool.NewTodoStore()
	todos.Set([]agenttool.TodoItem{{Content: "keep the todo provider", Status: agenttool.TodoPending}})
	hh = startPolicyHost(t, Spec{
		Approver: approver,
		Approve:  true,
		Tools:    []agentcore.AgentTool{&agenttool.TodoTool{Store: todos}},
		PolicyRebuildBarrier: func(phase string) {
			if phase != "start" {
				return
			}
			// The rebuild must run outside stateMu (spec §3.3 lock order).
			if !hh.stateMu.TryLock() {
				t.Errorf("PolicyRebuildBarrier(start) ran with stateMu held")
				return
			}
			hh.stateMu.Unlock()
			select {
			case barrierFired <- struct{}{}:
			default:
			}
		},
	}, cwd, mgr)

	if _, ok := lookupCatalog(hh, "proj"); !ok {
		t.Fatal("setup: trusted project template missing from the catalog")
	}
	// Grant alwaysApproved through the gate: drop the Approve-seeded session flag
	// first so the Approver is consulted, then restore sessionTrusted so both
	// flags are set before the clear.
	writeTool := &agenttool.WriteTool{Root: cwd}
	call := agentcore.AgentToolCall{ID: "c1", Name: "write", Arguments: json.RawMessage(`{"path":"x.txt","content":"x"}`)}
	hh.stateMu.Lock()
	hh.sessionTrusted = false
	hh.stateMu.Unlock()
	if dec := hh.authorizeToolCall(context.Background(), call, writeTool); dec != nil {
		t.Fatalf("authorizeToolCall blocked the Always approver path: %+v", dec)
	}
	hh.stateMu.Lock()
	hh.sessionTrusted = true
	hh.publishSnapshotLocked()
	hh.stateMu.Unlock()
	if !hh.Snapshot().Trust.AlwaysApproved || !hh.Snapshot().Trust.SessionTrusted {
		t.Fatalf("setup: grants = %+v, want both true", hh.Snapshot().Trust)
	}

	reminders := hh.remindersSnapshot()
	if reminders == nil {
		t.Fatal("setup: no reminder registry")
	}
	prevBinding := hh.currentBinding()
	prevRev := hh.revSnapshot()

	hh.ClearSessionGrants()

	select {
	case <-barrierFired:
	default:
		t.Fatal("PolicyRebuildBarrier(start) did not run during ClearSessionGrants")
	}
	snap := hh.Snapshot().Trust
	if snap.SessionTrusted || snap.AlwaysApproved {
		t.Errorf("grants survived ClearSessionGrants: %+v", snap)
	}
	if hh.hooksTrusted() {
		t.Error("hooksTrusted() = true after ClearSessionGrants")
	}
	if _, ok := lookupCatalog(hh, "proj"); ok {
		t.Error("project template still in the catalog after ClearSessionGrants")
	}
	if hh.currentBinding() != prevBinding {
		t.Error("ClearSessionGrants replaced the binding")
	}
	if got := hh.revSnapshot(); got <= prevRev {
		t.Errorf("ClearSessionGrants did not republish the snapshot: rev stayed at %d (was %d)", got, prevRev)
	}
	// The old one-shot provider must be dropped; the todo provider survives.
	texts := reminderTexts(context.Background(), reminders)
	if containsAny(texts, "OLD-HOOK-CONTEXT") {
		t.Fatalf("old SessionStart one-shot context leaked after ClearSessionGrants: %v", texts)
	}
	if !containsAny(texts, "unfinished items") {
		t.Errorf("todo reminder provider was dropped by ClearSessionGrants: %v", texts)
	}
}

// TestP2_SwitchSessionClearsGrants covers /new and /resume clearing the outgoing
// session's grants before wiring the new hooks: neither sessionTrusted nor
// alwaysApproved carries across, no persistent decision is written, and the new
// session's hooks see the cleared trust.
func TestP2_SwitchSessionClearsGrants(t *testing.T) {
	approver := &trustApprover{decision: PermissionDecision{Allow: true, Always: true}}
	hh, cwd, mgr := newPolicyHost(t, Spec{Approver: approver, Approve: true})
	writeTool := &agenttool.WriteTool{Root: cwd}
	call := agentcore.AgentToolCall{ID: "c1", Name: "write", Arguments: json.RawMessage(`{"path":"x.txt","content":"x"}`)}
	// Drop the seed so the Approver sets alwaysApproved, then restore sessionTrusted.
	hh.stateMu.Lock()
	hh.sessionTrusted = false
	hh.stateMu.Unlock()
	if dec := hh.authorizeToolCall(context.Background(), call, writeTool); dec != nil {
		t.Fatalf("authorizeToolCall: %+v", dec)
	}
	hh.stateMu.Lock()
	hh.sessionTrusted = true
	hh.stateMu.Unlock()

	if _, err := hh.NewSession(context.Background()); err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	snap := hh.Snapshot().Trust
	if snap.SessionTrusted || snap.AlwaysApproved {
		t.Errorf("grants survived /new: %+v", snap)
	}
	if hh.hooksTrusted() {
		t.Error("hooksTrusted() = true after /new")
	}
	if got := mgr.NearestTrustDecision(cwd); got.Decision == trust.Trusted {
		t.Errorf("persisted decision = %v, /new must not write trust.json", got.Decision)
	}
}

// TestP2_SetDenySideEffects covers the deny-side-effects decision order: read_only
// always passes, side_effect and session are denied even with a persistent
// Trusted decision and a session grant, and flipping the flag back takes effect on
// the very next call.
func TestP2_SetDenySideEffects(t *testing.T) {
	approver := &trustApprover{decision: PermissionDecision{Allow: true, Always: true}}
	hh, cwd, mgr := newPolicyHost(t, Spec{Approver: approver, Approve: true})
	if err := mgr.SetDecision(cwd, trust.Trusted); err != nil {
		t.Fatalf("SetDecision: %v", err)
	}
	read := &agenttool.ReadTool{Root: cwd}
	todo := &agenttool.TodoTool{Store: agenttool.NewTodoStore()}
	write := &agenttool.WriteTool{Root: cwd}
	call := func(name string) agentcore.AgentToolCall {
		return agentcore.AgentToolCall{ID: "c", Name: name, Arguments: json.RawMessage(`{}`)}
	}
	hh.SetDenySideEffects(true)
	if dec := hh.authorizeToolCall(context.Background(), call("read"), read); dec != nil {
		t.Errorf("read_only blocked under deny-side-effects: %+v", dec)
	}
	if dec := hh.authorizeToolCall(context.Background(), call("todo"), todo); dec == nil || !dec.Block {
		t.Errorf("session tool was allowed under deny-side-effects: %+v", dec)
	}
	if dec := hh.authorizeToolCall(context.Background(), call("write"), write); dec == nil || !dec.Block {
		t.Errorf("side_effect tool was allowed under deny-side-effects: %+v", dec)
	}
	if got := approver.callCount(); got != 0 {
		t.Errorf("deny-side-effects consulted the Approver %d times, want 0", got)
	}
	hh.SetDenySideEffects(false)
	if dec := hh.authorizeToolCall(context.Background(), call("todo"), todo); dec != nil {
		t.Errorf("session tool blocked after deny cleared: %+v", dec)
	}
	if dec := hh.authorizeToolCall(context.Background(), call("write"), write); dec != nil {
		t.Errorf("side_effect tool blocked after deny cleared: %+v", dec)
	}
}

// recordingReloader is a Reloader that also implements the SetHookTrusted seam,
// recording the provider the host installs so the test can assert the host wires
// its live trust into the reloader.
type recordingReloader struct {
	mu  sync.Mutex
	fn  func() bool
	set bool
}

func (r *recordingReloader) Changed() bool { return false }
func (r *recordingReloader) Reload() (ReloadOutcome, error) {
	return ReloadOutcome{}, nil
}
func (r *recordingReloader) SetHookTrusted(fn func() bool) {
	r.mu.Lock()
	r.fn = fn
	r.set = true
	r.mu.Unlock()
}
func (r *recordingReloader) installed() (func() bool, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.fn, r.set
}

// TestP2_HostInjectsReloaderHookTrust proves assemble installs the host's live
// hooksTrusted on the reloader, and that the installed provider tracks /trust
// changes as the session grant changes.
func TestP2_HostInjectsReloaderHookTrust(t *testing.T) {
	rel := &recordingReloader{}
	hh, _, _ := newPolicyHost(t, Spec{Reloader: rel, Approve: true})
	fn, set := rel.installed()
	if !set || fn == nil {
		t.Fatal("assemble did not install the host's hook-trust provider on the reloader")
	}
	if !fn() {
		t.Error("installed provider = false, want true while Approve seeded sessionTrusted")
	}
	hh.ClearSessionGrants()
	if fn() {
		t.Error("installed provider = true after ClearSessionGrants, want false")
	}
	// The exported adapter forwards SetHookTrusted, tolerating a nil wrapped
	// reloader; the dynamic type implements the setter seam.
	setter, ok := NewRunReloader(nil).(interface{ SetHookTrusted(func() bool) })
	if !ok {
		t.Fatal("NewRunReloader's value does not implement SetHookTrusted")
	}
	setter.SetHookTrusted(func() bool { return true })
}

// TestP2_TrustOnceAtomicity covers the /trust once transition clearing a prior
// alwaysApproved grant in the same transition: the result is sessionTrusted true
// and alwaysApproved false.
func TestP2_TrustOnceAtomicity(t *testing.T) {
	approver := &trustApprover{decision: PermissionDecision{Allow: true, Always: true}}
	hh, cwd, _ := newPolicyHost(t, Spec{Approver: approver})
	write := &agenttool.WriteTool{Root: cwd}
	call := agentcore.AgentToolCall{ID: "c", Name: "write", Arguments: json.RawMessage(`{"path":"x.txt","content":"x"}`)}
	if dec := hh.authorizeToolCall(context.Background(), call, write); dec != nil {
		t.Fatalf("authorizeToolCall: %+v", dec)
	}
	if !hh.Snapshot().Trust.AlwaysApproved {
		t.Fatal("setup: alwaysApproved not set")
	}
	hh.trustOnce()
	snap := hh.Snapshot().Trust
	if !snap.SessionTrusted || snap.AlwaysApproved {
		t.Errorf("after trustOnce: SessionTrusted=%v AlwaysApproved=%v, want true/false", snap.SessionTrusted, snap.AlwaysApproved)
	}
}

// TestP2_PolicyRebuildBarrierSeesNoStateMu is a direct white-box check that a
// rebuild started through /trust once also runs outside stateMu.
func TestP2_PolicyRebuildBarrierSeesNoStateMu(t *testing.T) {
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var hh *agentHost
	var once sync.Once
	spec := Spec{
		PolicyRebuildBarrier: func(phase string) {
			if phase != "start" {
				return
			}
			if !hh.stateMu.TryLock() {
				t.Errorf("PolicyRebuildBarrier(start) ran with stateMu held")
				return
			}
			hh.stateMu.Unlock()
			once.Do(func() {
				close(entered)
				<-release
			})
		},
	}
	hh, _, _ = newPolicyHost(t, spec)
	done := make(chan struct{})
	go func() {
		defer close(done)
		hh.trustOnce()
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("rebuild barrier never reached")
	}
	if !hh.stateMu.TryLock() {
		t.Error("stateMu was held by the rebuild while parked at the barrier")
	} else {
		hh.stateMu.Unlock()
	}
	close(release)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("trustOnce did not finish after releasing the barrier")
	}
}
