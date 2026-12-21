// This file implements the client's SSE subscription stream
// (spec-host-standard-interface §4.4, §5.2, §6.3, §7.1): GET /v2/events, the
// `id:`/`data:`/`retry:`/comment line parser, routing every frame into the same
// event pipeline the socket feeds, the reconnect grace with Last-Event-ID, and
// resync.required as the terminal signal.
//
// The stream does not carry a second event model. Every frame's `data:` is one
// JSON-RPC message — an `event` notification, a reverse request — and reaches
// decodeEventNotification / handleServerRequest exactly as a socket frame
// would, so OnEvent/OnSessionEvent/OnControl and the reverse-request handlers
// behave identically on both transports (§9.4).
package hostclient

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/roberChen/pigo/internal/hostapi"
)

const (
	// defaultReconnectGrace is the SSE reconnect window when neither the
	// subscribe options nor Options set one: the host's own grace (§5.2).
	defaultReconnectGrace = time.Duration(hostapi.DefaultReconnectGraceMs) * time.Millisecond
	// initialReconnectBackoff and maxReconnectBackoff bound the delay between
	// reconnect attempts inside the grace window.
	initialReconnectBackoff = 250 * time.Millisecond
	maxReconnectBackoff     = 2 * time.Second
	// subscriptionCloseWait bounds how long Subscription.Close waits for its
	// stream goroutine to exit.
	subscriptionCloseWait = 2 * time.Second
)

// SubscribeOptions configures Subscribe. The subscription id comes from the
// session.create / session.resume answer: HTTP subscribes per session through
// GET /v2/events?subscription=<id> (§5.2). The socket transport has no use for
// Subscribe — its connection already delivers every event it is subscribed to.
type SubscribeOptions struct {
	// SubscriptionID is the subscription the host minted for this lease
	// (WireCreateResult.SubscriptionID / WireResumeResult.SubscriptionID).
	// Required: /v2/events accepts `subscription` only and never `afterSeq`.
	SubscriptionID string
	// SessionID is for diagnostics; events carry their own session id.
	SessionID string
	// Ticket is an optional short-lived event ticket from host.issueEventTicket.
	// It is only sent when WithoutBearer is set — a Bearer token always wins on
	// the host (§5.2).
	Ticket string
	// WithoutBearer opens the stream with ?ticket= and no Authorization header,
	// the browser/EventSource shape. Ticket is required when it is set. RPC
	// (including reverse-request replies) still uses the Bearer token: a ticket
	// is never valid on /v2/rpc.
	WithoutBearer bool
	// LastEventID resumes from "<epoch>:<seq>". Empty means "no header" — the
	// host then starts at replayTo+1, which is what a fresh session.resume
	// expects.
	LastEventID string
	// DisableReconnect stops the client from reopening a dropped stream. The
	// default (false) reopens it carrying Last-Event-ID, which is what the
	// host's reconnect grace is for (§5.2, §6.3).
	DisableReconnect bool
	// ReconnectGrace bounds the reconnect window. Zero uses
	// Options.ReconnectGrace, then 30s.
	ReconnectGrace time.Duration
	// OnResync is called when the host sends resync.required. The subscription
	// ends immediately after; the caller must session.resume for a new one. It
	// runs on the stream goroutine and must not block.
	OnResync func(hostapi.WireResyncRequiredData)
}

// Subscription is one GET /v2/events stream. Sequenced events enter the client's
// normal event pipeline (OnEvent/OnSessionEvent), control notifications its
// control pipeline (OnControl). Done closes when the stream ends for good — a
// resync, an exhausted reconnect grace, a refused stream or Close — never for a
// reconnect attempt inside the grace window.
type Subscription struct {
	c *Client

	subscriptionID string
	sessionID      string
	ticket         string
	withoutBearer  bool
	reconnect      bool
	grace          time.Duration
	onResync       func(hostapi.WireResyncRequiredData)

	ctx    context.Context
	cancel context.CancelFunc

	mu       sync.Mutex
	body     io.Closer
	epoch    string
	seq      uint64
	hasID    bool
	err      error
	closing  bool
	stopRead bool // stream.ready{eventsTruncated} or server.shutdown: do not reconnect
	resync   chan hostapi.WireResyncRequiredData

	done      chan struct{}
	doneOnce  sync.Once
	closeOnce sync.Once
}

