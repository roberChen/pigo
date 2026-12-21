// This file tests the line client's reconstruction paths
// (spec-host-standard-interface §4.4 replay/history/partial rules, §6.3 client
// resync, §7.1): what attach prints when the turn it joins is already half
// streamed, and what a resync after a dropped event stream appends to a
// transcript it cannot erase.
//
// The property under test is always the same, including for a *local* queue
// overflow: the operator sees every token of the reply exactly once, in order,
// no matter which events reached this client and which had to be recovered from
// the host's authoritative history, replay or partial. A line client cannot
// erase, so recovering means appending only what the transcript does not hold
// yet — an overflow suspends live rendering (§7.1: the stream is untrusted)
// until the reconstruction that repairs the gap completes, and the partial's
// text is appended as a suffix, never re-stated. The scripted host pins the
// exact recovery call sequence (afterSeq/includeHistory); the real host proves
// the streamed-prefix case with production's own loop, hub and provider.
package hostcmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostclient"
)

// ---------- helpers ----------

// probePartial reads the session's unfinished-turn partial as an observer with
// no subscription, so the stream a running owner holds is left untouched
// (§4.4: subscribe=false neither creates nor replaces a subscription). A test
// uses it to wait for the host to publish a streamed prefix before attaching.
func probePartial(c *hostclient.Client, sessionID string) (*hostapi.WirePartial, error) {
	ctx, cancel := context.WithTimeout(context.Background(), attachCallTimeout)
	defer cancel()
	no := false
	rr, err := c.Resume(ctx, sessionID, hostapi.WireSessionResumeParams{
		Mode:      hostapi.ResumeModeObserver,
		Subscribe: &no,
	})
	if err != nil {
		return nil, err
	}
	return rr.Partial, nil
}

// waitForPartialText blocks until the host reports the given text in the
// session's partial, i.e. the streamed prefix is published and attached to the
// unfinished turn. It fails the test rather than attaching before the host is
// ready, which would make the assertion a race.
func waitForPartialText(t *testing.T, c *hostclient.Client, sessionID, want string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		partial, err := probePartial(c, sessionID)
		if err == nil && partial != nil && partial.Text == want {
			return
		}
		if time.Now().After(deadline) {
			got := "<nil>"
			if partial != nil {
				got = partial.Text
			}
			t.Fatalf("host partial text = %q (err %v), want the streamed prefix %q", got, err, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// resumeParams is the shape of one session.resume request the client sent, kept
// so a test can assert which recovery path the client chose.
type resumeParams struct {
	Mode           string  `json:"mode"`
	AfterSeq       *uint64 `json:"afterSeq,omitempty"`
	IncludeHistory *bool   `json:"includeHistory,omitempty"`
	Subscribe      *bool   `json:"subscribe,omitempty"`
}

// resumeLog records the parameters of every session.resume the client sent. It
// is the seam that tells a test which recovery path attach chose
// (afterSeq/includeHistory) and how many re-subscriptions happened.
type resumeLog struct {
	mu   sync.Mutex
	seen []resumeParams
}

// record appends one resume's parameters.
func (l *resumeLog) record(p resumeParams) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.seen = append(l.seen, p)
	return len(l.seen)
}

// snapshot copies the recorded parameters.
func (l *resumeLog) snapshot() []resumeParams {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]resumeParams(nil), l.seen...)
}

// count reports how many resumes arrived so far.
func (l *resumeLog) count() int { return len(l.snapshot()) }

// recordResumes installs a session.resume handler that records the decoded
// parameters of every resume before delegating to answer, which receives the
// 1-based index of the resume.
func recordResumes(h *scriptedHost, answer func(c *scriptedConn, f scriptedFrame, n int, p resumeParams)) *resumeLog {
	log := &resumeLog{}
	h.on(hostapi.MethodSessionResume, func(c *scriptedConn, f scriptedFrame) {
		var p resumeParams
		_ = json.Unmarshal(f.Params, &p)
		answer(c, f, log.record(p), p)
	})
	return log
}

// historyMessage builds one wire history message with a single text block.
func historyMessage(role, text string) hostapi.WireMessage {
	return hostapi.WireMessage{
		Role:    role,
		Content: hostapi.WireContentList{{Type: "text", Text: text}},
	}
}

// userHistory is the committed history of a session whose first prompt was
// accepted: the host commits the user message at run start, so a resume during
// the turn already carries it.
func userHistory(prompt string) *hostapi.WireMessageList {
	list := hostapi.WireMessageList{historyMessage("user", prompt)}
	return &list
}

// resumeResult builds a session.resume result for a scripted host: owner,
// running, subscribed, with the given history page, replay window, epoch and
// partial.
func resumeResult(sessionID, cwd, epoch string, running bool, history *hostapi.WireMessageList, partial *hostapi.WirePartial) hostapi.WireResumeResult {
	state := scriptedState(sessionID, cwd)
	state.Snapshot.Running = running
	state.Snapshot.Busy = running
	complete := true
	rr := hostapi.WireResumeResult{
		Role:            hostapi.RoleOwner,
		State:           state,
		Epoch:           epoch,
		SubscriptionID:  "sub-scripted-1",
		Replay:          []hostapi.WireEvent{},
		HistoryComplete: &complete,
		Partial:         partial,
	}
	if history != nil {
		rr.History = history
		next := len(*history)
		rr.HistoryNextOffset = &next
		rr.HistorySnapshotID = "snap-1"
	}
	return rr
}

