// This file implements `pigo attach`: the line-based client that proves the
// host split is real. It speaks only internal/hostclient, so it never links the
// run assembly — the same property the TUI and a future web UI need.
//
//	pigo attach                  # new session in the current directory
//	pigo attach <session-id>     # resume a persisted conversation
//	pigo attach --list           # list the sessions this connection can see
//
// Inside the prompt, `/exit` or Ctrl-D detaches (the session keeps its history)
// and Ctrl-C cancels the running turn.
//
// Protocol v2 shape (spec-host-standard-interface §4.3, §4.4, §4.7, P5):
//
//   - `session.prompt` returns as soon as the host accepts the prompt
//     (started / queued / awaiting_reload). The turn's output arrives as
//     sequenced events and its outcome is the `done` event, so the loop waits
//     for the event stream instead of a blocking RPC.
//   - A permission confirmation is a server-initiated reverse request. Its
//     handler runs off the client's read loop and blocks until the loop — the
//     one goroutine that owns stdin — takes the operator's answer, so the
//     reader, other events and the RPC surface all keep running while a
//     question is on screen. Anything but an explicit yes/always is a denial.
//   - `ask.request` is registered explicitly and answers with a JSON-RPC error:
//     the line client has no interactive question UI, and a question tool must
//     get an error rather than a fabricated answer (fail-closed).
//   - Control notifications (`server.shutdown`, `resync.required`) arrive on
//     the control channel, never in the ordered event stream. `resync.required`
//     re-subscribes with `session.resume` and never resends a prompt; if the
//     resume (or a prompt) is answered with ERR_LEASE_EXPIRED (1018) — defense in
//     depth, since a socket connection's lease lives as long as its connection
//     (§5.1) — `hello` renews it first, because the retried call needs one.
//     `resync.required(reason=replaced)` is the client's own doing and is
//     ignored: it announces the subscription this client just replaced.
//   - A resumed session that is still running is observed read-only (the host
//     answers role "observer" for an ownerless running session). When its turn
//     settles (`done`) the client resumes again to adopt it — bounded by
//     attachResumeGrace, and reported when it cannot.
//   - `session.closed` is terminal for the line client: the host finalized the
//     session and removed it from its registry, so after the already-printed
//     "session closed: <reason>" line the loop exits cleanly (returning 0)
//     instead of prompting a session that no longer exists. An in-flight turn
//     settles first so its tail still prints, an observation is not adopted (no
//     futile "could not adopt"), and the session remains on disk for
//     `pigo attach <id>`. The manager never emits reason `replaced` today (it
//     answers a replaced *subscription* with `resync.required` instead), but a
//     host that did is handled defensively: one `session.resume` is attempted
//     before giving up, since the id would still be resumable.
//   - Reconstruction follows §4.4. A resume that carries history is a full
//     rebuild: the history page is authoritative, the partial describes the
//     unfinished turn, and no replay is applied on top of either. A resume
//     without history is incremental: its replay (seq > afterSeq) is applied
//     and the partial laid over the unfinished turn. Because the line client is
//     an append-only transcript, a reconstruction appends only what the
//     operator has not seen: the client keeps a cursor (epoch, lastSeq) and a
//     watermark into the host's history plus the unfinished turn's already-drawn
//     state, so a drop mid-turn shows the missing text exactly once. A local
//     event-queue overflow suspends live rendering (the stream is untrusted,
//     §7.1) until a reconstruction covers it, so a surviving fragment can never
//     reach the transcript ahead of the authoritative text that re-states it.
package hostcmd

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync"
	"time"

	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostclient"
)

// AttachOptions configures `pigo attach`.
type AttachOptions struct {
	// Dir is the host state directory; empty means hostpath.DefaultDir().
	Dir string
	// SessionID resumes a persisted session; empty starts a new one.
	SessionID string
	// Cwd roots a new session; empty means the host's own working directory.
	Cwd string
	// Model overrides the host's default model for a new session.
	Model string
	// List prints the visible sessions and exits.
	List bool
	// HTTPURL selects the HTTP transport (§7.3): empty uses the local socket or
	// pipe, "auto" reads the http block of the host's server.json, and anything
	// else is a base URL such as "http://127.0.0.1:5432".
	HTTPURL string
	// TokenFile is the HTTP bearer token file. Empty uses <Dir>/http.token, the
	// owner token a host started with --http generates.
	TokenFile string
}

// The two stop reasons this file has to tell apart, spelled out so its only
// pigo imports are hostapi and hostclient: the client must not drag the runtime
// into an attach binary. stopReasonEndTurn is agentcore.StopReasonEndTurn and
// stopReasonError is agentcore.StopReasonError.
const (
	stopReasonEndTurn = "end_turn"
	stopReasonError   = "error"
)

// RPC bounds for the line client. The host owns the work; these only keep a
// wedged connection from hanging the UI.
const (
	// attachCallTimeout bounds one control-plane RPC (resume, history, list).
	attachCallTimeout = 30 * time.Second
	// attachResumeGrace bounds how long adoptObserved keeps retrying a resume
	// while the host is still finalizing the previous owner's release.
	attachResumeGrace = 5 * time.Second
	// maxTranscriptPages bounds the history paging of one resume.
	maxTranscriptPages = 500
)

// Attach runs the line client against a running host until the user detaches.
func Attach(opts AttachOptions, in io.Reader, out, errOut io.Writer) int {
	c, err := hostclient.Connect(attachClientOptions(opts))
	if err != nil {
		fmt.Fprintf(errOut, "pigo attach: %v\n", err)
		return 1
	}
	defer c.Close()

	info := c.ServerInfo()
	fmt.Fprintf(out, "attached to pigo host pid %d (protocol v%d)\n", info.PID, info.Version)

	if opts.List {
		ctx, cancel := context.WithTimeout(context.Background(), attachCallTimeout)
		defer cancel()
		sessions, err := c.ListSessions(ctx, 0)
		if err != nil {
			fmt.Fprintf(errOut, "pigo attach: %v\n", err)
			return 1
		}
		if len(sessions) == 0 {
			fmt.Fprintln(out, "no sessions on this connection")
			return 0
		}
		for _, s := range sessions {
			fmt.Fprintf(out, "%s  %s  %s  %s\n", s.ID, s.UpdatedAt.Local().Format("2006-01-02 15:04"), s.Model, s.Preview)
		}
		return 0
	}

	a := newAttacher(c, out, errOut)
	return a.run(opts, in)
}

// attachClientOptions maps the CLI options onto a hostclient connection.
//
// The socket is the default transport. --http (or an explicit URL) switches to
// POST /v2/rpc + SSE; "auto" leaves Options.URL empty so the client reads the
// http block of the host's server.json itself (§5.2, §7.3).
func attachClientOptions(opts AttachOptions) hostclient.Options {
	co := hostclient.Options{Dir: opts.Dir, Client: "attach", TokenFile: opts.TokenFile}
	if url := strings.TrimSpace(opts.HTTPURL); url != "" {
		co.Transport = hostclient.TransportHTTP
		if !strings.EqualFold(url, "auto") {
			co.URL = url
		}
	}
	return co
}

// ClientOptions turns AttachOptions into the connection options the line client
// uses. It is exported for the `pigo attach --tui` entry, which opens the same
// connection and then hands the client to a remote host adapter instead of
// running the line protocol: one place decides what --dir, --http and
// --token-file mean, so both fronts of `pigo attach` reach the host the same
// way.
func ClientOptions(opts AttachOptions) hostclient.Options { return attachClientOptions(opts) }

// permissionAsk is one permission reverse request waiting for the operator's
// answer. The handler goroutine publishes it and waits on reply; the input loop
// (the only goroutine that reads stdin) answers it.
type permissionAsk struct {
	req   hostapi.WirePermissionRequest
	reply chan hostclient.PermissionResponse
	// resolved is set once the question left the screen (answered, timed out or
	// disconnected), so its on-screen accounting is decremented exactly once.
	// Guarded by attacher.mu.
	resolved bool
}

// turnResult is the outcome of one prompt turn: the submit reply that accepted
// it plus the stream evidence that settled it.
type turnResult struct {
	// submitErr is set when the prompt was never accepted (a transport failure
	// or a wire error such as ERR_BUSY / ERR_CLOSED).
	submitErr error
	// state is the submit reply's state: started, queued or awaiting_reload.
	state string
	// stopReason is the last assistant message's stop reason (turn.end).
	stopReason string
	// errorMessage is the assistant message's own failure text (turn.end). A
	// provider failure ends the run with stopReason "error" and the reason on the
	// message, not on the done event, so without it the only line the operator
	// sees is a bare "[error]".
	errorMessage string
	// doneErr is the run's own error from the done event (cancel is 1015, a
	// failed run 1019).
	doneErr *hostapi.WireError
	// saveWarning is a persistence failure reported by the done event.
	saveWarning *hostapi.WireError
	// closedReason is set when session.closed ended the turn instead of done.
	closedReason string
}

// turnState tracks one submitted prompt until both its submit reply and its
// settle event are known.
type turnState struct {
	sessionID string
	turnResult
	// submitted is set once the session.prompt reply arrived.
	submitted bool
	// settled is set once the done event (or session.closed) arrived.
	settled bool
	// sent reports whether the outcome was already handed to the loop.
	sent bool
	// runID is the run this turn is waiting on. A started reply names it; a
	// queued reply does not, so it is adopted from the session's next
	// run.started.
	runID string
	// baselineRunID is the run that was current when the prompt was accepted.
	// Its done belongs to an earlier turn, not this one: settling on it would
	// report a queued prompt that never ran as finished.
	baselineRunID string
}

// toolDraw records how far one tool call's card has been drawn, so a
// reconstruction (history + partial) never prints a line the operator already
// saw.
type toolDraw int

const (
	// toolDrawStarted means the call's start line is on the transcript; a call
	// that is still running owes its outcome line to the live stream.
	toolDrawStarted toolDraw = iota + 1
	// toolDrawEnded means the outcome line is on the transcript too.
	toolDrawEnded
)

// transcriptState is the append-only transcript's reconstruction bookkeeping
// (spec-host-standard-interface §4.4, §6.3). A terminal cannot erase, so a
// reconstruction must append exactly the missing suffix: this is what tells the
// renderer which part of the host's authoritative state the operator has
// already been shown.
type transcriptState struct {
	// historyRendered is how many messages of the host's history the transcript
	// already holds. A reconstruction prints history[historyRendered:]. The
	// count advances as commits are observed — a run start commits the user
	// message, a turn end commits the assistant message and its tool results —
	// and is re-anchored to the snapshot length by every history render.
	historyRendered int
	// runID is the unfinished run the fields below belong to.
	runID string
	// text is the assistant text already printed for the run's current
	// (uncommitted) message. The host's partial restarts it at every turn end,
	// and so does this.
	text string
	// thinking reports whether the working marker was already drawn for the
	// current message.
	thinking bool
	// promptShown reports whether the run's user line is on the transcript —
	// printed from history or added once by run id from the partial — so it is
	// never drawn twice (§4.4).
	promptShown bool
	// userCommitCounted reports whether the current run's user message has
	// already been counted into historyRendered. The host commits that message
	// right after run.started, and a reconstruction that had to add it from the
	// partial accounts for the same slot, so both must not count it.
	userCommitCounted bool
	// tools records how far each tool call of the unfinished turn was drawn.
	tools map[string]toolDraw
}