// Subscribe opens the SSE event stream of one subscription (HTTP only). The
// context governs the subscription's lifetime: cancelling it is equivalent to
// Subscription.Close.
func (c *Client) Subscribe(ctx context.Context, opts SubscribeOptions) (*Subscription, error) {
	if c.hx == nil {
		return nil, errors.New("hostclient: Subscribe is only for the HTTP transport (a socket connection already delivers its own events)")
	}
	id := strings.TrimSpace(opts.SubscriptionID)
	if id == "" {
		return nil, errors.New("hostclient: Subscribe needs a SubscriptionID from session.create or session.resume")
	}
	if opts.WithoutBearer && opts.Ticket == "" {
		return nil, errors.New("hostclient: Subscribe with WithoutBearer needs a Ticket from host.issueEventTicket")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	grace := opts.ReconnectGrace
	if grace <= 0 {
		grace = c.opt.ReconnectGrace
	}
	if grace <= 0 {
		grace = defaultReconnectGrace
	}
	subCtx, cancel := context.WithCancel(ctx)
	s := &Subscription{
		c:              c,
		subscriptionID: id,
		sessionID:      opts.SessionID,
		ticket:         opts.Ticket,
		withoutBearer:  opts.WithoutBearer,
		reconnect:      !opts.DisableReconnect,
		grace:          grace,
		onResync:       opts.OnResync,
		ctx:            subCtx,
		cancel:         cancel,
		resync:         make(chan hostapi.WireResyncRequiredData, 1),
		done:           make(chan struct{}),
	}
	if epoch, seq, ok := parseEventID(opts.LastEventID); ok {
		s.epoch, s.seq, s.hasID = epoch, seq, true
	}
	c.mu.Lock()
	if c.closed {
		err := c.readErr
		c.mu.Unlock()
		cancel()
		if err == nil {
			err = errors.New("hostclient: connection closed")
		}
		return nil, err
	}
	if c.subs == nil {
		c.subs = make(map[*Subscription]struct{})
	}
	c.subs[s] = struct{}{}
	c.mu.Unlock()
	go s.run()
	return s, nil
}

// ID is the host's subscription id this stream drains.
func (s *Subscription) ID() string { return s.subscriptionID }

// SessionID is the session the subscription belongs to (diagnostics).
func (s *Subscription) SessionID() string { return s.sessionID }

// Done is closed once the stream ended for good.
func (s *Subscription) Done() <-chan struct{} { return s.done }

// Err reports why the stream ended: nil after resync.required (see ResyncCh),
// server.shutdown or Close; an error after a refused stream or an exhausted
// reconnect grace.
func (s *Subscription) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

// ResyncCh delivers the payload of the resync.required that ended the stream, if
// any. It is buffered (size 1), so the stream goroutine never blocks on a caller
// that only reads it after Done.
func (s *Subscription) ResyncCh() <-chan hostapi.WireResyncRequiredData { return s.resync }

// EventID is the last sequenced event position delivered on this stream
// ("<epoch>", seq, true); ok is false before the first sequenced event. It is
// what a reconnect sends as Last-Event-ID, and what a caller passes back into
// SubscribeOptions.LastEventID after a resync.
func (s *Subscription) EventID() (epoch string, seq uint64, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.epoch, s.seq, s.hasID
}

// Close ends the stream. It is idempotent and safe to call from any goroutine.
func (s *Subscription) Close() error {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closing = true
		body := s.body
		s.mu.Unlock()
		s.cancel()
		if body != nil {
			_ = body.Close()
		}
	})
	select {
	case <-s.done:
	case <-time.After(subscriptionCloseWait):
	}
	return nil
}