// startReconstructAttach runs attacher.run over a pipe against a scripted host
// session and waits for the resume banner, so every subsequent assertion is
// about events the test itself pushed.
func startReconstructAttach(t *testing.T, dir, sessionID string, out, errOut *syncBuffer) (*attacher, *io.PipeWriter, <-chan int, <-chan struct{}) {
	t.Helper()
	c := connectScriptedHost(t, dir, "attach-reconstruct")
	a := newAttacher(c, out, errOut)
	pr, pw := io.Pipe()
	done, exited := runDirect(t, a, AttachOptions{SessionID: sessionID}, pr, pw, out, errOut)
	waitForOutput(t, out, "resumed "+sessionID)
	return a, pw, done, exited
}

// exitAttach sends /exit and waits for the loop to return, asserting a clean
// exit so a leaked goroutine or a stuck turn shows up as a failure.
func exitAttach(t *testing.T, pw *io.PipeWriter, done <-chan int, exited <-chan struct{}, out, errOut *syncBuffer) {
	t.Helper()
	if _, err := io.WriteString(pw, "/exit\n"); err != nil {
		t.Fatalf("write stdin: %v", err)
	}
	select {
	case code := <-done:
		<-exited
		if code != 0 {
			t.Fatalf("exit = %d, want 0 (stderr %q, stdout %q)", code, errOut.String(), out.String())
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("attacher did not exit; output=%q stderr=%q", out.String(), errOut.String())
	}
}

// countOnce fails unless substr appears exactly once in out.
func countOnce(t *testing.T, out *syncBuffer, substr string) {
	t.Helper()
	if n := strings.Count(out.String(), substr); n != 1 {
		t.Fatalf("%q appears %d times, want exactly 1; transcript=%q", substr, n, out.String())
	}
}

// promptFree removes the loop's input prompt marker ("\n> ") from a transcript
// so a test can match a reply that was streamed across it: the loop redraws its
// prompt each time it returns to waiting for a line, which happens while an
// observed or reconstructed turn is still streaming.
//
// It removes the marker wherever it appears, and a committed user line starts
// with the same text: history drawn as "\n> prompt\n" reads as "\n prompt\n"
// afterwards. So a transcript promptFree has touched is not the transcript the
// operator saw, and a reply assertion must not be made against a marker that a
// prompt or a history line could have supplied. matchReplyOnce is the assertion
// that guarantees this; tests use it instead of counting on promptFree output
// directly.
func promptFree(transcript string) string {
	return strings.ReplaceAll(transcript, "\n> ", "")
}

// matchReplyOnce fails unless want appears exactly once in the transcript, taken
// as a reply: the loop's redrawn prompt markers are stripped first, because a
// reply can be streamed across them.
//
// Because promptFree also strips the "> " prefix of a committed user line, want
// must be text the host cannot have produced from a prompt or from history. The
// prompts the test's session carries are passed in as prompts, and both a want
// that contains a prompt and a want that carries the prompt marker itself are
// rejected: otherwise the assertion could pass on a transcript promptFree had
// rewritten.
func matchReplyOnce(t *testing.T, out *syncBuffer, want string, prompts ...string) {
	t.Helper()
	if want == "" {
		t.Fatal("matchReplyOnce: empty reply marker")
	}
	if strings.Contains(want, "\n> ") || strings.HasPrefix(want, "> ") {
		t.Fatalf("reply marker %q contains the loop's prompt marker %q, which promptFree strips from the transcript",
			want, "\n> ")
	}
	for _, prompt := range prompts {
		if prompt != "" && strings.Contains(want, prompt) {
			t.Fatalf("reply marker %q contains the prompt %q: promptFree strips a user line's %q prefix, so this assertion could pass on a rewritten transcript",
				want, prompt, "> ")
		}
	}
	text := promptFree(out.String())
	if n := strings.Count(text, want); n != 1 {
		t.Fatalf("%q appears %d times, want exactly 1; transcript=%q", want, n, text)
	}
}

// ---------- F2: attaching to a turn that is already streaming ----------

// TestAttachResumesPartialTextStreamedBeforeAttach is the F2 contract on a real
// agenthost (spec §4.4 full rebuild path): the provider streams the first half
// of the reply before this client attaches, so the resume returns committed
// history plus a partial carrying that half and an empty replay. The line client
// must print the partial and then the live remainder, so the operator sees the
// complete reply exactly once.
func TestAttachResumesPartialTextStreamedBeforeAttach(t *testing.T) {
	const firstHalf = "ALPHA-first-half "
	const secondHalf = "OMEGA-second-half"
	const reply = firstHalf + secondHalf

	llm := newLoopLLM(t)
	llm.setReply(reply)
	streamed, release := llm.gateMidStream()
	f := startRealHost(t, llm)

	owner := connectFixture(t, f.Dir, "original-owner")
	created, err := owner.CreateSession(context.Background(), hostclient.CreateOptions{Cwd: f.Cfg.StartupCwd})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	sessionID := created.Session.ID
	if _, err := owner.SubmitPrompt(context.Background(), sessionID, "tell me something"); err != nil {
		t.Fatalf("submit: %v", err)
	}
	select {
	case <-streamed:
	case <-time.After(15 * time.Second):
		t.Fatal("the model stream never started")
	}
	// Wait until the host has published that first delta into the unfinished
	// turn's partial: only then is the turn in the state attach has to
	// reconstruct (history + partial, no replay).
	probe := connectFixture(t, f.Dir, "probe")
	waitForPartialText(t, probe, sessionID, firstHalf)

	// The owner's connection drops mid-turn: the session becomes ownerless and
	// stays running, which is what makes it resumable while streaming (§6.1).
	_ = owner.Close()
	observer := connectFixture(t, f.Dir, "visibility")
	waitUntil(t, 10*time.Second, func() bool { return listedBy(t, observer, sessionID) },
		"the session never became ownerless after its owner disconnected")

	out, errOut := &syncBuffer{}, &syncBuffer{}
	a := newAttacher(connectFixture(t, f.Dir, "attach-partial"), out, errOut)
	pr, pw := io.Pipe()
	done, exited := runDirect(t, a, AttachOptions{SessionID: sessionID}, pr, pw, out, errOut)
	waitForOutput(t, out, "resumed "+sessionID)

	// The streamed prefix is already on the transcript when attach resumes.
	waitForOutput(t, out, firstHalf)
	// The history page carried the committed user message (ViewChanged fires
	// after run.started), so the partial's userPrompt must not be printed again
	// (spec §4.4 dedup rule): the prompt line appears exactly once.
	countOnce(t, out, "> tell me something")

	// The live remainder of the stream follows.
	release()
	waitForOutputOf(t, out, secondHalf, 20*time.Second)
	waitUntil(t, 15*time.Second, func() bool { return !a.busy() },
		"the attacher never finished observing the real turn")

	// The complete reply, in order, exactly once. The loop keeps drawing its
	// input prompt while it waits for the observed turn, so the reply is matched
	// with those markers stripped; the marker carries no prompt text.
	matchReplyOnce(t, out, reply, "tell me something")
	text := promptFree(out.String())
	countOnce(t, out, firstHalf)
	countOnce(t, out, secondHalf)
	if strings.Index(text, firstHalf) > strings.Index(text, secondHalf) {
		t.Fatalf("the partial half printed after the live half: %q", text)
	}
	if strings.Contains(errOut.String(), "could not adopt") {
		t.Fatalf("adoption failed: %q", errOut.String())
	}
	exitAttach(t, pw, done, exited, out, errOut)
}

// TestAttachAddsThePartialPromptOnceWhenHistoryLags covers the other half of the
// §4.4 dedup rule: when the history race has not committed the run's user
// message yet, the partial's prompt is added once by run id — and when history
// catches up at the adopt resume, neither the prompt nor the streamed half is
// printed a second time.
func TestAttachAddsThePartialPromptOnceWhenHistoryLags(t *testing.T) {
	h, dir := startScriptedHost(t)
	const sessionID = "s-partial-prompt"
	partial := &hostapi.WirePartial{RunID: "r-1", UserPrompt: "the prompt", Text: "streamed half"}
	seen := recordResumes(h, func(c *scriptedConn, f scriptedFrame, n int, p resumeParams) {
		if n == 1 {
			// The history page is empty: run.started has been published but the
			// host's view refresh that commits the user message has not.
			rr := resumeResult(sessionID, t.TempDir(), "e-1", true, userHistory(""), partial)
			empty := hostapi.WireMessageList{}
			rr.History = &empty
			c.respond(f, rr)
			return
		}
		// The adopt resume: the session is idle and history has caught up with
		// both the prompt and the streamed half the partial carried.
		committed := hostapi.WireMessageList{
			historyMessage("user", "the prompt"),
			historyMessage("assistant", "streamed half"),
		}
		c.respond(f, resumeResult(sessionID, t.TempDir(), "e-1", false, &committed, nil))
	})

	out, errOut := &syncBuffer{}, &syncBuffer{}
	a, pw, done, exited := startReconstructAttach(t, dir, sessionID, out, errOut)
	waitForOutput(t, out, "streamed half")
	countOnce(t, out, "> the prompt")
	countOnce(t, out, "streamed half")
	if got := seen.count(); got != 1 {
		t.Fatalf("session.resume calls = %d, want 1", got)
	}

	// The turn settles: attach adopts the session, and the history that now
	// carries the same prompt and reply must not duplicate either.
	h.firstConn().pushEvent(wireEvent(sessionID, hostapi.EventTypeDone, 1, hostapi.WireDoneData{}))
	waitUntil(t, 15*time.Second, func() bool { return seen.count() >= 2 },
		"the attacher never resumed to adopt the finished turn")
	waitUntil(t, 15*time.Second, func() bool { return !a.busy() },
		"the attacher never finished adopting the turn")
	countOnce(t, out, "> the prompt")
	countOnce(t, out, "streamed half")
	exitAttach(t, pw, done, exited, out, errOut)
	if strings.Contains(errOut.String(), "pigo attach:") {
		t.Fatalf("attach reported an error: %q", errOut.String())
	}
}

// ---------- F3: resync after a dropped event stream ----------

// TestAttachResyncReplaysMissingDeltasMidTurn is the F3 contract on the
// incremental path (spec §4.4, §6.3): the subscription is dropped mid-turn, the
// client resumes with afterSeq=lastSeq and includeHistory=false, applies the
// replay it never saw, and the partial that summarises the turn adds nothing
// twice. The turn then continues live and a later prompt is delivered normally
// — no prompt is ever resent.
func TestAttachResyncReplaysMissingDeltasMidTurn(t *testing.T) {
	h, dir := startScriptedHost(t)
	const sessionID = "s-resync-replay"
	var prompts int
	var mu sync.Mutex
	var conns []*scriptedConn

	seen := recordResumes(h, func(c *scriptedConn, f scriptedFrame, n int, p resumeParams) {
		mu.Lock()
		conns = append(conns, c)
		mu.Unlock()
		if n == 1 {
			rr := resumeResult(sessionID, t.TempDir(), "e-1", false, userHistory("first prompt"), nil)
			rr.ReplayTo = 1
			c.respond(f, rr)
			return
		}
		// The incremental resume: the client asks for everything after seq 3.
		rr := resumeResult(sessionID, t.TempDir(), "e-1", false, nil, &hostapi.WirePartial{
			RunID: "r-1", UserPrompt: "second prompt", Text: "ONE-TWO-THREE",
		})
		rr.History = nil
		rr.HistoryComplete = nil
		rr.HistoryNextOffset = nil
		rr.HistorySnapshotID = ""
		rr.ReplayFrom = 4
		rr.ReplayTo = 5
		rr.Replay = []hostapi.WireEvent{
			wireEvent(sessionID, hostapi.EventTypeTextDelta, 4, hostapi.WireTextDeltaData{Delta: "TWO-"}),
			wireEvent(sessionID, hostapi.EventTypeTextDelta, 5, hostapi.WireTextDeltaData{Delta: "THREE"}),
		}
		c.respond(f, rr)
	})
	h.on(hostapi.MethodSessionPrompt, func(c *scriptedConn, f scriptedFrame) {
		mu.Lock()
		prompts++
		mu.Unlock()
		c.respond(f, hostapi.WireSubmitResult{State: hostapi.SubmitStateStarted, RunID: "r-2"})
		c.pushEvent(wireEvent(sessionID, hostapi.EventTypeRunStarted, 8, hostapi.WireRunStartedData{RunID: "r-2", Prompt: "next"}))
		c.pushEvent(wireEvent(sessionID, hostapi.EventTypeTextDelta, 9, hostapi.WireTextDeltaData{Delta: "ANSWER-2"}))
		c.pushEvent(wireEvent(sessionID, hostapi.EventTypeTurnEnd, 10, hostapi.WireTurnEndData{
			Message: hostapi.WireAssistantMessage{Role: "assistant", StopReason: "end_turn"},
		}))
		c.pushEvent(wireEvent(sessionID, hostapi.EventTypeDone, 11, hostapi.WireDoneData{}))
	})

	out, errOut := &syncBuffer{}, &syncBuffer{}
	_, pw, done, exited := startReconstructAttach(t, dir, sessionID, out, errOut)
	countOnce(t, out, "> first prompt")

	// The turn starts and its first delta reaches this client.
	first := waitConn(t, &mu, &conns, 1)
	first.pushEvent(wireEvent(sessionID, hostapi.EventTypeRunStarted, 2, hostapi.WireRunStartedData{
		RunID: "r-1", Prompt: "second prompt",
	}))
	first.pushEvent(wireEvent(sessionID, hostapi.EventTypeTextDelta, 3, hostapi.WireTextDeltaData{Delta: "ONE-"}))
	waitForOutput(t, out, "ONE-")

	// The subscription overflows: the host drops it. Sequences 3 and 4 are gone
	// from this client's stream, so only a replay can restore them.
	first.pushEvent(wireEvent(sessionID, hostapi.EventTypeResyncRequired, 0, hostapi.WireResyncRequiredData{
		SessionID: sessionID, LastSeq: 4, Reason: hostapi.ResyncOverflow,
	}))
	waitUntil(t, 15*time.Second, func() bool { return seen.count() >= 2 },
		"the loop never re-subscribed after resync.required")

	// The incremental repair carries exactly the missed events, and the partial
	// (the whole accumulated text) adds nothing twice.
	waitForOutput(t, out, "ONE-TWO-THREE")
	countOnce(t, out, "ONE-TWO-THREE")
	second := seen.snapshot()[1]
	if second.AfterSeq == nil || *second.AfterSeq != 3 {
		t.Fatalf("resync afterSeq = %v, want 3 (the last sequence applied)", second.AfterSeq)
	}
	if second.IncludeHistory == nil || *second.IncludeHistory {
		t.Fatalf("resync includeHistory = %v, want false (incremental path)", second.IncludeHistory)
	}

	// The turn continues live from replayTo+1.
	reconnected := waitConn(t, &mu, &conns, 2)
	reconnected.pushEvent(wireEvent(sessionID, hostapi.EventTypeTextDelta, 6, hostapi.WireTextDeltaData{Delta: "-FOUR"}))
	reconnected.pushEvent(wireEvent(sessionID, hostapi.EventTypeTurnEnd, 7, hostapi.WireTurnEndData{
		Message: hostapi.WireAssistantMessage{Role: "assistant", StopReason: "end_turn"},
	}))
	reconnected.pushEvent(wireEvent(sessionID, hostapi.EventTypeDone, 7, hostapi.WireDoneData{}))
	waitForOutput(t, out, "-FOUR")
	// The loop redraws its input prompt between the repair and the live tail, so
	// the reply is matched with those markers stripped.
	matchReplyOnce(t, out, "ONE-TWO-THREE-FOUR", "first prompt", "second prompt", "next")
	countOnce(t, out, "ONE-TWO-THREE")
	countOnce(t, out, "-FOUR")

	mu.Lock()
	got := prompts
	mu.Unlock()
	if got != 0 {
		t.Fatalf("resync sent %d prompt(s); a resync must never resend one", got)
	}

	// The session is still driveable: the next prompt runs normally.
	if _, err := io.WriteString(pw, "next\n"); err != nil {
		t.Fatalf("write stdin: %v", err)
	}
	waitForOutput(t, out, "ANSWER-2")
	countOnce(t, out, "ANSWER-2")
	exitAttach(t, pw, done, exited, out, errOut)
	if strings.Contains(errOut.String(), "pigo attach:") {
		t.Fatalf("a healthy resync reported an error: %q", errOut.String())
	}
}

// TestAttachResyncFallsBackToHistoryAndPartialWhenTruncated covers the other
// recovery path (§4.4, §6.3): the replay ring no longer covers the client's
// cursor, so the host answers eventsTruncated with no replay and the client must
// rebuild from history + partial — appending only the suffix the operator has
// not seen, and remembering the names of tool calls still running so their
// outcome line is labelled.
func TestAttachResyncFallsBackToHistoryAndPartialWhenTruncated(t *testing.T) {
	h, dir := startScriptedHost(t)
	const sessionID = "s-resync-truncated"
	var mu sync.Mutex
	var conns []*scriptedConn

	seen := recordResumes(h, func(c *scriptedConn, f scriptedFrame, n int, p resumeParams) {
		mu.Lock()
		conns = append(conns, c)
		mu.Unlock()
		switch n {
		case 1:
			rr := resumeResult(sessionID, t.TempDir(), "e-1", false, userHistory("prompt"), nil)
			rr.ReplayTo = 1
			c.respond(f, rr)
		case 2:
			// The incremental resume cannot be answered from the ring.
			rr := resumeResult(sessionID, t.TempDir(), "e-1", false, nil, nil)
			rr.History = nil
			rr.HistoryComplete = nil
			rr.HistoryNextOffset = nil
			rr.HistorySnapshotID = ""
			rr.EventsTruncated = true
			rr.ReplayFrom = 6
			rr.ReplayTo = 6
			c.respond(f, rr)
		default:
			// The full rebuild: history + the unfinished turn's partial.
			rr := resumeResult(sessionID, t.TempDir(), "e-1", false, userHistory("prompt"), &hostapi.WirePartial{
				RunID: "r-1", UserPrompt: "prompt", Text: "PARTIAL",
				Tools: []hostapi.WirePartialTool{
					{ID: "c1", Name: "bash", Status: "done"},
					{ID: "c2", Name: "grep", Status: "running"},
				},
			})
			rr.ReplayFrom = 6
			rr.ReplayTo = 6
			c.respond(f, rr)
		}
	})

	out, errOut := &syncBuffer{}, &syncBuffer{}
	_, pw, done, exited := startReconstructAttach(t, dir, sessionID, out, errOut)
	countOnce(t, out, "> prompt")

	// Mid-turn: the run started, one tool call ran, and the reply's head has
	// already been printed.
	first := waitConn(t, &mu, &conns, 1)
	first.pushEvent(wireEvent(sessionID, hostapi.EventTypeRunStarted, 2, hostapi.WireRunStartedData{RunID: "r-1", Prompt: "prompt"}))
	first.pushEvent(wireEvent(sessionID, hostapi.EventTypeToolStart, 3, hostapi.WireToolStartData{ID: "c1", Name: "bash"}))
	first.pushEvent(wireEvent(sessionID, hostapi.EventTypeToolEnd, 4, hostapi.WireToolEndData{ID: "c1", OK: true}))
	first.pushEvent(wireEvent(sessionID, hostapi.EventTypeTextDelta, 5, hostapi.WireTextDeltaData{Delta: "PART"}))
	waitForOutput(t, out, "PART")
	countOnce(t, out, "  ⚙ bash\n")
	countOnce(t, out, "  ⚙ bash → ok\n")

	// Overflow: the ring has evicted what this client missed.
	first.pushEvent(wireEvent(sessionID, hostapi.EventTypeResyncRequired, 0, hostapi.WireResyncRequiredData{
		SessionID: sessionID, LastSeq: 5, Reason: hostapi.ResyncOverflow,
	}))
	waitUntil(t, 15*time.Second, func() bool { return seen.count() >= 3 },
		"the loop never fell back to a full rebuild after eventsTruncated")

	resumes := seen.snapshot()
	if resumes[1].AfterSeq == nil || *resumes[1].AfterSeq != 5 {
		t.Fatalf("incremental resume afterSeq = %v, want 5", resumes[1].AfterSeq)
	}
	if resumes[2].AfterSeq == nil || *resumes[2].AfterSeq != 0 {
		t.Fatalf("rebuild resume afterSeq = %v, want 0", resumes[2].AfterSeq)
	}
	if resumes[2].IncludeHistory == nil || !*resumes[2].IncludeHistory {
		t.Fatalf("rebuild resume includeHistory = %v, want true", resumes[2].IncludeHistory)
	}

	// The rebuild appends only the missing tail of the partial: "PART" was
	// already printed, so the transcript holds "PARTIAL" — and never
	// "PARTPARTIAL" — the user line is not repeated, and neither tool is printed
	// twice.
	waitForOutput(t, out, "PARTIAL")
	countOnce(t, out, "PART")
	countOnce(t, out, "PARTIAL")
	countOnce(t, out, "> prompt")
	countOnce(t, out, "  ⚙ bash\n")
	countOnce(t, out, "  ⚙ bash → ok\n")
	// The still-running call is owed its card, one line, named.
	countOnce(t, out, "  ⚙ grep\n")

	// The live stream resumes at replayTo+1. The running tool's end line carries
	// its name (remembered from the partial, not "tool") and the reply's tail is
	// appended without a gap.
	second := waitConn(t, &mu, &conns, 3)
	second.pushEvent(wireEvent(sessionID, hostapi.EventTypeToolEnd, 7, hostapi.WireToolEndData{ID: "c2", OK: true}))
	second.pushEvent(wireEvent(sessionID, hostapi.EventTypeTextDelta, 8, hostapi.WireTextDeltaData{Delta: "-TAIL"}))
	second.pushEvent(wireEvent(sessionID, hostapi.EventTypeTurnEnd, 9, hostapi.WireTurnEndData{
		Message: hostapi.WireAssistantMessage{Role: "assistant", StopReason: "end_turn"},
	}))
	second.pushEvent(wireEvent(sessionID, hostapi.EventTypeDone, 10, hostapi.WireDoneData{}))
	waitForOutput(t, out, "-TAIL")
	countOnce(t, out, "-TAIL")
	countOnce(t, out, "PARTIAL")
	countOnce(t, out, "  ⚙ grep → ok\n")
	if strings.Contains(out.String(), "⚙ tool") {
		t.Fatalf("a reconstructed tool lost its name: %q", out.String())
	}
	exitAttach(t, pw, done, exited, out, errOut)
	for _, m := range h.methodsSeen() {
		if m == hostapi.MethodSessionPrompt {
			t.Fatalf("resync sent a prompt: %v", h.methodsSeen())
		}
	}
	if strings.Contains(errOut.String(), "pigo attach:") {
		t.Fatalf("a healthy resync reported an error: %q", errOut.String())
	}
}

// TestAttachResyncRebuildsWhenTheEpochChanges pins §4.4's epoch rule: a reply
// carrying a different epoch means the host restarted the sequence, so the
// client must discard its cursor and rebuild from history instead of trusting
// the replay of a stream that no longer exists.
func TestAttachResyncRebuildsWhenTheEpochChanges(t *testing.T) {
	h, dir := startScriptedHost(t)
	const sessionID = "s-resync-epoch"
	var mu sync.Mutex
	var conns []*scriptedConn

	seen := recordResumes(h, func(c *scriptedConn, f scriptedFrame, n int, p resumeParams) {
		mu.Lock()
		conns = append(conns, c)
		mu.Unlock()
		switch n {
		case 1:
			rr := resumeResult(sessionID, t.TempDir(), "e-old", false, userHistory("prompt"), nil)
			rr.ReplayTo = 3
			c.respond(f, rr)
		case 2:
			// The incremental resume answers with a new epoch: the replay belongs
			// to a stream this client never saw.
			rr := resumeResult(sessionID, t.TempDir(), "e-new", false, nil, nil)
			rr.History = nil
			rr.HistoryComplete = nil
			rr.HistoryNextOffset = nil
			rr.HistorySnapshotID = ""
			rr.ReplayFrom = 1
			rr.ReplayTo = 2
			rr.Replay = []hostapi.WireEvent{
				wireEvent(sessionID, hostapi.EventTypeTextDelta, 1, hostapi.WireTextDeltaData{Delta: "STALE-REPLAY"}),
			}
			c.respond(f, rr)
		default:
			rr := resumeResult(sessionID, t.TempDir(), "e-new", false, userHistory("prompt"), nil)
			rr.ReplayFrom = 1
			rr.ReplayTo = 1
			c.respond(f, rr)
		}
	})

	out, errOut := &syncBuffer{}, &syncBuffer{}
	_, pw, done, exited := startReconstructAttach(t, dir, sessionID, out, errOut)
	countOnce(t, out, "> prompt")

	first := waitConn(t, &mu, &conns, 1)
	first.pushEvent(wireEvent(sessionID, hostapi.EventTypeResyncRequired, 0, hostapi.WireResyncRequiredData{
		SessionID: sessionID, LastSeq: 3, Reason: hostapi.ResyncEpochMismatch,
	}))
	waitUntil(t, 15*time.Second, func() bool { return seen.count() >= 3 },
		"the loop never rebuilt after the epoch changed")

	resumes := seen.snapshot()
	if resumes[1].AfterSeq == nil || *resumes[1].AfterSeq != 3 {
		t.Fatalf("first resume afterSeq = %v, want 3", resumes[1].AfterSeq)
	}
	if resumes[2].AfterSeq == nil || *resumes[2].AfterSeq != 0 {
		t.Fatalf("rebuild resume afterSeq = %v, want 0", resumes[2].AfterSeq)
	}
	if resumes[2].IncludeHistory == nil || !*resumes[2].IncludeHistory {
		t.Fatalf("rebuild resume includeHistory = %v, want true", resumes[2].IncludeHistory)
	}
	// The replay of the dead stream was discarded; the history was rendered.
	if strings.Contains(out.String(), "STALE-REPLAY") {
		t.Fatalf("the replay of a discarded epoch was applied: %q", out.String())
	}
	waitForOutput(t, out, "> prompt")
	exitAttach(t, pw, done, exited, out, errOut)
}

// waitConn blocks until the scripted host has seen n client connections and
// returns the newest, so a test can push events on the connection that resumed
// the session.
func waitConn(t *testing.T, mu *sync.Mutex, conns *[]*scriptedConn, n int) *scriptedConn {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		mu.Lock()
		if len(*conns) >= n {
			c := (*conns)[n-1]
			mu.Unlock()
			return c
		}
		mu.Unlock()
		if time.Now().After(deadline) {
			t.Fatalf("the attacher never sent resume #%d", n)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// localOverflowEvents is how many deltas the local-overflow test pushes. It has
// to exceed the client's bounded event queue (hostclient's local limit), so the
// queue evicts under the stalled renderer and raises the overflow notice that
// makes attach resync (§7.1).
const localOverflowEvents = 4400

// TestAttachResyncRepairsALocalQueueOverflowMidTurn covers the other half of
// §7.1: the *local* event queue overflowed, so the ordered stream on this side
// can no longer be trusted and the session must be re-read rather than patched.
// The renderer is stalled while a turn streams past it, which is what a slow
// consumer looks like from the client's point of view, so the queue evicts the
// oldest deltas and raises the overflow notice; attach must resync, restore the
// missing text from the host's partial, and carry on — never resending the
// prompt.
//
// What this test pins is exact-once (§1.2 不丢不重): the overflow notice
// suspends live rendering before any surviving event is delivered, the replay
// fills the gap, and the partial (the whole accumulated text) adds only what is
// still missing. Every chunk appears once, in order, and the whole reply is
// contiguous — never "…c0.c305…c4399.c0.c1…c4399.".
func TestAttachResyncRepairsALocalQueueOverflowMidTurn(t *testing.T) {
	h, dir := startScriptedHost(t)
	const sessionID = "s-local-overflow"
	// Unique chunks, so the repair cannot be confused with the text the live
	// stream already managed to print.
	var want strings.Builder
	deltas := make([]hostapi.WireEvent, 0, localOverflowEvents)
	for i := 0; i < localOverflowEvents; i++ {
		chunk := fmt.Sprintf("c%d.", i)
		want.WriteString(chunk)
		deltas = append(deltas, wireEvent(sessionID, hostapi.EventTypeTextDelta, uint64(i+2), hostapi.WireTextDeltaData{Delta: chunk}))
	}
	fullText := want.String()
	lastSeq := uint64(localOverflowEvents + 1)

	var mu sync.Mutex
	var conns []*scriptedConn
	seen := recordResumes(h, func(c *scriptedConn, f scriptedFrame, n int, p resumeParams) {
		mu.Lock()
		conns = append(conns, c)
		mu.Unlock()
		if n == 1 {
			rr := resumeResult(sessionID, t.TempDir(), "e-1", false, userHistory("prompt"), nil)
			c.respond(f, rr)
			return
		}
		// The repair: whatever the cursor still asks for replays, and the partial
		// carries the unfinished turn's whole accumulated text.
		rr := resumeResult(sessionID, t.TempDir(), "e-1", false, nil, &hostapi.WirePartial{
			RunID: "r-1", UserPrompt: "prompt", Text: fullText,
		})
		rr.History = nil
		rr.HistoryComplete = nil
		rr.HistoryNextOffset = nil
		rr.HistorySnapshotID = ""
		from := uint64(1)
		if p.AfterSeq != nil {
			from = *p.AfterSeq + 1
		}
		rr.ReplayFrom = from
		rr.ReplayTo = lastSeq
		replay := make([]hostapi.WireEvent, 0, lastSeq)
		if from <= 1 {
			replay = append(replay, wireEvent(sessionID, hostapi.EventTypeRunStarted, 1, hostapi.WireRunStartedData{RunID: "r-1", Prompt: "prompt"}))
		}
		for i, ev := range deltas {
			if uint64(i+2) >= from {
				replay = append(replay, ev)
			}
		}
		rr.Replay = replay
		c.respond(f, rr)
	})
	h.on(hostapi.MethodSessionPrompt, func(c *scriptedConn, f scriptedFrame) {
		c.respond(f, hostapi.WireSubmitResult{State: hostapi.SubmitStateStarted, RunID: "r-2"})
		c.pushEvent(wireEvent(sessionID, hostapi.EventTypeRunStarted, lastSeq+1, hostapi.WireRunStartedData{RunID: "r-2", Prompt: "after"}))
		c.pushEvent(wireEvent(sessionID, hostapi.EventTypeTextDelta, lastSeq+2, hostapi.WireTextDeltaData{Delta: "AFTER-REPAIR"}))
		c.pushEvent(wireEvent(sessionID, hostapi.EventTypeTurnEnd, lastSeq+3, hostapi.WireTurnEndData{
			Message: hostapi.WireAssistantMessage{Role: "assistant", StopReason: "end_turn"},
		}))
		c.pushEvent(wireEvent(sessionID, hostapi.EventTypeDone, lastSeq+4, hostapi.WireDoneData{}))
	})

	out, errOut := &syncBuffer{}, &syncBuffer{}
	a, pw, done, exited := startReconstructAttach(t, dir, sessionID, out, errOut)
	countOnce(t, out, "> prompt")
	first := waitConn(t, &mu, &conns, 1)

	// Stall the renderer (a slow consumer: the attacher's lock is what the
	// dispatcher's callback takes) and stream a whole turn past it. The queue
	// evicts the oldest deltas and raises the overflow notice as soon as the
	// renderer is released again.
	a.mu.Lock()
	first.pushEvent(wireEvent(sessionID, hostapi.EventTypeRunStarted, 1, hostapi.WireRunStartedData{RunID: "r-1", Prompt: "prompt"}))
	for _, ev := range deltas {
		first.pushEvent(ev)
	}
	// The socket is local and the client's reader enqueues without blocking, so
	// every event is in the bounded queue by the time this hold ends.
	time.Sleep(250 * time.Millisecond)
	a.mu.Unlock()

	// The overflow notice wakes the loop, which resyncs and restores the text the
	// queue dropped from the host's partial.
	waitUntil(t, 30*time.Second, func() bool { return seen.count() >= 2 },
		"the loop never resynced after the local event queue overflowed")
	waitForOutputOf(t, out, fullText, 30*time.Second)

	// The complete reply is on the transcript exactly once and in order: the
	// surviving deltas stayed buffered behind the overflow suspension and were
	// floor-filtered away once the replay applied them.
	text := out.String()
	if n := strings.Count(text, fullText); n != 1 {
		t.Fatalf("the repaired reply appears %d times, want exactly 1; transcript=%q", n, text)
	}
	// No chunk is duplicated anywhere on the transcript. The pre-fix fallback
	// re-printed the whole partial after a surviving fragment, so the reply read
	// "c0.c305…c4399.c0.c1…c4399." and this loop caught it.
	for i := 0; i < localOverflowEvents; i++ {
		chunk := fmt.Sprintf("c%d.", i)
		if n := strings.Count(text, chunk); n != 1 {
			t.Fatalf("chunk %q appears %d times, want exactly 1; transcript=%q", chunk, n, text)
		}
	}

	// The session is still driveable and no prompt was ever resent.
	if _, err := io.WriteString(pw, "after\n"); err != nil {
		t.Fatalf("write stdin: %v", err)
	}
	waitForOutput(t, out, "AFTER-REPAIR")
	exitAttach(t, pw, done, exited, out, errOut)
	prompts := 0
	for _, m := range h.methodsSeen() {
		if m == hostapi.MethodSessionPrompt {
			prompts++
		}
	}
	if prompts != 1 {
		t.Fatalf("session.prompt calls = %d, want 1 (the resync must never resend one)", prompts)
	}
	if !strings.Contains(errOut.String(), "overflowed") {
		t.Fatalf("the local overflow was never reported: %q", errOut.String())
	}
	if strings.Contains(errOut.String(), "pigo attach: resync ") {
		t.Fatalf("the repair failed: %q", errOut.String())
	}
}
