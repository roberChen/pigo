package hostmanager

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/agenttool"
	runcli "github.com/roberChen/pigo/internal/cli/run"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/provider"
	"github.com/roberChen/pigo/internal/runtime"
)

// transcriptTestHost adds only the optional capability; fakeHost itself stays
// unchanged, as do every other existing manager fake.
type transcriptTestHost struct {
	*fakeHost
	mu       sync.Mutex
	fn       func(context.Context, string, string, agentcore.SubAgentTranscriptQuery) (agentcore.SubAgentTranscriptSnapshot, error)
	calls    int
	sessions []string
	ids      []string
	queries  []agentcore.SubAgentTranscriptQuery
}

func (h *transcriptTestHost) SubAgentTranscript(ctx context.Context, sessionID, id string, q agentcore.SubAgentTranscriptQuery) (agentcore.SubAgentTranscriptSnapshot, error) {
	h.mu.Lock()
	h.calls++
	h.sessions = append(h.sessions, sessionID)
	h.ids = append(h.ids, id)
	h.queries = append(h.queries, q)
	fn := h.fn
	h.mu.Unlock()
	if fn != nil {
		return fn(ctx, sessionID, id, q)
	}
	return agentcore.SubAgentTranscriptSnapshot{
		ID: id, Instance: 7, Description: "desc", Activity: "working", Tokens: 11,
		StartedAt: time.Unix(1700000000, 0).UTC(), Rev: 3, Pinned: q.Pin,
		Blocks: []agentcore.SubAgentTranscriptBlock{{Seq: 1, Rev: 3, Kind: "text", Text: "complete"}},
	}, nil
}

func (h *transcriptTestHost) set(fn func(context.Context, string, string, agentcore.SubAgentTranscriptQuery) (agentcore.SubAgentTranscriptSnapshot, error)) {
	h.mu.Lock()
	h.fn = fn
	h.mu.Unlock()
}

func (h *transcriptTestHost) lastQuery() agentcore.SubAgentTranscriptQuery {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.queries) == 0 {
		return agentcore.SubAgentTranscriptQuery{}
	}
	return h.queries[len(h.queries)-1]
}

func (h *transcriptTestHost) callCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.calls
}

// transcriptFactory preserves fakeFactory's concrete return type while giving
// each session its own optional-capability wrapper.
type transcriptFactory struct {
	mu   sync.Mutex
	host *transcriptTestHost
}

func (f *transcriptFactory) NewSession(_ context.Context, cfg SessionConfig) (agenthost.Host, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.host = &transcriptTestHost{fakeHost: newFakeHost(cfg.Cwd)}
	return f.host, nil
}

func (f *transcriptFactory) current() *transcriptTestHost {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.host
}

func (f *transcriptFactory) set(fn func(context.Context, string, string, agentcore.SubAgentTranscriptQuery) (agentcore.SubAgentTranscriptSnapshot, error)) {
	f.current().set(fn)
}

func (f *transcriptFactory) lastQuery() agentcore.SubAgentTranscriptQuery {
	return f.current().lastQuery()
}

func (f *transcriptFactory) callCount() int { return f.current().callCount() }

// transcriptFixture installs the optional host on every newly created session.
func transcriptFixture(t *testing.T, mutate ...func(*Config)) (*fixture, *transcriptFactory) {
	t.Helper()
	factory := &transcriptFactory{}
	f := newFixture(t, append([]func(*Config){func(cfg *Config) {
		cfg.Factory = factory
	}}, mutate...)...)
	// The factory resolves the current host lazily after each test creates its
	// session; its forwarding methods keep the test call sites concise.
	return f, factory
}

func transcriptParams(sessionID string) hostapi.WireSubAgentTranscriptParams {
	return hostapi.WireSubAgentTranscriptParams{SessionID: sessionID, ID: "job-1"}
}