// sseEndKind classifies why one connection ended.
type sseEndKind int

const (
	// sseEndDropped is an unexpected stream end: reconnect inside the grace.
	sseEndDropped sseEndKind = iota
	// sseEndResync is resync.required: the caller must session.resume.
	sseEndResync
	// sseEndCleanTerminal is server.shutdown or a refused Last-Event-ID resume
	// that ended the stream without an error: no reconnect, no error.
	sseEndCleanTerminal
	// sseEndFatal is a refused stream (401/403/410/…) or a wrong content type.
	sseEndFatal
)

// sseEnd is the outcome of one stream connection.
type sseEnd struct {
	kind  sseEndKind
	err   error
	alive bool // the stream opened and produced at least one frame
}

// sseFrame accumulates one SSE event block until the blank line dispatches it
// (§5.2 frame rules: `id:` only on sequenced events, no `event:` field, `:`
// comments are the keep-alive, `retry:` is advisory).
type sseFrame struct {
	id    string
	event string
	data  [][]byte
	retry int
}

// addData appends one `data:` line. Multiple lines join with "\n" at dispatch
// time, as SSE specifies.
func (f *sseFrame) addData(value []byte) {
	if len(value) == 0 {
		f.data = append(f.data, nil)
		return
	}
	cp := make([]byte, len(value))
	copy(cp, value)
	f.data = append(f.data, cp)
}

// reset clears the frame for the next block.
func (f *sseFrame) reset() {
	f.id = ""
	f.event = ""
	f.retry = 0
	f.data = f.data[:0]
}

// dispatchFrame routes one complete SSE frame into the client's normal
// pipelines. It reports a terminal end when the frame ended the subscription.
func (s *Subscription) dispatchFrame(f *sseFrame) (sseEnd, bool) {
	if len(f.data) == 0 {
		// An id-only or comment-only block carries no message.
		return sseEnd{}, false
	}
	payload := bytes.Join(f.data, []byte("\n"))
	var msg inbound
	if err := json.Unmarshal(payload, &msg); err != nil {
		// A frame the client cannot decode is ignored, like an unknown event
		// type: a forward-compatible host must not be able to kill the stream
		// with a frame this client predates (§4.4 rule 6).
		return sseEnd{}, false
	}
	switch {
	case msg.Method != "" && inboundHasID(msg.ID):
		// A reverse request riding the stream (permission.request, ask.request).
		s.c.handleServerRequest(msg)
		return sseEnd{}, false
	case msg.Method != "":
		// An event notification. Anything that is not `method:"event"` is
		// ignored, exactly as the socket path ignores it.
		ev, ok := decodeEventNotification(msg)
		if !ok {
			return sseEnd{}, false
		}
		s.c.enqueueNotificationEvent(ev)
		if ev.IsControl() {
			return s.noteControl(ev)
		}
		// Only a sequenced event advances Last-Event-ID (§5.2); control
		// notifications, reverse requests and keep-alives never do.
		s.noteDelivered(f.id, ev)
		return sseEnd{}, false
	default:
		return sseEnd{}, false
	}
}

// noteControl handles the control notifications that end a stream. Everything
// else is delivered to OnControl and ignored here.
func (s *Subscription) noteControl(ev hostapi.WireEvent) (sseEnd, bool) {
	switch ev.Type {
	case hostapi.EventTypeStreamReady:
		var ready hostapi.WireStreamReadyData
		if err := json.Unmarshal(ev.Data, &ready); err == nil && ready.EventsTruncated {
			// The host refused the resume position: it follows with
			// resync.required and closes. Reconnecting would repeat the refusal.
			s.markStopRead()
		}
		return sseEnd{}, false
	case hostapi.EventTypeResyncRequired:
		var data hostapi.WireResyncRequiredData
		_ = json.Unmarshal(ev.Data, &data)
		select {
		case s.resync <- data:
		default:
		}
		if s.onResync != nil {
			s.onResync(data)
		}
		return sseEnd{kind: sseEndResync, alive: true}, true
	case hostapi.EventTypeServerShutdown:
		// The host is shutting down and ends the stream right after; a
		// reconnect would only find a closed listener.
		s.markStopRead()
		return sseEnd{}, false
	}
	return sseEnd{}, false
}

