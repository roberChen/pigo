package tui

// Tests for the frame reader (bridge.go): the loop no longer lives in the TUI —
// the host's pump translates agentcore events into agenthost.Event frames and
// this side reads them one at a time and re-arms itself after every one, Done
// included. The translation itself is covered in internal/agenthost; what is left
// to test here is that the reader is armed exactly when it can be, delivers one
// frame per call, and stops when the host closes the channel.

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/roberChen/pigo/internal/agenthost"
)

// eventHost is a fakeHost whose event channel the test drives.
type eventHost struct {
	*fakeHost
	ch chan agenthost.Event
}

func (h *eventHost) Events() <-chan agenthost.Event { return h.ch }

func TestWaitHostEventDeliversOneFrameAtATime(t *testing.T) {
	// No host, or a host with no channel: nothing to arm. Returning nil is what
	// stops the chain — a reader that armed itself anyway would block the tea loop
	// on a channel that can never deliver.
	if cmd := NewModel(Options{}, nil, nil, nil).waitHostEvent(); cmd != nil {
		t.Error("a model with no host must not arm a frame reader")
	}
	if cmd := NewModel(Options{}, &fakeHost{}, nil, nil).waitHostEvent(); cmd != nil {
		t.Error("a host with a nil event channel must not arm a frame reader")
	}

	ch := make(chan agenthost.Event, 2)
	host := &eventHost{fakeHost: &fakeHost{}, ch: ch}
	m := NewModel(Options{}, host, nil, nil)

	// One frame per call, delivered as the wire type: the model translates it on
	// its own goroutine, never on the producer's.
	ch <- agenthost.Notice{Text: "hello"}
	msg, ok := m.waitHostEvent()().(hostEventMsg)
	if !ok {
		t.Fatalf("the reader delivered %T, want hostEventMsg", msg)
	}
	if n, ok := msg.ev.(agenthost.Notice); !ok || n.Text != "hello" {
		t.Fatalf("frame = %#v, want the Notice that was published", msg.ev)
	}
	// Folding it in puts the notice in the transcript, which is the round trip the
	// reader exists for.
	m.running = true
	m = apply(t, m, msg)
	if got := transcriptText(m.transcript); !strings.Contains(got, "note: hello") {
		t.Errorf("the frame did not reach the transcript:\n%s", got)
	}

	// A closed channel yields nil, which is how the chain ends: the host finished
	// closing and nothing else will arrive.
	close(ch)
	if got := m.waitHostEvent()(); got != nil {
		t.Errorf("a closed event channel delivered %T, want nothing", got)
	}
}

// hostFrameSamples returns one of every agenthost.Event frame, so the re-arm
// guard below covers the whole face rather than the frames a test happened to
// remember. The compiler enforces the coverage: every frame is a value type, and
// a new frame would have to be added here to be exercised.
func hostFrameSamples() []agenthost.Event {
	return []agenthost.Event{
		agenthost.RunStarted{RunID: "run-1", Prompt: "hi"},
		agenthost.TextDelta{RunID: "run-1", Delta: "hello"},
		agenthost.ThinkingDelta{RunID: "run-1", Text: "thinking"},
		agenthost.TurnEnd{RunID: "run-1"},
		agenthost.ToolStart{RunID: "run-1", ID: "call-1", Name: "read"},
		agenthost.ToolEnd{RunID: "run-1", ID: "call-1", OK: true, Result: "ok"},
		agenthost.SubAgentProgress{RunID: "run-1", ID: "job-1", Desc: "d", Activity: "Editing"},
		agenthost.SubAgentEnd{RunID: "run-1", ID: "job-1"},
		agenthost.CompactionStart{RunID: "run-1", Attempt: 1},
		agenthost.Compaction{RunID: "run-1"},
		agenthost.Telemetry{RunID: "run-1"},
		agenthost.Done{RunID: "run-1"},
		agenthost.Notice{Rev: 1, Text: "note"},
		agenthost.QueueUpdate{Rev: 2, Items: []agenthost.QueuedPrompt{{ID: 1, Text: "queued"}}},
		agenthost.ReloadNotice{Rev: 3, Text: "configuration reloaded"},
	}
}

