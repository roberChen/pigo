package tui

// This file implements the env-gated in-process soak for the remote TUI path
// (`pigo attach --tui`): one real host from the shared fixture (hostserver
// transports, hostmanager state machine and hosthttp), real hostclient
// connections over the local socket AND HTTP + SSE, the real internal/hostremote
// agenthost.Host adapter, and the TUI Model driven through updateModel plus a
// Bubble Tea command pump. Every cycle opens a fresh connection and session on
// that one host, runs a scripted prompt flow through the full remote stack —
// host frames, ask.request and permission.request reverse requests routed back
// to the operator panels, resizes, a held turn interrupted through the keyboard
// and an occasional /new — and closes the adapter and client again.
//
// It complements the local soaks (TestSoak_HostLifecycle, TestSoak_TUIEventLoop)
// and the remote single-shot tests: those pin one flow each, this one keeps the
// remote transport, the adapter's sequencing/lease/reverse-request plumbing and
// the TUI's bridge under -race while frames, reverse requests and terminal
// resizes interleave.
//
// Everything is hermetic: the host listens on a private temp state directory
// and loopback HTTP port, PIGO_HOME points at a temp trust/session store so the
// shared cwd is untrusted (which is what makes the permission panel open on
// both transports), the provider is the fixture's scripted turn list and the
// only network traffic is loopback.
//
// It is skipped unless PIGO_SOAK=1. PIGO_SOAK_DURATION bounds the run (Go
// duration, default 30s) and PIGO_SOAK_SEED seeds the variant/action RNG
// (default 1). The first cycles walk every variant in a fixed order and the rng
// picks the rest, so the same seed replays the same opening; the action stream
// of later cycles is data-dependent and the run is wall-clock bounded, so a
// failure is reproduced by re-running the same seed with a longer duration.

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/agenttool"
	"github.com/roberChen/pigo/internal/hostclient"
	"github.com/roberChen/pigo/internal/hostremote"
)

const (
	// remoteSoakFixtureFile is the file the read cycle reads from the shared
	// cwd; remoteSoakFixtureText is the marker the tool result must carry.
	remoteSoakFixtureFile = "soak-fixture.txt"
	remoteSoakFixtureText = "remote soak fixture line"
	// remoteSoakQuestionText is the question the question tool asks; the answer
	// is either one of remoteSoakQuestionOptions (picked with its number key) or
	// remoteSoakFreeAnswer (typed into the composer).
	remoteSoakQuestionText = "Which soak option?"
	// A space key toggles the highlighted option while the panel shows one, so
	// the free-text answer is space-free and digit-free (a digit picks an option).
	remoteSoakFreeAnswer   = "freeform-answer"
	remoteSoakAnswerPrefix = "The user answered: "
	remoteSoakCloseTimeout = 20 * time.Second
	remoteSoakOpenTimeout  = 30 * time.Second
)

// remoteSoakQuestionOptions are the menu options the scripted question tool
// offers. The numbers 1..n pick them in the ask panel.
var remoteSoakQuestionOptions = []string{"alpha", "beta"}

// remoteSoakVariant is the prompt flow one cycle runs. The provider script and
// the prompts are derived from the same variant so they always line up.
type remoteSoakVariant int

const (
	// remoteSoakRead runs a read-only tool call: no reverse request, just a
	// tool round trip through the host.
	remoteSoakRead remoteSoakVariant = iota
	// remoteSoakQuestion calls the real question tool, whose ask.request must
	// reach the ask panel and whose answer must return to the blocked tool.
	remoteSoakQuestion
	// remoteSoakWrite calls the write tool in the untrusted cwd, whose
	// permission.request must reach the permission panel; the operator allows
	// or denies it.
	remoteSoakWrite
	// remoteSoakHold streams a held turn that the operator interrupts through
	// the keyboard (Esc) before it can finish.
	remoteSoakHold
	remoteSoakVariantCount
)

// prompt is the operator prompt for this variant.
func (v remoteSoakVariant) prompt() string {
	switch v {
	case remoteSoakRead:
		return "read the soak fixture"
	case remoteSoakQuestion:
		return "ask the soak question"
	case remoteSoakWrite:
		return "write the soak file"
	default:
		return "stream a held soak turn"
	}
}

// writePath names this phase's write target so an allowed and a denied phase
// (or the same phase on a new session) never share a file.
func writePathFor(seq, phase int) string {
	return fmt.Sprintf("soak-write-%d-%d.txt", seq, phase)
}