// noteDelivered advances the delivered event position. The SSE `id:` line is
// authoritative when present (it is the value the host would read back as
// Last-Event-ID); the event's own epoch/seq are the fallback.
func (s *Subscription) noteDelivered(frameID string, ev hostapi.WireEvent) {
	if !ev.IsSequenced() {
		return
	}
	epoch, seq := ev.Epoch, ev.Seq
	if e, n, ok := parseEventID(frameID); ok {
		epoch, seq = e, n
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if epoch != "" && epoch != s.epoch {
		// A new epoch restarts Seq at 1: never compare across epochs (§4.4).
		s.epoch, s.seq, s.hasID = epoch, seq, true
		return
	}
	if s.hasID && seq <= s.seq {
		return
	}
	if epoch != "" {
		s.epoch = epoch
	}
	s.seq, s.hasID = seq, true
}

// markStopRead records that the stream must not be reopened when it ends.
func (s *Subscription) markStopRead() {
	s.mu.Lock()
	s.stopRead = true
	s.mu.Unlock()
}

// isStopped reports whether Close or the caller's context ended the stream.
func (s *Subscription) isStopped() bool {
	s.mu.Lock()
	closing := s.closing
	s.mu.Unlock()
	return closing || s.ctx.Err() != nil
}

// stoppedForGood reports whether a stream end must not be retried.
func (s *Subscription) stoppedForGood() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopRead
}

// setErr records the terminal error.
func (s *Subscription) setErr(err error) {
	s.mu.Lock()
	s.err = err
	s.mu.Unlock()
}

// finish closes Done exactly once.
func (s *Subscription) finish() {
	s.doneOnce.Do(func() { close(s.done) })
}

