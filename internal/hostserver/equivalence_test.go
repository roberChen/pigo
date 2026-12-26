// This file proves the central promise of the standard interface: a client on
// the socket sees the same event stream, in the same order, as a front-end
// driving the very same agenthost in-process — and the model receives the same
// request on both paths.
//
// The in-process side converts its agenthost frames with the same hostconvert
// call the hub makes, so any difference the test reports is a difference the
// hub introduces (or fails to preserve), not a difference in how the test
// renders the two streams. Volatile values (run ids, tool-call ids, sequence
// numbers, epochs, session ids, model-response ids, timings) are normalised;
// everything a user sees — prompt text, content blocks, delta chunks, tool
// input/result text, assistant content, stop reasons, token usage, telemetry
// counts and done errors — is compared verbatim.
package hostserver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostconvert"
	"github.com/roberChen/pigo/internal/hostmanager"
	"github.com/roberChen/pigo/internal/provider"
)

// eqPrompt1/2 are the two turns the equivalence run sends: a tool round trip
// (a tool call turn and a final answer turn) and a plain follow-up prompt.
//
// A cancelled run is deliberately not part of this comparison: a cancellation
// races the end-of-run telemetry frame inside the runtime itself, so the host
// may or may not emit telemetry before its done — an in-process nondeterminism
// that has nothing to do with the wire path. Cancellation is pinned on the wire
// in realhost_e2e_test.go instead.
const (
	eqPrompt1 = "read hello.txt for me"
	eqPrompt2 = "thanks, what did it say?"
)

// equivalenceScript is the loopback model script both paths consume: one tool
// call, then two streamed text answers (the second carrying token usage).
func equivalenceScript(llm *scriptedLLM) {
	llm.push(llmReply{Tool: "read", Args: `{"path":"hello.txt","description":"read the fixture file"}`})
	llm.push(llmReply{Text: "The file contains two lines."})
	llm.push(llmReply{Text: "It says line one and line two.", InTok: 11, OutTok: 7})
}

// TestWireStreamMatchesDirectHostStream is the equivalence contract: a real
// agenthost driven through the socket (manager + hostserver + hostconvert +
// hub) emits the same sequenced event stream, and sends the model the same
// requests, as the same agenthost driven in-process.
func TestWireStreamMatchesDirectHostStream(t *testing.T) {
	cwd := t.TempDir()
	if err := os.WriteFile(filepath.Join(cwd, "hello.txt"), []byte("line one\nline two\n"), 0o644); err != nil {
		t.Fatalf("write fixture file: %v", err)
	}

	directLLM := newScriptedLLM(t, realLoopModel)
	equivalenceScript(directLLM)
	directEvents, directBodies := runDirectPath(t, directLLM, cwd)

	socketLLM := newScriptedLLM(t, realLoopModel)
	equivalenceScript(socketLLM)
	socketEvents, socketBodies, sessionID := runSocketPath(t, socketLLM, cwd)

	// The socket stream is a real sequenced stream: seq starts at 1, is dense,
	// and every event carries the session id and epoch the hub assigned.
	var wantSeq uint64 = 1
	for _, ev := range socketEvents {
		if ev.Seq != wantSeq {
			t.Fatalf("socket event %s has seq %d, want %d (seqs: %v)", ev.Type, ev.Seq, wantSeq, eventTypes(socketEvents))
		}
		wantSeq++
		if ev.IsControl() {
			t.Fatalf("socket event %s has no seq; sequenced events must be numbered", ev.Type)
		}
		if ev.SessionID != sessionID {
			t.Fatalf("socket event %s carries sessionId %q, want %q", ev.Type, ev.SessionID, sessionID)
		}
		if ev.Epoch == "" {
			t.Fatalf("socket event %s carries no epoch", ev.Type)
		}
	}

	// Both runs must have produced the shape this test is about, or an
	// accidental all-empty stream would compare equal.
	requireEventMix(t, "direct", directEvents)
	requireEventMix(t, "socket", socketEvents)

	directCanon := normalizeStream(directEvents)
	socketCanon := normalizeStream(socketEvents)
	if !reflect.DeepEqual(directCanon, socketCanon) {
		t.Fatalf("socket stream differs from the direct host stream\n--- direct ---\n%s\n--- socket ---\n%s",
			strings.Join(directCanon, "\n"), strings.Join(socketCanon, "\n"))
	}

	// What reached the model is part of the contract: the same messages, the
	// same tools and the same system prompt. The session id is the one thing
	// that legitimately differs (the manager allocates it); it is replaced.
	directReqs := canonicalBodies(directBodies, "equiv-direct-session")
	socketReqs := canonicalBodies(socketBodies, sessionID)
	if !reflect.DeepEqual(directReqs, socketReqs) {
		t.Fatalf("the model saw different requests on the two paths (%d direct, %d socket)\n--- direct ---\n%s\n--- socket ---\n%s",
			len(directReqs), len(socketReqs),
			strings.Join(directReqs, "\n"), strings.Join(socketReqs, "\n"))
	}
}

