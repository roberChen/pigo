// This file is the §9.4 socket-vs-HTTP contract parity suite: one real host
// (hostmanager + hostserver + the same agenthost assembly) driven by two
// clients — one on the local socket, one on HTTP JSON-RPC + SSE — through the
// same scenario on their own sessions, comparing every RPC answer the two
// wires produce.
//
// The scenario walks the whole contract both transports must implement
// identically (business semantics, not transport chrome):
//
//  1. session.create: session cwd/model/provider, state (idle operation,
//     inputQueueable, model, session);
//  2. session.prompt #1 → done → session.state snapshot, session.list
//     summary, first session.history page (messages + paging shape);
//  3. session.prompt #2 → done → the transcript now has both turns, and
//     session.report {session} renders the same text (ids/timestamps
//     normalised);
//  4. error parity: session.resume of an unknown id, an invalid resume mode,
//     an empty prompt, session.state of an unknown id;
//  5. session.detach → session.resume {mode:"owner", includeHistory:true} of
//     the ownerless session → session.close → session.state after the close →
//     client.detach (result shape);
//  6. the persisted transcript on disk: the same message count, roles and
//     texts for both sessions.
//
// The observer role is deliberately outside this parity comparison: "observer"
// is a capability set a principal carries (§5.4 item 4), and the local socket
// principal is always a trusted owner, so no socket client can be an observer.
// The observer matrix is pinned over HTTP in TC-SEC-001/TC-SEC-018 instead
// (internal/cli/hostcmd/http_test.go, internal/hostmanager/security_test.go).
//
// Whitelisted differences (§9.4) are the only things not compared: the lease
// lifetime (connection vs TTL), the event channel (connection vs SSE), the
// absolute seq/epoch values, the per-session subscription id, the ticket /
// first-open window (subTtlMs) and the `transport` field. Ids, timestamps,
// rev/seq, response ids and the session id inside derived strings (resume
// hints) are normalised; the snapshot's Trust.SessionTrusted is compared
// separately because --approve is a local-socket-only policy (§5.4 item 4,
// TC-SEC-020) and is the one intentional transport-policy difference.
package hostserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostclient"
	"github.com/roberChen/pigo/internal/session"
)

const (
	parityPrompt1 = "parity prompt one"
	parityPrompt2 = "parity prompt two"
	parityAnswer1 = "parity answer one"
	parityAnswer2 = "parity answer two"
)