func writeContentFor(seq, phase int) string {
	return fmt.Sprintf("soak write %d/%d", seq, phase)
}

// turns is the scripted provider turn list for one phase of this variant.
func (v remoteSoakVariant) turns(hold <-chan struct{}, seq, phase int) []tuiTurn {
	switch v {
	case remoteSoakRead:
		return []tuiTurn{
			tuiToolTurn("read-1", "read", map[string]any{
				"path":        remoteSoakFixtureFile,
				"description": "read the soak fixture",
			}),
			tuiTextTurn("read ", "the fixture"),
		}
	case remoteSoakQuestion:
		return []tuiTurn{
			tuiToolTurn("q1", "question", map[string]any{
				"questions": []map[string]any{{
					"question": remoteSoakQuestionText,
					"options":  remoteSoakQuestionOptions,
				}},
			}),
			tuiTextTurn("answered ", "the question"),
		}
	case remoteSoakWrite:
		return []tuiTurn{
			tuiToolTurn("w1", "write", map[string]any{
				"path":        writePathFor(seq, phase),
				"content":     writeContentFor(seq, phase),
				"description": "write the soak file",
			}),
			tuiTextTurn("wrote ", "the soak file"),
		}
	default:
		return []tuiTurn{{
			chunks: []string{"slow ", fmt.Sprintf("held turn %d", phase)},
			hold:   hold,
		}}
	}
}

// remoteSoakCounters are the cycle's observable totals. They are summed across
// cycles into the marker line the CI workflow greps for.
type remoteSoakCounters struct {
	msgs, prompts, toolCalls, askAnswers, permissionAnswers int
	interrupts, resizes, closes                             int
	oscChecks, oscResumes, oscBlocked                       int
}

// remoteSoakScript publishes the turn script for the session the host is about
// to build. Each cycle (and its optional /new phase) publishes the script its
// prompts align with before the session is created; every session gets a fresh
// scripted provider replaying a copy from turn 0.
type remoteSoakScript struct {
	mu    sync.Mutex
	turns []tuiTurn
}

func (s *remoteSoakScript) set(turns []tuiTurn) {
	s.mu.Lock()
	s.turns = append([]tuiTurn(nil), turns...)
	s.mu.Unlock()
}

func (s *remoteSoakScript) newProvider() *tuiScriptProvider {
	s.mu.Lock()
	turns := append([]tuiTurn(nil), s.turns...)
	s.mu.Unlock()
	return &tuiScriptProvider{turns: turns}
}

