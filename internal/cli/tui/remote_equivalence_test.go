package tui

// This file pins TC-TUI-011 (spec-host-standard-interface §10.10 "本地/远程等价",
// §7.2): the same scripted provider run through a local agenthost and through the
// remote stack (hostserver + hostmanager + hosthttp + hostclient + hostremote)
// must reach the TUI as the same event sequence and the same rendered transcript.
//
// The comparison is made on what the *TUI* receives: both models are driven by
// pumping their host's Events() channel through updateModel(hostEventMsg), so a
// difference the transport or the adapter introduces is a difference the
// operator would see. Frame payloads are normalised only where the value cannot
// survive a process boundary or a second run: run ids, tool-call ids, wall-clock
// timestamps and tool durations, the memory-sharing flag of a tool's Details, and
// the host-internal ViewChanged frame that is never mapped to the wire (§4.4).
// Everything the operator reads — prompt text, streamed deltas, tool name, input
// and result text, assistant content, stop reasons, token usage, telemetry
// counters and the done error — is compared verbatim.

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
	"github.com/roberChen/pigo/internal/agenttool"
	"github.com/roberChen/pigo/internal/hostremote"
)

// eqPrompt1 drives a tool round trip (a read call, then the answer);
// eqPrompt2 is a plain follow-up so both paths also render a second turn.
const (
	eqPrompt1 = "read hello.txt for me"
	eqPrompt2 = "thanks, what did it say?"
)

// eqFixtureText is the file the read tool reads on both paths, so the tool
// result text the transcript renders comes from the same bytes.
const eqFixtureText = "line one\nline two\n"

// eqScript is the script both paths consume: one tool call, then two streamed
// text answers.
func eqScript() []tuiTurn {
	return []tuiTurn{
		tuiToolTurn("read-1", "read", map[string]any{"path": "hello.txt", "description": "read the fixture file"}),
		tuiTextTurn("The file contains ", "two lines."),
		tuiTextTurn("It says ", "line one ", "and line two."),
	}
}

// TestTUILocalRemoteEquivalence is TC-TUI-011: a local host and a remote host run
// the same script and are compared on the normalised frame stream and on the
// transcript the model rendered. Both transports (socket and HTTP + SSE) are
// exercised, because each is a different code path in hostclient/hostremote.
func TestTUILocalRemoteEquivalence(t *testing.T) {
	cwd := t.TempDir()
	if err := os.WriteFile(filepath.Join(cwd, "hello.txt"), []byte(eqFixtureText), 0o644); err != nil {
		t.Fatalf("write fixture file: %v", err)
	}

	for _, transport := range []tuiTransport{tuiSocketTransport, tuiHTTPTransport} {
		t.Run(string(transport), func(t *testing.T) {
			// One PIGO_HOME for both runs of this subtest: the trust store and the
			// session store stay hermetic and both hosts see the same (untrusted)
			// world. The session ids differ, which is why they are not compared.
			home := t.TempDir()
			t.Setenv("PIGO_HOME", home)

			local := runTUIEquivalenceLocal(t, cwd)
			remote := runTUIEquivalenceRemote(t, cwd, home, transport)

			requireEventMix(t, "local", local.events)
			requireEventMix(t, "remote", remote.events)

			localCanon := normalizeTUIEvents(local.events)
			remoteCanon := normalizeTUIEvents(remote.events)
			if !reflect.DeepEqual(localCanon, remoteCanon) {
				t.Fatalf("the remote adapter delivered a different frame stream than the local host\n--- local ---\n%s\n--- remote ---\n%s",
					strings.Join(localCanon, "\n"), strings.Join(remoteCanon, "\n"))
			}

			// What the operator reads: the same transcript text, the same number of
			// turns, and the same tool card.
			if local.transcript != remote.transcript {
				t.Fatalf("transcript differs between the local and the %s path\n--- local ---\n%s\n--- remote ---\n%s",
					transport, local.transcript, remote.transcript)
			}
			if local.prompts != 2 || remote.prompts != 2 {
				t.Fatalf("prompt count = %d local / %d remote, want 2 each", local.prompts, remote.prompts)
			}
			// The tool card is the one rendered object whose state comes from two
			// different frames (ToolStart, ToolEnd): both paths must land on the same
			// finished card.
			if !reflect.DeepEqual(local.cards, remote.cards) {
				t.Fatalf("tool cards differ between the local and the %s path: %v vs %v",
					transport, local.cards, remote.cards)
			}
			if len(local.cards) != 1 || !strings.HasPrefix(local.cards[0], "read: success") {
				t.Fatalf("tool cards = %v, want one finished read card", local.cards)
			}
			if local.painted != remote.painted {
				t.Fatalf("painted frame differs between the local and the %s path\n--- local ---\n%s\n--- remote ---\n%s",
					transport, local.painted, remote.painted)
			}
		})
	}
}