// TestSocketAndHTTPContractParity is §9.4 for the RPC contract: the socket and
// HTTP bindings of the same host must answer the same scenario with the same
// snapshots, transcripts, error codes, close shapes and persisted files.
func TestSocketAndHTTPContractParity(t *testing.T) {
	cwd := t.TempDir()

	llm := newScriptedLLM(t, realLoopModel)
	// The socket client consumes the first two replies, the HTTP client the
	// next two: the two transports run the same scenario sequentially over one
	// host, so the model sees the same answers in the same order.
	llm.push(llmReply{Text: parityAnswer1})
	llm.push(llmReply{Text: parityAnswer2})
	llm.push(llmReply{Text: parityAnswer1})
	llm.push(llmReply{Text: parityAnswer2})

	host := startRealHostServer(t, llm, &equivSocketFactory{baseURL: llm.baseURL()}, cwd, func(c *Config) {
		c.HTTPAddr = "127.0.0.1:0"
	})

	// The fixture runs with --approve, which reaches the local socket session
	// only: the HTTP session is never constructed with Approve (§5.4 item 4).
	// That is the one policy difference in the snapshot, asserted below.
	socketClient, socketLog := host.connectWithEvents("socket-parity")
	httpClient, httpLog := host.connectHTTPWithEvents("http-parity")

	socketOut := runParityScenario(t, parityTransport{name: "socket", host: host, c: socketClient, log: socketLog}, cwd)
	httpOut := runParityScenario(t, parityTransport{name: "http", host: host, c: httpClient, log: httpLog, http: true}, cwd)

	socketOut.compare(t, "socket", httpOut, "http")

	// The one intentional transport-policy difference (§5.4 item 4,
	// TC-SEC-020): --approve seeds sessionTrusted on the local socket and never
	// on HTTP. It is asserted explicitly rather than normalised away, so a
	// regression that pre-approves an HTTP session fails here.
	if !socketOut.createTrusted {
		t.Fatal("the local socket session with --approve was not seeded trusted: --approve is local-only policy and must keep working")
	}
	if httpOut.createTrusted {
		t.Fatal("the HTTP session was seeded trusted: --approve is local-only and must never pre-approve an HTTP session (§5.4 item 4)")
	}

	// Beyond agreeing with each other, the error codes must be the ones the
	// contract documents (§4.5): parity on a wrong code would still be a bug.
	wantCodes := map[string]int{
		"resume-unknown-session": hostapi.ErrCodeNotFound,
		"resume-invalid-mode":    hostapi.CodeInvalidParams,
		"prompt-empty":           hostapi.CodeInvalidParams,
		"state-unknown-session":  hostapi.ErrCodeNotFound,
		"state-closed-session":   hostapi.ErrCodeNotFound,
	}
	for _, named := range []struct {
		name string
		out  parityOutcome
	}{{"socket", socketOut}, {"http", httpOut}} {
		for key, want := range wantCodes {
			got, ok := named.out.errors[key]
			if !ok {
				t.Fatalf("%s produced no error for the %q case", named.name, key)
			}
			if got != want {
				t.Fatalf("%s %q error code = %d, want %d", named.name, key, got, want)
			}
		}
	}
}

// parityTransport is one client riding one wire through the parity scenario.
type parityTransport struct {
	name string
	host *realHost
	c    *hostclient.Client
	log  *wireLog
	// http marks the transport that needs an SSE subscription: HTTP delivers
	// events only through GET /v2/events, so the subscription named by
	// session.create is opened before the first prompt.
	http bool
}

// parityOutcome is everything the scenario observed on one transport,
// normalised into comparable lines.
type parityOutcome struct {
	sessionID     string
	create        []string
	createState   []string
	createTrusted bool

	submit1  []string
	state1   []string
	list1    []string
	history1 []string
	history2 []string
	page1    []string
	page2    []string
	report   []string

	// errors maps a scenario error name to the wire error code both wires must
	// answer with.
	errors map[string]int

	detached  []string
	resumed   []string
	closed    []string
	detachAll []string

	persisted []string
}

// compare fails the test on the first normalised line that differs, printing
// both sides.
func (o parityOutcome) compare(t *testing.T, aName string, other parityOutcome, bName string) {
	t.Helper()
	requireParityLines(t, "session.create", aName, o.create, bName, other.create)
	requireParityLines(t, "session.state after create", aName, o.createState, bName, other.createState)
	requireParityLines(t, "session.prompt #1 result", aName, o.submit1, bName, other.submit1)
	requireParityLines(t, "session.state after prompt #1", aName, o.state1, bName, other.state1)
	requireParityLines(t, "session.list summary", aName, o.list1, bName, other.list1)
	requireParityLines(t, "session.history page #1", aName, o.history1, bName, other.history1)
	requireParityLines(t, "session.history paging after prompt #1", aName, o.page1, bName, other.page1)
	requireParityLines(t, "session.history after prompt #2", aName, o.history2, bName, other.history2)
	requireParityLines(t, "session.history paging after prompt #2", aName, o.page2, bName, other.page2)
	requireParityLines(t, "session.report {session} text", aName, o.report, bName, other.report)
	requireParityLines(t, "session.detach result", aName, o.detached, bName, other.detached)
	requireParityLines(t, "session.resume {owner} result", aName, o.resumed, bName, other.resumed)
	requireParityLines(t, "session.close result", aName, o.closed, bName, other.closed)
	requireParityLines(t, "client.detach result shape", aName, o.detachAll, bName, other.detachAll)
	requireParityLines(t, "persisted transcript", aName, o.persisted, bName, other.persisted)

	keys := make([]string, 0, len(o.errors))
	for k := range o.errors {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		want := o.errors[k]
		got, ok := other.errors[k]
		if !ok {
			t.Fatalf("%s answered the %q error case with code %d; %s produced no error at all", aName, k, want, bName)
		}
		if got != want {
			t.Fatalf("%q error parity: %s code %d, %s code %d", k, aName, want, bName, got)
		}
	}
}