// TestSoak_TUIRemote cycles fresh client+session pairs on one real host through
// the socket and HTTP transports until PIGO_SOAK_DURATION elapses, driving the
// TUI model, its operator panels and a Bubble Tea command pump over the real
// remote stack.
func TestSoak_TUIRemote(t *testing.T) {
	duration, seed := soakTuiGate(t)
	home := t.TempDir()
	t.Setenv("PIGO_HOME", home)
	cwd := t.TempDir()
	if err := os.WriteFile(filepath.Join(cwd, remoteSoakFixtureFile), []byte(remoteSoakFixtureText+"\n"), 0o644); err != nil {
		t.Fatalf("write the soak fixture file: %v", err)
	}

	scripts := &remoteSoakScript{}
	factory := &tuiHostFactory{
		newProvider: func() *tuiScriptProvider { return scripts.newProvider() },
		tools: func(dir string) []agentcore.AgentTool {
			// All three tools are offered to every session; the scripted call
			// decides which one runs. Approve stays false (the manager never
			// grants it to an HTTP session and the cwd is untrusted), so the
			// write cycle crosses the permission gate on both transports.
			return []agentcore.AgentTool{
				&agenttool.ReadTool{Root: dir},
				&agenttool.WriteTool{Root: dir},
				&agenttool.QuestionTool{},
			}
		},
	}
	// One real host with both transports for the whole soak. startTUIHost
	// registers a t.Cleanup per call, so starting a host per cycle would pile
	// up cleanups (and hosts) for the duration of the soak.
	//
	// This fixture host outlives every cycle, so the sessions a cycle leaves
	// behind (notably each /new's outgoing session, detached with reason
	// "switched" and kept ownerless for hostapi.DefaultSessionIdleTTLMs = 5m)
	// stay until the host's idle sweep or Close at test end. Within the CI-capped
	// 2-minute run that is a bounded handful, not a leak; a long local run holds
	// one ownerless session per /new for up to the TTL, which is the host's
	// documented retention, not this soak retaining state of its own.
	fixture := startTUIHost(t, factory, cwd, home, true)

	rng := rand.New(rand.NewSource(seed))
	deadline := time.Now().Add(duration)
	var cycles int
	var total remoteSoakCounters
	for time.Now().Before(deadline) {
		// Alternate the transports so a short soak still covers both wires; the
		// first cycles also walk every variant once in a fixed order.
		transport := tuiSocketTransport
		if cycles%2 == 1 {
			transport = tuiHTTPTransport
		}
		var variant remoteSoakVariant
		if cycles < int(remoteSoakVariantCount) {
			variant = remoteSoakVariant(cycles)
		} else {
			variant = remoteSoakVariant(rng.Intn(int(remoteSoakVariantCount)))
		}
		ctr := runRemoteSoakCycle(t, rng, fixture, factory, scripts, cwd, transport, variant, cycles)
		cycles++
		total.msgs += ctr.msgs
		total.prompts += ctr.prompts
		total.toolCalls += ctr.toolCalls
		total.askAnswers += ctr.askAnswers
		total.permissionAnswers += ctr.permissionAnswers
		total.interrupts += ctr.interrupts
		total.resizes += ctr.resizes
		total.closes += ctr.closes
		total.oscChecks += ctr.oscChecks
		total.oscResumes += ctr.oscResumes
		total.oscBlocked += ctr.oscBlocked
	}
	t.Logf("tui remote soak: cycles=%d msgs=%d seed=%d prompts=%d toolCalls=%d askAnswers=%d permissionAnswers=%d interrupts=%d resizes=%d closes=%d oscChecks=%d oscResumes=%d oscBlocked=%d",
		cycles, total.msgs, seed, total.prompts, total.toolCalls, total.askAnswers, total.permissionAnswers,
		total.interrupts, total.resizes, total.closes, total.oscChecks, total.oscResumes, total.oscBlocked)
	if cycles == 0 || total.msgs == 0 {
		t.Fatal("tui remote soak processed no cycles/frames")
	}
	// Every cycle must have torn its connection down cleanly; a close that
	// failed or an event stream that stayed open failed inside the cycle.
	if total.closes != cycles {
		t.Fatalf("tui remote soak closed %d of %d cycles", total.closes, cycles)
	}
}

// remoteSoakCycle owns one fresh connection, adapter, model and command pump.
type remoteSoakCycle struct {
	t         *testing.T
	rng       *rand.Rand
	seq       int
	phase     int
	variant   remoteSoakVariant
	transport tuiTransport
	cwd       string

	m        Model
	h        *hostremote.Host
	client   *hostclient.Client
	channels *OperatorChannels
	pump     *tuiSoakPump
	factory  *tuiHostFactory
	prov     *tuiScriptProvider
	ctr      *remoteSoakCounters

	// releaseHold closes the scripted provider's hold channel once, so a held
	// turn can never outlive its cycle.
	releaseHold func()

	// Per-cycle observations driving the loop and its assertions.
	doneCount      int
	lastDoneErr    error
	sawDelta       bool
	interrupted    bool
	msgs           int
	toolNames      []string
	lastAskDisplay string
	lastPermAllow  bool
}