func transcriptCall(t *testing.T, f *fixture, lease string, p hostapi.WireSubAgentTranscriptParams) (hostapi.WireSubAgentTranscriptResult, error) {
	t.Helper()
	res, err := f.call(lease, hostapi.MethodSessionSubagentTranscript, p)
	if err != nil {
		return hostapi.WireSubAgentTranscriptResult{}, err
	}
	out, ok := res.(hostapi.WireSubAgentTranscriptResult)
	if !ok {
		t.Fatalf("transcript returned %T, want WireSubAgentTranscriptResult", res)
	}
	return out, nil
}

func transcriptWireError(t *testing.T, err error) *hostapi.WireError {
	t.Helper()
	var we *hostapi.WireError
	if !errors.As(err, &we) {
		t.Fatalf("error %v is %T, want *WireError", err, err)
	}
	return we
}

func transcriptReason(t *testing.T, we *hostapi.WireError) string {
	t.Helper()
	var data map[string]string
	if err := json.Unmarshal(we.Data, &data); err != nil {
		t.Fatalf("error data %q is invalid: %v", we.Data, err)
	}
	return data["reason"]
}

func TestManagerSubAgentTranscriptSuccessAuthorizationAndQuery(t *testing.T) {
	f, th := transcriptFixture(t)
	owner := f.localLease()
	sid := f.create(owner).Session.ID

	p := transcriptParams(sid)
	// An explicit page may exceed the 1 MiB default up to MaxHistoryPageBytes.
	p.Rev, p.Instance, p.PageBytes = 2, 7, 2<<20
	p.WatchID, p.Pin, p.Release, p.PinSeq = "watch", true, true, 19
	p.Known = make([]hostapi.WireSubAgentBlockVersion, hostapi.SubAgentTranscriptKnownMax+3)
	for i := range p.Known {
		p.Known[i].Seq = i + 1
	}
	got, err := transcriptCall(t, f, owner, p)
	if err != nil {
		t.Fatalf("owner transcript: %v", err)
	}
	if got.ID != "job-1" || got.Instance != 7 || !got.Pinned || got.Blocks == nil || got.Blocks[0].Text != "complete" {
		t.Fatalf("owner result = %+v", got)
	}
	q := th.lastQuery()
	if q.PageBytes != 2<<20 || q.PinSeq != 19 || !q.Pin || !q.Release || q.Instance != 7 || q.Rev != 2 {
		t.Fatalf("forwarded query = %+v", q)
	}
	if len(q.Known) != hostapi.SubAgentTranscriptKnownMax || q.Known[0].Seq != 4 || q.Known[len(q.Known)-1].Seq != len(p.Known) {
		t.Fatalf("Known tail = %+v, want final %d entries", q.Known, hostapi.SubAgentTranscriptKnownMax)
	}

	observer := f.hello(f.m.NewHTTPPrincipal("observer", hostapi.RoleObserver, hostapi.CapHistory))
	f.m.session(sid).addObserver(observer)
	if _, err := transcriptCall(t, f, observer, transcriptParams(sid)); err != nil {
		t.Fatalf("observer+history transcript: %v", err)
	}
	plainObserver := f.hello(f.m.NewHTTPPrincipal("plain-observer", hostapi.RoleObserver))
	before := th.callCount()
	_, err = transcriptCall(t, f, plainObserver, transcriptParams(sid))
	if we := transcriptWireError(t, err); we.Code != hostapi.ErrCodeForbidden {
		t.Fatalf("plain observer code = %d (%v), want ERR_FORBIDDEN", we.Code, err)
	}
	if after := th.callCount(); after != before {
		t.Fatal("authorization failure reached the optional host")
	}
}