// startRun forgets the previous run's live state: a new run means a new
// partial, and stale text must never be matched against the new one. The caller
// records whether the run's user commit is already accounted for.
func (t *transcriptState) startRun(runID string) {
	t.runID = runID
	t.text = ""
	t.thinking = false
	t.promptShown = false
	t.userCommitCounted = false
	t.tools = nil
}

// commitSegment forgets the current message once the host committed it (a turn
// end): the next deltas belong to a new message, and the committed one is
// covered by the history watermark.
func (t *transcriptState) commitSegment() {
	t.text = ""
	t.thinking = false
	t.tools = nil
}

// attacher holds the renderer and turn state for one attached client.
type attacher struct {
	client *hostclient.Client
	out    io.Writer
	errOut io.Writer

	// mu guards every field below. Events arrive on the client's dispatcher
	// goroutine and permission questions on a handler goroutine while the loop
	// reads stdin, so all shared state goes through it.
	mu sync.Mutex
	// atLineStart tracks whether the last byte written was a newline, so a delta
	// is not glued to a prompt marker and tool lines start cleanly.
	atLineStart bool
	// sessionID is the session this client drives; permission requests for any
	// other session on the lease are denied.
	sessionID string
	// permQueue holds permission questions waiting for the loop to take them.
	permQueue []*permissionAsk
	// permOnScreen counts permission questions whose prompt is currently printed
	// and unanswered. While it is non-zero live events are buffered in
	// pendingPerm instead of being rendered, so a text.delta can never be
	// appended onto the question line (or print before the operator answered).
	permOnScreen int
	// pendingPerm holds sequenced events that arrived while a permission question
	// was on screen. They are flushed in arrival order when the last question is
	// answered (or times out/disconnects).
	pendingPerm []hostapi.WireEvent
	// permSig wakes the loop when a question is on screen.
	permSig chan struct{}
	// queued holds lines typed while a turn was running. They are the natural
	// answer to a permission question that arrives later (a user types ahead),
	// and otherwise get processed once the turn settles — never dropped.
	queued []string
	// turn is the in-flight prompt, or nil when idle.
	turn *turnState
	// runIDs is the latest run.started run id per session: done carries no run
	// id, so it is attributed to a turn through the current run.
	runIDs map[string]string
	// observed is set while this client only watches a running session it does
	// not own; the session is busy for input purposes until the turn settles and
	// the client adopts it.
	observed bool
	// observedSig wakes the loop when an observed turn settled.
	observedSig chan struct{}
	// resyncSig wakes the loop when the host dropped this connection's
	// subscription and the session must be re-resumed.
	resyncSig chan struct{}
	// shutDown is set by a server.shutdown control notification so the loop can
	// stop instead of prompting a host that is going away.
	shutDown bool
	// sessionClosedReason is the reason from the session.closed event that ended
	// this session, or "" while it is alive. session.closed is terminal (the
	// host finalized the session and dropped it from its registry), so the loop
	// exits after printing the reason instead of prompting a session that can
	// only answer "not found"; an observation is not adopted either.
	sessionClosedReason string
	// replacedResumeTried records the one defensive session.resume attempted for
	// a session.closed{reason=replaced}, so a host that keeps answering
	// replaced cannot spin the loop.
	replacedResumeTried bool
	// closedSig wakes the loop when session.closed ended the session, so an
	// idle loop parked at its prompt (or one waiting on an in-flight turn)
	// notices instead of waiting for input the host will refuse.
	closedSig chan struct{}
	// bootstrapped is set once the resume reply's history has been rendered.
	// Until then live events are buffered in pendingLive instead of printed, so
	// the history is never interleaved with (or overtaken by) new output. It is
	// also cleared whenever the ordered stream becomes untrusted (a local queue
	// overflow, §7.1) and restored only by a reconstruction that covers the
	// stream, so a surviving suffix can never be printed ahead of the
	// authoritative state that will re-state it.
	bootstrapped bool
	pendingLive  []hostapi.WireEvent
	// overflowGen counts local-queue overflow notices. A reconstruction resumes
	// live rendering only when no newer notice arrived while it was in flight:
	// an overflow raised after the request dropped events the host published
	// after the reply's snapshot (seq > replayTo), which that reconstruction
	// therefore does not cover.
	overflowGen uint64
	// epoch and lastSeq are this client's event cursor for the session (§4.4,
	// §6.3): the epoch the recorded position belongs to, and the highest Seq
	// already applied. An incremental resync asks for afterSeq=lastSeq; a reply
	// carrying a different epoch means the host restarted the sequence, so the
	// cursor is void and the transcript is rebuilt.
	epoch   string
	lastSeq uint64
	// tr is the reconstruction bookkeeping: how much of the host's history and
	// of the unfinished turn the append-only transcript already holds.
	tr transcriptState
	// toolNames maps a tool call id to its name: tool.end carries only the id,
	// so the name is remembered from the tool.start that opened the call.
	toolNames map[string]string
	// turnCh carries one turn's outcome to the loop. It is created once and
	// buffered, so a settle that happens on the client's dispatcher goroutine
	// never blocks it.
	turnCh chan turnResult
	// sub is the live SSE subscription on the HTTP transport (§5.2). The socket
	// connection is its own event channel, so this stays nil there. subFailures
	// counts consecutive fatal stream failures that triggered a resync, so a
	// host that keeps refusing the stream cannot spin the loop.
	sub         *hostclient.Subscription
	subFailures int
}

func newAttacher(c *hostclient.Client, out, errOut io.Writer) *attacher {
	return &attacher{
		client:      c,
		out:         out,
		errOut:      errOut,
		atLineStart: true,
		turnCh:      make(chan turnResult, 1),
		permSig:     make(chan struct{}, 1),
		observedSig: make(chan struct{}, 1),
		resyncSig:   make(chan struct{}, 1),
		closedSig:   make(chan struct{}, 1),
		toolNames:   make(map[string]string),
		// Rendering is live by default: only run() subscribes to a host, and it
		// clears this while a resume is in flight. Any other caller wants events
		// drawn as they arrive.
		bootstrapped: true,
	}
}

// printOut writes to the transcript under mu, which is what makes it safe to
// call from the input loop and the signal goroutine. Event callbacks already
// run with mu held, so they write to a.out directly: mu is not reentrant.
func (a *attacher) printOut(format string, args ...any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	fmt.Fprintf(a.out, format, args...)
}

// printErr is the same for diagnostics, which own a separate writer.
func (a *attacher) printErr(format string, args ...any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	fmt.Fprintf(a.errOut, format, args...)
}

// input is one line read from stdin, or the reader's terminal error.
type input struct {
	line string
	err  error
}

// maxSubFatalResyncs bounds how many consecutive fatal SSE stream failures ask
// for a resync. A stream that cannot be opened at all would otherwise make the
// loop resume forever.
const maxSubFatalResyncs = 3

// bindSubscription opens the SSE stream of the subscription a session.create or
// session.resume reply minted (§5.2, §7.3).
//
// On the socket the connection itself is the event channel, so this is a no-op.
// On HTTP every session reply carries a subscriptionId and the events flow only
// once GET /v2/events is open: the host buffers from the moment the subscription
// exists, so opening it after the reply loses nothing, and the replay the reply
// already delivered is never repeated on the stream.
func (a *attacher) bindSubscription(sessionID, subID string) bool {
	if a.client.Transport() != hostclient.TransportHTTP {
		return true
	}
	if subID == "" {
		// The host answered a create/resume without a subscription: the command
		// still succeeded, but no event can reach this client.
		a.printErr("pigo attach: the host returned no subscription for %s; no events will arrive\n", sessionID)
		return true
	}
	// Close the stream this one replaces first: a resume always replaces the
	// lease's subscription for the session, and an old stream left open would
	// reconnect into a subscription that no longer exists.
	a.closeSubscription()
	sub, err := a.client.Subscribe(context.Background(), hostclient.SubscribeOptions{
		SubscriptionID: subID,
		SessionID:      sessionID,
		OnResync: func(data hostapi.WireResyncRequiredData) {
			// The host dropped this stream and the client must re-subscribe; a
			// prompt is never resent (§7.1). The signal coalesces with the one
			// onControl raises for the same notice.
			//
			// "replaced" is the one reason this client caused itself: every
			// resume replaces the lease's subscription for the session, so the
			// stream a resume just superseded is told it was replaced. The
			// replacement is already live in the reply this client is awaiting,
			// and resyncing on that notice would replace it again and loop
			// forever (§4.4: only a *removed* subscription needs a re-resume).
			if data.Reason == hostapi.ResyncReplaced {
				return
			}
			a.requestResync()
		},
	})
	if err != nil {
		a.printErr("pigo attach: subscribe %s: %v\n", sessionID, err)
		return false
	}
	a.mu.Lock()
	a.sub = sub
	a.mu.Unlock()
	a.watchSubscription(sub)
	return true
}

// closeSubscription ends the current SSE stream, if any. It is idempotent and
// safe to call from any goroutine.
func (a *attacher) closeSubscription() {
	a.mu.Lock()
	sub := a.sub
	a.sub = nil
	a.mu.Unlock()
	if sub != nil {
		_ = sub.Close()
	}
}

// watchSubscription reports the one stream failure the client cannot repair
// itself: the subscription ended for good with an error (a refused stream, or a
// reconnect grace that ran out). A stream that ended because the host said
// resync.required, because the host is shutting down, or because the attacher
// closed it carries no error and is handled elsewhere.
func (a *attacher) watchSubscription(sub *hostclient.Subscription) {
	go func() {
		<-sub.Done()
		err := sub.Err()
		if err == nil {
			return
		}
		a.mu.Lock()
		current := a.sub == sub
		a.subFailures++
		failures := a.subFailures
		stop := a.shutDown || a.sessionClosedReason != ""
		a.mu.Unlock()
		if !current || stop {
			return // replaced or closed by us, or the session is already over
		}
		a.printErr("\npigo attach: event stream failed: %v\n", err)
		if failures <= maxSubFatalResyncs {
			a.requestResync()
		}
	}()
}