// run owns one subscription for its whole life: open, consume, reconnect inside
// the grace, stop on resync/shutdown/Close/grace expiry.
func (s *Subscription) run() {
	defer func() {
		s.cancel()
		s.c.mu.Lock()
		delete(s.c.subs, s)
		s.c.mu.Unlock()
		s.finish()
	}()
	var (
		firstFailure time.Time
		attempt      int
	)
	for {
		if s.isStopped() {
			return
		}
		end := s.openAndConsume()
		if s.isStopped() {
			return
		}
		if end.alive {
			// The stream was live: the reconnect window restarts on the next
			// drop instead of inheriting the first failure's clock.
			firstFailure = time.Time{}
			attempt = 0
		}
		switch end.kind {
		case sseEndResync, sseEndCleanTerminal:
			return
		case sseEndFatal:
			s.setErr(end.err)
			return
		}
		if !s.reconnect {
			s.setErr(end.err)
			return
		}
		now := time.Now()
		if firstFailure.IsZero() {
			firstFailure = now
		}
		remaining := s.grace - now.Sub(firstFailure)
		if remaining <= 0 {
			if end.err != nil {
				s.setErr(fmt.Errorf("hostclient: event stream did not recover within %s: %w", s.grace, end.err))
			} else {
				s.setErr(fmt.Errorf("hostclient: event stream did not recover within %s", s.grace))
			}
			return
		}
		wait := reconnectBackoff(attempt)
		attempt++
		if wait > remaining {
			wait = remaining
		}
		timer := time.NewTimer(wait)
		select {
		case <-s.ctx.Done():
			timer.Stop()
			return
		case <-s.c.done:
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// reconnectBackoff is the delay before attempt n (0-based): 250ms doubling to
// 2s. The host's reconnect grace is 30s, so a stream that recovers does so
// promptly while a dead host costs at most a few requests per second.
func reconnectBackoff(attempt int) time.Duration {
	d := initialReconnectBackoff
	for i := 0; i < attempt && d < maxReconnectBackoff; i++ {
		d *= 2
	}
	if d > maxReconnectBackoff {
		d = maxReconnectBackoff
	}
	return d
}

// openAndConsume runs one connection attempt end to end.
func (s *Subscription) openAndConsume() sseEnd {
	resp, cancel, err := s.open()
	if err != nil {
		if s.isStopped() {
			return sseEnd{kind: sseEndCleanTerminal}
		}
		if terminalSSEError(err) {
			return sseEnd{kind: sseEndFatal, err: err}
		}
		return sseEnd{kind: sseEndDropped, err: err}
	}
	return s.consume(resp, cancel)
}

// open issues GET /v2/events?subscription=<id>[&ticket=<ticket>] with the
// credential of this subscription and, when a position is known, the
// Last-Event-ID header (§5.2). `afterSeq` is never sent: /v2/events rejects it.
func (s *Subscription) open() (*http.Response, context.CancelFunc, error) {
	u := s.c.hx.resolve(eventsPath)
	q := url.Values{}
	q.Set("subscription", s.subscriptionID)
	if s.withoutBearer && s.ticket != "" {
		q.Set("ticket", s.ticket)
	}
	u.RawQuery = q.Encode()

	ctx, cancel := context.WithCancel(s.ctx)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		cancel()
		return nil, nil, fmt.Errorf("hostclient: build event stream request: %w", err)
	}
	req.Header.Set("Accept", "text/event-stream")
	if !s.withoutBearer {
		req.Header.Set("Authorization", "Bearer "+s.c.hx.token)
		if lease := s.c.LeaseID(); lease != "" {
			req.Header.Set("X-Pigo-Lease", lease)
		}
	}
	if epoch, seq, ok := s.EventID(); ok {
		req.Header.Set("Last-Event-ID", fmt.Sprintf("%s:%d", epoch, seq))
	}

	resp, err := s.c.hx.client.Do(req)
	if err != nil {
		cancel()
		if s.isStopped() {
			return nil, nil, s.ctx.Err()
		}
		// A *url.Error's message embeds the full request URL, and with ticket
		// authentication that URL carries the ticket: scrub it (and, belt and
		// braces, the bearer token) before the error reaches the caller.
		werr := fmt.Errorf("hostclient: open event stream at %s: %w", s.c.hx.endpoint, err)
		return nil, nil, redactError(redactError(werr, s.ticket), s.c.hx.token)
	}
	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, maxStreamErrorBody))
		_ = resp.Body.Close()
		cancel()
		return nil, nil, redactError(redactError(s.c.httpStatusError(resp.StatusCode, data), s.ticket), s.c.hx.token)
	}
	if mt, _, merr := mime.ParseMediaType(resp.Header.Get("Content-Type")); merr != nil || mt != "text/event-stream" {
		_ = resp.Body.Close()
		cancel()
		return nil, nil, &badStreamContentType{got: resp.Header.Get("Content-Type")}
	}
	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		_ = resp.Body.Close()
		cancel()
		return nil, nil, s.ctx.Err()
	}
	s.body = resp.Body
	s.mu.Unlock()
	return resp, cancel, nil
}

// redactError replaces one secret in an error's message with "***" while
// keeping the unwrap chain intact, so errors.Is/As still see the original. It is
// how the ticket stays out of an error built from a request URL.
func redactError(err error, secret string) error {
	if err == nil || secret == "" || !strings.Contains(err.Error(), secret) {
		return err
	}
	return &redactedError{msg: strings.ReplaceAll(err.Error(), secret, "***"), err: err}
}

// redactedError is an error whose message had a secret redacted.
type redactedError struct {
	msg string
	err error
}

func (e *redactedError) Error() string { return e.msg }
func (e *redactedError) Unwrap() error { return e.err }