func TestManagerSubAgentTranscriptValidationIsSideEffectFree(t *testing.T) {
	f, th := transcriptFixture(t)
	lease := f.localLease()
	sid := f.create(lease).Session.ID
	cases := []struct {
		name   string
		params hostapi.WireSubAgentTranscriptParams
		want   string
	}{
		{"empty object", hostapi.WireSubAgentTranscriptParams{}, "sessionId is required"},
		{"bad session", hostapi.WireSubAgentTranscriptParams{SessionID: "../bad", ID: "job"}, "sessionId is not a valid session identifier"},
		{"missing id", hostapi.WireSubAgentTranscriptParams{SessionID: sid}, "id is required"},
		{"long id", hostapi.WireSubAgentTranscriptParams{SessionID: sid, ID: strings.Repeat("i", hostapi.SubAgentTranscriptMaxIDBytes+1)}, "id is too long"},
		{"long watch", hostapi.WireSubAgentTranscriptParams{SessionID: sid, ID: "job", WatchID: strings.Repeat("w", hostapi.SubAgentTranscriptMaxWatchIDBytes+1)}, "watchId is too long"},
		{"long cursor", hostapi.WireSubAgentTranscriptParams{SessionID: sid, ID: "job", Cursor: strings.Repeat("c", hostapi.SubAgentTranscriptMaxCursorBytes+1)}, "cursor is too long"},
		{"negative page", hostapi.WireSubAgentTranscriptParams{SessionID: sid, ID: "job", PageBytes: -1}, "pageBytes must be non-negative"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := transcriptCall(t, f, lease, tc.params)
			we := transcriptWireError(t, err)
			if we.Code != hostapi.CodeInvalidParams || we.Message != tc.want {
				t.Fatalf("error = %+v, want INVALID_PARAMS %q", we, tc.want)
			}
		})
	}
	if got := th.callCount(); got != 0 {
		t.Fatalf("invalid calls reached host %d times", got)
	}

	// Decode failures use the same side-effect-free INVALID_PARAMS path.
	if _, err := f.m.Call(context.Background(), lease, hostapi.MethodSessionSubagentTranscript, json.RawMessage(`[]`)); errCodeOf(t, err) != hostapi.CodeInvalidParams {
		t.Fatalf("array params error = %v", err)
	}
}