// requireParityLines compares two normalised renderings and prints both on a
// mismatch.
func requireParityLines(t *testing.T, what, aName string, a []string, bName string, b []string) {
	t.Helper()
	if !reflect.DeepEqual(a, b) {
		t.Fatalf("%s differs between %s and %s\n--- %s ---\n%s\n--- %s ---\n%s",
			what, aName, bName, aName, strings.Join(a, "\n"), bName, strings.Join(b, "\n"))
	}
}

// runParityScenario drives one transport through the scenario and returns the
// normalised outcome.
func runParityScenario(t *testing.T, tr parityTransport, cwd string) parityOutcome {
	t.Helper()
	ctx := context.Background()
	out := parityOutcome{errors: map[string]int{}}

	// ---- 1. session.create ----
	created, err := tr.c.CreateSession(ctx, hostclient.CreateOptions{Cwd: cwd})
	if err != nil {
		t.Fatalf("%s session.create: %v", tr.name, err)
	}
	if created.Session.ID == "" {
		t.Fatalf("%s session.create returned no session id: %+v", tr.name, created)
	}
	out.sessionID = created.Session.ID
	if tr.http {
		if created.SubscriptionID == "" {
			t.Fatalf("http session.create returned no subscription id: %+v", created)
		}
		tr.host.openSubscription(t, tr.c, created.Session.ID, created.SubscriptionID)
	}
	if got := created.State.Snapshot.Operation; got != string(agenthost.OpIdle) {
		t.Fatalf("%s session.create snapshot operation = %q, want %q", tr.name, got, string(agenthost.OpIdle))
	}
	if !created.State.Snapshot.InputQueueable {
		t.Fatalf("%s session.create snapshot inputQueueable = false, want true", tr.name)
	}
	out.create = canonCreateResult(created, out.sessionID)
	out.createTrusted = created.State.Snapshot.Trust.SessionTrusted

	state, err := tr.c.SessionState(ctx, out.sessionID)
	if err != nil {
		t.Fatalf("%s session.state after create: %v", tr.name, err)
	}
	out.createState = canonWireState(state, out.sessionID)

	// ---- 2. prompt #1 → done → state, list, history ----
	res1, err := tr.c.SubmitPrompt(ctx, out.sessionID, parityPrompt1)
	if err != nil {
		t.Fatalf("%s session.prompt #1: %v", tr.name, err)
	}
	out.submit1 = []string{"state=" + res1.State, "runId=" + strconv.FormatBool(res1.RunID != "")}
	tr.waitDone(t, 1)

	state, err = tr.c.SessionState(ctx, out.sessionID)
	if err != nil {
		t.Fatalf("%s session.state after prompt #1: %v", tr.name, err)
	}
	if state.Snapshot.Operation != string(agenthost.OpIdle) || state.Snapshot.Running || state.Snapshot.Busy {
		t.Fatalf("%s session.state after prompt #1 = operation %q running=%v busy=%v, want idle",
			tr.name, state.Snapshot.Operation, state.Snapshot.Running, state.Snapshot.Busy)
	}
	if state.Snapshot.Model.ID != realLoopModel {
		t.Fatalf("%s session.state model = %q, want %q", tr.name, state.Snapshot.Model.ID, realLoopModel)
	}
	out.state1 = canonWireState(state, out.sessionID)

	sessions, err := tr.c.ListSessions(ctx, 50)
	if err != nil {
		t.Fatalf("%s session.list: %v", tr.name, err)
	}
	found := false
	for _, s := range sessions {
		if s.ID == out.sessionID {
			found = true
			out.list1 = canonSessionSummary(s)
			break
		}
	}
	if !found {
		t.Fatalf("%s session.list does not show its own session %s", tr.name, out.sessionID)
	}

	page1, err := tr.c.HistoryPage(ctx, hostapi.WireSessionHistoryParams{SessionID: out.sessionID})
	if err != nil {
		t.Fatalf("%s session.history #1: %v", tr.name, err)
	}
	out.page1 = canonHistoryPageShape(page1)
	out.history1 = historyTexts(page1.Messages)

	// ---- 3. prompt #2 → done → the transcript holds both turns ----
	res2, err := tr.c.SubmitPrompt(ctx, out.sessionID, parityPrompt2)
	if err != nil {
		t.Fatalf("%s session.prompt #2: %v", tr.name, err)
	}
	if res2.State != hostapi.SubmitStateStarted {
		t.Fatalf("%s session.prompt #2 state = %q, want started", tr.name, res2.State)
	}
	tr.waitDone(t, 2)

	page2, err := tr.c.HistoryPage(ctx, hostapi.WireSessionHistoryParams{SessionID: out.sessionID})
	if err != nil {
		t.Fatalf("%s session.history #2: %v", tr.name, err)
	}
	out.page2 = canonHistoryPageShape(page2)
	out.history2 = historyTexts(page2.Messages)
	if len(out.history2) != 4 {
		t.Fatalf("%s history after two prompts has %d messages, want 4: %v", tr.name, len(out.history2), out.history2)
	}

	report, err := tr.c.Report(ctx, out.sessionID, "session", false)
	if err != nil {
		t.Fatalf("%s session.report {session}: %v", tr.name, err)
	}
	out.report = canonReportText(report.Text, out.sessionID)

	// ---- 4. error parity ----
	out.errors["resume-unknown-session"] = parityCode(t, func() error {
		_, rerr := tr.c.Resume(ctx, "parity-no-such-session", hostapi.WireSessionResumeParams{
			Mode: hostapi.ResumeModeOwner, Subscribe: parityBoolPtr(false),
		})
		return rerr
	}())
	out.errors["resume-invalid-mode"] = parityCode(t, func() error {
		_, rerr := tr.c.Resume(ctx, out.sessionID, hostapi.WireSessionResumeParams{Mode: "parity-bogus"})
		return rerr
	}())
	out.errors["prompt-empty"] = parityCode(t, func() error {
		_, perr := tr.c.SubmitPrompt(ctx, out.sessionID, "")
		return perr
	}())
	out.errors["state-unknown-session"] = parityCode(t, func() error {
		_, serr := tr.c.SessionState(ctx, "parity-no-such-session")
		return serr
	}())

	// ---- 5. detach → resume owner → close ----
	detachedRes, err := tr.c.DetachSession(ctx, out.sessionID, "parity")
	if err != nil {
		t.Fatalf("%s session.detach: %v", tr.name, err)
	}
	out.detached = []string{"ok=" + strconv.FormatBool(detachedRes.OK)}

	subscribe, includeHistory := false, true
	resumed, err := tr.c.Resume(ctx, out.sessionID, hostapi.WireSessionResumeParams{
		Mode:           hostapi.ResumeModeOwner,
		Subscribe:      &subscribe,
		IncludeHistory: &includeHistory,
	})
	if err != nil {
		t.Fatalf("%s session.resume after detach: %v", tr.name, err)
	}
	out.resumed = canonResumeResult(resumed, out.sessionID)

	closed, err := tr.c.CloseSession(ctx, out.sessionID)
	if err != nil {
		t.Fatalf("%s session.close: %v", tr.name, err)
	}
	out.closed = canonCloseResult(closed, out.sessionID)

	out.errors["state-closed-session"] = parityCode(t, func() error {
		_, serr := tr.c.SessionState(ctx, out.sessionID)
		return serr
	}())

	// client.detach on a lease that owns nothing any more: the result shape
	// (ok + the detached/watching counts) must agree even when both are zero.
	detachAll, err := tr.c.Detach(ctx)
	if err != nil {
		t.Fatalf("%s client.detach: %v", tr.name, err)
	}
	out.detachAll = []string{
		"ok=" + strconv.FormatBool(detachAll.OK),
		"detached=" + strconv.Itoa(detachAll.Detached),
		"watching=" + strconv.Itoa(detachAll.Watching),
	}

	// ---- 6. the persisted transcript ----
	out.persisted = persistedTranscript(t, out.sessionID)
	return out
}