// run wires the renderer and drives the loop until the user detaches.
func (a *attacher) run(opts AttachOptions, in io.Reader) int {
	// Subscribe before the first request. The host starts fanning events out the
	// moment it registers this connection as the session's subscriber, and a
	// subscriber installed afterwards would silently miss everything emitted in
	// between. Events that arrive before the resume reply is rendered are
	// buffered (see render) and replayed after it, which preserves
	// history-then-live order without losing the gap.
	a.mu.Lock()
	a.bootstrapped = false
	a.pendingLive = nil
	gen := a.overflowGen
	a.mu.Unlock()
	a.installHandlers()
	// Every event stream opened below belongs to this run: leaving closes it, so
	// a detached client never keeps an SSE stream (and its lease renewal) alive.
	defer a.closeSubscription()

	ctx, cancel := context.WithTimeout(context.Background(), attachCallTimeout)
	sessionID := opts.SessionID
	var floor uint64
	if sessionID != "" {
		rr, err := a.client.ResumeSession(ctx, sessionID)
		cancel()
		if err != nil {
			a.printErr("pigo attach: resume %s: %v\n", sessionID, err)
			return 1
		}
		// On HTTP the reply carries the subscription the events will arrive on
		// (§5.2): open its SSE stream before anything is rendered, so the live
		// events buffered by the host start draining into pendingLive.
		a.bindSubscription(sessionID, rr.SubscriptionID)
		// session.resume with a fresh cursor (afterSeq 0) answers a full rebuild:
		// the history page is authoritative, the partial carries the unfinished
		// turn's streamed state, and replay is empty (§4.4). Both are rendered
		// here, before any live event is flushed, so a turn that was already
		// streaming when this client attached is shown from its first token.
		msgs := a.transcript(sessionID, rr)
		session := rr.State.Snapshot.Session
		if session.ID == "" {
			session.ID = sessionID
		}
		a.printOut("resumed %s (%d messages, %s) in %s\n", session.ID, len(msgs), session.Model, session.Cwd)
		floor = a.applyResume(sessionID, rr, msgs)
		if observingRole(rr) {
			a.mu.Lock()
			a.observed = true
			a.mu.Unlock()
		}
	} else {
		res, err := a.client.CreateSession(ctx, hostclient.CreateOptions{Cwd: opts.Cwd, Model: opts.Model})
		cancel()
		if err != nil {
			a.printErr("pigo attach: create session: %v\n", err)
			return 1
		}
		sessionID = res.Session.ID
		a.printOut("session %s in %s\n", sessionID, res.Session.Cwd)
		a.bindSubscription(sessionID, res.SubscriptionID)
		floor = a.applyCreate(sessionID, res)
	}
	if !a.settleReconstruction(floor, gen) {
		// A local queue overflow was announced while the resume was in flight:
		// the stream is untrusted, so rendering stays suspended and the loop
		// reconstructs again as soon as it starts selecting.
		a.requestResync()
	}

	lines := make(chan input)
	go pumpLines(in, lines)

	// Ctrl-C cancels the running turn (or detaches when idle). Only installed for
	// a real terminal: tests drive Attach with a buffer, and a process-wide signal
	// handler there would be both useless and racy.
	if f, ok := in.(*os.File); ok && f == os.Stdin {
		sigs := make(chan os.Signal, 1)
		signal.Notify(sigs, os.Interrupt)
		defer signal.Stop(sigs)
		go func() {
			for range sigs {
				if a.cancelTurn(sessionID) {
					a.printOut("\n[cancelling…]\n")
				} else {
					// Idle Ctrl-C with nothing to cancel: treat as detach so the user
					// is never stuck (the REPL's behaviour is the same).
					_ = a.client.Close()
				}
			}
		}()
	}

	// One select loop over five sources: user input, a permission request from
	// the host, the running turn settling, an observed turn settling, and a
	// resync request. A single loop (rather than a nested "wait for the turn"
	// loop) is what lets a permission question arrive while the turn is
	// mid-flight without either side starving.
	exit := false
	// exitPending is set when stdin closed while a turn was running: finish the
	// turn, then detach.
	exitPending := false
	// sessionEnded is set when the loop leaves because the host closed the
	// session: that is a terminal close, not a detach, so no detach line is
	// printed (the "session closed: <reason>" line already said everything).
	sessionEnded := false
	for !exit {
		if a.isShutDown() {
			a.printOut("\nhost is gone; detaching\n")
			break
		}
		if a.sessionClosed() {
			// The host closed and dropped the session: its "session closed:
			// <reason>" line is the whole tail. An in-flight turn settles
			// first so its outcome still prints, but no prompt is printed for a
			// session that is already gone.
			if !a.busy() {
				if a.tryResumeReplacedClosed(sessionID) {
					continue
				}
				sessionEnded = true
				break
			}
			select {
			case r := <-a.turnCh:
				a.clearTurn()
				a.finishTurn(r)
			case <-a.client.Done():
				exit = true
			}
			continue
		}
		a.printOut("\n> ")
		select {
		case <-a.client.Done():
			// The connection is gone: no permission answer and no turn outcome can
			// arrive any more, and prompting again would block on stdin forever
			// (a crashed host sends nothing at all). The session is already
			// persisted on the host side, so this is a detach, not a loss.
			a.printOut("\nhost is gone; detaching\n")
			exit = true

		case <-a.permSig:
			// A question is on screen. Its answer is either already queued (the
			// user typed ahead) or the next line from stdin.
			ask := a.takePermission()
			if ask == nil {
				continue
			}
			if reply, ok := a.popQueued(); ok {
				a.answerPermission(ask, reply)
				continue
			}
			if lines == nil {
				// stdin is already gone, so no line can ever answer this question.
				// Denying is the only safe answer, and waiting here would block on a
				// channel nobody will write to (the turn would never settle).
				a.answerPermission(ask, "")
				continue
			}
			select {
			case in, ok := <-lines:
				if !ok {
					// Detaching with a question on screen denies it; silence must
					// never grant a tool. stdin is gone for good now, so the loop
					// must leave exactly like an EOF at the prompt: detach once
					// the running turn settles, never wait on a closed channel.
					a.answerPermission(ask, "")
					lines = nil
					if a.busy() {
						exitPending = true
					} else {
						exit = true
					}
					continue
				}
				a.answerPermission(ask, in.line)
			case <-a.client.Done():
				a.answerPermission(ask, "")
				exit = true
			}

		case in, ok := <-lines:
			if !ok {
				// stdin is gone. With a turn in flight, let it settle first rather
				// than dropping the connection under it.
				lines = nil
				if ask := a.takePermission(); ask != nil {
					a.answerPermission(ask, "")
				}
				if a.busy() {
					exitPending = true
				} else {
					exit = true
				}
				continue
			}
			if in.err != nil {
				// The reader is unusable from here on: pumpLines closes the channel
				// next, so falling into the closed-channel case detaches (or lets a
				// running turn settle) exactly like EOF.
				a.printErr("\npigo attach: read input: %v\n", in.err)
				continue
			}
			if a.sessionClosed() {
				// The session ended while this line was in flight: the loop top
				// exits on the close reason instead of prompting a dead session.
				continue
			}
			if a.busy() {
				// Typed ahead: hold it. It may be this turn's permission answer,
				// and if it is not it becomes the next input instead of vanishing.
				a.pushQueued(in.line)
				if ask := a.takePermission(); ask != nil {
					if reply, ok := a.popQueued(); ok {
						a.answerPermission(ask, reply)
					}
				}
				continue
			}
			if !a.handleLine(sessionID, in.line) {
				exit = true
			}

		case r := <-a.turnCh:
			a.clearTurn()
			a.finishTurn(r)
			// A closed session cannot take the next queued prompt: submitting
			// it would only report "session not found" after the close line.
			if !a.sessionClosed() && !a.drainQueued(sessionID) {
				exit = true
			}
			// EOF was seen while a turn was running. If the queue started another
			// turn (typed-ahead prompts), let it finish too instead of detaching
			// under it; the next outcome re-enters here with an empty queue.
			if exitPending && !a.busy() {
				exit = true
			}

		case <-a.observedSig:
			// A closed session has nothing left to adopt: reporting "could not
			// adopt" for a legitimate host close would be a lie. The loop top
			// exits cleanly on the already-printed close reason.
			if a.sessionClosed() {
				continue
			}
			// Observation is read-only. Adopt only after the original turn has
			// finished and its owner released the session.
			if !a.adoptObserved(sessionID) {
				a.printErr("pigo attach: could not adopt %s after its turn\n", sessionID)
				exit = true
				break
			}
			if !a.drainQueued(sessionID) {
				exit = true
			}
			if exitPending && !a.busy() {
				exit = true
			}

		case <-a.resyncSig:
			// The host dropped this connection's subscription. A closed session
			// cannot be re-subscribed; the loop top exits on its close reason.
			if a.sessionClosed() {
				continue
			}
			// Re-subscribe; the prompt is never resent (§7.1).
			if !a.resync(sessionID) {
				exit = true
			}

		case <-a.closedSig:
			// session.closed ended the session. The loop top prints an in-flight
			// turn's outcome first and then leaves by the close reason.
			continue
		}
	}
	// A detached session is not deleted: its history is on disk and
	// `attach <id>` (or the REPL's --resume) picks it up. A session the host
	// closed is already gone from the host's registry; its "session closed:
	// <reason>" line was the whole tail, so no detach line is printed for it.
	if !sessionEnded {
		a.printOut("\ndetached from %s\n", sessionID)
	}
	return 0
}

// busy reports whether the session is occupied: a turn of ours is running, or a
// turn we are only observing is.
func (a *attacher) busy() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.turn != nil || a.observed
}

// clearTurn forgets the settled turn so the next prompt can start.
func (a *attacher) clearTurn() {
	a.mu.Lock()
	a.turn = nil
	a.mu.Unlock()
}

// drainQueued starts at most one typed-ahead prompt. Remaining lines are handled
// when that turn finishes, rather than being rejected as concurrent prompts.
func (a *attacher) drainQueued(sessionID string) bool {
	for {
		line, ok := a.popQueued()
		if !ok {
			return true
		}
		if !a.handleLine(sessionID, line) {
			return false
		}
		if a.busy() {
			return true
		}
	}
}