// requireEventMix asserts the stream exercised what the equivalence is meant to
// cover: run starts, streamed deltas (never merged), a tool call and its
// result, committed turns, telemetry and both done frames.
func requireEventMix(t *testing.T, name string, events []hostapi.WireEvent) {
	t.Helper()
	want := map[string]int{
		hostapi.EventTypeRunStarted: 2,
		hostapi.EventTypeToolStart:  1,
		hostapi.EventTypeToolEnd:    1,
		hostapi.EventTypeTurnEnd:    3,
		hostapi.EventTypeTelemetry:  2,
		hostapi.EventTypeDone:       2,
		// Two deltas per text answer: the stream must arrive as increments, never
		// merged into one frame.
		hostapi.EventTypeTextDelta: 4,
	}
	for typ, n := range want {
		if got := countType(events, typ); got != n {
			t.Fatalf("%s stream has %d %s event(s), want %d (events: %v)", name, got, typ, n, eventTypes(events))
		}
	}
}

// ---------- direct path ----------

// runDirectPath drives a real agenthost in-process the way an embedded
// front-end does: Submit with structured content (the shape the wire path
// builds) and collect Events(). It converts the host frames with the hub's own
// converter so the two streams are directly comparable.
func runDirectPath(t *testing.T, llm *scriptedLLM, cwd string) ([]hostapi.WireEvent, []string) {
	t.Helper()
	// Hermetic session store and trust store for the in-process host.
	t.Setenv("PIGO_HOME", t.TempDir())

	const sessionID = "equiv-direct-session"
	h, err := agenthost.New(directSpec(llm, cwd, sessionID, true), nil)
	if err != nil {
		t.Fatalf("agenthost.New: %v", err)
	}
	closed := false
	defer func() {
		if closed {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := h.Close(ctx); err != nil {
			t.Errorf("direct host close: %v", err)
		}
	}()

	log := newWireLog()
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		for ev := range h.Events() {
			if _, ok := ev.(agenthost.ViewChanged); ok {
				// Host-internal: the hub keeps it and emits nothing.
				continue
			}
			// Neither run is cancelled; the cancellation mapping (a run the
			// operator stopped arrives as ERR_CANCELLED) is pinned end to end in
			// realhost_e2e_test.go instead, because a cancelled run races its own
			// end-of-run telemetry inside the runtime and so has no single
			// deterministic stream to compare.
			wire, ok := hostconvert.ToWireEvent(hostconvert.EventInput{
				SessionID: sessionID,
				Epoch:     "direct-epoch",
			}, ev)
			if !ok {
				continue
			}
			log.add(wire)
		}
	}()

	submit := func(prompt string) {
		t.Helper()
		res, err := h.Submit(context.Background(), agenthost.SubmitRequest{
			Raw: prompt,
			// The wire path always sends structured content (ops.buildSubmitRequest);
			// an in-process front-end that wants the same run does the same.
			Content: agentcore.ContentList{agentcore.NewTextContent(prompt)},
		})
		if err != nil {
			t.Fatalf("direct submit %q: %v", prompt, err)
		}
		if res.State != agenthost.SubmitStarted {
			t.Fatalf("direct submit %q state = %v, want started", prompt, res.State)
		}
	}

	submit(eqPrompt1)
	log.waitFor(t, "first run done", func(evs []hostapi.WireEvent) bool {
		return countType(evs, hostapi.EventTypeDone) >= 1
	})
	submit(eqPrompt2)
	events := log.waitFor(t, "second run done", func(evs []hostapi.WireEvent) bool {
		return countType(evs, hostapi.EventTypeDone) >= 2
	})

	// Close the host before draining so the channel ends; the stream up to the
	// second done is already recorded.
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	closed = true
	if err := h.Close(ctx); err != nil {
		t.Fatalf("direct host close: %v", err)
	}
	<-drained
	return trimThroughDone(events, 2), llm.requestBodies()
}

// ---------- socket path ----------