// TestEveryHostFrameKeepsTheReaderArmed is the regression for a frame branch
// that handled its frame and returned no command: the tea loop would wait for a
// message that never comes, so every later frame — the next RunStarted, the
// run's Done — would never be delivered and the UI would sit in the running
// state forever.
//
// The assertion is per frame and is deliberately about the command, not about
// what the frame rendered: a Notice (the image warning, or a prompt a hook
// blocked) is informational, so its rendering looks fine while the chain is
// already severed.
func TestEveryHostFrameKeepsTheReaderArmed(t *testing.T) {
	for _, ev := range hostFrameSamples() {
		name := fmt.Sprintf("%T", ev)
		t.Run(name, func(t *testing.T) {
			ch := make(chan agenthost.Event, 1)
			host := &eventHost{fakeHost: &fakeHost{}, ch: ch}
			m := NewModel(Options{}, host, nil, nil)

			next, cmd := m.Update(hostEventMsg{ev: ev})
			if _, ok := next.(Model); !ok {
				t.Fatalf("Update returned %T, want tui.Model", next)
			}
			if cmd == nil {
				t.Fatalf("%s left the model with no command: the frame reader is no "+
					"longer armed, so no later frame can ever be delivered", name)
			}
		})
	}
}

// TestDirectFrameBranchesDeliverTheNextFrame is the behavioural half of the
// structural guard below: the four frames handleHostEvent folds in itself —
// RunStarted and the three session-scoped ones — must return a command that
// actually reads the next frame. `cmd != nil` would also be true for a spinner
// tick or a git probe that never re-armed the reader, which is exactly the
// severed-chain bug.
//
// The other eleven frames go through m.Update(<translated message>) instead;
// for those the structural guard pins the arming, and the probe here would have
// to run a batch's unrelated commands to find the reader.
func TestDirectFrameBranchesDeliverTheNextFrame(t *testing.T) {
	frames := []agenthost.Event{
		agenthost.RunStarted{RunID: "run-1", Prompt: "hi"},
		agenthost.Notice{Rev: 1, Text: "note"},
		agenthost.QueueUpdate{Rev: 2},
		agenthost.ReloadNotice{Rev: 3, Text: "configuration reloaded"},
	}
	for _, ev := range frames {
		name := fmt.Sprintf("%T", ev)
		t.Run(name, func(t *testing.T) {
			ch := make(chan agenthost.Event, 1)
			host := &eventHost{fakeHost: &fakeHost{}, ch: ch}
			m := NewModel(Options{}, host, nil, nil)

			_, cmd := m.Update(hostEventMsg{ev: ev})
			if cmd == nil {
				t.Fatalf("%s left the model with no command: the frame reader is no "+
					"longer armed, so no later frame can ever be delivered", name)
			}
			// Queue the next frame, then run the returned command: a re-armed
			// reader hands it straight back, while any other command stops or
			// returns something else.
			probe := agenthost.TextDelta{RunID: "run-1", Delta: "the next frame"}
			ch <- probe
			msg, ok := cmd().(hostEventMsg)
			if !ok {
				t.Fatalf("%s returned a command that did not deliver the next host frame", name)
			}
			if got, ok := msg.ev.(agenthost.TextDelta); !ok || got.Delta != probe.Delta {
				t.Fatalf("%s: the re-armed reader delivered %#v, want the frame queued after it", name, msg.ev)
			}
		})
	}
}

// nextHostFrame pulls the next host frame out of cmd. A host-frame branch may
// return a tea.Batch (a git probe beside the re-armed reader), so one level of
// batching is followed; the other commands in such a batch are unrelated work
// and their messages are not part of the chain.
func nextHostFrame(cmd tea.Cmd) tea.Msg {
	if cmd == nil {
		return nil
	}
	msg := cmd()
	if _, ok := msg.(hostEventMsg); ok {
		return msg
	}
	batch, ok := msg.(tea.BatchMsg)
	if !ok {
		return nil
	}
	for _, sub := range batch {
		if sub == nil {
			continue
		}
		if m := sub(); m != nil {
			if _, ok := m.(hostEventMsg); ok {
				return m
			}
		}
	}
	return nil
}

