// This file drives the local socket end to end against *real* agenthosts
// assembled by the production SpecFactory (spec-host-standard-interface §8 P5
// acceptance: create/resume/history/prompt/stream/done/queue/cancel/compact/
// reload/close/detach/observer/adopt, each through a real host with
// production's own provider resolution, tool registry, system prompt and
// persistence).
//
// The transport's own contract (framing, codes, shutdown) and the manager's
// state machine are pinned over a scripted fake host in transport_test.go and
// the hostmanager tests. What these tests add is the wiring only a real runtime
// can prove: a real model streamed over a real socket, a real tool executed, a
// real transcript persisted and resumed, real queueing and cancellation, a real
// compaction summarization call and a real config reload.
//
// One seam is supplied by the test rather than by NewProdFactory: the reload
// test's factory mirrors the production assembly but also wires Spec.Reloader
// (the production factory wires none today, so session.reload against it fails
// with an internal error instead of reaching a reload). Everything the host
// does with the reload outcome — applying the fresh environment, preserving the
// transcript, publishing reload.notice and state.changed — is the production
// path.
package hostserver

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/cli/run"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostclient"
	"github.com/roberChen/pigo/internal/hostmanager"
	"github.com/roberChen/pigo/internal/sessionshell"
)

// ---------- assertions and projections ----------

// writeFixture writes one file into the session working directory.
func writeFixture(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatalf("write fixture %s: %v", name, err)
	}
}

// requireWireCode asserts that err is a WireError carrying code.
func requireWireCode(t *testing.T, err error, code int, what string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: expected wire error %d, got no error", what, code)
	}
	var we *hostapi.WireError
	if !errors.As(err, &we) {
		t.Fatalf("%s: error %v (%T) is not a *hostapi.WireError", what, err, err)
	}
	if we.Code != code {
		t.Fatalf("%s: wire error code = %d (%s), want %d", what, we.Code, we.Message, code)
	}
}

// runStartedPrompts returns the prompt of every run.started frame, in order.
func runStartedPrompts(events []hostapi.WireEvent) []string {
	var out []string
	for _, ev := range events {
		if ev.Type != hostapi.EventTypeRunStarted {
			continue
		}
		var d hostapi.WireRunStartedData
		if err := json.Unmarshal(ev.Data, &d); err == nil {
			out = append(out, d.Prompt)
		}
	}
	return out
}

// doneErrors returns the error of every done frame, in order.
func doneErrors(events []hostapi.WireEvent) []*hostapi.WireError {
	var out []*hostapi.WireError
	for _, ev := range events {
		if ev.Type != hostapi.EventTypeDone {
			continue
		}
		var d hostapi.WireDoneData
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			out = append(out, &hostapi.WireError{Code: -1, Message: "undecodable done: " + err.Error()})
			continue
		}
		out = append(out, d.Error)
	}
	return out
}

// queueUpdates returns every queue.update frame's item texts, in order.
func queueUpdates(events []hostapi.WireEvent) [][]string {
	var out [][]string
	for _, ev := range events {
		if ev.Type != hostapi.EventTypeQueueUpdate {
			continue
		}
		var d hostapi.WireQueueUpdateData
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			continue
		}
		texts := make([]string, 0, len(d.Items))
		for _, it := range d.Items {
			texts = append(texts, it.Text)
		}
		out = append(out, texts)
	}
	return out
}

// streamedText concatenates every text.delta in the list.
func streamedText(events []hostapi.WireEvent) string {
	var b strings.Builder
	for _, ev := range events {
		if ev.Type != hostapi.EventTypeTextDelta {
			continue
		}
		var d hostapi.WireTextDeltaData
		if err := json.Unmarshal(ev.Data, &d); err == nil {
			b.WriteString(d.Delta)
		}
	}
	return b.String()
}

// messageText extracts the readable text of one history message: its text
// blocks, its compaction summary, or its tool result content.
func messageText(m hostapi.WireMessage) string {
	if m.Summary != "" {
		return m.Summary
	}
	var b strings.Builder
	for _, c := range m.Content {
		switch c.Type {
		case "text":
			b.WriteString(c.Text)
		case "toolCall":
			b.WriteString("[call:" + c.Name + " " + string(c.Arguments) + "]")
		}
	}
	return b.String()
}

// historyTexts renders a transcript as "role: text" lines for assertions.
func historyTexts(msgs []hostapi.WireMessage) []string {
	out := make([]string, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, m.Role+": "+messageText(m))
	}
	return out
}

// requestJSON decodes one captured chat-completion request body.
func requestJSON(t *testing.T, body string) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("decode request body: %v\n%s", err, body)
	}
	return out
}

// requestUserTexts returns the user messages carried in one captured request.
func requestUserTexts(t *testing.T, body string) []string {
	t.Helper()
	req := requestJSON(t, body)
	msgs, _ := req["messages"].([]any)
	var out []string
	for _, raw := range msgs {
		m, _ := raw.(map[string]any)
		if m["role"] != "user" {
			continue
		}
		if text, ok := m["content"].(string); ok {
			out = append(out, text)
		}
	}
	return out
}

// toolNamesInRequest lists the tool names the model was offered in one request.
func toolNamesInRequest(t *testing.T, body string) []string {
	t.Helper()
	req := requestJSON(t, body)
	tools, _ := req["tools"].([]any)
	names := make([]string, 0, len(tools))
	for _, raw := range tools {
		tool, _ := raw.(map[string]any)
		fn, _ := tool["function"].(map[string]any)
		if name, ok := fn["name"].(string); ok {
			names = append(names, name)
		}
	}
	return names
}

// ---------- tests ----------