// equivSocketFactory mirrors directSpec for sessions the manager creates: the
// same provider, tool set and prompt settings, with the session id and
// approver the manager decided.
type equivSocketFactory struct{ baseURL string }

func (f *equivSocketFactory) NewSession(_ context.Context, cfg hostmanager.SessionConfig) (agenthost.Host, error) {
	spec := agenthost.Spec{
		Model:             realLoopModel,
		ProviderName:      "loopback",
		Provider:          provider.NewOpenAICompatibleProvider(f.baseURL, nil),
		BaseURL:           f.baseURL,
		APIKey:            realLoopAPIKey,
		Cwd:               cfg.Cwd,
		Approve:           cfg.Approve,
		Trust:             cfg.Trust,
		Approver:          cfg.Approver,
		PermissionTimeout: cfg.PermissionTimeout,
		AskTimeout:        cfg.AskTimeout,
		DenySideEffects:   cfg.DenySideEffects,
		OnSnapshotChanged: cfg.OnSnapshotChanged,
		Tools:             builtinTools(cfg.Cwd),
		NoPromptTemplates: true,
		SessionID:         cfg.SessionID,
	}
	return agenthost.New(spec, cfg.Prompter)
}

// runSocketPath drives the same two turns over the socket as a hostclient.
func runSocketPath(t *testing.T, llm *scriptedLLM, cwd string) ([]hostapi.WireEvent, []string, string) {
	t.Helper()
	host := startRealHostServer(t, llm, &equivSocketFactory{baseURL: llm.baseURL()}, cwd)
	c, log := host.connectWithEvents("equivalence")
	sessionID := host.createSession(c)
	ctx := context.Background()

	if res, err := c.SubmitPrompt(ctx, sessionID, eqPrompt1); err != nil {
		t.Fatalf("session.prompt 1: %v", err)
	} else if res.State != hostapi.SubmitStateStarted {
		t.Fatalf("session.prompt 1 state = %q, want started", res.State)
	}
	log.waitFor(t, "first run done", func(evs []hostapi.WireEvent) bool {
		return countType(evs, hostapi.EventTypeDone) >= 1
	})

	if res, err := c.SubmitPrompt(ctx, sessionID, eqPrompt2); err != nil {
		t.Fatalf("session.prompt 2: %v", err)
	} else if res.State != hostapi.SubmitStateStarted {
		t.Fatalf("session.prompt 2 state = %q, want started", res.State)
	}
	events := log.waitFor(t, "second run done", func(evs []hostapi.WireEvent) bool {
		return countType(evs, hostapi.EventTypeDone) >= 2
	})
	return trimThroughDone(events, 2), llm.requestBodies(), sessionID
}

// ---------- stream normalisation ----------

// trimThroughDone cuts the stream after the nth done frame: both paths may
// legitimately emit session-scoped frames after a run ends (a queue update on
// the drain side), and the test snapshots as soon as the done arrives.
func trimThroughDone(events []hostapi.WireEvent, n int) []hostapi.WireEvent {
	seen := 0
	for i, ev := range events {
		if ev.Type == hostapi.EventTypeDone {
			seen++
			if seen == n {
				return events[:i+1]
			}
		}
	}
	return events
}

// canonState maps the ids that differ between two hosts (run ids, tool-call
// ids, queue item ids) onto stable placeholders, keeping the cross-references
// inside the stream intact.
type canonState struct {
	runs       map[string]string
	toolCalls  map[string]string
	queueItems map[uint64]string
}

func newCanonState() *canonState {
	return &canonState{
		runs:       map[string]string{},
		toolCalls:  map[string]string{},
		queueItems: map[uint64]string{},
	}
}

func (s *canonState) run(raw string) string {
	if raw == "" {
		return ""
	}
	if v, ok := s.runs[raw]; ok {
		return v
	}
	v := fmt.Sprintf("run#%d", len(s.runs)+1)
	s.runs[raw] = v
	return v
}

func (s *canonState) toolCall(raw string) string {
	if raw == "" {
		return ""
	}
	if v, ok := s.toolCalls[raw]; ok {
		return v
	}
	v := fmt.Sprintf("call#%d", len(s.toolCalls)+1)
	s.toolCalls[raw] = v
	return v
}

func (s *canonState) queueItem(id uint64) string {
	if v, ok := s.queueItems[id]; ok {
		return v
	}
	v := fmt.Sprintf("item#%d", len(s.queueItems)+1)
	s.queueItems[id] = v
	return v
}