// waitDone blocks until the transport's event log holds n done frames.
func (tr parityTransport) waitDone(t *testing.T, n int) {
	t.Helper()
	tr.log.waitFor(t, fmt.Sprintf("done #%d over %s", n, tr.name), func(evs []hostapi.WireEvent) bool {
		return countType(evs, hostapi.EventTypeDone) >= n
	})
}

// parityCode reduces an error to its wire code, asserting the call really
// failed with a protocol error rather than a transport failure (an HTTP-level
// 4xx is *hostclient.ErrHTTPStatus, not a *hostapi.WireError).
func parityCode(t *testing.T, err error) int {
	t.Helper()
	if err == nil {
		return 0
	}
	var we *hostapi.WireError
	if !errors.As(err, &we) {
		t.Fatalf("error %v (%T) is not a *hostapi.WireError: a transport-level refusal would hide a contract difference", err, err)
	}
	return we.Code
}

// parityBoolPtr returns a pointer to v for the tri-state resume params.
func parityBoolPtr(v bool) *bool { return &v }

// normalizeSessionID replaces the session id with a placeholder wherever a
// derived string (a resume hint) carries it.
func normalizeSessionID(s, sessionID string) string {
	if sessionID == "" {
		return s
	}
	return strings.ReplaceAll(s, sessionID, "<session-id>")
}