// adoptObserved converts a finished read-only observation into ownership. The
// host releases the previous owner and finalizes the turn asynchronously, so a
// short bounded retry is required before the next prompt.
//
// Each attempt's reply is also reconciled with the transcript: the observed turn
// may have streamed its head before this client attached (§4.4 partial rule), and
// its committed tail must not be printed twice.
func (a *attacher) adoptObserved(sessionID string) bool {
	a.mu.Lock()
	a.observed = false
	a.mu.Unlock()
	deadline := time.Now().Add(attachResumeGrace)
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), attachCallTimeout)
		rr, err := a.client.ResumeSession(ctx, sessionID)
		cancel()
		if err == nil {
			msgs := a.transcript(sessionID, rr)
			a.bindSubscription(sessionID, rr.SubscriptionID)
			a.applyResume(sessionID, rr, msgs)
			if rr.Role == hostapi.RoleOwner && !snapshotRunning(rr.State) {
				return true
			}
			if rr.Role == hostapi.RoleObserver {
				// Still running (or still owned elsewhere): keep watching.
				a.mu.Lock()
				a.observed = true
				a.mu.Unlock()
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	return false
}

// resync re-subscribes after the host dropped this connection's subscription
// (resync.required, e.g. a subscription overflow) or the local event queue
// overflowed. It never resends a prompt (§7.1): the transcript is repaired from
// the host's own state instead.
//
//	A cursor exists: afterSeq=lastSeq, includeHistory=false replays exactly the
//	events this client missed, and the partial supplies the unfinished turn's
//	accumulated state.
//	The ring no longer covers the cursor, or the host restarted the sequence
//	(a different epoch): afterSeq=0, includeHistory=true returns the
//	authoritative history plus the partial, and only the part the transcript
//	does not hold yet is appended.
func (a *attacher) resync(sessionID string) bool {
	// Live rendering is suspended for the round trip: an event that arrives
	// while the resume is in flight must not be printed ahead of the replayed
	// state it follows. It is buffered instead and flushed afterwards, keeping
	// only what the reconstruction does not already cover (seq <= replayTo).
	//
	// The events already buffered when this call starts are kept, not dropped:
	// they are the surviving tail of an untrusted stream, and a reconstruction
	// that does not cover them (a full rebuild carries no replay, and a host may
	// report a lower floor) must still show them. The same floor filter decides,
	// so keeping them can only add events the reply does not hold.
	//
	// gen records the overflow generation this round is answering. Any overflow
	// raised after this point dropped events published after the Resume's
	// snapshot, which this reply therefore does not cover; settleReconstruction
	// keeps rendering suspended for it instead of resuming live.
	a.mu.Lock()
	a.bootstrapped = false
	gen := a.overflowGen
	epoch, lastSeq := a.epoch, a.lastSeq
	a.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), attachCallTimeout)
	defer cancel()
	rr, err := a.resumeForResync(ctx, sessionID, epoch, lastSeq)
	if err != nil {
		a.printErr("\npigo attach: resync %s: %v\n", sessionID, err)
		// Rendering stays suspended: the repair failed, so the stream is still
		// untrusted and the events buffered behind the suspension are still the
		// surviving fragment of a stream with a hole in it. Printing them now —
		// as bootstrap once did — would show the operator a truncated reply
		// after the error, ahead of the reconstruction that never happened
		// (§1.2 不丢不重, §7.1). The buffers are dropped with the connection;
		// both callers (the loop's resync request and the replaced-session
		// retry) exit when this reports failure.
		return false
	}
	var history []hostapi.WireMessage
	if rr.History != nil {
		history = a.transcript(sessionID, rr)
	}
	// The resume replaced the lease's subscription (§5.2): drain the new one's
	// stream before the reconstruction re-enables live rendering.
	a.bindSubscription(sessionID, rr.SubscriptionID)
	floor := a.applyResume(sessionID, rr, history)
	a.mu.Lock()
	if a.turn == nil && observingRole(rr) {
		a.observed = true
	}
	a.mu.Unlock()
	if !a.settleReconstruction(floor, gen) {
		// A local queue overflow arrived while this resume was in flight, so
		// the stream is still untrusted: rendering stays suspended (surviving
		// events keep buffering, nothing is printed) and the loop re-subscribes
		// again to cover the new gap.
		a.requestResync()
	}
	return true
}

// resumeForResync performs the session.resume one resync needs: incremental
// when there is a cursor to continue from, falling back to the full rebuild path
// when the stream cannot be repaired incrementally (§4.4, §6.3).
func (a *attacher) resumeForResync(ctx context.Context, sessionID, epoch string, lastSeq uint64) (hostapi.WireResumeResult, error) {
	yes := true
	if epoch == "" {
		// Nothing was ever resumed on this connection, so there is no cursor to
		// continue from: the reply must be a full rebuild.
		return a.resumeWithLease(ctx, sessionID, hostapi.WireSessionResumeParams{
			Mode:      hostapi.ResumeModeAuto,
			Subscribe: &yes,
		})
	}
	no := false
	rr, err := a.resumeWithLease(ctx, sessionID, hostapi.WireSessionResumeParams{
		Mode:           hostapi.ResumeModeAuto,
		AfterSeq:       &lastSeq,
		IncludeHistory: &no,
		Subscribe:      &yes,
	})
	if err != nil {
		return rr, err
	}
	if rr.Epoch == epoch && !rr.EventsTruncated {
		return rr, nil
	}
	// The ring no longer covers afterSeq (eventsTruncated) or the host restarted
	// the sequence under a new epoch: the incremental path cannot repair the
	// stream, so the client falls back to the full rebuild (§4.4).
	zero := uint64(0)
	return a.resumeWithLease(ctx, sessionID, hostapi.WireSessionResumeParams{
		Mode:           hostapi.ResumeModeAuto,
		AfterSeq:       &zero,
		IncludeHistory: &yes,
		Subscribe:      &yes,
	})
}

// resumeWithLease sends one session.resume and recovers once from
// ERR_LEASE_EXPIRED (1018).
//
// Defense in depth: a socket lease lives as long as its connection (§5.1), but a
// host that released or dropped the lease answers 1018 and session.resume has no
// lease to run under. hello renews one in place without touching the session,
// its epoch or its Seq (§4.2), so the re-subscribe can go through instead of
// stranding the user at a prompt.
func (a *attacher) resumeWithLease(ctx context.Context, sessionID string, params hostapi.WireSessionResumeParams) (hostapi.WireResumeResult, error) {
	rr, err := a.client.Resume(ctx, sessionID, params)
	if !isCode(err, hostapi.ErrCodeLeaseExpired) {
		return rr, err
	}
	if _, herr := a.client.Rehello(ctx); herr != nil {
		return rr, herr
	}
	return a.client.Resume(ctx, sessionID, params)
}

// observingRole reports whether a resume result means this client is only
// watching: the host granted observer, or the session is running and the turn
// therefore belongs to someone else (or to a previous lifetime of this client).
func observingRole(rr hostapi.WireResumeResult) bool {
	return rr.Role == hostapi.RoleObserver || snapshotRunning(rr.State)
}

// snapshotRunning reports whether a snapshot says a run is in flight.
func snapshotRunning(state hostapi.WireState) bool {
	return state.Snapshot.Running
}

// transcript returns the whole persisted transcript of a resumed session: the
// first page came with the resume reply, the rest is paged from the same
// immutable snapshot so the pages cannot drift while the session runs.
func (a *attacher) transcript(sessionID string, rr hostapi.WireResumeResult) []hostapi.WireMessage {
	if rr.History == nil {
		// includeHistory was false (an observer without the history
		// capability): there is no transcript to render.
		return nil
	}
	msgs := append([]hostapi.WireMessage(nil), (*rr.History)...)
	complete := rr.HistoryComplete != nil && *rr.HistoryComplete
	next := 0
	if rr.HistoryNextOffset != nil {
		next = *rr.HistoryNextOffset
	}
	for page := 0; !complete && page < maxTranscriptPages; page++ {
		ctx, cancel := context.WithTimeout(context.Background(), attachCallTimeout)
		res, err := a.client.HistoryPage(ctx, hostapi.WireSessionHistoryParams{
			SessionID:  sessionID,
			SnapshotID: rr.HistorySnapshotID,
			Offset:     next,
		})
		cancel()
		if err != nil {
			a.printErr("pigo attach: history: %v\n", err)
			break
		}
		msgs = append(msgs, res.Messages...)
		if res.Complete || res.NextOffset <= next {
			break
		}
		next = res.NextOffset
	}
	return msgs
}

// handleLine applies one input line when no turn is running. It reports whether
// the session should continue (false ends the loop).
func (a *attacher) handleLine(sessionID, raw string) bool {
	line := strings.TrimSpace(raw)
	switch {
	case line == "":
		return true
	case line == "/exit" || line == "/quit":
		return false
	case line == "/sessions":
		a.listSessions()
		return true
	}
	if a.startTurn(sessionID, line) {
		return true
	}
	a.printOut("  (a turn is already running; Ctrl-C cancels it)\n")
	return true
}

// pushQueued records a line typed while a turn was running.
func (a *attacher) pushQueued(line string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.queued = append(a.queued, line)
}

// popQueued returns the oldest queued line, if any.
func (a *attacher) popQueued() (string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.queued) == 0 {
		return "", false
	}
	line := a.queued[0]
	a.queued = a.queued[1:]
	return line, true
}

// pumpLines turns a reader into a channel of lines. The goroutine owns the
// reader for the whole session, which is what makes the loop free to multiplex.
func pumpLines(in io.Reader, out chan<- input) {
	defer close(out)
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for sc.Scan() {
		out <- input{line: sc.Text()}
	}
	if err := sc.Err(); err != nil {
		if !errors.Is(err, io.EOF) {
			out <- input{err: err}
		}
	}
}

// startTurn submits one prompt and returns immediately: in v2 the prompt RPC
// only accepts the prompt, and the turn's output follows as events.
func (a *attacher) startTurn(sessionID, text string) bool {
	a.mu.Lock()
	if a.turn != nil || a.observed {
		a.mu.Unlock()
		return false
	}
	t := &turnState{sessionID: sessionID, baselineRunID: a.runIDs[sessionID]}
	a.turn = t
	a.mu.Unlock()

	go func() {
		res, err := a.submitPrompt(sessionID, text)
		a.noteSubmit(t, res, err)
	}()
	return true
}

// submitPrompt sends one prompt and recovers from ERR_LEASE_EXPIRED (1018).
//
// A socket connection's lease lives as long as its connection (§5.1, D13), so
// this is defense in depth: the host still answers 1018 for a lease it released
// or never knew. ERR_LEASE_EXPIRED is answered before the prompt reaches the
// session — the lease check precedes the method dispatch — so a refused prompt
// was never submitted and repeating it once cannot duplicate a turn. That is the
// one retry §4.6 allows: hello, then session.resume, then the original request.
// A session that another client took over in the meantime is reported instead
// of driven.
func (a *attacher) submitPrompt(sessionID, text string) (hostapi.WireSubmitResult, error) {
	ctx := context.Background()
	res, err := a.client.SubmitPrompt(ctx, sessionID, text)
	if !isCode(err, hostapi.ErrCodeLeaseExpired) {
		return res, err
	}
	a.printErr("\npigo attach: the host lease expired; taking %s back\n", sessionID)
	if _, rerr := a.client.Rehello(ctx); rerr != nil {
		return res, fmt.Errorf("%w (renewing the lease failed: %v)", err, rerr)
	}
	rr, rerr := a.client.ResumeSession(ctx, sessionID)
	if rerr != nil {
		return res, fmt.Errorf("%w (resuming the session failed: %v)", err, rerr)
	}
	// The recovery resume minted a fresh subscription: without opening its stream
	// the reply to this prompt would have no way to reach the transcript.
	a.bindSubscription(sessionID, rr.SubscriptionID)
	if observingRole(rr) {
		a.mu.Lock()
		a.observed = true
		a.mu.Unlock()
		return res, errors.New("another client owns the session now; the prompt was not sent")
	}
	return a.client.SubmitPrompt(ctx, sessionID, text)
}