// TestNoticeKeepsTheFrameChainAlive drives a Notice followed by the rest of a
// run through the real Update loop: each frame's command must deliver the next
// one. This is the failure a Notice used to cause — it was the one frame whose
// branch forgot to re-arm, so an image warning or a hook-blocked prompt froze
// the UI with the run still marked live.
func TestNoticeKeepsTheFrameChainAlive(t *testing.T) {
	ch := make(chan agenthost.Event, 8)
	host := &eventHost{fakeHost: &fakeHost{}, ch: ch}
	m := apply(t, NewModel(Options{}, host, nil, nil), tea.WindowSizeMsg{Width: 80, Height: 24})
	// Point the git probe at a directory that does not exist: it then fails fast
	// instead of shelling out to git, so the test measures the frame chain only.
	m.cwd = filepath.Join(t.TempDir(), "no-such-repo")

	// The frames run 1 emits when the prompt carried an image the model cannot
	// take (Notice first), then a blocked prompt's Done, then the next run.
	ch <- agenthost.Notice{Rev: 1, Text: "the attached image was not sent"}
	ch <- agenthost.Done{RunID: "run-1", Err: errors.New("prompt blocked by hook: nope")}
	ch <- agenthost.RunStarted{RunID: "run-2", Prompt: "second"}
	ch <- agenthost.TextDelta{RunID: "run-2", Delta: "answer"}
	ch <- agenthost.Done{RunID: "run-2"}

	cmd := m.waitHostEvent()
	for i := 0; i < 5; i++ {
		msg := nextHostFrame(cmd)
		if msg == nil {
			t.Fatalf("the chain died after %d of 5 frames", i)
		}
		next, nextCmd := m.Update(msg)
		got, ok := next.(Model)
		if !ok {
			t.Fatalf("Update returned %T, want tui.Model", next)
		}
		m, cmd = got, nextCmd
	}

	text := transcriptText(m.transcript)
	if !strings.Contains(text, "note: the attached image was not sent") {
		t.Errorf("the Notice never reached the transcript:\n%s", text)
	}
	if !strings.Contains(text, "prompt blocked by hook: nope") {
		t.Errorf("the blocked prompt's Done never reached the transcript:\n%s", text)
	}
	// The delta after the Notice is still a live streaming block (no turn end
	// arrived for run-2), so it is on the screen rather than in the finalized
	// transcript text.
	if out := stripANSI(m.View().Content); !strings.Contains(out, "answer") {
		t.Errorf("the frame after the Notice never reached the screen:\n%s", out)
	}
}

// TestCompactDoneDoesNotArmASecondReader is the regression for a manual
// /compact's completion arming its own frame reader on top of the one the model
// already has. Two readers race for every later frame, so the run-scoped
// ordering guarantee is lost and each /compact leaves one more permanent reader
// behind.
func TestCompactDoneDoesNotArmASecondReader(t *testing.T) {
	ch := make(chan agenthost.Event, 1)
	host := &eventHost{fakeHost: &fakeHost{}, ch: ch}
	m := NewModel(Options{}, host, nil, nil)

	_, cmd := m.Update(compactDoneMsg{summary: "context compacted", applied: true})
	if cmd != nil {
		t.Error("a finished manual /compact armed a command: the frame reader is " +
			"already armed, so this would put a second reader on the channel")
	}
	// A failed attempt and a no-op are the same story: the host reports them and
	// the chain did not move.
	for _, msg := range []compactDoneMsg{{err: errors.New("boom")}, {summary: "nothing to compact", noop: true}} {
		if _, cmd := m.Update(msg); cmd != nil {
			t.Errorf("compactDoneMsg%+v armed a command, want none", msg)
		}
	}
}