// ---------- normalisers ----------

// canonCreateResult renders the parts of session.create both transports must
// agree on. Epoch, ReplayFrom/ReplayTo, the subscription id and SubTTLMs are
// the whitelisted transport/seq differences (§9.4) and are deliberately not
// part of the comparison.
func canonCreateResult(r hostapi.WireCreateResult, sessionID string) []string {
	lines := []string{
		"session.cwd=" + r.Session.Cwd,
		"session.model=" + r.Session.Model,
		"session.provider=" + r.Session.Provider,
		"session.isSubAgent=" + strconv.FormatBool(r.Session.IsSubAgent),
		"replay.count=" + strconv.Itoa(len(r.Replay)),
		"partial=" + strconv.FormatBool(r.Partial != nil),
	}
	return append(lines, prefixLines("state.", canonWireState(r.State, sessionID))...)
}

// canonState renders the snapshot fields a client acts on. Volatile values
// (rev, timestamps, sub-agent versions) are dropped; the transport-scoped
// --approve seed (Trust.SessionTrusted) is compared separately in compare.
func canonWireState(s hostapi.WireState, sessionID string) []string {
	sn := s.Snapshot
	tools := make([]string, 0, len(sn.Tools))
	for _, tool := range sn.Tools {
		tools = append(tools, tool.Name)
	}
	// The tool list preserves registration order in the host; sorting makes the
	// comparison independent of map iteration anywhere in the assembly.
	sort.Strings(tools)
	return []string{
		"operation=" + sn.Operation,
		"running=" + strconv.FormatBool(sn.Running),
		"busy=" + strconv.FormatBool(sn.Busy),
		"inputQueueable=" + strconv.FormatBool(sn.InputQueueable),
		"compactOwnsKeyboard=" + strconv.FormatBool(sn.CompactOwnsKeyboard),
		"shellBusy=" + strconv.FormatBool(sn.ShellBusy),
		"session.cwd=" + sn.Session.Cwd,
		"session.model=" + sn.Session.Model,
		"session.provider=" + sn.Session.Provider,
		"session.title=" + sn.Session.Title,
		"session.isSubAgent=" + strconv.FormatBool(sn.Session.IsSubAgent),
		"model.id=" + sn.Model.ID,
		"model.provider=" + sn.Model.Provider,
		"model.protocol=" + sn.Model.Protocol,
		"model.thinking=" + string(sn.Model.Thinking),
		fmt.Sprintf("model.budget=%d/%d/%d/%d/%.4f/%s",
			sn.Model.Budget.InputBudget, sn.Model.Budget.TriggerPoint, sn.Model.Budget.LoopWindow,
			sn.Model.Budget.Reserve, sn.Model.Budget.Fraction, sn.Model.Budget.TriggerSource),
		"pending=" + strconv.FormatBool(sn.Pending != nil),
		"tools=" + strings.Join(tools, ","),
		"skills=" + strconv.Itoa(len(sn.Skills)),
		"mcp=" + strconv.Itoa(len(sn.MCP)),
		"trust.enabled=" + strconv.FormatBool(sn.Trust.Enabled),
		"trust.found=" + strconv.FormatBool(sn.Trust.Found),
		"trust.decision=" + string(sn.Trust.Decision),
		"trust.alwaysApproved=" + strconv.FormatBool(sn.Trust.AlwaysApproved),
		"gate.active=" + strconv.FormatBool(sn.Gate.Active),
		"gate.automatic=" + strconv.FormatBool(sn.Gate.Automatic),
		"gate.attempt=" + strconv.Itoa(sn.Gate.Attempt),
		"gate.lastErr=" + sn.Gate.LastErr,
		"reload.inProgress=" + strconv.FormatBool(sn.Reload.InProgress),
		"reload.lastErr=" + sn.Reload.LastErr,
		"reload.summary=" + strings.Join(sn.Reload.Summary, "|"),
		"subAgents=" + strconv.Itoa(len(s.SubAgents)),
		"resumeHint=" + normalizeSessionID(s.ResumeHint, sessionID),
	}
}