// normalizeStream renders every sequenced event as one canonical line.
func normalizeStream(events []hostapi.WireEvent) []string {
	s := newCanonState()
	out := make([]string, 0, len(events))
	for _, ev := range events {
		out = append(out, s.event(ev))
	}
	return out
}

func (s *canonState) event(ev hostapi.WireEvent) string {
	switch ev.Type {
	case hostapi.EventTypeRunStarted:
		var d hostapi.WireRunStartedData
		return s.must(ev, &d, func() string {
			return fmt.Sprintf("run.started run=%s prompt=%q content=%s", s.run(d.RunID), d.Prompt, s.content(d.Content))
		})
	case hostapi.EventTypeTextDelta:
		var d hostapi.WireTextDeltaData
		return s.must(ev, &d, func() string { return fmt.Sprintf("text.delta run=%s delta=%q", s.run(ev.RunID), d.Delta) })
	case hostapi.EventTypeThinkingDelta:
		var d hostapi.WireThinkingDeltaData
		return s.must(ev, &d, func() string { return fmt.Sprintf("thinking.delta run=%s text=%q", s.run(ev.RunID), d.Text) })
	case hostapi.EventTypeToolStart:
		var d hostapi.WireToolStartData
		return s.must(ev, &d, func() string {
			return fmt.Sprintf("tool.start run=%s call=%s name=%s input=%s rawArgs=%q",
				s.run(ev.RunID), s.toolCall(d.ID), d.Name, canonJSON(d.Input), d.RawArgs)
		})
	case hostapi.EventTypeToolEnd:
		var d hostapi.WireToolEndData
		return s.must(ev, &d, func() string {
			return fmt.Sprintf("tool.end run=%s call=%s ok=%v result=%q details=%s detailsOmitted=%v",
				s.run(ev.RunID), s.toolCall(d.ID), d.OK, d.Result, canonJSON(d.Details), d.DetailsOmitted)
		})
	case hostapi.EventTypeTurnEnd:
		var d hostapi.WireTurnEndData
		return s.must(ev, &d, func() string {
			msg := d.Message
			usage := "none"
			if msg.Usage != nil {
				usage = fmt.Sprintf("%d/%d", msg.Usage.InputTokens, msg.Usage.OutputTokens)
			}
			results := make([]string, 0, len(d.Results))
			for _, r := range d.Results {
				results = append(results, fmt.Sprintf("{call=%s name=%s isError=%v content=%s details=%s omitted=%v}",
					s.toolCall(r.ToolCallID), r.ToolName, r.IsError, s.content(r.Content), canonJSON(r.Details), r.DetailsOmitted))
			}
			return fmt.Sprintf("turn.end run=%s role=%s stop=%s err=%q model=%s responseModel=%s responseId=%s api=%s provider=%s usage=%s content=%s results=[%s]",
				s.run(ev.RunID), msg.Role, msg.StopReason, msg.ErrorMessage, msg.Model, msg.ResponseModel, msg.ResponseID,
				msg.API, msg.Provider, usage, s.content(msg.Content), strings.Join(results, " "))
		})
	case hostapi.EventTypeTelemetry:
		var d hostapi.WireTelemetryEvent
		return s.must(ev, &d, func() string {
			names := make([]string, 0, len(d.ToolDurationsMs))
			for name := range d.ToolDurationsMs {
				names = append(names, name)
			}
			sort.Strings(names)
			tools := make([]string, 0, len(names))
			for _, name := range names {
				// Durations are wall-clock; only how often each tool ran is a
				// property of the run.
				tools = append(tools, fmt.Sprintf("%s:%d", name, d.ToolDurationsMs[name].Count))
			}
			return fmt.Sprintf("telemetry run=%s turns=%d tools=[%s] trunc=%d compact=%d ctxTokens=%d ctxWindow=%d",
				s.run(ev.RunID), d.Turns, strings.Join(tools, ","), d.TruncationCount, d.CompactionCount, d.ContextTokens, d.ContextWindow)
		})
	case hostapi.EventTypeDone:
		var d hostapi.WireDoneData
		return s.must(ev, &d, func() string {
			return fmt.Sprintf("done run=%s error=%s saveWarning=%s", s.run(ev.RunID), canonWireError(d.Error), canonWireError(d.SaveWarning))
		})
	case hostapi.EventTypeNotice:
		var d hostapi.WireNoticeData
		return s.must(ev, &d, func() string { return fmt.Sprintf("notice text=%q", d.Text) })
	case hostapi.EventTypeQueueUpdate:
		var d hostapi.WireQueueUpdateData
		return s.must(ev, &d, func() string {
			items := make([]string, 0, len(d.Items))
			for _, it := range d.Items {
				items = append(items, fmt.Sprintf("{id=%s text=%q display=%q content=%s}",
					s.queueItem(it.ID), it.Text, it.Display, s.content(it.Content)))
			}
			return fmt.Sprintf("queue.update items=[%s]", strings.Join(items, " "))
		})
	case hostapi.EventTypeReloadNotice:
		var d hostapi.WireReloadNoticeData
		return s.must(ev, &d, func() string { return fmt.Sprintf("reload.notice text=%q", d.Text) })
	case hostapi.EventTypeCompaction:
		var d hostapi.WireCompactionEvent
		return s.must(ev, &d, func() string {
			return fmt.Sprintf("compaction run=%s reason=%q before=%d after=%d summarized=%d kept=%d err=%q summary=%q attempt=%d retrying=%v",
				s.run(ev.RunID), d.Reason, d.TokensBefore, d.TokensAfter, d.SummarizedCount, d.KeptCount,
				d.ErrorMessage, d.Summary, d.Attempt, d.Retrying)
		})
	case hostapi.EventTypeCompactionStart:
		var d hostapi.WireCompactionStartData
		return s.must(ev, &d, func() string {
			return fmt.Sprintf("compaction.start run=%s attempt=%d reason=%q tokensBefore=%d",
				s.run(ev.RunID), d.Attempt, d.Reason, d.TokensBefore)
		})
	case hostapi.EventTypeCompactionProgress:
		var d hostapi.WireCompactionProgressData
		return s.must(ev, &d, func() string {
			return fmt.Sprintf("compaction.progress run=%s attempt=%d thinking=%q text=%q content=%s",
				s.run(ev.RunID), d.Attempt, d.Thinking, d.Text, s.content(d.Content))
		})
	case hostapi.EventTypeSessionClosed:
		var d hostapi.WireSessionClosedData
		return s.must(ev, &d, func() string { return fmt.Sprintf("session.closed reason=%s", d.Reason) })
	default:
		// An event this test did not anticipate still compares, on its type and
		// its canonical data, so a new frame type cannot slip past unnoticed.
		return fmt.Sprintf("%s data=%s", ev.Type, canonJSON(ev.Data))
	}
}