// badStreamContentType reports a 200 stream response whose Content-Type is not
// text/event-stream: the endpoint is not an SSE stream, so retrying it is
// pointless.
type badStreamContentType struct{ got string }

func (e *badStreamContentType) Error() string {
	return fmt.Sprintf("hostclient: event stream answered with Content-Type %q, want text/event-stream", e.got)
}

// terminalSSEError reports whether an open failure must not be retried: a
// scope/auth refusal, a gone subscription, a bad request, a wrong content type.
// Rate limiting and server-side 5xx are the transient cases the grace is for.
func terminalSSEError(err error) bool {
	var se *ErrHTTPStatus
	if errors.As(err, &se) {
		switch se.Status {
		case http.StatusTooManyRequests, http.StatusInternalServerError,
			http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return false
		}
		return true
	}
	var ct *badStreamContentType
	return errors.As(err, &ct)
}

// consume reads one stream until it ends: EOF, a terminal control frame, a read
// failure or Close.
func (s *Subscription) consume(resp *http.Response, cancel context.CancelFunc) sseEnd {
	defer func() {
		_ = resp.Body.Close()
		cancel()
		s.mu.Lock()
		if s.body == resp.Body {
			s.body = nil
		}
		s.mu.Unlock()
	}()
	br := bufio.NewReaderSize(resp.Body, readBufferBytes)
	var (
		frame sseFrame
		alive bool
	)
	for {
		line, err := readLine(br, int(s.c.maxLine.Load()))
		if err != nil {
			switch {
			case s.isStopped():
				return sseEnd{kind: sseEndCleanTerminal, alive: alive}
			case s.stoppedForGood():
				// The host said the stream is over (server.shutdown, or a
				// refused resume that should have sent resync.required).
				return sseEnd{kind: sseEndCleanTerminal, alive: alive}
			case errors.Is(err, io.EOF):
				return sseEnd{kind: sseEndDropped, alive: alive,
					err: errors.New("hostclient: event stream closed by the host")}
			default:
				return sseEnd{kind: sseEndDropped, alive: alive,
					err: fmt.Errorf("hostclient: read event stream: %w", err)}
			}
		}
		if len(line) == 0 {
			// A blank line dispatches the frame (SSE framing).
			end, done := s.dispatchFrame(&frame)
			if done {
				end.alive = end.alive || alive
				return end
			}
			if len(frame.data) > 0 {
				alive = true
			}
			frame.reset()
			continue
		}
		if line[0] == ':' {
			// A comment line: the host's keep-alive (`: ping`). It carries no
			// message and never touches Last-Event-ID.
			continue
		}
		field, value := splitSSEField(line)
		switch field {
		case "data":
			frame.addData(value)
		case "id":
			if !bytes.ContainsRune(value, 0) {
				frame.id = string(value)
			}
		case "event":
			frame.event = string(value)
		case "retry":
			if n, perr := strconv.Atoi(strings.TrimSpace(string(value))); perr == nil && n >= 0 {
				frame.retry = n
			}
		default:
			// Unknown fields are ignored (SSE).
		}
	}
}

// splitSSEField splits one SSE line into its field name and value. Per the SSE
// grammar a single leading space after the colon is part of the framing, not
// the value.
func splitSSEField(line []byte) (string, []byte) {
	i := bytes.IndexByte(line, ':')
	if i < 0 {
		return string(line), nil
	}
	value := line[i+1:]
	if len(value) > 0 && value[0] == ' ' {
		value = value[1:]
	}
	return string(line[:i]), value
}

// parseEventID parses the `<epoch>:<seq>` form of an SSE id and of
// Last-Event-ID. Anything malformed is reported as not parsed.
func parseEventID(raw string) (epoch string, seq uint64, ok bool) {
	i := strings.LastIndex(raw, ":")
	if i <= 0 || i == len(raw)-1 {
		return "", 0, false
	}
	n, err := strconv.ParseUint(raw[i+1:], 10, 64)
	if err != nil {
		return "", 0, false
	}
	return raw[:i], n, true
}