func TestManagerSubAgentTranscriptErrorMatrix(t *testing.T) {
	cases := []struct {
		name   string
		err    error
		code   int
		reason string
	}{
		{"not found", agentcore.ErrNoSuchSubAgent, hostapi.ErrCodeNotFound, hostapi.SubAgentReasonNotFound},
		{"cursor expired", agentcore.ErrTranscriptCursorExpired, hostapi.ErrCodeNotFound, hostapi.SubAgentReasonCursorExpired},
		{"too large", agentcore.ErrTranscriptTooLarge, hostapi.ErrCodePayloadTooLarge, hostapi.SubAgentReasonPayloadTooLarge},
		{"unsupported", agenthost.ErrTranscriptUnsupported, hostapi.ErrCodeUnsupported, ""},
		{"forbidden", agenthost.ErrTranscriptForbidden, hostapi.ErrCodeForbidden, ""},
		{"closed", agenthost.ErrClosed, hostapi.ErrCodeClosed, ""},
		{"cancelled", context.Canceled, hostapi.ErrCodeCancelled, ""},
		{"deadline", context.DeadlineExceeded, hostapi.ErrCodeDeadline, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, th := transcriptFixture(t)
			lease := f.localLease()
			sid := f.create(lease).Session.ID
			th.set(func(context.Context, string, string, agentcore.SubAgentTranscriptQuery) (agentcore.SubAgentTranscriptSnapshot, error) {
				return agentcore.SubAgentTranscriptSnapshot{}, tc.err
			})
			_, err := transcriptCall(t, f, lease, transcriptParams(sid))
			we := transcriptWireError(t, err)
			if we.Code != tc.code {
				t.Fatalf("code = %d (%v), want %d", we.Code, err, tc.code)
			}
			if tc.reason != "" && transcriptReason(t, we) != tc.reason {
				t.Fatalf("reason = %q, want %q", transcriptReason(t, we), tc.reason)
			}
		})
	}

	t.Run("host without optional capability", func(t *testing.T) {
		f := newFixture(t) // ordinary fakeHost intentionally lacks the method
		lease := f.localLease()
		sid := f.create(lease).Session.ID
		_, err := transcriptCall(t, f, lease, transcriptParams(sid))
		if code := errCodeOf(t, err); code != hostapi.ErrCodeUnsupported {
			t.Fatalf("code = %d, want ERR_UNSUPPORTED", code)
		}
	})

	t.Run("unknown session", func(t *testing.T) {
		f, _ := transcriptFixture(t)
		lease := f.localLease()
		_, err := transcriptCall(t, f, lease, transcriptParams("s-unknown"))
		if code := errCodeOf(t, err); code != hostapi.ErrCodeNotFound {
			t.Fatalf("code = %d, want NOT_FOUND", code)
		}
	})

	t.Run("closing session remains readable until finalization", func(t *testing.T) {
		f, th := transcriptFixture(t, func(cfg *Config) { cfg.SessionCloseGrace = 30 * time.Millisecond })
		lease := f.localLease()
		sid := f.create(lease).Session.ID
		release := th.current().blockClose()
		_, err := f.call(lease, hostapi.MethodSessionClose, hostapi.WireSessionIDParams{SessionID: sid})
		if code := errCodeOf(t, err); code != hostapi.ErrCodeDeadline {
			t.Fatalf("close past grace code = %d, want deadline", code)
		}
		if _, err := transcriptCall(t, f, lease, transcriptParams(sid)); err != nil {
			t.Fatalf("transcript while closing: %v", err)
		}
		release()
		waitFor(t, func() bool { return f.m.session(sid) == nil })
		_, err = transcriptCall(t, f, lease, transcriptParams(sid))
		if code := errCodeOf(t, err); code != hostapi.ErrCodeNotFound {
			t.Fatalf("transcript after finalization code = %d, want NOT_FOUND", code)
		}
	})
}

