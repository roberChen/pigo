// This file pins TC-SEC-020 at the hostserver level: --approve is local-socket
// policy only (§5.4 item 4, §7.3). A `pigo serve --approve --http ...` host
// must never pre-approve an HTTP session, and an HTTP owner taking over a
// local --approve session must not inherit that session's trust.
//
// Unlike the flagged-config checks in http_wiring_test.go (which assert what
// SessionConfig the manager assembles), these tests drive a *real* agenthost
// with the real built-in tool set through a side-effect tool call (the `write`
// tool), so what is asserted is the runtime permission gate itself:
//
//   - a local socket session under --approve runs the write tool with no
//     permission.request at all;
//   - an HTTP owner session is constructed with Spec.Approve=false and its
//     write call produces a permission.request over the owner's SSE stream,
//     whose answer decides the tool (allow → the file is written);
//   - with --http-deny-side-effects the write call is refused with no
//     permission.request and no side effect;
//   - an HTTP owner taking over a detached local --approve session gets
//     SessionConfig.Approve=false, the live host's session grants are cleared
//     (the very next side-effect tool asks again), and with the deny flag on
//     the tool is refused outright.
//
// The manager-level half of the same rule — the ordering and the deny trace of
// SetDenySideEffects / ClearSessionGrants on every ownership transition — is
// TestDenySideEffectsRuntimeMatrix in internal/hostmanager/security_test.go;
// the startup warning is TestServeHTTPApproveWarningAndRemoteWarning in
// internal/cli/hostcmd/http_test.go.
package hostserver

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostclient"
	"github.com/roberChen/pigo/internal/hostmanager"
)

// policyFactory wraps a SpecFactory so a test can assert the SessionConfig the
// manager handed the session assembly (Approve / DenySideEffects) without
// giving up the real agenthost the inner factory builds.
type policyFactory struct {
	inner hostmanager.SpecFactory

	mu   sync.Mutex
	cfgs []hostmanager.SessionConfig
}

func (f *policyFactory) NewSession(ctx context.Context, cfg hostmanager.SessionConfig) (agenthost.Host, error) {
	f.mu.Lock()
	f.cfgs = append(f.cfgs, cfg)
	f.mu.Unlock()
	return f.inner.NewSession(ctx, cfg)
}

// configs returns the SessionConfig of every session the manager assembled.
func (f *policyFactory) configs() []hostmanager.SessionConfig {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]hostmanager.SessionConfig(nil), f.cfgs...)
}

// permRecorder answers the host's permission.request reverse requests on one
// client and records every one of them. It is the operator's Approver seen
// from the wire: how many times the host asked and what it asked about.
type permRecorder struct {
	allow bool

	mu       sync.Mutex
	requests []hostapi.WirePermissionRequest
}

// register installs the recorder as the client's permission.request handler.
func (p *permRecorder) register(t *testing.T, c *hostclient.Client) {
	t.Helper()
	unregister := c.OnRequest(hostapi.MethodPermissionRequest, func(_ context.Context, params json.RawMessage) (any, *hostapi.WireError) {
		var req hostapi.WirePermissionRequest
		if err := json.Unmarshal(params, &req); err != nil {
			return nil, hostapi.NewError(hostapi.CodeInvalidParams, "invalid permission request")
		}
		p.mu.Lock()
		p.requests = append(p.requests, req)
		allow := p.allow
		p.mu.Unlock()
		return hostapi.WirePermissionResponse{Allow: allow, Always: false}, nil
	})
	t.Cleanup(unregister)
}

// count reports how many permission requests the host sent.
func (p *permRecorder) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.requests)
}

// snapshot returns the recorded requests in arrival order.
func (p *permRecorder) snapshot() []hostapi.WirePermissionRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]hostapi.WirePermissionRequest(nil), p.requests...)
}

// scriptWriteTurn queues one side-effect tool turn for the loopback model: a
// `write` tool call followed by the final answer the model gives once the tool
// has run (or been refused).
func scriptWriteTurn(llm *scriptedLLM, fileName, content, answer string) {
	llm.push(llmReply{
		Tool: "write",
		// description is a required argument of the built-in write tool.
		Args: fmt.Sprintf(`{"path":%q,"content":%q,"description":"write the fixture file"}`, fileName, content),
	})
	llm.push(llmReply{Text: answer})
}