// isCode reports whether err is a wire error with the given code.
func isCode(err error, code int) bool {
	var wireError *hostapi.WireError
	return errors.As(err, &wireError) && wireError.Code == code
}

// noteSubmit records the session.prompt reply and hands the outcome to the loop
// when the turn has already settled (the done event can reach the dispatcher
// before this goroutine resumes: both arrive on the same socket).
func (a *attacher) noteSubmit(t *turnState, res hostapi.WireSubmitResult, err error) {
	a.mu.Lock()
	t.submitted = true
	t.submitErr = err
	t.state = res.State
	if err == nil {
		// A prompt that went through proves the connection works: the next fatal
		// stream failure starts counting from zero again.
		a.subFailures = 0
	}
	if err == nil && res.State == hostapi.SubmitStateStarted {
		// The reply names the run, so a late done from an earlier run can be
		// told apart from this turn's own settle point. A host that omits the
		// id still said "started": the earlier run is over, so its done is no
		// longer expected and the baseline window closes.
		t.runID = res.RunID
		t.baselineRunID = ""
	}
	out, ok := a.settleLocked(t)
	a.mu.Unlock()
	if ok {
		a.sendOutcome(out)
	}
}

// settleLocked reports the turn as finished once both its submit reply and its
// settle event are known, so the loop never reports a turn the host has not
// accepted yet, nor one whose tail is still arriving. A caller must hold mu.
func (a *attacher) settleLocked(t *turnState) (turnResult, bool) {
	if t.sent || !t.submitted {
		return turnResult{}, false
	}
	if t.submitErr == nil && !t.settled {
		return turnResult{}, false
	}
	t.sent = true
	return t.turnResult, true
}

// sendOutcome hands one settled turn to the loop. The channel is buffered and
// carries one result per turn, so this never blocks.
func (a *attacher) sendOutcome(r turnResult) {
	select {
	case a.turnCh <- r:
	default:
	}
}

// cancelTurn asks the host to abort the running turn, reporting whether one was
// running.
func (a *attacher) cancelTurn(sessionID string) bool {
	a.mu.Lock()
	running := a.turn != nil
	a.mu.Unlock()
	if !running {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), attachCallTimeout)
	defer cancel()
	if _, err := a.client.Cancel(ctx, sessionID); err != nil {
		a.printErr("pigo attach: cancel: %v\n", err)
	}
	return true
}

// finishTurn reports the tail of a settled turn. The outcome comes from the
// event stream (done carries the run error and the save warning; turn.end
// carries the last stop reason), so nothing here depends on the prompt RPC
// staying open.
func (a *attacher) finishTurn(r turnResult) {
	if r.submitErr != nil {
		if errors.Is(r.submitErr, context.Canceled) {
			a.printOut("\n[cancelled]\n")
			return
		}
		a.printErr("\npigo attach: %v\n", r.submitErr)
		return
	}
	a.mu.Lock()
	atStart := a.atLineStart
	a.mu.Unlock()
	if !atStart {
		a.printOut("\n")
	}
	if r.closedReason != "" {
		// The session.closed event already reported why the session is gone.
		return
	}
	switch {
	case r.doneErr != nil && r.doneErr.Code == hostapi.ErrCodeCancelled:
		a.printOut("[cancelled]\n")
	case r.doneErr != nil:
		// A failed run: its stop reason is "error", which the error line already
		// says, so it is not repeated.
		a.printOut("[error: %s]\n", r.doneErr.Message)
	case r.stopReason == stopReasonError && r.errorMessage != "":
		a.printOut("[error: %s]\n", r.errorMessage)
	case r.stopReason != "" && r.stopReason != stopReasonEndTurn:
		a.printOut("[%s]\n", r.stopReason)
	}
	if r.saveWarning != nil {
		a.printOut("[save failed: %s]\n", r.saveWarning.Message)
	}
}

// listSessions prints the sessions visible to this connection.
func (a *attacher) listSessions() {
	ctx, cancel := context.WithTimeout(context.Background(), attachCallTimeout)
	defer cancel()
	sessions, err := a.client.ListSessions(ctx, 0)
	if err != nil {
		a.printErr("\n%v\n", err)
		return
	}
	if len(sessions) == 0 {
		a.printOut("  no sessions on this connection\n")
		return
	}
	for _, s := range sessions {
		a.printOut("\n%s  %s  %s  %s", s.ID, s.UpdatedAt.Local().Format("2006-01-02 15:04"), s.Model, s.Preview)
	}
}

// takePermission returns the question awaiting an answer and clears it.
func (a *attacher) takePermission() *permissionAsk {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.permQueue) == 0 {
		return nil
	}
	ask := a.permQueue[0]
	a.permQueue = a.permQueue[1:]
	return ask
}

// isShutDown reports whether the host announced it is going away.
func (a *attacher) isShutDown() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.shutDown
}

// sessionClosed reports whether a session.closed event ended this session.
func (a *attacher) sessionClosed() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.sessionClosedReason != ""
}

// tryResumeReplacedClosed handles the defensive case of a session.closed whose
// reason is `replaced`: the manager never emits it today (a replaced
// subscription is answered with resync.required, and a reload keeps the
// session), but a host that replaces a session under the same id would leave it
// resumable. One session.resume is attempted (resync), and only a success keeps
// the loop alive. It reports whether the session is alive again.
func (a *attacher) tryResumeReplacedClosed(sessionID string) bool {
	a.mu.Lock()
	eligible := a.sessionClosedReason == hostapi.CloseReasonReplaced && !a.replacedResumeTried
	if eligible {
		a.replacedResumeTried = true
	}
	a.mu.Unlock()
	if !eligible {
		return false
	}
	if !a.resync(sessionID) {
		a.printErr("\npigo attach: could not resume %s after it was replaced\n", sessionID)
		return false
	}
	a.mu.Lock()
	a.sessionClosedReason = ""
	a.mu.Unlock()
	return true
}