func TestManagerSubAgentTranscriptBudgetsFramesAndRelease(t *testing.T) {
	const frameLimit = 70000
	f, th := transcriptFixture(t, func(cfg *Config) {
		cfg.Limits.MaxFrameBytes = frameLimit
		cfg.Limits.MaxHistoryPageBytes = 1 << 20
	})
	lease := f.localLease()
	sid := f.create(lease).Session.ID

	t.Run("default page is frame bounded", func(t *testing.T) {
		_, err := transcriptCall(t, f, lease, transcriptParams(sid))
		if err != nil {
			t.Fatal(err)
		}
		if got, want := th.lastQuery().PageBytes, frameLimit-hostapi.SubAgentTranscriptFrameReserve; got != want {
			t.Fatalf("default PageBytes = %d, want %d", got, want)
		}
	})

	t.Run("max cursor and real response ids fit", func(t *testing.T) {
		for _, idLen := range []int{24, 64} {
			p := transcriptParams(sid)
			p.Cursor = strings.Repeat("c", hostapi.SubAgentTranscriptMaxCursorBytes)
			p.PageBytes = frameLimit
			res, err := transcriptCall(t, f, lease, p)
			if err != nil {
				t.Fatalf("id length %d: %v", idLen, err)
			}
			raw, _ := json.Marshal(res)
			id, _ := json.Marshal(strings.Repeat("i", idLen))
			frame, _ := json.Marshal(hostapi.SuccessResponse(id, raw))
			if len(frame)+1 > frameLimit {
				t.Fatalf("id length %d response = %d bytes, limit %d", idLen, len(frame)+1, frameLimit)
			}
			// Cursor continuation must use the clamped page argument, while the
			// manager does not reject it merely because that cursor is long.
			if got := th.lastQuery().PageBytes; got != frameLimit-hostapi.SubAgentTranscriptFrameReserve {
				t.Fatalf("cursor PageBytes = %d", got)
			}
		}
	})

	t.Run("fake over page is rejected not truncated", func(t *testing.T) {
		th.set(func(context.Context, string, string, agentcore.SubAgentTranscriptQuery) (agentcore.SubAgentTranscriptSnapshot, error) {
			return agentcore.SubAgentTranscriptSnapshot{ID: "job-1", Blocks: []agentcore.SubAgentTranscriptBlock{{Seq: 1, Kind: "text", Text: strings.Repeat("x", 80<<10)}}}, nil
		})
		p := transcriptParams(sid)
		p.PageBytes = 1
		_, err := transcriptCall(t, f, lease, p)
		we := transcriptWireError(t, err)
		if we.Code != hostapi.ErrCodePayloadTooLarge || transcriptReason(t, we) != hostapi.SubAgentReasonPayloadTooLarge {
			t.Fatalf("over-page error = %+v", we)
		}
		// Cursor responses intentionally skip the new-request page comparison;
		// use a body that still fits the independent whole-frame hard check.
		th.set(func(context.Context, string, string, agentcore.SubAgentTranscriptQuery) (agentcore.SubAgentTranscriptSnapshot, error) {
			return agentcore.SubAgentTranscriptSnapshot{ID: "job-1", Blocks: []agentcore.SubAgentTranscriptBlock{{Seq: 1, Kind: "text", Text: strings.Repeat("x", 4096)}}}, nil
		})
		p.Cursor = "cursor"
		if _, err := transcriptCall(t, f, lease, p); err != nil {
			t.Fatalf("cursor over current page should use its snapshot budget: %v", err)
		}
	})

	t.Run("pathological frame rejects before host call", func(t *testing.T) {
		small, thSmall := transcriptFixture(t, func(cfg *Config) {
			cfg.Limits.MaxFrameBytes = hostapi.SubAgentTranscriptFrameReserve
		})
		smallLease := small.localLease()
		smallSID := small.create(smallLease).Session.ID
		before := thSmall.callCount()
		_, err := transcriptCall(t, small, smallLease, transcriptParams(smallSID))
		if we := transcriptWireError(t, err); we.Code != hostapi.ErrCodePayloadTooLarge || transcriptReason(t, we) != hostapi.SubAgentReasonPayloadTooLarge {
			t.Fatalf("tiny-frame error = %+v", we)
		}
		if thSmall.callCount() != before {
			t.Fatal("pathological frame limit reached host")
		}
	})

	t.Run("release short circuits body construction", func(t *testing.T) {
		th.set(func(_ context.Context, _ string, _ string, q agentcore.SubAgentTranscriptQuery) (agentcore.SubAgentTranscriptSnapshot, error) {
			if !q.Release || q.PinSeq != 99 || q.WatchID != "watch-release" {
				t.Fatalf("release query = %+v", q)
			}
			return agentcore.SubAgentTranscriptSnapshot{ID: "job-1", Blocks: []agentcore.SubAgentTranscriptBlock{}}, nil
		})
		p := transcriptParams(sid)
		p.Release, p.WatchID, p.PinSeq = true, "watch-release", 99
		res, err := transcriptCall(t, f, lease, p)
		if err != nil || res.Blocks == nil || len(res.Blocks) != 0 {
			t.Fatalf("Release = (%+v, %v), want empty non-nil blocks", res, err)
		}
	})
}