// prefixLines prefixes every line of list with p.
func prefixLines(p string, list []string) []string {
	out := make([]string, 0, len(list))
	for _, line := range list {
		out = append(out, p+line)
	}
	return out
}

// canonSessionSummary renders a session.list entry without its id or
// timestamp: what remains is the cwd, the model and the preview both
// transports must compute identically.
func canonSessionSummary(s hostapi.WireSessionSummary) []string {
	return []string{
		"cwd=" + s.Cwd,
		"model=" + s.Model,
		"preview=" + s.Preview,
	}
}

// canonHistoryPageShape renders the paging shape of one session.history page;
// the snapshot id is per-call state, not a business value.
func canonHistoryPageShape(p hostapi.WireHistoryPage) []string {
	return []string{
		"messages=" + strconv.Itoa(len(p.Messages)),
		"complete=" + strconv.FormatBool(p.Complete),
		"nextOffset=" + strconv.Itoa(p.NextOffset),
		"pageOversize=" + strconv.FormatBool(p.PageOversize),
		"contentOmitted=" + strconv.FormatBool(p.ContentOmitted),
	}
}

// canonResumeResult renders a session.resume answer: the granted role, the
// history page (rendered as the same role/text lines historyTexts produces)
// and the snapshot. Epoch/Replay/SubscriptionID are the whitelisted
// transport/seq values.
func canonResumeResult(r hostapi.WireResumeResult, sessionID string) []string {
	lines := []string{
		"role=" + r.Role,
		"history=" + strconv.FormatBool(r.History != nil),
		"replay.count=" + strconv.Itoa(len(r.Replay)),
		"eventsTruncated=" + strconv.FormatBool(r.EventsTruncated),
		"partial=" + strconv.FormatBool(r.Partial != nil),
		"historyComplete=" + optionalBool(r.HistoryComplete),
		"historyNextOffset=" + optionalInt(r.HistoryNextOffset),
	}
	if r.History != nil {
		lines = append(lines, "historyTexts="+strings.Join(historyTexts(*r.History), "; "))
	}
	return append(lines, prefixLines("state.", canonWireState(r.State, sessionID))...)
}