// runRemoteSoakCycle opens one fresh client and session on fixture, runs the
// variant's prompt flow (once, or twice across a /new), then tears everything
// down and returns the cycle's counters.
func runRemoteSoakCycle(t *testing.T, rng *rand.Rand, fixture *tuiHostFixture, factory *tuiHostFactory, scripts *remoteSoakScript, cwd string, transport tuiTransport, variant remoteSoakVariant, seq int) remoteSoakCounters {
	t.Helper()
	ctr := remoteSoakCounters{}
	hold := make(chan struct{})
	var holdOnce sync.Once
	releaseHold := func() { holdOnce.Do(func() { close(hold) }) }
	defer releaseHold()

	scripts.set(variant.turns(hold, seq, 1))
	channels := NewOperatorChannels()
	// dial (not connect) so no t.Cleanup is retained per cycle; the cycle closes
	// the client itself below.
	client := fixture.dial(t, transport)
	openCtx, cancelOpen := context.WithTimeout(context.Background(), remoteSoakOpenTimeout)
	h, err := hostremote.Open(openCtx, hostremote.Options{
		Client:   client,
		Cwd:      cwd,
		Prompter: channels.Prompter(),
		Approver: channels.Approver(),
	})
	cancelOpen()
	if err != nil {
		_ = client.Close()
		t.Fatalf("tui remote soak: hostremote.Open (%s) on cycle %d: %v", transport, seq, err)
	}

	c := &remoteSoakCycle{
		t: t, rng: rng, seq: seq, variant: variant, transport: transport, cwd: cwd,
		// One shared non-existent git-probe path: newRemoteTUIModel would call
		// t.TempDir + t.Cleanup per cycle and pile up for the whole run.
		m: newRemoteTUIModelAt(t, h, channels, filepath.Join(cwd, "no-such-repo")),
		h: h, client: client, channels: channels,
		pump: newTUISoakPump(), factory: factory, prov: factory.provider(),
		ctr: &ctr, releaseHold: releaseHold,
	}
	c.pump.submit(c.m.Init())
	c.checkInvariants("after init")
	c.checkView("after init")

	c.runPhase(1)
	// Occasional /new between runs: a new session (fresh provider, fresh lease
	// slot) on the same adapter, then the same variant again. Cycle 2 (the write
	// variant) always does it so a short soak still walks the session switch.
	if variant != remoteSoakHold && (seq == 2 || rng.Intn(50) == 0) {
		scripts.set(variant.turns(hold, seq, 2))
		c.newSession()
		c.runPhase(2)
	}

	// Stop the scripted hold so a provider turn can never outlive the cycle. No
	// run is in flight here: every phase waited for its Done (the held variant
	// interrupts and waits too), so Close finalizes an idle session.
	releaseHold()
	if c.m.running {
		// Defensive: a phase that ended without a clean Done must not make Close
		// wait out the host's close grace with a live run.
		c.m.cancelRun()
	}

	closeCtx, cancelClose := context.WithTimeout(context.Background(), remoteSoakCloseTimeout)
	closeStart := time.Now()
	closeErr := h.Close(closeCtx)
	cancelClose()
	if closeErr != nil {
		t.Fatalf("tui remote soak: hostremote.Close on cycle %d (%s): %v", seq, transport, closeErr)
	}
	if elapsed := time.Since(closeStart); elapsed >= remoteSoakCloseTimeout {
		t.Fatalf("tui remote soak: Close took %s on cycle %d, want it bounded by %s", elapsed, seq, remoteSoakCloseTimeout)
	}
	c.waitEventsClosed()
	// h.Close owns and closes the client; calling Close again is idempotent and
	// asserts the adapter really released the connection.
	if err := client.Close(); err != nil {
		t.Fatalf("tui remote soak: client.Close on cycle %d: %v", seq, err)
	}
	select {
	case <-client.Done():
	default:
		t.Fatalf("tui remote soak: the client connection is still open after Close (cycle %d)", seq)
	}

	// Every phase ended with its own Done, so the model holds no run and no
	// panel; the event reader and the ask reader are still parked, and teardown
	// releases both before the pump is closed.
	if c.m.running {
		t.Fatalf("tui remote soak: the model is still running at cycle end (cycle %d)", seq)
	}
	if c.m.ask != nil || c.m.permission != nil {
		t.Fatalf("tui remote soak: an operator panel outlived the cycle (ask=%v permission=%v, cycle %d)",
			c.m.ask != nil, c.m.permission != nil, seq)
	}
	// Attach never injects ResumeExecutable, so OSC 7577 must stay nil even
	// after persisted turns, while quitting must still clear it and report done.
	c.m.quitting = true
	v := c.checkOSCView("quitting")
	if v.ProgramStatus == nil || v.ProgramStatus.State != tea.ProgramStateDone {
		c.ctr.oscChecks++
		t.Fatalf("tui remote soak: quitting View().ProgramStatus = %+v, want state=done", v.ProgramStatus)
	}
	if v.ProgramResume != nil {
		c.ctr.oscChecks++
		t.Fatalf("tui remote soak: quitting View().ProgramResume = %+v, want nil", v.ProgramResume)
	}
	c.releaseAskReader()
	c.pump.close(t)
	ctr.closes++
	return ctr
}