// TestOnlyTheFrameChainArmsTheReader is the structural half of the two guards
// above: it reads model.go and checks where waitHostEvent is called at all. The
// invariant is "exactly one reader, re-armed once per host frame" — Init starts
// it, the host-frame branches keep it alive, and nothing else touches it. A tea
// message that is not a host frame re-arming it (a /compact reply, a reload
// reply) is the double-reader bug; a host frame branch that forgets is the
// severed-chain bug.
func TestOnlyTheFrameChainArmsTheReader(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "model.go", nil, 0)
	if err != nil {
		t.Fatalf("parse model.go: %v", err)
	}

	// Every function that calls m.waitHostEvent(), by name.
	sites := map[string]int{}
	var armedCases []string
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		count := 0
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "waitHostEvent" {
				return true
			}
			count++
			return true
		})
		if count > 0 {
			sites[fn.Name.Name] = count
		}
		if fn.Name.Name != "Update" {
			continue
		}
		// The message-type cases of Update's type switch that re-arm.
		for _, stmt := range fn.Body.List {
			ts, ok := stmt.(*ast.TypeSwitchStmt)
			if !ok {
				continue
			}
			for _, clause := range ts.Body.List {
				cc, ok := clause.(*ast.CaseClause)
				if !ok {
					continue
				}
				name := "default"
				if len(cc.List) > 0 {
					if id, ok := cc.List[0].(*ast.Ident); ok {
						name = id.Name
					}
				}
				if callsWaitHostEvent(cc.Body) {
					armedCases = append(armedCases, name)
				}
			}
		}
	}

	// Init arms the chain once; handleHostEvent re-arms it for the frames it
	// folds in directly; Update re-arms it for the frames it translates into its
	// own message types. No other function may arm it.
	wantSites := map[string]bool{"Init": true, "Update": true, "handleHostEvent": true}
	for name := range sites {
		if !wantSites[name] {
			t.Errorf("%s arms the frame reader; only Init, Update's host-frame cases and "+
				"handleHostEvent may", name)
		}
	}
	if got := sites["Init"]; got != 1 {
		t.Errorf("Init arms the reader %d times, want exactly 1", got)
	}
	if got := sites["handleHostEvent"]; got == 0 {
		t.Error("handleHostEvent never re-arms the reader")
	}

	// The translated host frames. toolUpdateMsg has no producer any more (the
	// host's event face carries no ToolUpdate) but its branch was written as a
	// frame branch, so it stays on the list; compactDoneMsg and the other
	// off-loop replies must never appear here.
	//
	// toolUpdateMsg (msgs.go, model.go's `case toolUpdateMsg`, and this entry)
	// is dead code kept for the tool-interaction surface (P7): the P6 cleanup
	// pass that removes the message type must drop it from this list in the same
	// commit, or the guard fails on a case that no longer exists.
	wantCases := []string{
		"thinkingDeltaMsg", "textDeltaMsg", "turnEndMsg", "toolStartMsg",
		"toolUpdateMsg", "subagentProgressMsg", "subagentDoneMsg", "toolEndMsg",
		"telemetryMsg", "compactionStartMsg", "compactionMsg", "runEndMsg",
	}
	sort.Strings(wantCases)
	gotCases := append([]string(nil), armedCases...)
	sort.Strings(gotCases)
	if !reflect.DeepEqual(gotCases, wantCases) {
		t.Errorf("Update cases that re-arm the reader = %v\nwant %v\n"+
			"a case missing from want (or added to got) means either a severed frame "+
			"chain or a second reader", gotCases, wantCases)
	}
	for _, forbidden := range []string{"compactDoneMsg", "rebuildDoneMsg", "reloadDoneMsg", "mcpToggleDoneMsg", "noticeMsg"} {
		for _, name := range armedCases {
			if name == forbidden {
				t.Errorf("Update's %s case arms the frame reader; it is a reply to an "+
					"off-loop call, not a host frame, so arming here leaves a second reader", name)
			}
		}
	}
}

// callsWaitHostEvent reports whether any node in nodes calls m.waitHostEvent().
func callsWaitHostEvent(nodes []ast.Stmt) bool {
	found := false
	for _, stmt := range nodes {
		ast.Inspect(stmt, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "waitHostEvent" {
				found = true
			}
			return !found
		})
		if found {
			return true
		}
	}
	return false
}