// answerPermission interprets the user's reply to a permission question and
// hands it to the waiting handler goroutine.
//
// Anything other than an explicit yes/always denies: a typo, an empty line, or
// a detach must never widen what a tool may do.
func (a *attacher) answerPermission(ask *permissionAsk, reply string) {
	approve, always := false, false
	switch strings.ToLower(strings.TrimSpace(reply)) {
	case "y", "yes":
		approve = true
	case "a", "always":
		approve, always = true, true
	}
	// The reply channel is buffered, so a handler that already gave up (the
	// connection died) cannot block this send.
	select {
	case ask.reply <- hostclient.PermissionResponse{Allow: approve, Always: always}:
	default:
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	switch {
	case always:
		fmt.Fprint(a.out, "  allowed for this session\n")
	case approve:
		fmt.Fprint(a.out, "  allowed once\n")
	default:
		fmt.Fprint(a.out, "  denied\n")
	}
	// The decision line ends with a newline, so whatever was buffered while the
	// question was up starts on its own line.
	a.atLineStart = true
	a.resolveAskLocked(ask)
}

// resolveAskLocked marks one permission question resolved exactly once and
// flushes the events buffered while it was on screen once no question remains.
// The caller holds mu.
//
// Answering the question is not a licence to print: while rendering is
// suspended (see render) the ordered stream is untrusted or not yet
// reconstructed, so the buffered events are handed to the suspension instead of
// the transcript. Printing them here would advance the cursor past the very gap
// the reconstruction in flight is repairing (its afterSeq is lastSeq), so the
// repair would ask for events that were never applied and the missing ones
// would stay missing (§1.2 不丢不重, §4.4, §7.1).
func (a *attacher) resolveAskLocked(ask *permissionAsk) {
	if ask != nil {
		if ask.resolved {
			return
		}
		ask.resolved = true
		if a.permOnScreen > 0 {
			a.permOnScreen--
		}
	} else if a.permOnScreen > 0 {
		a.permOnScreen--
	}
	if a.permOnScreen > 0 || len(a.pendingPerm) == 0 {
		return
	}
	pending := a.pendingPerm
	a.pendingPerm = nil
	if !a.bootstrapped {
		// Rendering is suspended, so nothing is printed and lastSeq does not
		// move. Events enter pendingPerm only while live rendering is on
		// (render delivers there when bootstrapped, and flushLiveLocked turns
		// it back on before delivering) and pendingLive only after it was
		// suspended, so the pendingPerm events are the older half of the same
		// stream: they go in front of pendingLive, in arrival order, and are
		// then subject to the same floor filter as the rest of it (see
		// settleReconstruction, flushLiveLocked). No newline is printed either:
		// the transcript's line state belongs to the reconstruction that is
		// about to state this text authoritatively. The buffer is copied rather
		// than appended onto pendingLive's backing array, which the drops in
		// keepUncovered still share.
		merged := make([]hostapi.WireEvent, 0, len(pending)+len(a.pendingLive))
		merged = append(merged, pending...)
		merged = append(merged, a.pendingLive...)
		a.pendingLive = merged
		return
	}
	if !a.atLineStart {
		fmt.Fprint(a.out, "\n")
		a.atLineStart = true
	}
	for _, ev := range pending {
		a.renderLocked(ev)
	}
}

// handlePermission is the permission.request reverse-request handler. It runs
// on its own goroutine (the server awaits the answer), prints the question and
// blocks until the input loop answers. It never approves anything on its own:
// an unreadable request, another session's request, or a connection that dies
// while the question is on screen all answer deny.
func (a *attacher) handlePermission(ctx context.Context, params json.RawMessage) (any, *hostapi.WireError) {
	deny := hostclient.PermissionResponse{Allow: false, Always: false}
	var req hostapi.WirePermissionRequest
	if err := json.Unmarshal(params, &req); err != nil {
		return deny, nil
	}
	a.mu.Lock()
	own := a.sessionID == "" || a.sessionID == req.SessionID
	a.mu.Unlock()
	if !own {
		return deny, nil
	}
	ask := &permissionAsk{req: req, reply: make(chan hostclient.PermissionResponse, 1)}
	a.mu.Lock()
	a.permQueue = append(a.permQueue, ask)
	// Print while holding mu so the question cannot be interleaved with a text
	// delta from the same turn; every live event that arrives while the question
	// is on screen is buffered by deliverLocked instead of rendering.
	a.permOnScreen++
	fmt.Fprintf(a.out, "\n  \u26a0 %s wants to run outside a trusted directory\n    %s\n  allow? [y]es / [a]lways / [N]o: ",
		req.ToolName, strings.TrimSpace(req.Summary))
	a.atLineStart = false
	a.mu.Unlock()
	select {
	case a.permSig <- struct{}{}:
	default:
	}
	select {
	case resp := <-ask.reply:
		return resp, nil
	case <-ctx.Done():
	case <-a.client.Done():
	}
	// The connection (or the handler's context) ended while the question was on
	// screen: silence must never grant a tool. Release the question so the
	// buffered events are flushed and the buffer cannot grow past this point.
	a.mu.Lock()
	a.resolveAskLocked(ask)
	a.mu.Unlock()
	return deny, nil
}

// installHandlers wires the renderer, the control channel and the reverse
// request handlers.
func (a *attacher) installHandlers() {
	a.client.OnEvent(a.render)
	a.client.OnControl(a.onControl)
	a.client.OnOverflow(func(dropped uint64) {
		// The local queue overflowed: events were lost and the ordered stream
		// can no longer be trusted. The session is re-read (resync) instead of
		// patched, which is exactly what the overflow notice means (§7.1).
		//
		// Rendering is suspended *first*, under mu, and before anything else:
		// this callback runs on the client's dispatcher goroutine, at the top of
		// its drain loop and therefore before the next queued event is handed to
		// a.render. From here until a reconstruction covers the stream, every
		// surviving event is buffered (see render) instead of printed — a
		// surviving suffix printed now would be re-stated (duplicated) by the
		// authoritative state that repairs the gap (§1.2 不丢不重, §4.4).
		// overflowGen lets the reconstruction detect an overflow that arrives
		// while its resume is in flight, which it cannot cover.
		a.mu.Lock()
		a.bootstrapped = false
		a.overflowGen++
		a.mu.Unlock()
		// printErr takes mu itself, so the notice is printed after the lock is
		// released; the suspension is already in place.
		a.printErr("\npigo attach: event backlog overflowed (%d dropped); resyncing\n", dropped)
		a.requestResync()
	})
	a.client.OnRequest(hostapi.MethodPermissionRequest, a.handlePermission)
	a.client.OnRequest(hostapi.MethodAskRequest, func(context.Context, json.RawMessage) (any, *hostapi.WireError) {
		// The line client has no interactive question UI, so ask fails closed:
		// the tool gets an error instead of a fabricated answer.
		return nil, hostapi.NewError(hostapi.ErrCodeUnsupported, "pigo attach does not answer ask.request")
	})
}

// onControl handles unsequenced control notifications (§4.4). They never enter
// the ordered event stream, so nothing here renders into the transcript except
// the two that are user-visible.
func (a *attacher) onControl(ev hostapi.WireEvent) {
	switch ev.Type {
	case hostapi.EventTypeServerShutdown:
		var data hostapi.WireServerShutdownData
		_ = json.Unmarshal(ev.Data, &data)
		a.mu.Lock()
		a.shutDown = true
		fmt.Fprintf(a.out, "\nhost is shutting down: %s\n", data.Reason)
		a.atLineStart = true
		a.mu.Unlock()
	case hostapi.EventTypeResyncRequired:
		// The host dropped this connection's subscription (overflow, replaced,
		// detached). Re-subscribe; a prompt is never resent.
		//
		// "replaced" is the one reason this client caused itself: session.resume
		// always replaces the lease's subscription for the session (adopting an
		// observed turn, or a resync), and the host tells the old subscription it
		// was replaced. The replacement subscription is already live in the reply
		// this client is awaiting, so resyncing on that notice would replace it
		// again and loop forever (§4.4: only a *removed* subscription needs a
		// re-resume).
		var data hostapi.WireResyncRequiredData
		if json.Unmarshal(ev.Data, &data) == nil && data.Reason == hostapi.ResyncReplaced {
			return
		}
		a.requestResync()
	case hostapi.EventTypeStateChanged, hostapi.EventTypeStreamReady,
		hostapi.EventTypeToolView, hostapi.EventTypeToolClosed:
		// Ignored: the line client renders events rather than a cached state and
		// has no tool attachments (tool.view/tool.closed drive the TUI's cards).
	}
}

// requestResync wakes the loop to re-subscribe.
func (a *attacher) requestResync() {
	select {
	case a.resyncSig <- struct{}{}:
	default:
	}
}

// render draws one sequenced event. While rendering is suspended — before the
// first resume reply's history has been rendered (a brand new session, where
// bootstrapped is set immediately, or a resume still in flight), and after a
// local queue overflow until a reconstruction covers the stream — events are
// buffered rather than printed, so the authoritative state cannot be
// interleaved with (or preceded by) a surviving fragment of the same text.
func (a *attacher) render(ev hostapi.WireEvent) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.bootstrapped {
		a.pendingLive = append(a.pendingLive, ev)
		return
	}
	a.deliverLocked(ev)
}

// deliverLocked renders one event unless a permission question is on screen: a
// live delta must not land on the question line or print before the operator
// answered, so it is buffered until the last question resolves. The caller holds
// mu.
func (a *attacher) deliverLocked(ev hostapi.WireEvent) {
	if a.permOnScreen > 0 {
		a.pendingPerm = append(a.pendingPerm, ev)
		return
	}
	a.renderLocked(ev)
}

// settleReconstruction ends one reconstruction round that started when the local
// overflow generation was gen and applied the authoritative state up to floor.
//
// When no newer overflow was announced meanwhile (gen is still current), live
// rendering resumes and the buffered events are flushed through the floor
// filter. When a newer overflow intervened, the events it dropped were published
// after this reply's snapshot (seq > floor), so this reconstruction does not
// cover them (§7.1: the stream is untrusted): rendering stays suspended, only
// the buffered events this reply does cover are discarded, and the caller must
// reconstruct again. It reports whether live rendering resumed.
func (a *attacher) settleReconstruction(floor, gen uint64) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.overflowGen != gen {
		a.dropCoveredLocked(floor)
		return false
	}
	a.flushLiveLocked(floor)
	return true
}

// dropCoveredLocked discards the buffered events an applied reconstruction
// already covers (seq <= floor) while leaving the rest in arrival order and
// rendering suspended, so a later resume sees and repairs the newer gap. The
// caller holds mu.
func (a *attacher) dropCoveredLocked(floor uint64) {
	a.pendingLive = keepUncovered(a.pendingLive, floor)
	a.pendingPerm = keepUncovered(a.pendingPerm, floor)
}

// keepUncovered keeps the events the reconstruction at floor does not already
// cover, in arrival order, reusing the slice. An event with Seq 0 carries no
// position in the ordered stream (a host that omits it), so it is always kept.
func keepUncovered(evs []hostapi.WireEvent, floor uint64) []hostapi.WireEvent {
	kept := evs[:0]
	for _, ev := range evs {
		if ev.Seq != 0 && ev.Seq <= floor {
			// Already covered by the history/partial state or by the replay the
			// resume carried; printing it again would duplicate it.
			continue
		}
		kept = append(kept, ev)
	}
	return kept
}

// flushLiveLocked ends the suspended-rendering window: live mode resumes and the
// events buffered meanwhile are delivered in arrival order, minus anything the
// reconstruction already applied. The caller holds mu.
func (a *attacher) flushLiveLocked(floor uint64) {
	a.bootstrapped = true
	pending := a.pendingLive
	a.pendingLive = nil
	for _, ev := range keepUncovered(pending, floor) {
		a.deliverLocked(ev)
	}
	if len(a.pendingPerm) == 0 {
		return
	}
	// Events buffered behind a permission question are the same stream, so they
	// get the same filter before the question is ever answered.
	a.pendingPerm = keepUncovered(a.pendingPerm, floor)
}

// applyCreate records the state a session.create reply carries. A fresh session
// has no finished turn, so its replay (if any) is applied and the cursor set.
func (a *attacher) applyCreate(sessionID string, res hostapi.WireCreateResult) uint64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sessionID = sessionID
	a.epoch = res.Epoch
	for _, ev := range res.Replay {
		a.renderLocked(ev)
	}
	if res.ReplayTo > a.lastSeq {
		a.lastSeq = res.ReplayTo
	}
	a.applyPartialLocked(res.Partial, nil, false)
	return res.ReplayTo
}

// applyResume reconciles the transcript with one session.resume reply (§4.4,
// §6.3): the epoch and cursor, the history the operator has not seen, the replay
// of an incremental resume, and the unfinished turn's partial. history is the
// already-paged transcript, or nil when the reply carried none. It returns the
// sequence the live stream continues from.
//
// It must not be called with mu held: the caller pages the history first.
func (a *attacher) applyResume(sessionID string, rr hostapi.WireResumeResult, history []hostapi.WireMessage) uint64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sessionID = sessionID
	if rr.Epoch != "" && rr.Epoch != a.epoch {
		// The host restarted the sequence (session reloaded or host restarted),
		// so the cursor and every reconstructed position belong to a stream that
		// no longer exists: discard them and rebuild from the history (§4.4).
		a.resetTranscriptLocked()
		a.epoch = rr.Epoch
	}
	rebuild := rr.History != nil
	if rebuild {
		// Full rebuild: the history page is authoritative (§4.4). The reply's
		// replay is never applied on top of it, and the partial supplies the
		// unfinished turn the history does not hold.
		a.renderHistoryLocked(history)
	} else {
		// Incremental resume: the replay covers afterSeq+1..replayTo and holds
		// nothing this client applied before.
		for _, ev := range rr.Replay {
			if ev.Seq != 0 && ev.Seq <= a.lastSeq {
				continue
			}
			a.renderLocked(ev)
		}
	}
	a.applyPartialLocked(rr.Partial, history, rebuild)
	if rr.ReplayTo > a.lastSeq {
		a.lastSeq = rr.ReplayTo
	}
	return rr.ReplayTo
}

// resetTranscriptLocked forgets every reconstructed position: the transcript is
// about to be rebuilt from an authoritative history, so the client re-anchors on
// the start of the stream. The caller holds mu.
func (a *attacher) resetTranscriptLocked() {
	a.tr = transcriptState{}
	a.lastSeq = 0
}