// canonReportText normalises a session.report text: the session id becomes a
// placeholder and the creation timestamp line (the only wall-clock value the
// session report carries) is reduced to its presence. Every other line —
// message count, estimated tokens, model/provider, compaction count — is
// compared verbatim.
func canonReportText(text, sessionID string) []string {
	raw := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	out := make([]string, 0, len(raw))
	for _, line := range raw {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "created:") {
			out = append(out, "created: <timestamp>")
			continue
		}
		out = append(out, normalizeSessionID(trimmed, sessionID))
	}
	return out
}

// canonCloseResult renders a session.close answer. The resume hint is expected
// to be the same command on both wires once the session id is normalised.
func canonCloseResult(r hostapi.WireCloseResult, sessionID string) []string {
	return []string{
		"ok=" + strconv.FormatBool(r.OK),
		"resumeHint=" + normalizeSessionID(r.ResumeHint, sessionID),
		"saveWarning=" + canonWireErr(r.SaveWarning),
	}
}

// canonWireErr renders a wire error by code and message (nil renders "none").
func canonWireErr(e *hostapi.WireError) string {
	if e == nil {
		return "none"
	}
	return fmt.Sprintf("code=%d message=%q", e.Code, e.Message)
}

// optionalBool renders a *bool with a distinct "nil" state: absent and false
// are different answers.
func optionalBool(v *bool) string {
	if v == nil {
		return "nil"
	}
	return strconv.FormatBool(*v)
}

// optionalInt renders a *int with a distinct "nil" state.
func optionalInt(v *int) string {
	if v == nil {
		return "nil"
	}
	return strconv.Itoa(*v)
}

// ---------- persisted transcript ----------

// persistedTranscript reads the session file the host wrote under the session
// store and renders every persisted message as "role: text". This is the
// on-disk half of §9.4: the same script must leave the same transcript on disk
// whichever transport carried it.
func persistedTranscript(t *testing.T, sessionID string) []string {
	t.Helper()
	store, err := session.NewStore(session.DefaultDir())
	if err != nil {
		t.Fatalf("open session store %s: %v", session.DefaultDir(), err)
	}
	if !store.Exists(sessionID) {
		dir := store.Dir()
		entries, _ := os.ReadDir(dir)
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("no persisted transcript for %s under %s (files: %v)", sessionID, dir, names)
	}
	_, msgs, err := store.Load(sessionID)
	if err != nil {
		t.Fatalf("load persisted transcript %s: %v", sessionID, err)
	}
	out := make([]string, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, persistedMessageLine(t, m))
	}
	return out
}

// persistedMessageLine renders one persisted agentcore message as
// "role: text". It decodes through JSON rather than type-switching so the
// rendering follows the on-disk format (which is what this test is about).
func persistedMessageLine(t *testing.T, m agentcore.Message) string {
	t.Helper()
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal persisted message: %v", err)
	}
	var dec struct {
		Role    string `json:"role"`
		Summary string `json:"summary"`
		Content []struct {
			Type      string          `json:"type"`
			Text      string          `json:"text"`
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &dec); err != nil {
		t.Fatalf("decode persisted message %s: %v", raw, err)
	}
	if dec.Summary != "" {
		return dec.Role + ": " + dec.Summary
	}
	var b strings.Builder
	for _, c := range dec.Content {
		switch c.Type {
		case "text":
			b.WriteString(c.Text)
		case "thinking":
			b.WriteString("[thinking]")
		case "toolCall":
			b.WriteString("[call:" + c.Name + " " + string(c.Arguments) + "]")
		case "image":
			b.WriteString("[image]")
		default:
			b.WriteString("[" + c.Type + "]")
		}
	}
	return dec.Role + ": " + b.String()
}