// tuiEquivRun is what one path produced: the frames its adapter delivered, the
// transcript the model rendered and the frame it painted.
type tuiEquivRun struct {
	events     []agenthost.Event
	transcript string
	painted    string
	cards      []string
	prompts    int
}

// runTUIEquivalenceLocal drives the two prompts against a real agenthost bound
// straight to a TUI model — the in-process path tui.Run uses.
func runTUIEquivalenceLocal(t *testing.T, cwd string) tuiEquivRun {
	t.Helper()
	prov := &tuiScriptProvider{turns: eqScript()}
	h, err := agenthost.New(agenthost.Spec{
		Model:             tuiRemoteModel,
		ProviderName:      tuiRemoteProviderName,
		Provider:          prov,
		Tools:             []agentcore.AgentTool{&agenttool.ReadTool{Root: cwd}},
		Cwd:               cwd,
		NoPromptTemplates: true,
	}, nil)
	if err != nil {
		t.Fatalf("agenthost.New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = h.Close(ctx)
	})

	m := newRemoteTUIModel(t, h, nil)
	return driveEquivalence(t, m, prov)
}

// runTUIEquivalenceRemote drives the same two prompts through the remote stack:
// a real host over transport, a hostclient, and hostremote's agenthost.Host
// adapter bound to a second TUI model.
func runTUIEquivalenceRemote(t *testing.T, cwd, home string, transport tuiTransport) tuiEquivRun {
	t.Helper()
	factory := &tuiHostFactory{
		newProvider: func() *tuiScriptProvider { return &tuiScriptProvider{turns: eqScript()} },
		tools:       func(dir string) []agentcore.AgentTool { return []agentcore.AgentTool{&agenttool.ReadTool{Root: dir}} },
	}
	f := startTUIHost(t, factory, cwd, home, transport == tuiHTTPTransport)
	c := f.connect(t, transport)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	h, err := hostremote.Open(ctx, hostremote.Options{Client: c, Cwd: cwd})
	if err != nil {
		t.Fatalf("hostremote.Open (%s): %v", transport, err)
	}
	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer ccancel()
		_ = h.Close(cctx)
	})

	m := newRemoteTUIModel(t, h, nil)
	return driveEquivalence(t, m, factory.provider())
}

// driveEquivalence submits the two prompts in sequence, folding every frame into
// the model the way the Bubble Tea loop does, and reads back what the operator
// would see after each run.
func driveEquivalence(t *testing.T, m Model, prov *tuiScriptProvider) tuiEquivRun {
	t.Helper()
	var run tuiEquivRun
	for _, prompt := range []string{eqPrompt1, eqPrompt2} {
		m = submitPrompt(t, m, prompt)
		var events []agenthost.Event
		m, events = pumpTUIRun(t, m)
		run.events = append(run.events, events...)
		run.prompts++
		if m.running {
			t.Fatalf("model still running after Done for %q", prompt)
		}
	}
	if prov == nil {
		t.Fatal("no scripted provider was handed to the host")
	}
	if n := prov.requestCount(); n != 3 {
		t.Fatalf("provider calls = %d, want 3 (tool turn + answer + follow-up)", n)
	}
	run.transcript = stripANSI(transcriptText(m.transcript))
	run.painted = screenTextOf(m)
	run.cards = toolCardStates(m)
	if !strings.Contains(run.painted, "read") {
		t.Fatalf("the painted frame does not show the tool card:\n%s", run.painted)
	}
	return run
}