// renderHistoryLocked prints the part of the host's history snapshot the
// transcript does not hold yet. The line client is append-only, so a
// reconstruction appends exactly the missing messages: the walk starts at the
// watermark, and a message the live stream already drew is trimmed rather than
// repeated. The caller holds mu.
func (a *attacher) renderHistoryLocked(msgs []hostapi.WireMessage) {
	start := a.tr.historyRendered
	if start < 0 || start > len(msgs) {
		// A compaction that rewrote history leaves the watermark past the end of
		// the host's list. Everything the client printed is already gone from it,
		// so it re-anchors on the end and prints nothing here: the live
		// "[compacted …]" line is what explained the rewrite.
		start = len(msgs)
	}
	for _, msg := range msgs[start:] {
		a.renderHistoryMessageLocked(msg)
	}
	a.tr.historyRendered = len(msgs)
}

// renderHistoryMessageLocked prints one reconstructed history message, skipping
// the part the live stream already drew for the same message. The caller holds
// mu.
func (a *attacher) renderHistoryMessageLocked(msg hostapi.WireMessage) {
	switch msg.Role {
	case "assistant":
		text := contentText(msg.Content)
		if text != "" && a.tr.text != "" && strings.HasPrefix(text, a.tr.text) {
			// The live stream printed this message's head before the host
			// committed it: only the tail is missing.
			rest := text[len(a.tr.text):]
			a.tr.text = ""
			if rest == "" {
				return
			}
			fmt.Fprint(a.out, rest)
			a.atLineStart = strings.HasSuffix(rest, "\n")
			return
		}
	case "toolResult":
		if msg.ToolCallID != "" && a.tr.tools[msg.ToolCallID] == toolDrawEnded {
			// The outcome line is already on the transcript.
			return
		}
	}
	a.renderMessageLocked(msg)
}

// applyPartialLocked lays the unfinished turn's partial on top of the
// transcript (§4.4): only the part the operator has not seen, aligned by run id.
// The partial is authoritative for the unfinished turn, so it is also what
// repairs the text a dropped delta left behind. history is the reconstructed
// transcript and rebuild reports whether this is a history + partial rebuild:
// only a rebuild may add the run's user line, because only a rebuild owns the
// turn the operator has not seen from the start (the incremental and live paths
// treat partial.userPrompt as the alignment key alone). The caller holds mu.
func (a *attacher) applyPartialLocked(p *hostapi.WirePartial, history []hostapi.WireMessage, rebuild bool) {
	if p == nil || (p.RunID == "" && p.Text == "" && p.Thinking == "" && len(p.Tools) == 0) {
		// No unfinished turn: the next live delta starts a fresh message, and
		// nothing here can be aligned to a run this client is not tracking.
		return
	}
	if p.RunID != "" && p.RunID != a.tr.runID {
		// A run this client holds no live state for: the partial is the only
		// description of its unfinished turn, so start from an empty record.
		a.tr.startRun(p.RunID)
	}
	if rebuild && !a.tr.promptShown && promptInHistory(history, p) {
		// The transcript already carries the run's user message: the partial's
		// prompt must never be drawn again (§4.4).
		a.tr.promptShown = true
	}
	if rebuild && !a.tr.promptShown {
		// History does not carry the run's user message yet (the host commits it
		// between run.started and its next view refresh): add it once, by run id,
		// and never duplicate the last user message (§4.4).
		if text := strings.TrimSpace(partialPromptText(p)); text != "" {
			if !a.atLineStart {
				fmt.Fprint(a.out, "\n")
			}
			fmt.Fprintf(a.out, "> %s\n", text)
			a.atLineStart = true
			a.tr.promptShown = true
			if !a.tr.userCommitCounted {
				// The host commits this user message right after run.started, so
				// it owns the next history slot: count it so a later reconstruction
				// does not print it again.
				a.tr.historyRendered++
				a.tr.userCommitCounted = true
			}
		}
	}
	if text := p.Text; text != "" {
		a.applyPartialTextLocked(text)
	} else {
		// The partial streams no text for the current message: whatever the live
		// stream printed belongs to a message the host already committed.
		a.tr.text = ""
	}
	if p.Thinking != "" && !a.tr.thinking {
		// The working marker stands in for thinking text, exactly as the live
		// renderer draws it.
		if a.atLineStart {
			fmt.Fprint(a.out, "… ")
			a.atLineStart = false
		}
		a.tr.thinking = true
	}
	for _, tool := range p.Tools {
		a.applyPartialToolLocked(tool)
	}
}

// applyPartialTextLocked appends the part of the partial's authoritative message
// text the transcript does not hold yet. The transcript is append-only and the
// partial re-states the whole message, so appending it wholesale would print the
// already-visible text twice (§1.2 不丢不重, §4.4).
//
// The normal case is a plain extension: the partial starts with everything
// printed so far and only its tail is missing. The live stream is suspended from
// the moment a local overflow is announced until the reconstruction that repairs
// it completes (see installHandlers, render), so a surviving suffix can never be
// on the transcript ahead of the partial in normal flow. The remaining cases are
// therefore defensive: a partial that shrank (compaction folded the message, or
// the host reset it), one that repeats visible text out of order, or a disjoint
// restatement still append exactly what the operator has not seen and never
// repeat a visible character.
func (a *attacher) applyPartialTextLocked(text string) {
	printed := a.tr.text
	switch {
	case printed == "":
		// Nothing printed for this message yet: the partial is all of it.
		a.printPartialSegmentLocked(text)
	case strings.HasPrefix(text, printed):
		// The normal case: the partial extends what is on the transcript, so
		// only the remainder is missing.
		a.printPartialSegmentLocked(text[len(printed):])
	case strings.HasPrefix(printed, text):
		// The partial shrank (a compaction folded the message, or the host reset
		// it): everything it says is already on the transcript. Nothing is
		// printed; the shrink is recorded so the next extension aligns against
		// the host's current text.
	case strings.HasSuffix(text, printed):
		// Defensive (the F4 shape: a surviving tail printed out of order across
		// a gap, which the overflow suspension now prevents): the visible text is
		// the tail of the authoritative partial. Only its leading part is new,
		// and it starts on its own line so it is not glued onto the last line of
		// the tail that reached the transcript first. The tail is not reprinted.
		if !a.atLineStart {
			fmt.Fprint(a.out, "\n")
			a.atLineStart = true
		}
		a.printPartialSegmentLocked(text[:len(text)-len(printed)])
	case strings.Contains(printed, text):
		// The whole partial is already on the transcript, inside what the live
		// stream printed: nothing to add.
	default:
		// No prefix/suffix containment either way. Overlap as much of what is
		// already printed with the start of the partial as possible (the tail of
		// the visible text is the head of the authoritative one), so the
		// continuation is appended without repeating it; with no overlap at all
		// nothing can be duplicated, and the partial starts a new line.
		if overlap := overlapSuffixPrefix(printed, text); overlap > 0 {
			a.printPartialSegmentLocked(text[overlap:])
			break
		}
		if !a.atLineStart {
			fmt.Fprint(a.out, "\n")
			a.atLineStart = true
		}
		a.printPartialSegmentLocked(text)
	}
	a.tr.text = text
}

// printPartialSegmentLocked writes one not-yet-printed piece of the partial's
// text and tracks whether the transcript now sits at a line start. The caller
// holds mu.
func (a *attacher) printPartialSegmentLocked(seg string) {
	if seg == "" {
		return
	}
	fmt.Fprint(a.out, seg)
	a.atLineStart = strings.HasSuffix(seg, "\n")
}

// overlapSuffixPrefix returns the length of the longest suffix of printed that
// is a prefix of next: the part of the authoritative text the transcript already
// holds contiguously, so appending next[overlap:] repeats nothing.
func overlapSuffixPrefix(printed, next string) int {
	max := len(printed)
	if len(next) < max {
		max = len(next)
	}
	for n := max; n > 0; n-- {
		if strings.HasSuffix(printed, next[:n]) {
			return n
		}
	}
	return 0
}

// applyPartialToolLocked brings one tool call of the unfinished turn up to the
// state the partial reports, printing only the lines the transcript does not
// hold yet and remembering the name a later tool.end needs (tool.end carries the
// call id only). The caller holds mu.
func (a *attacher) applyPartialToolLocked(tool hostapi.WirePartialTool) {
	name := tool.Name
	if name == "" {
		name = "tool"
	}
	draw := a.tr.tools[tool.ID]
	if draw == toolDrawEnded {
		return
	}
	ended := tool.Status != "" && tool.Status != "running"
	switch {
	case ended && draw == toolDrawStarted:
		// The start line is already on the transcript: finish the card.
		fmt.Fprintf(a.out, "  ⚙ %s → %s\n", name, toolStatus(tool.Status))
		a.atLineStart = true
		a.setToolDrawLocked(tool.ID, toolDrawEnded)
	case ended:
		// The call finished while this client was not looking: the outcome line
		// is the same summary a committed tool result prints.
		if !a.atLineStart {
			fmt.Fprint(a.out, "\n")
		}
		fmt.Fprintf(a.out, "  ⚙ %s → %s\n", name, toolStatus(tool.Status))
		a.atLineStart = true
		a.setToolDrawLocked(tool.ID, toolDrawEnded)
	default:
		// Still running: its card was either drawn live already or is owed now.
		if draw == 0 {
			if !a.atLineStart {
				fmt.Fprint(a.out, "\n")
			}
			fmt.Fprintf(a.out, "  ⚙ %s\n", name)
			a.atLineStart = true
			a.setToolDrawLocked(tool.ID, toolDrawStarted)
		}
		if tool.ID != "" {
			if a.toolNames == nil {
				a.toolNames = map[string]string{}
			}
			a.toolNames[tool.ID] = name
		}
	}
}

// setToolDrawLocked records how far a tool call's card is drawn. A call with no
// id cannot be matched again, so it is not recorded. The caller holds mu.
func (a *attacher) setToolDrawLocked(id string, draw toolDraw) {
	if id == "" {
		return
	}
	if a.tr.tools == nil {
		a.tr.tools = map[string]toolDraw{}
	}
	a.tr.tools[id] = draw
}

// partialPromptText is the prompt text a partial carries: the raw prompt when the
// host reported one, otherwise the text of the structured content.
func partialPromptText(p *hostapi.WirePartial) string {
	if strings.TrimSpace(p.UserPrompt) != "" {
		return p.UserPrompt
	}
	return contentText(p.Content)
}

// promptInHistory reports whether the reconstructed transcript already ends with
// the unfinished turn's user message, in which case the partial's prompt must
// not be drawn again (§4.4). Only the last user message can be this turn's, so
// that is the one compared.
func promptInHistory(history []hostapi.WireMessage, p *hostapi.WirePartial) bool {
	want := strings.TrimSpace(partialPromptText(p))
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].Role != "user" {
			continue
		}
		return strings.TrimSpace(contentText(history[i].Content)) == want
	}
	return false
}

// toolStatus maps a partial tool status onto the outcome word the transcript
// uses for a tool result.
func toolStatus(status string) string {
	if status == "error" {
		return "error"
	}
	return "ok"
}