func (s *canonState) must(ev hostapi.WireEvent, into any, render func() string) string {
	if err := json.Unmarshal(ev.Data, into); err != nil {
		return fmt.Sprintf("%s <undecodable data: %v>", ev.Type, err)
	}
	return render()
}

func (s *canonState) content(list hostapi.WireContentList) string {
	parts := make([]string, 0, len(list))
	for _, c := range list {
		switch c.Type {
		case "text":
			parts = append(parts, "text:"+strconv.Quote(c.Text))
		case "thinking":
			parts = append(parts, "thinking:"+strconv.Quote(c.Thinking))
		case "toolCall":
			parts = append(parts, fmt.Sprintf("toolCall:%s:%s:%s", s.toolCall(c.ToolCallID), c.Name, canonJSON(c.Arguments)))
		case "image":
			parts = append(parts, fmt.Sprintf("image:%s:%d", c.MimeType, len(c.ImageData)))
		default:
			parts = append(parts, c.Type)
		}
	}
	return "[" + strings.Join(parts, ",") + "]"
}

// canonWireError renders a done error by code and message: the code is the
// contract, the message is what the operator reads.
func canonWireError(e *hostapi.WireError) string {
	if e == nil {
		return "none"
	}
	return fmt.Sprintf("code=%d message=%q", e.Code, e.Message)
}

// canonJSON canonicalises an opaque JSON value: object keys sorted (encoding/json
// does that for maps), numbers kept as written, invalid JSON quoted verbatim so
// malformed tool arguments still compare exactly.
func canonJSON(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "null"
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return strconv.Quote(string(trimmed))
	}
	out, err := json.Marshal(v)
	if err != nil {
		return strconv.Quote(string(trimmed))
	}
	return string(out)
}

// canonicalBodies renders captured chat-completion request bodies canonically,
// replacing the session id with a placeholder wherever it appears (the
// manager allocates a different one than the in-process host).
func canonicalBodies(bodies []string, sessionID string) []string {
	out := make([]string, 0, len(bodies))
	for _, raw := range bodies {
		if sessionID != "" {
			raw = strings.ReplaceAll(raw, sessionID, "<session-id>")
		}
		out = append(out, canonJSON(json.RawMessage(raw)))
	}
	return out
}