// toolCardStates summarises the model's tool cards in transcript order: the name,
// the finished state and the flattened result the card shows. Two paths that
// render the same conversation must produce the same list.
func toolCardStates(m Model) []string {
	var out []string
	for _, b := range m.transcript.blocks {
		if b.role != roleTool || b.card == nil {
			continue
		}
		out = append(out, fmt.Sprintf("%s: %s: input=%s body=%q",
			b.card.name, toolCardStateName(b.card.state), canonAnyJSON(b.card.input), toolCardBody(b.card)))
	}
	return out
}

// toolCardBody is the text a finished card shows: the verbatim body for an
// authored-Markdown card, otherwise the flattened response tree.
func toolCardBody(c *toolCard) string {
	if c.body != "" {
		return c.body
	}
	parts := make([]string, 0, len(c.response))
	for _, n := range c.response {
		parts = append(parts, n.text)
	}
	return strings.Join(parts, "\n")
}

// toolCardStateName names a card lifecycle state.
func toolCardStateName(s cardState) string {
	switch s {
	case cardRunning:
		return "running"
	case cardSuccess:
		return "success"
	case cardWarn:
		return "warn"
	default:
		return "unknown"
	}
}

// requireEventMix asserts the stream exercised the surface this test compares,
// so an accidental all-empty stream cannot compare equal to another one.
func requireEventMix(t *testing.T, name string, events []agenthost.Event) {
	t.Helper()
	want := map[string]int{
		"run.started": 2,
		"text.delta":  1, // at least; the streamed answers are chunked
		"tool.start":  1,
		"tool.end":    1,
		"turn.end":    3,
		"done":        2,
	}
	got := map[string]int{}
	for _, ev := range events {
		got[hostEventKind(ev)]++
	}
	for kind, min := range want {
		if kind == "text.delta" {
			if got[kind] < min {
				t.Errorf("%s stream has %d text.delta frames, want at least %d", name, got[kind], min)
			}
			continue
		}
		if got[kind] != min {
			t.Errorf("%s stream has %d %s frames, want %d (frames: %v)", name, got[kind], kind, min, describeHostEvents(events))
		}
	}
}

// ---------- normalisation ----------

// tuiCanonState maps the ids that differ between two hosts (run ids and
// tool-call ids) onto stable placeholders, keeping the cross-references inside
// the stream intact.
type tuiCanonState struct {
	runs      map[string]string
	toolCalls map[string]string
}

func newTUICanonState() *tuiCanonState {
	return &tuiCanonState{runs: map[string]string{}, toolCalls: map[string]string{}}
}