func TestManagerSubAgentTranscriptRealRuntimePaging(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	const frameLimit = 70000
	f, th := transcriptFixture(t, func(cfg *Config) {
		cfg.Limits.MaxFrameBytes = frameLimit
		cfg.Limits.MaxHistoryPageBytes = 1 << 20
	})
	lease := f.localLease()
	sid := f.create(lease).Session.ID
	jobs := runtime.NewSubAgentJobs()
	t.Cleanup(jobs.ShutdownTranscript)
	// Install the real registry only after session creation so the fixture's
	// normal close/finalization behavior remains unchanged.
	th.current().set(func(ctx context.Context, _, id string, q agentcore.SubAgentTranscriptQuery) (agentcore.SubAgentTranscriptSnapshot, error) {
		return jobs.Transcript(ctx, id, q)
	})

	if _, err := transcriptCall(t, f, lease, transcriptParams(sid)); err == nil || errCodeOf(t, err) != hostapi.ErrCodeNotFound {
		t.Fatalf("empty real registry error = %v, want sub-agent NOT_FOUND", err)
	}
	jobID := startManagerTranscriptJob(t, jobs, strings.Repeat("large body <>& ", 10000))
	p := transcriptParams(sid)
	p.ID, p.PageBytes = jobID, 1 // clamped up to 64 KiB, then runtime pages for real
	p.WatchID, p.Pin, p.PinSeq = "watch-pages", true, 1
	var (
		pageCount int
		fragments int
	)
	for {
		page, err := transcriptCall(t, f, lease, p)
		if err != nil {
			t.Fatalf("real transcript page %d: %v", pageCount, err)
		}
		pageCount++
		fragments += len(page.Blocks)
		if page.ID != jobID || page.Blocks == nil {
			t.Fatalf("page %d identity/blocks = %+v", pageCount, page)
		}
		raw, _ := json.Marshal(page)
		for _, idLen := range []int{24, 64} {
			id, _ := json.Marshal(strings.Repeat("i", idLen))
			frame, _ := json.Marshal(hostapi.SuccessResponse(id, raw))
			if len(frame)+1 > frameLimit {
				t.Fatalf("page %d id %d frame = %d bytes, limit %d", pageCount, idLen, len(frame)+1, frameLimit)
			}
		}
		if len(p.Cursor) > 0 {
			// The cursor pins its original budget even when the continuation
			// requests a much larger PageBytes value.
			p.PageBytes = 1 << 30
		}
		if !page.HasMore {
			if page.NextCursor != "" {
				t.Fatalf("last page cursor = %q", page.NextCursor)
			}
			break
		}
		if page.NextCursor == "" || len(page.NextCursor) > hostapi.SubAgentTranscriptMaxCursorBytes {
			t.Fatalf("page %d cursor = %q (length %d)", pageCount, page.NextCursor, len(page.NextCursor))
		}
		p.Cursor, p.Rev, p.Instance, p.Known = page.NextCursor, 999, 999, nil
		if pageCount > 100 {
			t.Fatal("real transcript did not finish within 100 pages")
		}
	}
	if pageCount < 2 || fragments < 2 {
		t.Fatalf("large real transcript produced %d pages / %d fragments, want paging", pageCount, fragments)
	}
	if got := th.lastQuery(); got.PageBytes != frameLimit-hostapi.SubAgentTranscriptFrameReserve {
		t.Fatalf("continuation PageBytes = %d, want manager cap (runtime ignores it)", got.PageBytes)
	}
}

func startManagerTranscriptJob(t *testing.T, jobs *runtime.SubAgentJobs, body string) string {
	t.Helper()
	tool := runtime.NewSubAgentTool(runtime.SubAgentSpec{
		Name: "task", Description: "large transcript", Jobs: jobs,
		NewRunConfig: func() runtime.RunConfig {
			return runtime.RunConfig{LoopConfig: runtime.LoopConfig{
				Model: "manager-transcript-test",
				Stream: provider.StreamFn(func(ctx context.Context, _ string, _ provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
					final := agentcore.AssistantMessage{
						RoleField: agentcore.RoleAssistant, StopReason: agentcore.StopReasonEndTurn,
						Content: agentcore.ContentList{agentcore.NewTextContent(body)},
					}
					stream := provider.NewAssistantMessageEventStream(3)
					go func() {
						_ = stream.Emit(ctx, provider.StreamStartEvent{Partial: agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant}})
						_ = stream.Emit(ctx, provider.StreamTextEvent{Partial: final})
						_ = stream.Emit(ctx, provider.StreamDoneEvent{Message: final})
						stream.Close()
					}()
					return stream, nil
				}),
			}, Batch: agenttool.BatchConfig{ToolExecutorConfig: agenttool.ToolExecutorConfig{Registry: runcli.ToolRegistry(nil)}}}
		},
	})
	result, err := tool.Execute(context.Background(), "manager-transcript-job", json.RawMessage(`{"mode":"sync","prompt":"generate"}`), nil)
	if err != nil {
		t.Fatalf("real sub-agent tool: %v", err)
	}
	if !strings.Contains(agentcore.ContentToText(result.Content), "large body") {
		t.Fatalf("real sub-agent result = %+v", result)
	}
	return "manager-transcript-job"
}