// runPhase submits the variant's prompt and pumps the model until the run ends.
func (c *remoteSoakCycle) runPhase(phase int) {
	c.t.Helper()
	c.phase = phase
	c.sawDelta = false
	c.lastDoneErr = nil
	c.lastAskDisplay = ""
	c.lastPermAllow = false
	toolsFrom := len(c.toolNames)
	askBefore := c.ctr.askAnswers
	permBefore := c.ctr.permissionAnswers
	startDone := c.doneCount

	c.m = submitPrompt(c.t, c.m, c.variant.prompt())
	c.ctr.prompts++
	c.pumpUntilDone(startDone, c.variant.prompt())

	// The run ended; the model must be idle and hold no modal panel.
	if c.variant != remoteSoakHold && c.lastDoneErr != nil {
		c.t.Fatalf("tui remote soak: run %q (cycle %d phase %d) ended with an error Done: %v",
			c.variant.prompt(), c.seq, phase, c.lastDoneErr)
	}
	if c.m.running {
		c.t.Fatalf("tui remote soak: the model is still running after Done (cycle %d phase %d)", c.seq, phase)
	}
	if c.m.ask != nil || c.m.permission != nil {
		c.t.Fatalf("tui remote soak: a panel outlived the run (cycle %d phase %d ask=%v permission=%v)",
			c.seq, phase, c.m.ask != nil, c.m.permission != nil)
	}
	c.checkInvariants(fmt.Sprintf("after run phase %d", phase))
	c.checkView(fmt.Sprintf("after run phase %d", phase))
	c.assertPhase(phase, toolsFrom, askBefore, permBefore)
}

// pumpUntilDone drains the command pump into the model until the Done frame
// after startDone arrives, answering panels, interrupting a held turn and
// interleaving randomized safe actions between frames.
func (c *remoteSoakCycle) pumpUntilDone(startDone int, prompt string) {
	c.t.Helper()
	deadline := time.After(tuiRemotePromptTimeout)
	for c.doneCount == startDone {
		select {
		case msg := <-c.pump.msgs:
			if msg == nil {
				continue
			}
			c.step(msg)
		case <-deadline:
			c.t.Fatalf("tui remote soak: run %q did not reach Done within %s (cycle %d msgs=%d done=%d running=%v ask=%v permission=%v)",
				prompt, tuiRemotePromptTimeout, c.seq, c.msgs, c.doneCount, c.m.running, c.m.ask != nil, c.m.permission != nil)
		}
	}
}

// step folds one pumped message into the model, answers any operator panel it
// opened and injects a randomized safe action between frames.
func (c *remoteSoakCycle) step(msg tea.Msg) {
	c.t.Helper()
	c.msgs++
	c.ctr.msgs++
	c.applyMsg(msg)
	c.checkOSC("after frame")
	if c.m.ask != nil || c.m.permission != nil {
		c.checkOSCView("panel open")
	}
	if c.m.ask != nil {
		c.answerAsk()
	}
	if c.m.permission != nil {
		c.answerPermission()
	}
	// The held variant is interrupted from the keyboard once its first text has
	// streamed: the turn is parked before its done event, so the Esc key is the
	// operator's real interrupt path.
	if c.variant == remoteSoakHold && c.sawDelta && !c.interrupted {
		c.interrupted = true
		if c.m.ask != nil || c.m.permission != nil {
			c.t.Fatal("tui remote soak: a panel was open when the held turn was interrupted")
		}
		if !c.m.running {
			c.t.Fatal("tui remote soak: the held turn was not running when it was interrupted")
		}
		c.ctr.interrupts++
		c.pressKey(tea.KeyPressMsg{Code: tea.KeyEscape})
		c.checkInvariants("after interrupt")
	}
	if c.rng.Intn(10) == 0 {
		c.randomAction()
	}
	if c.msgs%23 == 0 {
		c.checkInvariants("periodic")
		c.checkView("periodic")
	}
}

// applyMsg feeds one message into Update and submits whatever command it
// returned to the pump, recording the frame-level facts the soak asserts on.
func (c *remoteSoakCycle) applyMsg(msg tea.Msg) {
	c.t.Helper()
	next, cmd := updateModel(c.t, c.m, msg)
	c.m = next
	c.pump.submit(cmd)
	switch m := msg.(type) {
	case hostEventMsg:
		switch ev := m.ev.(type) {
		case agenthost.Done:
			c.doneCount++
			c.lastDoneErr = ev.Err
		case agenthost.TextDelta:
			c.sawDelta = true
		case agenthost.ToolStart:
			c.ctr.toolCalls++
			c.toolNames = append(c.toolNames, ev.Name)
		}
	}
}