// TestRealHostProductionTurn drives one tool-using turn through the production
// wiring and checks the whole round trip: the model is offered the real tool
// set and system prompt, the tool runs in the session cwd, the event stream
// carries the turn, the transcript is persisted and resumed by a new
// connection, and the session closes cleanly.
func TestRealHostProductionTurn(t *testing.T) {
	cwd := t.TempDir()
	writeFixture(t, cwd, "hello.txt", "line one\nline two\n")

	llm := newScriptedLLM(t, realLoopModel)
	llm.push(llmReply{Tool: "read", Args: `{"path":"hello.txt","description":"read the fixture file"}`})
	llm.push(llmReply{Text: "The file contains two lines.", InTok: 30, OutTok: 8})

	host := startProdRealHost(t, llm, cwd)
	owner, log := host.connectWithEvents("owner")
	ctx := context.Background()
	sessionID := host.createSession(owner)

	res, err := owner.SubmitPrompt(ctx, sessionID, "read hello.txt for me")
	if err != nil {
		t.Fatalf("session.prompt: %v", err)
	}
	if res.State != hostapi.SubmitStateStarted || res.RunID == "" {
		t.Fatalf("session.prompt result = %+v, want started with a run id", res)
	}

	events := log.waitFor(t, "the turn to finish", func(evs []hostapi.WireEvent) bool {
		return countType(evs, hostapi.EventTypeDone) >= 1
	})

	// The production wiring really assembled the built-in tool set and a system
	// prompt: the model was offered the tools and a system message.
	bodies := llm.requestBodies()
	if len(bodies) != 2 {
		t.Fatalf("the model saw %d request(s), want 2 (tool call turn then answer)", len(bodies))
	}
	tools := toolNamesInRequest(t, bodies[0])
	for _, want := range []string{"read", "write", "edit", "bash", "grep", "task"} {
		found := false
		for _, name := range tools {
			if name == want {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("the model was not offered the built-in %q tool; tools = %v", want, tools)
		}
	}
	req := requestJSON(t, bodies[0])
	msgs, _ := req["messages"].([]any)
	if len(msgs) == 0 {
		t.Fatalf("the model request carries no messages: %v", req)
	}
	sys, _ := msgs[0].(map[string]any)
	if sys["role"] != "system" {
		t.Fatalf("first model message role = %v, want system (the production system prompt)", sys["role"])
	}
	if content, _ := sys["content"].(string); strings.TrimSpace(content) == "" {
		t.Fatalf("the production system prompt is empty")
	}

	// The tool call ran for real and its result reached the turn.
	if countType(events, hostapi.EventTypeToolStart) != 1 || countType(events, hostapi.EventTypeToolEnd) != 1 {
		t.Fatalf("tool lifecycle frames missing: %v", eventTypes(events))
	}
	var start hostapi.WireToolStartData
	var end hostapi.WireToolEndData
	for _, ev := range events {
		var err error
		switch ev.Type {
		case hostapi.EventTypeToolStart:
			err = json.Unmarshal(ev.Data, &start)
		case hostapi.EventTypeToolEnd:
			err = json.Unmarshal(ev.Data, &end)
		}
		if err != nil {
			t.Fatalf("decode %s: %v", ev.Type, err)
		}
	}
	if start.Name != "read" || !strings.Contains(string(start.Input), "hello.txt") {
		t.Fatalf("tool.start = %+v, want a read of hello.txt", start)
	}
	if !end.OK || !strings.Contains(end.Result, "line one") || !strings.Contains(end.Result, "line two") {
		t.Fatalf("tool.end = %+v, want the numbered file content", end)
	}
	dones := doneErrors(events)
	if len(dones) != 1 || dones[0] != nil {
		t.Fatalf("done errors = %v, want one clean done", dones)
	}
	if got := streamedText(events); !strings.Contains(got, "The file contains two lines.") {
		t.Fatalf("streamed text = %q, want the model's answer", got)
	}
	if got := runStartedPrompts(events); len(got) != 1 || got[0] != "read hello.txt for me" {
		t.Fatalf("run.started prompts = %v, want the prompt", got)
	}

	// The committed transcript: user, assistant tool call, tool result, answer.
	history, err := owner.FetchHistory(ctx, sessionID)
	if err != nil {
		t.Fatalf("session.history: %v", err)
	}
	lines := historyTexts(history)
	if len(lines) != 4 {
		t.Fatalf("history has %d messages, want 4: %v", len(lines), lines)
	}
	if lines[0] != "user: read hello.txt for me" {
		t.Fatalf("history[0] = %q", lines[0])
	}
	if !strings.HasPrefix(lines[1], "assistant: [call:read ") {
		t.Fatalf("history[1] = %q, want the assistant tool call", lines[1])
	}
	if history[2].Role != "toolResult" || !strings.Contains(lines[2], "line one") {
		t.Fatalf("history[2] = %q, want the tool result content", lines[2])
	}
	if lines[3] != "assistant: The file contains two lines." {
		t.Fatalf("history[3] = %q, want the final answer", lines[3])
	}

	// The authoritative state and the report agree with the session and the
	// production configuration.
	state, err := owner.SessionState(ctx, sessionID)
	if err != nil {
		t.Fatalf("session.state: %v", err)
	}
	if state.Snapshot.Running || state.Snapshot.Busy {
		t.Fatalf("state after done reports running=%v busy=%v, want idle", state.Snapshot.Running, state.Snapshot.Busy)
	}
	if state.Rev != state.Snapshot.Rev {
		t.Fatalf("state.Rev = %d, snapshot.Rev = %d, want the same counter", state.Rev, state.Snapshot.Rev)
	}
	if state.Snapshot.Session.ID != sessionID {
		t.Fatalf("state session id = %q, want %q", state.Snapshot.Session.ID, sessionID)
	}
	if state.Snapshot.Model.ID != realLoopModel {
		t.Fatalf("state model = %q, want %q", state.Snapshot.Model.ID, realLoopModel)
	}
	report, err := owner.Report(ctx, sessionID, "status", false)
	if err != nil {
		t.Fatalf("session.report: %v", err)
	}
	if !strings.Contains(report.Text, realLoopModel) || !strings.Contains(report.Text, cwd) {
		t.Fatalf("report does not describe the live session:\n%s", report.Text)
	}

	// The session is on disk under the id the create reply named, so the list
	// shows it.
	if !listedSession(t, owner, sessionID) {
		t.Fatalf("session %s is missing from session.list", sessionID)
	}

	// Detach (connection close) releases ownership without touching the
	// transcript; a second connection resumes it as owner with the history.
	if err := owner.Close(); err != nil {
		t.Fatalf("owner close: %v", err)
	}
	next, _ := host.connectWithEvents("owner-2")
	resumed, err := next.ResumeSession(ctx, sessionID)
	if err != nil {
		t.Fatalf("session.resume: %v", err)
	}
	if resumed.Role != hostapi.RoleOwner {
		t.Fatalf("resume role = %q, want owner", resumed.Role)
	}
	if resumed.History == nil {
		t.Fatalf("session.resume returned no history: %+v", resumed)
	}
	if got := historyTexts(*resumed.History); len(got) != 4 {
		t.Fatalf("resumed history has %d messages, want 4: %v", len(got), got)
	}
	if resumed.Epoch == "" || resumed.State.Snapshot.Session.ID != sessionID {
		t.Fatalf("resume result carries no epoch or the wrong session: %+v", resumed)
	}

	// The resumed session keeps going on the same transcript.
	llm.push(llmReply{Text: "Resumed answer."})
	if _, err := next.SubmitPrompt(ctx, sessionID, "say that again"); err != nil {
		t.Fatalf("prompt after resume: %v", err)
	}
	history = waitHistoryLen(t, next, sessionID, 6)
	if last := history[5]; last.Role != "assistant" || !strings.Contains(messageText(last), "Resumed answer.") {
		t.Fatalf("history[5] = %q, want the resumed answer", historyTexts(history)[5])
	}

	// Closing the session settles it and the id leaves the list.
	closed, err := next.CloseSession(ctx, sessionID)
	if err != nil {
		t.Fatalf("session.close: %v", err)
	}
	if !closed.OK {
		t.Fatalf("session.close result = %+v, want ok", closed)
	}
	if closed.ResumeHint == "" {
		t.Fatalf("session.close result carries no resume hint: %+v", closed)
	}
	// A finalized session leaves the registry: it is no longer addressable
	// (§4.6 -- the persisted transcript remains on disk for a later resume, so
	// session.list may still show it as a stored session).
	if _, err := next.SessionState(ctx, sessionID); err == nil {
		t.Fatalf("session.state answered for the closed session %s", sessionID)
	} else {
		requireWireCode(t, err, hostapi.ErrCodeNotFound, "session.state after close")
	}
}

// listedSession reports whether session.list shows the session.
func listedSession(t *testing.T, c *hostclient.Client, sessionID string) bool {
	t.Helper()
	sessions, err := c.ListSessions(context.Background(), 50)
	if err != nil {
		t.Fatalf("session.list: %v", err)
	}
	for _, s := range sessions {
		if s.ID == sessionID {
			return true
		}
	}
	return false
}

// waitHistoryLen waits until session.history has at least n messages and
// returns them.
func waitHistoryLen(t *testing.T, c *hostclient.Client, sessionID string, n int) []hostapi.WireMessage {
	t.Helper()
	deadline := time.Now().Add(realWaitTimeout)
	last, lastErr := 0, error(nil)
	for {
		hist, err := c.FetchHistory(context.Background(), sessionID)
		if err == nil && len(hist) >= n {
			return hist
		}
		last, lastErr = len(hist), err
		if time.Now().After(deadline) {
			t.Fatalf("history stayed at %d message(s) in %s, want >= %d (last error: %v)",
				last, realWaitTimeout, n, lastErr)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestRealHostQueueAndCancel pins the two asynchronous input paths against a
// real host (the host half of TC-TUI-005, plus the cancel path of TC-TUI-010's
// session lifecycle): prompts submitted while a turn is streaming join the queue
// and are delivered to that running turn when the model continues (the host's
// follow-up seam), and a parked model stream can be cancelled with the
// ERR_CANCELLED done while the session stays usable afterwards.
func TestRealHostQueueAndCancel(t *testing.T) {
	cwd := t.TempDir()
	llm := newScriptedLLM(t, realLoopModel)
	llm.push(llmReply{Text: "first answer"})
	llm.push(llmReply{Text: "follow-up answer"})
	llm.push(llmReply{Text: "cancelled answer"})
	llm.push(llmReply{Text: "answer after cancel"})

	host := startProdRealHost(t, llm, cwd)
	c, log := host.connectWithEvents("queue")
	ctx := context.Background()
	sessionID := host.createSession(c)

	// The first stream parks after its first delta, so the turn is genuinely
	// running while the next two prompts are submitted.
	entered, release := llm.gateNext()
	t.Cleanup(release)
	if res, err := c.SubmitPrompt(ctx, sessionID, "first prompt"); err != nil {
		t.Fatalf("session.prompt 1: %v", err)
	} else if res.State != hostapi.SubmitStateStarted {
		t.Fatalf("prompt 1 state = %q, want started", res.State)
	}
	select {
	case <-entered:
	case <-time.After(realWaitTimeout):
		t.Fatal("the first model stream never started")
	}
	log.waitFor(t, "the first delta", func(evs []hostapi.WireEvent) bool {
		return countType(evs, hostapi.EventTypeTextDelta) >= 1
	})

	for _, prompt := range []string{"second prompt", "third prompt"} {
		res, err := c.SubmitPrompt(ctx, sessionID, prompt)
		if err != nil {
			t.Fatalf("session.prompt %q: %v", prompt, err)
		}
		if res.State != hostapi.SubmitStateQueued || res.QueueID == 0 {
			t.Fatalf("prompt %q result = %+v, want queued with a queue id", prompt, res)
		}
	}
	// queue.update republishes the whole queue on every change: the last one
	// before the release holds both pending prompts in submission order.
	log.waitFor(t, "both queued prompts to be published", func(evs []hostapi.WireEvent) bool {
		ups := queueUpdates(evs)
		if len(ups) == 0 {
			return false
		}
		last := ups[len(ups)-1]
		return len(last) == 2 && last[0] == "second prompt" && last[1] == "third prompt"
	})

	// Releasing the model delivers the queued prompts to the running turn with
	// no further client call: one run, a second model request carrying both.
	release()
	events := log.waitFor(t, "the run to settle", func(evs []hostapi.WireEvent) bool {
		return countType(evs, hostapi.EventTypeDone) >= 1
	})
	if got := runStartedPrompts(events); len(got) != 1 || got[0] != "first prompt" {
		t.Fatalf("run.started prompts = %v, want only the running turn", got)
	}
	if errs := doneErrors(events); len(errs) != 1 || errs[0] != nil {
		t.Fatalf("done errors = %v, want one clean done", errs)
	}
	streamed := streamedText(events)
	if !strings.Contains(streamed, "first answer") || !strings.Contains(streamed, "follow-up answer") {
		t.Fatalf("streamed text = %q, want both the first answer and the follow-up answer", streamed)
	}
	if got := llm.chatCount(); got != 2 {
		t.Fatalf("the model saw %d request(s) in the queued run, want 2", got)
	}
	if users := requestUserTexts(t, llm.requestBodies()[1]); len(users) != 3 ||
		users[1] != "second prompt" || users[2] != "third prompt" {
		t.Fatalf("follow-up request user messages = %v, want both queued prompts appended", users)
	}
	// The queue is drained once the follow-up turn consumed it.
	ups := queueUpdates(log.snapshot())
	if len(ups) == 0 || len(ups[len(ups)-1]) != 0 {
		t.Fatalf("queue updates = %v, want a trailing empty queue", ups)
	}

	// Cancel while the model is parked mid-stream.
	entered2, release2 := llm.gateNext()
	t.Cleanup(release2)
	if res, err := c.SubmitPrompt(ctx, sessionID, "will be cancelled"); err != nil {
		t.Fatalf("session.prompt cancel-run: %v", err)
	} else if res.State != hostapi.SubmitStateStarted {
		t.Fatalf("cancel-run state = %q, want started", res.State)
	}
	select {
	case <-entered2:
	case <-time.After(realWaitTimeout):
		t.Fatal("the to-be-cancelled model stream never started")
	}
	cancelRes, err := c.Cancel(ctx, sessionID)
	if err != nil {
		t.Fatalf("session.cancel: %v", err)
	}
	if !cancelRes.Cancelled || cancelRes.Operation != hostapi.CancelOpRun || cancelRes.RunID == "" {
		t.Fatalf("session.cancel result = %+v, want a cancelled run", cancelRes)
	}
	events = log.waitFor(t, "the cancelled run's done", func(evs []hostapi.WireEvent) bool {
		return countType(evs, hostapi.EventTypeDone) >= 2
	})
	errs := doneErrors(events)
	if errs[1] == nil || errs[1].Code != hostapi.ErrCodeCancelled {
		t.Fatalf("cancelled run done error = %v, want ERR_CANCELLED (%d)", errs[1], hostapi.ErrCodeCancelled)
	}
	// The endpoint must have seen the parked stream closed by the client, not
	// completed. Its handler notices the closed connection just after the
	// runtime has already ended the run, so this waits rather than checks.
	llm.waitCancels(t, 1)
	if got := llm.cancelCount(); got != 1 {
		t.Fatalf("the model endpoint saw %d cancelled stream(s), want exactly 1", got)
	}

	// The session survives the cancel: the next prompt starts a fresh run and
	// completes cleanly.
	llm.push(llmReply{Text: "answer after cancel"})
	if res, err := c.SubmitPrompt(ctx, sessionID, "after cancel"); err != nil {
		t.Fatalf("session.prompt after cancel: %v", err)
	} else if res.State != hostapi.SubmitStateStarted {
		t.Fatalf("prompt after cancel state = %q, want started", res.State)
	}
	events = log.waitFor(t, "the run after cancel", func(evs []hostapi.WireEvent) bool {
		return countType(evs, hostapi.EventTypeDone) >= 3
	})
	errs = doneErrors(events)
	if len(errs) != 3 || errs[2] != nil {
		t.Fatalf("done errors = %v, want clean, cancelled, clean", errs)
	}
	if got := streamedText(events); !strings.Contains(got, "answer after cancel") {
		t.Fatalf("streamed text = %q, want the post-cancel answer", got)
	}
	if got := runStartedPrompts(events); len(got) != 3 ||
		got[0] != "first prompt" || got[1] != "will be cancelled" || got[2] != "after cancel" {
		t.Fatalf("run.started prompts = %v, want the three runs in order", got)
	}
	history, err := c.FetchHistory(ctx, sessionID)
	if err != nil {
		t.Fatalf("session.history: %v", err)
	}
	if len(history) < 2 || !strings.Contains(messageText(history[len(history)-1]), "answer after cancel") {
		t.Fatalf("history does not end with the post-cancel answer: %v", historyTexts(history))
	}
}

// Post-compact filler: long enough that the most recent messages exceed the
// compaction plan's KeepRecentTokens, so a manual compact really summarizes the
// earlier messages instead of answering "nothing to compact".
func longFiller() string {
	return strings.Repeat("This is a long filler sentence used to grow the context window. ", 2000)
}

// TestRealHostCompactSummarizesThroughTheModel runs a manual compaction over
// the socket with real history large enough to summarize: the host calls the
// model for the summary, publishes the compaction frame and result, rewrites
// the transcript into a checkpoint plus the retained tail, and keeps working
// afterwards.
func TestRealHostCompactSummarizesThroughTheModel(t *testing.T) {
	cwd := t.TempDir()
	const summaryText = "Summary of the earlier turns: the user asked for filler text."
	filler := longFiller()

	llm := newScriptedLLM(t, realLoopModel)
	llm.push(llmReply{Text: filler, InTok: 20000, OutTok: 25000})
	llm.push(llmReply{Text: "short answer"})
	llm.push(llmReply{Text: summaryText})
	llm.push(llmReply{Text: "post-compact answer"})

	host := startProdRealHost(t, llm, cwd)
	c, log := host.connectWithEvents("compact")
	ctx := context.Background()
	sessionID := host.createSession(c)

	// Two turns: the long one fills the context, the short one makes the cut
	// point land before the last two messages.
	if _, err := c.SubmitPrompt(ctx, sessionID, "please write a lot"); err != nil {
		t.Fatalf("session.prompt 1: %v", err)
	}
	log.waitFor(t, "run 1 done", func(evs []hostapi.WireEvent) bool {
		return countType(evs, hostapi.EventTypeDone) >= 1
	})
	if _, err := c.SubmitPrompt(ctx, sessionID, "say something short"); err != nil {
		t.Fatalf("session.prompt 2: %v", err)
	}
	log.waitFor(t, "run 2 done", func(evs []hostapi.WireEvent) bool {
		return countType(evs, hostapi.EventTypeDone) >= 2
	})
	before, err := c.FetchHistory(ctx, sessionID)
	if err != nil {
		t.Fatalf("session.history before compact: %v", err)
	}
	if len(before) != 4 {
		t.Fatalf("history before compact has %d messages, want 4", len(before))
	}

	res, err := c.Compact(ctx, sessionID)
	if err != nil {
		t.Fatalf("session.compact: %v", err)
	}
	if !res.Applied || res.NoOp {
		t.Fatalf("session.compact result = %+v, want an applied compaction", res)
	}
	if res.Event == nil {
		t.Fatalf("session.compact result carries no compaction event: %+v", res)
	}
	if res.Event.Reason != "manual" {
		t.Fatalf("compaction reason = %q, want manual", res.Event.Reason)
	}
	if res.Event.SummarizedCount < 1 || res.Event.KeptCount < 1 {
		t.Fatalf("compaction counts summarized=%d kept=%d, want both >= 1", res.Event.SummarizedCount, res.Event.KeptCount)
	}
	if res.Event.TokensBefore <= res.Event.TokensAfter {
		t.Fatalf("compaction did not shrink the context: %d -> %d tokens", res.Event.TokensBefore, res.Event.TokensAfter)
	}
	if !strings.Contains(res.Event.Summary, summaryText) {
		t.Fatalf("compaction summary does not carry the model's summary:\n%s", res.Event.Summary)
	}
	// The summarization was a real model call: the third request carries the
	// conversation transcript in the summarization prompt.
	if got := llm.chatCount(); got != 3 {
		t.Fatalf("the model saw %d request(s), want 3 (two turns plus the summarization)", got)
	}
	summarizeUsers := requestUserTexts(t, llm.requestBodies()[2])
	if len(summarizeUsers) != 1 || !strings.Contains(summarizeUsers[0], "<conversation>") {
		t.Fatalf("the summarization request does not carry the conversation transcript: %v", summarizeUsers)
	}

	// The compaction frame travels the sequenced stream with the same facts.
	var frame *hostapi.WireEvent
	events := log.waitFor(t, "the compaction frame", func(evs []hostapi.WireEvent) bool {
		for i := range evs {
			if evs[i].Type == hostapi.EventTypeCompaction {
				frame = &evs[i]
				return true
			}
		}
		return false
	})
	if frame == nil {
		t.Fatalf("no compaction frame in the stream: %v", eventTypes(events))
	}
	var ce hostapi.WireCompactionEvent
	if err := json.Unmarshal(frame.Data, &ce); err != nil {
		t.Fatalf("decode compaction frame: %v", err)
	}
	if ce.Reason != "manual" || ce.SummarizedCount != res.Event.SummarizedCount || ce.KeptCount != res.Event.KeptCount {
		t.Fatalf("wire compaction frame = %+v, want the same facts as the result %+v", ce, res.Event)
	}
	if !strings.Contains(ce.Summary, summaryText) {
		t.Fatalf("wire compaction summary does not carry the model's summary:\n%s", ce.Summary)
	}
	// The compaction is session-scoped, not a run: the frame carries no run id.
	if frame.RunID != "" {
		t.Fatalf("compaction frame carries runId %q, want none", frame.RunID)
	}

	// The transcript is now a checkpoint followed by the retained tail, and the
	// session keeps going on it.
	after, err := c.FetchHistory(ctx, sessionID)
	if err != nil {
		t.Fatalf("session.history after compact: %v", err)
	}
	if len(after) == 0 || after[0].Role != "compaction" {
		t.Fatalf("history after compact starts with %v, want a compaction checkpoint: %v",
			firstRole(after), historyTexts(after))
	}
	if !strings.Contains(after[0].Summary, summaryText) {
		t.Fatalf("checkpoint summary does not carry the model's summary:\n%s", after[0].Summary)
	}
	if len(after) != 1+res.Event.KeptCount {
		t.Fatalf("history after compact has %d messages, want the checkpoint plus %d kept", len(after), res.Event.KeptCount)
	}
	if _, err := c.SubmitPrompt(ctx, sessionID, "what now?"); err != nil {
		t.Fatalf("session.prompt after compact: %v", err)
	}
	events = log.waitFor(t, "the post-compact run", func(evs []hostapi.WireEvent) bool {
		return countType(evs, hostapi.EventTypeDone) >= 3
	})
	if errs := doneErrors(events); len(errs) != 3 || errs[2] != nil {
		t.Fatalf("done errors = %v, want the post-compact run clean", errs)
	}
	if got := streamedText(events); !strings.Contains(got, "post-compact answer") {
		t.Fatalf("streamed text = %q, want the post-compact answer", got)
	}
}

// firstRole renders the role of the first message, or "none".
func firstRole(msgs []hostapi.WireMessage) string {
	if len(msgs) == 0 {
		return "none"
	}
	return msgs[0].Role
}

// reloadingFactory is the production session assembly plus the reload seam:
// every Reload re-runs the same environment assembly (the session shell is
// reused, exactly as a reload must) and hands the fresh Env back through the
// host's ReloadOutcome. It stands in for the config-file loader the CLI owns;
// everything the host then does with the outcome is the production path.
type reloadingFactory struct {
	llm     *scriptedLLM
	summary string
}

func (f *reloadingFactory) NewSession(_ context.Context, cfg hostmanager.SessionConfig) (agenthost.Host, error) {
	env, err := f.assemble(cfg.Cwd, nil)
	if err != nil {
		return nil, err
	}
	spec := agenthost.Spec{
		Model:             f.llm.model,
		ProviderName:      env.ProviderName,
		Provider:          env.Provider,
		BaseURL:           f.llm.baseURL(),
		APIKey:            realLoopAPIKey,
		Protocol:          "openai",
		Tools:             env.Tools,
		SysPrompt:         env.SysPrompt,
		Skills:            env.Skills,
		Plugins:           env.Plugins,
		MCP:               env.MCP,
		Cwd:               cfg.Cwd,
		Approve:           cfg.Approve,
		Trust:             cfg.Trust,
		Approver:          cfg.Approver,
		PermissionTimeout: cfg.PermissionTimeout,
		AskTimeout:        cfg.AskTimeout,
		DenySideEffects:   cfg.DenySideEffects,
		OnSnapshotChanged: cfg.OnSnapshotChanged,
		NoPromptTemplates: true,
		SessionID:         cfg.SessionID,
		Reloader:          &assemblingReloader{factory: f, cwd: cfg.Cwd, shell: env.Shell},
	}
	if cfg.Resume {
		spec.SessionID = ""
		spec.ResumeID = cfg.SessionID
	}
	return agenthost.New(spec, cfg.Prompter)
}

// assemble builds the production environment rooted at cwd on the given shell
// (nil creates the session's shell).
func (f *reloadingFactory) assemble(cwd string, shell *sessionshell.Shell) (run.Env, error) {
	return run.SetupEnvIn(cwd, f.llm.model, f.llm.baseURL(), "openai", "", realLoopAPIKey,
		false, true, "", nil, false, run.ToolPolicy{}, run.WithShell(shell))
}

// assemblingReloader is the host's Reloader seam over assemble.
type assemblingReloader struct {
	factory *reloadingFactory
	cwd     string
	shell   *sessionshell.Shell
}

func (r *assemblingReloader) Changed() bool { return false }

func (r *assemblingReloader) Reload() (agenthost.ReloadOutcome, error) {
	env, err := r.factory.assemble(r.cwd, r.shell)
	if err != nil {
		return agenthost.ReloadOutcome{}, err
	}
	return agenthost.ReloadOutcome{
		Env: env,
		Settings: run.ReloadSettings{
			Model:    r.factory.llm.model,
			BaseURL:  r.factory.llm.baseURL(),
			Protocol: "openai",
			APIKey:   realLoopAPIKey,
		},
		Summary: []string{r.factory.summary},
	}, nil
}

// TestRealHostReloadRebuildsTheEnvironment reloads a live session over the
// socket: the host applies the fresh environment, publishes the reload.notice
// frame and the new snapshot (state.changed), leaves the transcript untouched,
// and the next turn runs on the rebuilt binding.
func TestRealHostReloadRebuildsTheEnvironment(t *testing.T) {
	cwd := t.TempDir()
	llm := newScriptedLLM(t, realLoopModel)
	llm.push(llmReply{Text: "before reload answer"})
	llm.push(llmReply{Text: "after reload answer"})

	factory := &reloadingFactory{llm: llm, summary: "reloaded for the test"}
	host := startRealHostServer(t, llm, factory, cwd)
	c, log := host.connectWithEvents("reload")
	control := newWireLog()
	c.OnControl(control.add)
	ctx := context.Background()
	sessionID := host.createSession(c)

	if _, err := c.SubmitPrompt(ctx, sessionID, "before reload"); err != nil {
		t.Fatalf("session.prompt before reload: %v", err)
	}
	log.waitFor(t, "the pre-reload turn", func(evs []hostapi.WireEvent) bool {
		return countType(evs, hostapi.EventTypeDone) >= 1
	})
	before, err := c.FetchHistory(ctx, sessionID)
	if err != nil {
		t.Fatalf("session.history before reload: %v", err)
	}
	if len(before) != 2 {
		t.Fatalf("history before reload has %d messages, want 2", len(before))
	}
	stateBefore, err := c.SessionState(ctx, sessionID)
	if err != nil {
		t.Fatalf("session.state before reload: %v", err)
	}

	res, err := c.Reload(ctx, sessionID)
	if err != nil {
		t.Fatalf("session.reload: %v", err)
	}
	if len(res.Summary) != 1 || res.Summary[0] != "reloaded for the test" {
		t.Fatalf("session.reload summary = %v, want the reloader's summary", res.Summary)
	}
	if res.ViewOmitted {
		t.Fatalf("session.reload reported the view omitted for an idle session")
	}
	if res.View == nil {
		t.Fatalf("session.reload returned no view for an idle session")
	}
	if len(res.View.History) != 2 {
		t.Fatalf("reload view history has %d messages, want the unchanged 2", len(res.View.History))
	}

	// The reload is announced on the sequenced stream as a session-scoped frame.
	events := log.waitFor(t, "the reload.notice frame", func(evs []hostapi.WireEvent) bool {
		return countType(evs, hostapi.EventTypeReloadNotice) >= 1
	})
	var notice hostapi.WireReloadNoticeData
	for _, ev := range events {
		if ev.Type == hostapi.EventTypeReloadNotice {
			if err := json.Unmarshal(ev.Data, &notice); err != nil {
				t.Fatalf("decode reload.notice: %v", err)
			}
			if ev.RunID != "" {
				t.Fatalf("reload.notice carries runId %q, want none", ev.RunID)
			}
		}
	}
	if !strings.Contains(notice.Text, "reloaded for the test") {
		t.Fatalf("reload.notice text = %q, want the reloader's summary", notice.Text)
	}

	// The reload published a new snapshot, so a state.changed control frame
	// carrying a later rev follows it.
	control.waitFor(t, "a state.changed after the reload", func(evs []hostapi.WireEvent) bool {
		for _, ev := range evs {
			if ev.Type != hostapi.EventTypeStateChanged {
				continue
			}
			var d hostapi.WireStateChangedData
			if err := json.Unmarshal(ev.Data, &d); err == nil && d.Rev > stateBefore.Rev {
				return true
			}
		}
		return false
	})

	// A reload is not a new conversation: no run started, history unchanged.
	if got := runStartedPrompts(log.snapshot()); len(got) != 1 {
		t.Fatalf("run.started prompts = %v, want the reload to start no run", got)
	}
	after, err := c.FetchHistory(ctx, sessionID)
	if err != nil {
		t.Fatalf("session.history after reload: %v", err)
	}
	if got := historyTexts(after); len(got) != 2 || got[0] != "user: before reload" || got[1] != "assistant: before reload answer" {
		t.Fatalf("history after reload = %v, want the unchanged transcript", got)
	}

	// The next turn runs on the rebuilt binding: the model is offered the fresh
	// tool set and system prompt and sees the earlier conversation.
	if _, err := c.SubmitPrompt(ctx, sessionID, "after reload"); err != nil {
		t.Fatalf("session.prompt after reload: %v", err)
	}
	events = log.waitFor(t, "the post-reload turn", func(evs []hostapi.WireEvent) bool {
		return countType(evs, hostapi.EventTypeDone) >= 2
	})
	if errs := doneErrors(events); len(errs) != 2 || errs[1] != nil {
		t.Fatalf("done errors = %v, want the post-reload run clean", errs)
	}
	if got := streamedText(events); !strings.Contains(got, "after reload answer") {
		t.Fatalf("streamed text = %q, want the post-reload answer", got)
	}
	bodies := llm.requestBodies()
	if len(bodies) != 2 {
		t.Fatalf("the model saw %d request(s), want 2", len(bodies))
	}
	tools := toolNamesInRequest(t, bodies[1])
	hasRead := false
	for _, name := range tools {
		if name == "read" {
			hasRead = true
		}
	}
	if !hasRead {
		t.Fatalf("the post-reload request does not offer the rebuilt tool set: %v", tools)
	}
	if users := requestUserTexts(t, bodies[1]); len(users) != 2 || users[0] != "before reload" || users[1] != "after reload" {
		t.Fatalf("post-reload request user messages = %v, want both turns", users)
	}
	history := waitHistoryLen(t, c, sessionID, 4)
	if got := historyTexts(history); len(got) != 4 || got[3] != "assistant: after reload answer" {
		t.Fatalf("history after the post-reload turn = %v", got)
	}
}

// TestRealHostObserverAdoptsAForeignTurn watches a running turn from a second
// connection and takes the session over once the owner leaves: the observer
// sees the live remainder of the stream (its replay tail and partial complete
// the turn for it), the owner's disconnect does not cancel the run, and the
// same lease becomes owner once the session is idle and prompts on it.
func TestRealHostObserverAdoptsAForeignTurn(t *testing.T) {
	cwd := t.TempDir()
	const firstReply = "The first half is here and the second half follows."
	llm := newScriptedLLM(t, realLoopModel)
	llm.push(llmReply{Text: firstReply})
	llm.push(llmReply{Text: "owner answer after adopt"})

	host := startProdRealHost(t, llm, cwd)
	owner, ownerLog := host.connectWithEvents("owner")
	ctx := context.Background()
	sessionID := host.createSession(owner)

	entered, release := llm.gateNext()
	t.Cleanup(release)
	if _, err := owner.SubmitPrompt(ctx, sessionID, "observe me"); err != nil {
		t.Fatalf("session.prompt: %v", err)
	}
	select {
	case <-entered:
	case <-time.After(realWaitTimeout):
		t.Fatal("the model stream never started")
	}
	ownerLog.waitFor(t, "the first delta to be published", func(evs []hostapi.WireEvent) bool {
		return countType(evs, hostapi.EventTypeTextDelta) >= 1
	})

	// A second connection joins as an observer while the turn is parked.
	observer, obsLog := host.connectWithEvents("observer")
	subscribe := true
	resumed, err := observer.Resume(ctx, sessionID, hostapi.WireSessionResumeParams{
		Mode:      hostapi.ResumeModeObserver,
		Subscribe: &subscribe,
	})
	if err != nil {
		t.Fatalf("session.resume as observer: %v", err)
	}
	if resumed.Role != hostapi.RoleObserver {
		t.Fatalf("resume role = %q, want observer while another client owns the session", resumed.Role)
	}
	if resumed.Epoch == "" || resumed.SubscriptionID == "" {
		t.Fatalf("observer resume carries no epoch/subscription: %+v", resumed)
	}
	if !resumed.State.Snapshot.Running {
		t.Fatalf("observer resume state reports running=false while the turn is parked")
	}
	// The history page and the partial are what let a late observer assemble
	// the turn it missed the start of: the committed user message is in the
	// history, the streamed half of the reply is in the partial. (A resume that
	// carries history replays no events: the history page is authoritative.)
	half := len(firstReply) / 2
	if resumed.Partial == nil {
		t.Fatalf("observer resume carries no partial for the running turn")
	}
	if resumed.Partial.Text != firstReply[:half] {
		t.Fatalf("observer partial text = %q, want the streamed half %q", resumed.Partial.Text, firstReply[:half])
	}
	if resumed.Partial.UserPrompt != "observe me" {
		t.Fatalf("observer partial user prompt = %q, want the running prompt", resumed.Partial.UserPrompt)
	}
	if resumed.History == nil {
		t.Fatalf("observer resume carries no history page: %+v", resumed)
	}
	if got := historyTexts(*resumed.History); len(got) != 1 || got[0] != "user: observe me" {
		t.Fatalf("observer resume history = %v, want the committed user message", got)
	}
	if len(resumed.Replay) != 0 {
		t.Fatalf("a history resume replayed events: %v", eventTypes(resumed.Replay))
	}
	// An observer cannot drive the session.
	if _, err := observer.SubmitPrompt(ctx, sessionID, "not allowed"); err == nil {
		t.Fatalf("an observer was allowed to prompt")
	} else {
		requireWireCode(t, err, hostapi.ErrCodeForbidden, "observer session.prompt")
	}

	// The owner disconnects mid-turn: ownership is released, the run is not
	// cancelled, and the observer already has the live subscription for the rest.
	if err := owner.Close(); err != nil {
		t.Fatalf("owner close: %v", err)
	}
	deadline := time.Now().Add(realWaitTimeout)
	for {
		st, err := observer.SessionState(ctx, sessionID)
		if err != nil {
			t.Fatalf("observer session.state: %v", err)
		}
		if st.Snapshot.Running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the run stopped when its owner disconnected; running=false without a cancel")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if llm.cancelCount() != 0 {
		t.Fatalf("the model stream was cancelled by the owner's disconnect")
	}

	// Releasing the parked model finishes the turn on the observer's stream.
	release()
	obsEvents := obsLog.waitFor(t, "the observed turn to finish", func(evs []hostapi.WireEvent) bool {
		return countType(evs, hostapi.EventTypeDone) >= 1
	})
	if errs := doneErrors(obsEvents); len(errs) != 1 || errs[0] != nil {
		t.Fatalf("observed done errors = %v, want one clean done", errs)
	}
	// The observer's partial plus its live deltas reconstruct the whole reply,
	// and the committed turn.end carries it too.
	live := streamedText(obsEvents)
	if got := resumed.Partial.Text + live; got != firstReply {
		t.Fatalf("partial + live deltas = %q, want the complete reply %q", got, firstReply)
	}
	foundTurnEnd := false
	for _, ev := range obsEvents {
		if ev.Type != hostapi.EventTypeTurnEnd {
			continue
		}
		var d hostapi.WireTurnEndData
		if err := json.Unmarshal(ev.Data, &d); err == nil {
			foundTurnEnd = true
			if text := messageText(hostapi.WireMessage{Role: d.Message.Role, Content: d.Message.Content}); text != firstReply {
				t.Fatalf("observed turn.end text = %q, want the complete reply", text)
			}
		}
	}
	if !foundTurnEnd {
		t.Fatalf("the observer never received the turn.end frame: %v", eventTypes(obsEvents))
	}

	// The session is ownerless and idle now: the observer's lease resumes in
	// auto mode and becomes the owner, with the transcript that just finished.
	adopted, err := observer.ResumeSession(ctx, sessionID)
	if err != nil {
		t.Fatalf("session.resume to adopt: %v", err)
	}
	if adopted.Role != hostapi.RoleOwner {
		t.Fatalf("adopting resume role = %q, want owner for an ownerless idle session", adopted.Role)
	}
	if adopted.History == nil {
		t.Fatalf("adopting resume returned no history: %+v", adopted)
	}
	if got := historyTexts(*adopted.History); len(got) != 2 || got[1] != "assistant: "+firstReply {
		t.Fatalf("adopted history = %v, want the observed turn", got)
	}

	// The new owner can prompt on the adopted session.
	llm.push(llmReply{Text: "owner answer after adopt"})
	if _, err := observer.SubmitPrompt(ctx, sessionID, "now I own it"); err != nil {
		t.Fatalf("session.prompt after adopting: %v", err)
	}
	obsEvents = obsLog.waitFor(t, "the adopted turn to finish", func(evs []hostapi.WireEvent) bool {
		return countType(evs, hostapi.EventTypeDone) >= 2
	})
	if errs := doneErrors(obsEvents); len(errs) != 2 || errs[1] != nil {
		t.Fatalf("done errors after adopt = %v, want the adopted turn clean", errs)
	}
	if got := streamedText(obsEvents); !strings.Contains(got, "owner answer after adopt") {
		t.Fatalf("streamed text after adopt = %q, want the new owner's answer", got)
	}
	if users := requestUserTexts(t, llm.requestBodies()[1]); len(users) != 2 ||
		users[0] != "observe me" || users[1] != "now I own it" {
		t.Fatalf("adopted turn request users = %v, want both turns", users)
	}
}