func TestManagerSubAgentTranscriptConcurrentPollsDoNotBlockRun(t *testing.T) {
	f, th := transcriptFixture(t)
	lease := f.localLease()
	sid := f.create(lease).Session.ID
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	th.set(func(context.Context, string, string, agentcore.SubAgentTranscriptQuery) (agentcore.SubAgentTranscriptSnapshot, error) {
		once.Do(func() { close(started) })
		<-release
		return agentcore.SubAgentTranscriptSnapshot{ID: "job-1", Blocks: []agentcore.SubAgentTranscriptBlock{}}, nil
	})
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for i := 0; i < cap(errs); i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := transcriptCall(t, f, lease, transcriptParams(sid))
			errs <- err
		}()
	}
	<-started
	stateDone := make(chan error, 1)
	go func() {
		_, err := f.call(lease, hostapi.MethodSessionState, hostapi.WireSessionIDParams{SessionID: sid})
		stateDone <- err
	}()
	select {
	case err := <-stateDone:
		if err != nil {
			t.Fatalf("concurrent session.state: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("four blocked transcript polls blocked the normal host read")
	}
	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent transcript poll: %v", err)
		}
	}
}

func TestManagerSubAgentTranscriptCancellationThroughCall(t *testing.T) {
	f, th := transcriptFixture(t)
	lease := f.localLease()
	sid := f.create(lease).Session.ID
	started := make(chan struct{})
	th.set(func(ctx context.Context, _, _ string, _ agentcore.SubAgentTranscriptQuery) (agentcore.SubAgentTranscriptSnapshot, error) {
		close(started)
		<-ctx.Done()
		return agentcore.SubAgentTranscriptSnapshot{}, ctx.Err()
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := f.m.Call(ctx, lease, hostapi.MethodSessionSubagentTranscript, mustTranscriptRaw(t, transcriptParams(sid)))
		done <- err
	}()
	<-started
	cancel()
	select {
	case err := <-done:
		if code := errCodeOf(t, err); code != hostapi.ErrCodeCancelled {
			t.Fatalf("cancel code = %d (%v), want ERR_CANCELLED", code, err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Manager.Call did not propagate cancellation")
	}
}

func mustTranscriptRaw(t *testing.T, value any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// Ensure the fake query copy itself is not accidentally shared with the wire
// request's Known backing array.
func TestManagerSubAgentTranscriptKnownIsCopied(t *testing.T) {
	f, th := transcriptFixture(t)
	lease := f.localLease()
	sid := f.create(lease).Session.ID
	known := make([]hostapi.WireSubAgentBlockVersion, hostapi.SubAgentTranscriptKnownMax+1)
	for i := range known {
		known[i].Seq = i
	}
	p := transcriptParams(sid)
	p.Known = known
	if _, err := transcriptCall(t, f, lease, p); err != nil {
		t.Fatal(err)
	}
	q := th.lastQuery()
	known[len(known)-1].Seq = 999
	if q.Known[len(q.Known)-1].Seq == 999 {
		t.Fatal("manager forwarded aliased Known storage")
	}
}