// pressKey feeds one key press through Update and the pump.
func (c *remoteSoakCycle) pressKey(k tea.KeyPressMsg) {
	c.t.Helper()
	c.applyMsg(k)
}

// typeKeys types text one printable key press per rune, the way a terminal
// delivers it.
func (c *remoteSoakCycle) typeKeys(text string) {
	c.t.Helper()
	for _, r := range text {
		c.pressKey(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
}

// answerAsk drives the ask panel to completion the way an operator does: pick a
// menu option with its number key or type a free-form answer, advance to the
// review screen and confirm it. The panel must paint the scripted question and
// close on the submit.
func (c *remoteSoakCycle) answerAsk() {
	c.t.Helper()
	q := c.m.ask.current()
	if q.Question != remoteSoakQuestionText {
		c.t.Fatalf("tui remote soak: ask panel question = %q, want %q", q.Question, remoteSoakQuestionText)
	}
	if panel := c.m.ask.view(c.m.theme, c.m.width, c.m.height); !hasText(panel, remoteSoakQuestionText) {
		c.t.Fatalf("tui remote soak: the ask panel does not paint the question:\n%s", panel)
	}
	c.ctr.askAnswers++
	if c.rng.Intn(2) == 0 {
		// Menu path: the number key picks the option, the composer stays empty.
		idx := c.rng.Intn(len(remoteSoakQuestionOptions))
		key := byte('1' + idx)
		c.lastAskDisplay = remoteSoakQuestionOptions[idx]
		c.pressKey(tea.KeyPressMsg{Code: rune(key), Text: string(key)})
	} else {
		// Free-text path: typed text beats the menu options.
		c.lastAskDisplay = remoteSoakFreeAnswer
		c.typeKeys(remoteSoakFreeAnswer)
	}
	c.pressKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	if c.m.ask == nil || c.m.ask.stage != askStageReviewing {
		c.t.Fatal("tui remote soak: Enter at the ask panel did not open the review screen")
	}
	c.pressKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	if c.m.ask != nil {
		c.t.Fatal("tui remote soak: the ask panel stayed open after the review was confirmed")
	}
}

// answerPermission drives the permission panel to completion: allow once (y),
// allow for the session (a), deny (n), or the fail-closed default highlight
// confirmed with plain Enter.
func (c *remoteSoakCycle) answerPermission() {
	c.t.Helper()
	req := c.m.permission.req
	if req.ToolName != "write" {
		c.t.Fatalf("tui remote soak: permission request for %q, want write", req.ToolName)
	}
	if panel := c.m.permission.view(c.m.theme, c.m.width, c.m.height); !hasText(panel, `allow tool "write"?`) {
		c.t.Fatalf("tui remote soak: the permission panel does not paint the request:\n%s", panel)
	}
	c.ctr.permissionAnswers++
	switch c.rng.Intn(4) {
	case 0:
		c.lastPermAllow = true
		c.pressKey(tea.KeyPressMsg{Code: 'y', Text: "y"})
	case 1:
		c.lastPermAllow = true
		c.pressKey(tea.KeyPressMsg{Code: 'a', Text: "a"})
	case 2:
		c.lastPermAllow = false
		c.pressKey(tea.KeyPressMsg{Code: 'n', Text: "n"})
	default:
		c.lastPermAllow = false
		// The highlight starts on Deny, so Enter alone must refuse.
		c.pressKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	}
	if c.m.permission != nil {
		c.t.Fatal("tui remote soak: the permission panel stayed open after the answer")
	}
}

// randomAction injects one safe operator action between frames: a resize with a
// full frame-fit repaint check, a paint check alone, or harmless transcript and
// card navigation.
func (c *remoteSoakCycle) randomAction() {
	c.t.Helper()
	switch c.rng.Intn(3) {
	case 0:
		c.ctr.resizes++
		c.applyMsg(tea.WindowSizeMsg{Width: 50 + c.rng.Intn(70), Height: 14 + c.rng.Intn(25)})
		c.checkInvariants("after resize")
		c.checkView("after resize")
	case 1:
		c.checkInvariants("after paint check")
		c.checkView("after paint check")
	default:
		keys := []tea.KeyPressMsg{
			{Code: tea.KeyPgUp},
			{Code: tea.KeyPgDown},
			{Code: tea.KeyUp, Mod: tea.ModAlt},
			{Code: tea.KeyDown, Mod: tea.ModAlt},
		}
		c.applyMsg(keys[c.rng.Intn(len(keys))])
	}
}

// newSession runs /new through the composer's real slash path: the model asks
// the host for a fresh session, swaps the screen to it and reports the new id.
func (c *remoteSoakCycle) newSession() {
	c.t.Helper()
	if c.m.running || c.m.ask != nil || c.m.permission != nil {
		c.t.Fatalf("tui remote soak: /new attempted while busy (running=%v ask=%v permission=%v)",
			c.m.running, c.m.ask != nil, c.m.permission != nil)
	}
	before := c.m.snapshot().Session.ID
	c.typeKeys("/new")
	c.pressKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	after := c.m.snapshot().Session.ID
	if after == "" || after == before {
		// Print the transcript (which carries a host error line when the switch
		// was refused) and the adapter's cached snapshot id, so a failure under
		// load names its cause instead of only the two equal ids.
		c.t.Fatalf("tui remote soak: /new did not switch sessions (before=%q after=%q snapshotModel=%q running=%v transcript:\n%s)",
			before, after, c.m.snapshot().Model.ID, c.m.running, transcriptText(c.m.transcript))
	}
	if !hasText(transcriptText(c.m.transcript), "new session "+after) {
		c.t.Fatalf("tui remote soak: the transcript does not report the new session %q:\n%s",
			after, transcriptText(c.m.transcript))
	}
	// The new session's host was built during the session.create RPC /new
	// waited for, so the factory's latest provider belongs to it.
	c.prov = c.factory.provider()
	c.checkInvariants("after /new")
	c.checkView("after /new")
}

// assertPhase checks the variant's host-side outcome for one phase: the
// scripted tool ran, the operator's answer reached the blocked call, the write
// landed or was refused, and the model's next request followed.
func (c *remoteSoakCycle) assertPhase(phase, toolsFrom, askBefore, permBefore int) {
	c.t.Helper()
	seen := c.toolNames[toolsFrom:]
	hasTool := func(name string) bool {
		for _, got := range seen {
			if got == name {
				return true
			}
		}
		return false
	}
	sawResult := func(substr string) bool {
		for _, text := range c.prov.toolResultTexts() {
			if strings.Contains(text, substr) {
				return true
			}
		}
		return false
	}
	fail := func(format string, args ...any) {
		c.t.Helper()
		c.t.Fatalf("tui remote soak %s cycle %d phase %d: %s (toolResults=%q)",
			c.transport, c.seq, phase, fmt.Sprintf(format, args...), c.prov.toolResultTexts())
	}

	switch c.variant {
	case remoteSoakRead:
		if !hasTool("read") {
			fail("no read tool call reached the host (tools seen %v)", seen)
		}
		if got := c.prov.requestCount(); got != 2 {
			fail("provider calls = %d, want 2 (tool turn + answer)", got)
		}
		if !sawResult(remoteSoakFixtureText) {
			fail("the model was not shown the fixture content %q", remoteSoakFixtureText)
		}
	case remoteSoakQuestion:
		if !hasTool("question") {
			fail("no question tool call reached the host (tools seen %v)", seen)
		}
		if got := c.ctr.askAnswers - askBefore; got != 1 {
			fail("ask panel answers = %d, want 1", got)
		}
		if got := c.prov.requestCount(); got != 2 {
			fail("provider calls = %d, want 2 (question turn + answer)", got)
		}
		if want := remoteSoakAnswerPrefix + c.lastAskDisplay; !sawResult(want) {
			fail("the operator's answer %q never reached the model as a tool result", want)
		}
	case remoteSoakWrite:
		if got := c.ctr.permissionAnswers - permBefore; got != 1 {
			fail("permission panel answers = %d, want 1", got)
		}
		if got := c.prov.requestCount(); got != 2 {
			fail("provider calls = %d, want 2 (write turn + answer)", got)
		}
		path := filepath.Join(c.cwd, writePathFor(c.seq, phase))
		got, err := os.ReadFile(path)
		if c.lastPermAllow {
			// An allowed call runs: its tool.start frame reaches the model and
			// the file lands on disk with the scripted content.
			if !hasTool("write") {
				fail("the allowed write never reported tool.start (tools seen %v)", seen)
			}
			if err != nil {
				fail("the allowed write did not create %s: %v", path, err)
			}
			if want := writeContentFor(c.seq, phase); string(got) != want {
				fail("%s = %q, want %q", path, got, want)
			}
		} else {
			// A refused call is blocked in the permission gate before tool.start;
			// only the refusal reaches the model and nothing is written.
			if !os.IsNotExist(err) {
				fail("a denied write left %s behind (read err = %v)", path, err)
			}
			if !sawResult("permission denied by the operator") {
				fail("the denied call's refusal did not reach the model")
			}
		}
	case remoteSoakHold:
		if !c.sawDelta {
			fail("the held turn never streamed text")
		}
		if c.ctr.interrupts == 0 {
			fail("the held turn was not interrupted")
		}
		if got := c.prov.requestCount(); got != 1 {
			fail("provider calls = %d, want 1 (the interrupted turn never reached a second request)", got)
		}
	}
}

// checkInvariants asserts the remote snapshot's own consistency and the
// front-end's local bookkeeping after one step, matching the local soak.
func (c *remoteSoakCycle) checkInvariants(what string) {
	c.t.Helper()
	soakTUIAssertSnapshotInvariants(c.t, c.h.Snapshot(), "tui remote soak "+what)
	if c.m.quitting {
		c.t.Fatalf("tui remote soak %s: model marked quitting unexpectedly", what)
	}
	if c.m.focusCall != "" {
		if _, ok := c.m.attachments[c.m.focusCall]; !ok {
			c.t.Fatalf("tui remote soak %s: focusCall = %q has no attachment (attachments=%d)", what, c.m.focusCall, len(c.m.attachments))
		}
	}
	for _, id := range c.m.attachOrder {
		if _, ok := c.m.attachments[id]; !ok {
			c.t.Fatalf("tui remote soak %s: attachOrder holds %q with no attachment", what, id)
		}
	}
	if c.m.attachOrder != nil && len(c.m.attachments) != len(c.m.attachOrder) {
		c.t.Fatalf("tui remote soak %s: attachments=%d attachOrder=%d disagree", what, len(c.m.attachments), len(c.m.attachOrder))
	}
	c.checkOSC(what)
}

// checkView paints the frame at the current size and asserts the shell occupies
// the terminal exactly: the painted rows equal the height, and whenever relayout
// reserved transcript rows the pre-clip assembly must fit without trimming
// (frameOverflow re-adds the rows each component renders).
func (c *remoteSoakCycle) checkView(what string) {
	c.t.Helper()
	v := c.checkOSCView(what)
	rows := strings.Split(stripANSI(v.Content), "\n")
	if frameReservesTranscript(&c.m) {
		if overflow := frameOverflow(&c.m); overflow > 0 {
			c.t.Fatalf("tui remote soak %s: assembly overflows the terminal by %d rows while relayout reserved %d transcript rows (w=%d h=%d running=%v compact=%v ask=%v permission=%v)",
				what, overflow, c.m.transcript.viewportHeight(), c.m.width, c.m.height, c.m.running, c.m.compacting.active, c.m.ask != nil, c.m.permission != nil)
		}
	}
	if c.m.width > 0 && c.m.height > 0 && len(rows) != c.m.height {
		c.t.Fatalf("tui remote soak %s: frame has %d rows, want %d (w=%d h=%d running=%v ask=%v permission=%v)",
			what, len(rows), c.m.height, c.m.width, c.m.height, c.m.running, c.m.ask != nil, c.m.permission != nil)
	}
}

// waitEventsClosed asserts the adapter's event channel closes promptly once
// Close returns (a blocked front-end reader must not leak past the cycle).
func (c *remoteSoakCycle) waitEventsClosed() {
	c.t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case _, ok := <-c.h.Events():
			if !ok {
				return
			}
		case <-deadline:
			c.t.Fatalf("tui remote soak: the host event channel did not close after Close (cycle %d)", c.seq)
		}
	}
}

// releaseAskReader unblocks the model's pending waitAsk command: the operator
// channels are process-lifetime channels production never closes, so a sentinel
// ask batch is offered to the single armed reader once the host and client are
// gone. Any stale reverse-request batch is drained first; the buffered sentinel
// is harmless when no reader is armed.
func (c *remoteSoakCycle) releaseAskReader() {
	for {
		select {
		case <-c.channels.ask:
		default:
			goto drained
		}
	}
drained:
	sentinel := agenthost.AskMsg{
		Req:   agentcore.AskRequest{Questions: []agentcore.AskQuestion{{Question: "soak teardown"}}},
		Reply: make(chan agentcore.AskResponse, 1),
	}
	for i := 0; i < 2; i++ {
		select {
		case c.channels.ask <- sentinel:
		default:
		}
	}
}