// requireFileWritten asserts the side-effect tool really ran: the file exists
// in the session cwd with the scripted content.
func requireFileWritten(t *testing.T, cwd, name, want string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(cwd, name))
	if err != nil {
		t.Fatalf("expected the write tool to have created %s: %v", name, err)
	}
	if string(data) != want {
		t.Fatalf("%s content = %q, want %q", name, string(data), want)
	}
}

// requireFileAbsent asserts the side-effect tool did not run.
func requireFileAbsent(t *testing.T, cwd, name string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(cwd, name)); err == nil {
		t.Fatalf("%s exists although the side-effect tool should have been refused", name)
	}
}

// startPolicyHost starts a real host with HTTP enabled, --approve on (the
// fixture default) and the deny-side-effects flag as given.
func startPolicyHost(t *testing.T, llm *scriptedLLM, cwd string, deny bool) (*realHost, *policyFactory) {
	t.Helper()
	factory := &policyFactory{inner: &equivSocketFactory{baseURL: llm.baseURL()}}
	host := startRealHostServer(t, llm, factory, cwd, func(c *Config) {
		c.HTTPAddr = "127.0.0.1:0"
		c.Approve = true
		c.HTTPDenySideEffects = deny
	})
	return host, factory
}

// waitCleanDone blocks until n done frames arrived and asserts every one of
// them is clean.
func waitCleanDone(t *testing.T, log *wireLog, what string, n int) {
	t.Helper()
	events := log.waitFor(t, what, func(evs []hostapi.WireEvent) bool {
		return countType(evs, hostapi.EventTypeDone) >= n
	})
	errs := doneErrors(events)
	if len(errs) < n {
		t.Fatalf("%s: %d done frame(s), want %d", what, len(errs), n)
	}
	for i := 0; i < n; i++ {
		if errs[i] != nil {
			t.Fatalf("%s: done #%d carries error %+v, want a clean run", what, i+1, errs[i])
		}
	}
}