// noteEventLocked advances the client's event cursor to the highest sequence it
// has applied, so a later resync asks for exactly what it missed. The caller
// holds mu.
func (a *attacher) noteEventLocked(ev hostapi.WireEvent) {
	if ev.Seq == 0 {
		return
	}
	if a.sessionID != "" && ev.SessionID != "" && ev.SessionID != a.sessionID {
		return
	}
	if ev.Seq > a.lastSeq {
		a.lastSeq = ev.Seq
	}
}

// renderLocked is render's body for one live event. The caller holds mu:
// printing here keeps a delta from being interleaved with a permission question
// or a prompt.
func (a *attacher) renderLocked(ev hostapi.WireEvent) {
	a.noteEventLocked(ev)
	switch ev.Type {
	case hostapi.EventTypeTextDelta:
		var data hostapi.WireTextDeltaData
		if json.Unmarshal(ev.Data, &data) != nil {
			return
		}
		fmt.Fprint(a.out, data.Delta)
		a.atLineStart = strings.HasSuffix(data.Delta, "\n")
		a.tr.text += data.Delta
	case hostapi.EventTypeThinkingDelta:
		// Thinking is dimmed in a full UI; a line client shows a marker so the
		// user knows the model is working rather than hung.
		if a.atLineStart {
			fmt.Fprint(a.out, "… ")
			a.atLineStart = false
		}
		a.tr.thinking = true
	case hostapi.EventTypeToolStart:
		var data hostapi.WireToolStartData
		if json.Unmarshal(ev.Data, &data) != nil {
			return
		}
		a.toolNames[data.ID] = data.Name
		a.setToolDrawLocked(data.ID, toolDrawStarted)
		if !a.atLineStart {
			fmt.Fprint(a.out, "\n")
		}
		fmt.Fprintf(a.out, "  ⚙ %s\n", data.Name)
		a.atLineStart = true
	case hostapi.EventTypeToolEnd:
		var data hostapi.WireToolEndData
		if json.Unmarshal(ev.Data, &data) != nil {
			return
		}
		if data.ID != "" && a.tr.tools[data.ID] == toolDrawEnded {
			// The outcome line is already on the transcript (drawn from the
			// partial): printing it again would duplicate the card.
			return
		}
		a.setToolDrawLocked(data.ID, toolDrawEnded)
		// tool.end carries the call id only: the name comes from the tool.start
		// that opened it.
		name := a.toolNames[data.ID]
		delete(a.toolNames, data.ID)
		if name == "" {
			name = "tool"
		}
		status := "ok"
		if !data.OK {
			status = "error"
		}
		fmt.Fprintf(a.out, "  ⚙ %s → %s\n", name, status)
		a.atLineStart = true
	case hostapi.EventTypeCompaction:
		var data hostapi.WireCompactionEvent
		if json.Unmarshal(ev.Data, &data) != nil {
			return
		}
		fmt.Fprintf(a.out, "  [compacted %d → %d tokens]\n", data.TokensBefore, data.TokensAfter)
		a.atLineStart = true
	case hostapi.EventTypeTurnEnd:
		var data hostapi.WireTurnEndData
		if json.Unmarshal(ev.Data, &data) != nil {
			return
		}
		if !a.atLineStart {
			fmt.Fprint(a.out, "\n")
			a.atLineStart = true
		}
		// The host committed this turn's assistant message and its tool results
		// to history before publishing turn.end, so the transcript's watermark
		// moves past them and the unfinished turn's live state starts over.
		a.tr.historyRendered += 1 + len(data.Results)
		a.tr.commitSegment()
		if t := a.turn; t != nil && t.sessionID == ev.SessionID && a.eventIsForTurnLocked(t) {
			if data.Message.StopReason != "" {
				t.stopReason = data.Message.StopReason
			}
			if data.Message.ErrorMessage != "" {
				t.errorMessage = data.Message.ErrorMessage
			}
		}
	case hostapi.EventTypeDone:
		// done is the per-run settle point: it carries the run error and the
		// save warning, and it — not turn.end, which fires for every assistant
		// message in a tool loop — is what ends the turn and the observation.
		var data hostapi.WireDoneData
		_ = json.Unmarshal(ev.Data, &data)
		if t := a.turn; t != nil && t.sessionID == ev.SessionID && a.eventIsForTurnLocked(t) {
			t.settled = true
			t.doneErr = data.Error
			t.saveWarning = data.SaveWarning
			if out, ok := a.settleLocked(t); ok {
				a.sendOutcome(out)
			}
		}
		a.endObservationLocked()
	case hostapi.EventTypeSessionClosed:
		var data hostapi.WireSessionClosedData
		_ = json.Unmarshal(ev.Data, &data)
		if !a.atLineStart {
			fmt.Fprint(a.out, "\n")
		}
		fmt.Fprintf(a.out, "session closed: %s\n", data.Reason)
		a.atLineStart = true
		if a.sessionID == "" || ev.SessionID == "" || ev.SessionID == a.sessionID {
			// Terminal for the loop: the host finalized the session and dropped
			// it from its registry, so no prompt can succeed and an observed
			// turn cannot be adopted.
			a.sessionClosedReason = data.Reason
			select {
			case a.closedSig <- struct{}{}:
			default:
			}
		}
		if t := a.turn; t != nil && t.sessionID == ev.SessionID {
			t.settled = true
			t.closedReason = data.Reason
			if out, ok := a.settleLocked(t); ok {
				a.sendOutcome(out)
			}
		}
		a.endObservationLocked()
	case hostapi.EventTypeNotice:
		var data hostapi.WireNoticeData
		if json.Unmarshal(ev.Data, &data) != nil {
			return
		}
		if text := strings.TrimSpace(data.Text); text != "" {
			if !a.atLineStart {
				fmt.Fprint(a.out, "\n")
			}
			fmt.Fprintf(a.out, "  %s\n", text)
			a.atLineStart = true
		}
	case hostapi.EventTypeReloadNotice:
		var data hostapi.WireReloadNoticeData
		if json.Unmarshal(ev.Data, &data) != nil {
			return
		}
		if text := strings.TrimSpace(data.Text); text != "" {
			if !a.atLineStart {
				fmt.Fprint(a.out, "\n")
			}
			fmt.Fprintf(a.out, "  %s\n", text)
			a.atLineStart = true
		}
	case hostapi.EventTypeRunStarted:
		// Nothing to draw, but the run id is how done (which carries none) is
		// attributed to a turn: record it and adopt it for a queued submit.
		var data hostapi.WireRunStartedData
		if json.Unmarshal(ev.Data, &data) != nil {
			return
		}
		a.noteRunStartedLocked(ev.SessionID, data.RunID)
		// A run opens a new partial, and the host commits the run's user message
		// to history right after run.started (§4.4): count that slot now so a
		// later reconstruction does not print the user line again.
		a.tr.startRun(data.RunID)
		a.tr.historyRendered++
		a.tr.userCommitCounted = true
	case hostapi.EventTypeQueueUpdate,
		hostapi.EventTypeSubAgentProgress, hostapi.EventTypeSubAgentEnd,
		hostapi.EventTypeCompactionStart, hostapi.EventTypeCompactionProgress,
		hostapi.EventTypeTelemetry:
		// Nothing to draw in a line client; the authoritative transcript is on
		// disk and the busy ones are the TUI's business.
	default:
		// An unknown event type is ignored (forward compatibility, §4.4): never
		// an error and never a stream reset.
	}
}

// noteRunStartedLocked records the session's current run and adopts it for a
// turn that is waiting on a queued prompt. The caller holds mu.
func (a *attacher) noteRunStartedLocked(sessionID, runID string) {
	if runID == "" {
		return
	}
	if a.runIDs == nil {
		a.runIDs = map[string]string{}
	}
	a.runIDs[sessionID] = runID
	if t := a.turn; t != nil && t.sessionID == sessionID && t.runID == "" {
		// The submit was queued, so its reply carried no run id: the session's
		// next run is the one that turn is waiting for.
		t.runID = runID
	}
}

// eventIsForTurnLocked reports whether a run-scoped event of the turn's session
// belongs to t. done and turn.end carry no run id, so they are attributed
// through the session's current run: the done of the run that was already
// running when a queued prompt was accepted belongs to the earlier turn, and a
// done while a known different run is current cannot be the one t is waiting
// on. The caller holds mu.
func (a *attacher) eventIsForTurnLocked(t *turnState) bool {
	cur := a.runIDs[t.sessionID]
	if t.runID == "" && t.baselineRunID != "" && cur == t.baselineRunID {
		return false
	}
	if t.runID != "" && cur != "" && cur != t.runID {
		return false
	}
	return true
}

// renderMessageLocked prints one persisted transcript message on resume. The
// line client has no scrolling pane, so the transcript is flattened to the same
// shape the live renderer uses: a user line is quoted, assistant text reads as
// it does live, and a tool result becomes the one-line tool summary. The caller
// holds mu.
func (a *attacher) renderMessageLocked(msg hostapi.WireMessage) {
	switch msg.Role {
	case "user":
		text := strings.TrimRight(contentText(msg.Content), "\n")
		if text == "" {
			return
		}
		if !a.atLineStart {
			fmt.Fprint(a.out, "\n")
		}
		fmt.Fprintf(a.out, "> %s\n", text)
		a.atLineStart = true
	case "assistant":
		text := contentText(msg.Content)
		if text == "" {
			return
		}
		fmt.Fprint(a.out, text)
		a.atLineStart = strings.HasSuffix(text, "\n")
	case "toolResult":
		status := "ok"
		if msg.IsError {
			status = "error"
		}
		name := msg.ToolName
		if name == "" {
			name = "tool"
		}
		if !a.atLineStart {
			fmt.Fprint(a.out, "\n")
		}
		fmt.Fprintf(a.out, "  ⚙ %s → %s\n", name, status)
		a.atLineStart = true
	case "compaction":
		if !a.atLineStart {
			fmt.Fprint(a.out, "\n")
		}
		fmt.Fprintf(a.out, "  [compacted %d tokens]\n", msg.TokensBefore)
		a.atLineStart = true
	}
}

// contentText joins the text blocks of a wire content list. Thinking, images
// and tool calls are not part of a line client's transcript.
func contentText(blocks hostapi.WireContentList) string {
	var b strings.Builder
	for _, block := range blocks {
		if block.Type == "text" && block.Text != "" {
			b.WriteString(block.Text)
		}
	}
	return b.String()
}

// endObservationLocked ends a read-only observation exactly once and wakes the
// loop to adopt the session. Both done and session.closed can end it. The caller
// holds mu.
func (a *attacher) endObservationLocked() {
	if !a.observed {
		return
	}
	a.observed = false
	select {
	case a.observedSig <- struct{}{}:
	default:
	}
}