// run replaces a run id with run#N. Run ids are allocated per host, so they
// cannot be equal across two runs.
func (s *tuiCanonState) run(raw string) string {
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

// toolCall replaces a tool-call id with call#N, for the same reason.
func (s *tuiCanonState) toolCall(raw string) string {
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

// normalizeTUIEvents renders every frame one adapter delivered as one canonical
// line. The rules, and why each field is volatile:
//
//   - ViewChanged is dropped: it is the local host's internal history shadow
//     (§4.4: never mapped to a wire event), so the remote adapter cannot have
//     one, and the model folds nothing from it either — it only re-arms its
//     reader (model.go, "case agenthost.ViewChanged").
//   - run ids and tool-call ids are allocated per host (run#N / call#N), so the
//     cross-references inside the stream stay comparable.
//   - message timestamps and tool durations are wall-clock values of one run;
//     the counts they belong to are compared instead.
//   - ToolEnd.DetailsShared says whether the local host had to share a pointer
//     instead of deep-copying it: a memory detail of one process, invisible to
//     the operator and meaningless after a wire round trip.
func normalizeTUIEvents(events []agenthost.Event) []string {
	s := newTUICanonState()
	out := make([]string, 0, len(events))
	for _, ev := range events {
		line, keep := s.event(ev)
		if keep {
			out = append(out, line)
		}
	}
	return out
}

func (s *tuiCanonState) event(ev agenthost.Event) (string, bool) {
	switch e := ev.(type) {
	case agenthost.ViewChanged:
		return "", false
	case agenthost.RunStarted:
		return fmt.Sprintf("run.started run=%s prompt=%q content=%s", s.run(e.RunID), e.Prompt, s.content(e.Content)), true
	case agenthost.TextDelta:
		return fmt.Sprintf("text.delta run=%s delta=%q", s.run(e.RunID), e.Delta), true
	case agenthost.ThinkingDelta:
		return fmt.Sprintf("thinking.delta run=%s text=%q", s.run(e.RunID), e.Text), true
	case agenthost.TurnEnd:
		msg := e.Message
		usage := "none"
		if msg.Usage != nil {
			usage = fmt.Sprintf("%d/%d", msg.Usage.InputTokens, msg.Usage.OutputTokens)
		}
		results := make([]string, 0, len(e.Results))
		for _, r := range e.Results {
			// Timestamp is when the result was produced; the text and the error
			// flag are what the TUI and the next request see.
			results = append(results, fmt.Sprintf("{call=%s name=%s isError=%v content=%s}",
				s.toolCall(r.ToolCallID), r.ToolName, r.IsError, s.content(r.Content)))
		}
		return fmt.Sprintf("turn.end run=%s role=%s stop=%s err=%q model=%s api=%s provider=%s usage=%s content=%s results=[%s]",
			s.run(e.RunID), msg.RoleField, msg.StopReason, msg.ErrorMessage, msg.Model, msg.API, msg.Provider,
			usage, s.content(msg.Content), strings.Join(results, " ")), true
	case agenthost.ToolStart:
		return fmt.Sprintf("tool.start run=%s call=%s name=%s input=%s rawArgs=%q",
			s.run(e.RunID), s.toolCall(e.ID), e.Name, canonAnyJSON(e.Input), e.RawArgs), true
	case agenthost.ToolEnd:
		return fmt.Sprintf("tool.end run=%s call=%s ok=%v result=%q details=%s",
			s.run(e.RunID), s.toolCall(e.ID), e.OK, e.Result, canonAnyJSON(e.Details)), true
	case agenthost.SubAgentProgress:
		return fmt.Sprintf("subagent.progress run=%s id=%s desc=%q activity=%q tokens=%d blocks=%d",
			s.run(e.RunID), e.ID, e.Desc, e.Activity, e.Tokens, len(e.Blocks)), true
	case agenthost.SubAgentEnd:
		return fmt.Sprintf("subagent.end run=%s id=%s", s.run(e.RunID), e.ID), true
	case agenthost.CompactionStart:
		return fmt.Sprintf("compaction.start run=%s attempt=%d reason=%q tokensBefore=%d",
			s.run(e.RunID), e.Attempt, e.Reason, e.TokensBefore), true
	case agenthost.CompactionProgress:
		return fmt.Sprintf("compaction.progress run=%s attempt=%d thinking=%q text=%q content=%s",
			s.run(e.RunID), e.Attempt, e.Thinking, e.Text, s.content(e.Content)), true
	case agenthost.Compaction:
		return fmt.Sprintf("compaction run=%s reason=%q before=%d after=%d summarized=%d kept=%d err=%q summary=%q attempt=%d retrying=%v",
			s.run(e.RunID), e.Ev.Reason, e.Ev.TokensBefore, e.Ev.TokensAfter, e.Ev.SummarizedCount, e.Ev.KeptCount,
			e.Ev.ErrorMessage, e.Ev.Summary, e.Ev.Attempt, e.Ev.Retrying), true
	case agenthost.Telemetry:
		return fmt.Sprintf("telemetry run=%s turns=%d tools=[%s] trunc=%d compact=%d ctxTokens=%d ctxWindow=%d",
			s.run(e.RunID), e.Ev.Turns, canonToolTimings(e.Ev.ToolDurationsMs), e.Ev.TruncationCount,
			e.Ev.CompactionCount, e.Ev.ContextTokens, e.Ev.ContextWindow), true
	case agenthost.Done:
		return fmt.Sprintf("done run=%s error=%s saveWarning=%s",
			s.run(e.RunID), canonError(e.Err), canonError(e.SaveWarning)), true
	case agenthost.Notice:
		return fmt.Sprintf("notice text=%q", e.Text), true
	case agenthost.QueueUpdate:
		items := make([]string, 0, len(e.Items))
		for _, it := range e.Items {
			items = append(items, fmt.Sprintf("{text=%q display=%q content=%s}", it.Text, it.Display, s.content(it.Content)))
		}
		return fmt.Sprintf("queue.update items=[%s]", strings.Join(items, " ")), true
	case agenthost.ReloadNotice:
		return fmt.Sprintf("reload.notice text=%q", e.Text), true
	default:
		// A frame this test did not anticipate still compares, on its type and its
		// rendered payload, so a new frame type cannot slip past unnoticed.
		return fmt.Sprintf("unknown %T %+v", ev, ev), true
	}
}

// canonToolTimings renders the telemetry tool table by invocation count only:
// the durations are wall-clock and differ between two runs of the same script.
func canonToolTimings(table map[string]agentcore.ToolTiming) string {
	names := make([]string, 0, len(table))
	for name := range table {
		names = append(names, name)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, name := range names {
		parts = append(parts, fmt.Sprintf("%s:%d", name, table[name].Count))
	}
	return strings.Join(parts, ",")
}

// canonError renders an error by its message: the two hosts construct their own
// error values, and a wire error carries a code the local one has no equivalent
// of. Both paths of this script end cleanly, so "none" is the expected value.
func canonError(err error) string {
	if err == nil {
		return "none"
	}
	return strconv.Quote(err.Error())
}

// s.content renders a content list canonically.
func (s *tuiCanonState) content(list agentcore.ContentList) string {
	parts := make([]string, 0, len(list))
	for _, c := range list {
		switch block := c.(type) {
		case agentcore.TextContent:
			parts = append(parts, "text:"+strconv.Quote(block.Text))
		case agentcore.ThinkingContent:
			parts = append(parts, "thinking:"+strconv.Quote(block.Thinking))
		case agentcore.ToolCallContent:
			parts = append(parts, fmt.Sprintf("toolCall:%s:%s:%s",
				s.toolCall(block.ID), block.Name, canonAnyJSON(block.Arguments)))
		case agentcore.ImageContent:
			parts = append(parts, fmt.Sprintf("image:%s:%d", block.MimeType, len(block.Data)))
		default:
			parts = append(parts, fmt.Sprintf("%T", c))
		}
	}
	return "[" + strings.Join(parts, ",") + "]"
}

// canonAnyJSON renders an opaque Go value as canonical JSON: object keys sorted
// (encoding/json does that for maps) and numbers kept as written, so a value the
// local host built in memory and the JSON one the remote adapter decoded compare
// equal.
func canonAnyJSON(v any) string {
	if v == nil {
		return "null"
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return strconv.Quote(fmt.Sprintf("%v", v))
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var decoded any
	if err := dec.Decode(&decoded); err != nil {
		return strconv.Quote(string(raw))
	}
	out, err := json.Marshal(decoded)
	if err != nil {
		return strconv.Quote(string(raw))
	}
	return string(out)
}