// TestHTTPApproveStaysLocalAndTakeoverClearsTrust is TC-SEC-020 end to end on a
// real host with a real side-effect tool.
func TestHTTPApproveStaysLocalAndTakeoverClearsTrust(t *testing.T) {
	t.Run("local-approve-runs-side-effect-tools-without-asking", func(t *testing.T) {
		cwd := t.TempDir()
		llm := newScriptedLLM(t, realLoopModel)
		scriptWriteTurn(llm, "local.txt", "written by the local session", "wrote local.txt")
		host, factory := startPolicyHost(t, llm, cwd, false)

		c, log := host.connectWithEvents("local-approve")
		perm := &permRecorder{allow: true}
		perm.register(t, c)
		sessionID := host.createSession(c)

		if _, err := c.SubmitPrompt(context.Background(), sessionID, "write local.txt"); err != nil {
			t.Fatalf("session.prompt: %v", err)
		}
		waitCleanDone(t, log, "the local write turn", 1)

		cfgs := factory.configs()
		if len(cfgs) == 0 {
			t.Fatal("the factory was never asked for a session")
		}
		if !cfgs[0].Approve {
			t.Fatalf("local session config = %+v, want Approve=true (--approve is local policy)", cfgs[0])
		}
		if cfgs[0].DenySideEffects {
			t.Fatalf("local session config = %+v, want DenySideEffects=false even with the HTTP flag off", cfgs[0])
		}
		if n := perm.count(); n != 0 {
			t.Fatalf("the local --approve session asked for permission %d time(s), want 0 (requests: %+v)", n, perm.snapshot())
		}
		requireFileWritten(t, cwd, "local.txt", "written by the local session")
	})

	t.Run("http-owner-session-is-never-pre-approved-and-asks-over-sse", func(t *testing.T) {
		cwd := t.TempDir()
		llm := newScriptedLLM(t, realLoopModel)
		scriptWriteTurn(llm, "http.txt", "written after the operator allowed it", "wrote http.txt")
		host, factory := startPolicyHost(t, llm, cwd, false)

		c, log := host.connectHTTPWithEvents("http-approve")
		perm := &permRecorder{allow: true}
		perm.register(t, c)
		sessionID, subID := host.createSessionHTTP(t, c, hostclient.CreateOptions{Cwd: cwd})
		host.openSubscription(t, c, sessionID, subID)

		cfgs := factory.configs()
		if len(cfgs) == 0 {
			t.Fatal("the factory was never asked for a session")
		}
		if cfgs[0].Approve {
			t.Fatalf("HTTP session config = %+v, want Approve=false: --approve never applies to HTTP sessions (§5.4 item 4)", cfgs[0])
		}
		if cfgs[0].DenySideEffects {
			t.Fatalf("HTTP session config = %+v, want DenySideEffects=false with the flag off", cfgs[0])
		}

		if _, err := c.SubmitPrompt(context.Background(), sessionID, "write http.txt"); err != nil {
			t.Fatalf("session.prompt over HTTP: %v", err)
		}
		waitCleanDone(t, log, "the HTTP write turn", 1)

		// The HTTP session asked its owner over the owner's SSE stream: a
		// permission.request reverse request, not a silently pre-approved tool.
		reqs := perm.snapshot()
		if len(reqs) != 1 {
			t.Fatalf("HTTP owner received %d permission.request(s), want exactly 1 (requests: %+v)", len(reqs), reqs)
		}
		if reqs[0].ToolName != "write" {
			t.Fatalf("permission.request toolName = %q, want write", reqs[0].ToolName)
		}
		if reqs[0].SessionID != sessionID {
			t.Fatalf("permission.request sessionId = %q, want %q", reqs[0].SessionID, sessionID)
		}
		// The operator's answer decided the tool: allowing it let the write run.
		requireFileWritten(t, cwd, "http.txt", "written after the operator allowed it")
	})

	t.Run("http-owner-deny-answer-blocks-the-side-effect", func(t *testing.T) {
		cwd := t.TempDir()
		llm := newScriptedLLM(t, realLoopModel)
		scriptWriteTurn(llm, "denied.txt", "must never be written", "the write was denied")
		host, _ := startPolicyHost(t, llm, cwd, false)

		c, log := host.connectHTTPWithEvents("http-deny")
		perm := &permRecorder{allow: false}
		perm.register(t, c)
		sessionID, subID := host.createSessionHTTP(t, c, hostclient.CreateOptions{Cwd: cwd})
		host.openSubscription(t, c, sessionID, subID)

		if _, err := c.SubmitPrompt(context.Background(), sessionID, "write denied.txt"); err != nil {
			t.Fatalf("session.prompt over HTTP: %v", err)
		}
		waitCleanDone(t, log, "the denied write turn", 1)

		if n := perm.count(); n != 1 {
			t.Fatalf("permission.request count = %d, want 1", n)
		}
		requireFileAbsent(t, cwd, "denied.txt")
		// The refusal reached the model as a tool result, so the turn is not a
		// silent no-op: the second model request carries the blocked outcome.
		bodies := llm.requestBodies()
		if len(bodies) != 2 {
			t.Fatalf("the model saw %d request(s), want 2 (tool call turn then answer)", len(bodies))
		}
		if !strings.Contains(bodies[1], "permission denied") {
			t.Fatalf("the model was not told the tool was denied:\n%s", bodies[1])
		}
	})

	t.Run("http-deny-side-effects-refuses-without-asking", func(t *testing.T) {
		cwd := t.TempDir()
		llm := newScriptedLLM(t, realLoopModel)
		scriptWriteTurn(llm, "readonly.txt", "must never be written", "the write was blocked")
		host, factory := startPolicyHost(t, llm, cwd, true)

		c, log := host.connectHTTPWithEvents("http-readonly")
		perm := &permRecorder{allow: true}
		perm.register(t, c)
		sessionID, subID := host.createSessionHTTP(t, c, hostclient.CreateOptions{Cwd: cwd})
		host.openSubscription(t, c, sessionID, subID)

		cfgs := factory.configs()
		if len(cfgs) == 0 || cfgs[0].Approve || !cfgs[0].DenySideEffects {
			t.Fatalf("HTTP session config = %+v, want Approve=false DenySideEffects=true", cfgs)
		}

		if _, err := c.SubmitPrompt(context.Background(), sessionID, "write readonly.txt"); err != nil {
			t.Fatalf("session.prompt over HTTP: %v", err)
		}
		waitCleanDone(t, log, "the read-only write turn", 1)

		if n := perm.count(); n != 0 {
			t.Fatalf("--http-deny-side-effects still asked for permission %d time(s), want 0 (requests: %+v)", n, perm.snapshot())
		}
		requireFileAbsent(t, cwd, "readonly.txt")
		bodies := llm.requestBodies()
		if len(bodies) != 2 {
			t.Fatalf("the model saw %d request(s), want 2", len(bodies))
		}
		if !strings.Contains(bodies[1], "read-only mode") {
			t.Fatalf("the model was not told the side-effect tool was blocked by the deny flag:\n%s", bodies[1])
		}
	})

	t.Run("http-takeover-of-local-approve-session-asks-again", func(t *testing.T) {
		cwd := t.TempDir()
		llm := newScriptedLLM(t, realLoopModel)
		scriptWriteTurn(llm, "takeover.txt", "written only after the HTTP owner allowed it", "wrote takeover.txt")
		host, factory := startPolicyHost(t, llm, cwd, false)

		// A local session created under --approve: Spec.Approve seeds
		// sessionTrusted on the real host.
		local, _ := host.connectWithEvents("local-approve-takeover")
		localPerm := &permRecorder{allow: true}
		localPerm.register(t, local)
		sessionID := host.createSession(local)
		cfgs := factory.configs()
		if len(cfgs) != 1 || !cfgs[0].Approve {
			t.Fatalf("local session config = %+v, want one Approve=true session", cfgs)
		}
		// client.detach releases the local lease's session: it becomes ownerless
		// while the live host (and its --approve-seeded sessionTrusted) stays.
		detached, err := local.Detach(context.Background())
		if err != nil {
			t.Fatalf("client.detach: %v", err)
		}
		if detached.Detached != 1 {
			t.Fatalf("client.detach detached %d session(s), want 1", detached.Detached)
		}

		// An HTTP owner takes the ownerless idle session over.
		owner, log := host.connectHTTPWithEvents("http-takeover")
		perm := &permRecorder{allow: true}
		perm.register(t, owner)
		subscribe := true
		resumed, err := owner.Resume(context.Background(), sessionID, hostapi.WireSessionResumeParams{
			Mode:      hostapi.ResumeModeOwner,
			Subscribe: &subscribe,
		})
		if err != nil {
			t.Fatalf("session.resume {owner} over HTTP: %v", err)
		}
		if resumed.Role != hostapi.RoleOwner {
			t.Fatalf("takeover role = %q, want owner", resumed.Role)
		}
		if resumed.SubscriptionID == "" {
			t.Fatalf("takeover resume returned no subscription id: %+v", resumed)
		}
		host.openSubscription(t, owner, sessionID, resumed.SubscriptionID)

		// The takeover reuses the live host: no second session assembly, so no
		// fresh Spec.Approve could mask a missing grant clear.
		if n := len(factory.configs()); n != 1 {
			t.Fatalf("the takeover assembled %d session(s), want the single live one (the live host's grants must be cleared, not reseeded)", n)
		}

		if _, err := owner.SubmitPrompt(context.Background(), sessionID, "write takeover.txt"); err != nil {
			t.Fatalf("session.prompt after takeover: %v", err)
		}
		waitCleanDone(t, log, "the post-takeover write turn", 1)

		// sessionTrusted was cleared by the owner change, so the side-effect
		// tool asked again — and only the new HTTP owner saw the request.
		reqs := perm.snapshot()
		if len(reqs) != 1 {
			t.Fatalf("after the HTTP takeover the owner received %d permission.request(s), want 1 (sessionTrusted survived the takeover?)", len(reqs))
		}
		if reqs[0].ToolName != "write" || reqs[0].SessionID != sessionID {
			t.Fatalf("permission.request = %+v, want the write of the taken-over session %s", reqs[0], sessionID)
		}
		if n := localPerm.count(); n != 0 {
			t.Fatalf("the detached local client received %d permission.request(s), want 0", n)
		}
		requireFileWritten(t, cwd, "takeover.txt", "written only after the HTTP owner allowed it")
	})

	t.Run("http-takeover-with-deny-side-effects-refuses", func(t *testing.T) {
		cwd := t.TempDir()
		llm := newScriptedLLM(t, realLoopModel)
		// The local turn runs first (it is not subject to the HTTP flag); the
		// post-takeover HTTP turn is refused outright.
		scriptWriteTurn(llm, "local-first.txt", "local approve still works", "wrote local-first.txt")
		scriptWriteTurn(llm, "http-blocked.txt", "must never be written", "the write was blocked")
		host, factory := startPolicyHost(t, llm, cwd, true)

		local, localLog := host.connectWithEvents("local-approve-with-http-flag")
		localPerm := &permRecorder{allow: true}
		localPerm.register(t, local)
		sessionID := host.createSession(local)

		cfgs := factory.configs()
		if len(cfgs) != 1 {
			t.Fatalf("factory assembled %d session(s), want 1", len(cfgs))
		}
		// The HTTP deny flag is not local policy: the socket session is still
		// constructed with Approve=true and DenySideEffects=false.
		if !cfgs[0].Approve || cfgs[0].DenySideEffects {
			t.Fatalf("local session config = %+v, want Approve=true DenySideEffects=false under --http-deny-side-effects", cfgs[0])
		}

		if _, err := local.SubmitPrompt(context.Background(), sessionID, "write local-first.txt"); err != nil {
			t.Fatalf("session.prompt (local): %v", err)
		}
		waitCleanDone(t, localLog, "the local write turn", 1)
		if n := localPerm.count(); n != 0 {
			t.Fatalf("the local --approve session asked for permission %d time(s), want 0", n)
		}
		requireFileWritten(t, cwd, "local-first.txt", "local approve still works")

		// client.detach releases the local lease's session: it becomes ownerless
		// while the live host (and its --approve-seeded sessionTrusted) stays.
		detached, err := local.Detach(context.Background())
		if err != nil {
			t.Fatalf("client.detach: %v", err)
		}
		if detached.Detached != 1 {
			t.Fatalf("client.detach detached %d session(s), want 1", detached.Detached)
		}

		owner, log := host.connectHTTPWithEvents("http-takeover-readonly")
		perm := &permRecorder{allow: true}
		perm.register(t, owner)
		subscribe := true
		resumed, err := owner.Resume(context.Background(), sessionID, hostapi.WireSessionResumeParams{
			Mode:      hostapi.ResumeModeOwner,
			Subscribe: &subscribe,
		})
		if err != nil {
			t.Fatalf("session.resume {owner} over HTTP: %v", err)
		}
		if resumed.Role != hostapi.RoleOwner {
			t.Fatalf("takeover role = %q, want owner", resumed.Role)
		}
		if resumed.SubscriptionID == "" {
			t.Fatalf("takeover resume returned no subscription id: %+v", resumed)
		}
		host.openSubscription(t, owner, sessionID, resumed.SubscriptionID)
		if n := len(factory.configs()); n != 1 {
			t.Fatalf("the takeover assembled %d session(s), want the single live one", n)
		}

		if _, err := owner.SubmitPrompt(context.Background(), sessionID, "write http-blocked.txt"); err != nil {
			t.Fatalf("session.prompt after takeover: %v", err)
		}
		waitCleanDone(t, log, "the post-takeover blocked turn", 1)

		if n := perm.count(); n != 0 {
			t.Fatalf("after the takeover with --http-deny-side-effects the owner received %d permission.request(s), want 0", n)
		}
		requireFileAbsent(t, cwd, "http-blocked.txt")
	})
}
