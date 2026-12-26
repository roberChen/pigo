package hostremote

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostmanager"
)

func transcriptRemoteQuery() agentcore.SubAgentTranscriptQuery {
	return agentcore.SubAgentTranscriptQuery{
		Rev: 7, Instance: 3,
		Known:  []agentcore.SubAgentBlockVersion{{Seq: 1, Rev: 8, TextLen: 11, ArgsLen: 12, ResultLen: 13, DiffLen: 14}},
		Cursor: "cursor-1", PageBytes: 65536, WatchID: "watch-1", Pin: true, Release: true, PinSeq: 22,
	}
}

func decodeTranscriptParams(t *testing.T, raw json.RawMessage) hostapi.WireSubAgentTranscriptParams {
	t.Helper()
	var p hostapi.WireSubAgentTranscriptParams
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatalf("decode transcript params: %v", err)
	}
	return p
}

func TestRemoteSubAgentTranscriptSuccessAndSessionFallback(t *testing.T) {
	stub := newRPCStub(t)
	h := newStubHost(t, stub)
	started := time.Date(2026, 1, 2, 3, 4, 5, 6, time.UTC)
	stub.on(hostapi.MethodSessionSubagentTranscript, func(raw json.RawMessage) (any, *hostapi.WireError) {
		p := decodeTranscriptParams(t, raw)
		if p.SessionID != "captured-session" || p.ID != "job-1" || p.Rev != 7 || p.Instance != 3 || p.Cursor != "cursor-1" || p.PageBytes != 65536 || p.WatchID != "watch-1" || !p.Pin || !p.Release || p.PinSeq != 22 {
			t.Fatalf("wire params = %+v", p)
		}
		if len(p.Known) != 1 || p.Known[0].DiffLen != 14 || p.Known[0].TextLen != 11 {
			t.Fatalf("wire Known = %+v", p.Known)
		}
		return hostapi.WireSubAgentTranscriptResult{
			ID: p.ID, Instance: p.Instance, Description: "desc", Activity: "working", Tokens: 4,
			StartedAt: started, Rev: 9, Done: true, Resync: true, HasMore: true, NextCursor: "cursor-2", Pinned: true,
			Blocks: []hostapi.WireSubAgentTranscriptBlock{{Seq: 1, Rev: 9, Kind: "text", Text: "完整", Omitted: true, OmittedReason: "spool", LiveCapped: true}},
		}, nil
	})
	snap, err := h.SubAgentTranscript(context.Background(), "captured-session", "job-1", transcriptRemoteQuery())
	if err != nil {
		t.Fatalf("SubAgentTranscript: %v", err)
	}
	if snap.ID != "job-1" || snap.Instance != 3 || snap.Description != "desc" || !snap.StartedAt.Equal(started) || !snap.Done || !snap.Resync || !snap.HasMore || !snap.Pinned || snap.NextCursor != "cursor-2" {
		t.Fatalf("snapshot = %+v", snap)
	}
	if len(snap.Blocks) != 1 || snap.Blocks[0].Text != "完整" || !snap.Blocks[0].Omitted || !snap.Blocks[0].LiveCapped {
		t.Fatalf("snapshot blocks = %+v", snap.Blocks)
	}

	// Empty explicit ids fall back to the active id for compatibility; a
	// non-empty captured id never reads this mutable field.
	stub.on(hostapi.MethodSessionSubagentTranscript, func(raw json.RawMessage) (any, *hostapi.WireError) {
		if got := decodeTranscriptParams(t, raw).SessionID; got != "sess-1" {
			t.Fatalf("fallback sessionId = %q, want sess-1", got)
		}
		return hostapi.WireSubAgentTranscriptResult{ID: "job-1", Blocks: []hostapi.WireSubAgentTranscriptBlock{}}, nil
	})
	if _, err := h.SubAgentTranscript(context.Background(), "", "job-1", agentcore.SubAgentTranscriptQuery{}); err != nil {
		t.Fatalf("fallback SubAgentTranscript: %v", err)
	}
}

func TestMapTranscriptErrorCodeTable(t *testing.T) {
	cases := []struct {
		name string
		code int
		data string
		want error
	}{
		{"old host method missing", hostapi.CodeMethodNotFound, "", agenthost.ErrTranscriptUnsupported},
		{"unsupported", hostapi.ErrCodeUnsupported, "", agenthost.ErrTranscriptUnsupported},
		{"unavailable", hostapi.ErrCodeUnavailable, "", agenthost.ErrTranscriptUnsupported},
		{"wire too large", hostapi.ErrCodePayloadTooLarge, `{"reason":"payload_too_large"}`, agenthost.ErrTranscriptTooLarge},
		{"forbidden", hostapi.ErrCodeForbidden, "", agenthost.ErrTranscriptForbidden},
		{"unauthorized", hostapi.ErrCodeUnauthorized, "", agenthost.ErrTranscriptForbidden},
		{"closed", hostapi.ErrCodeClosed, "", agenthost.ErrClosed},
		{"detached", hostapi.ErrCodeDetached, "", agenthost.ErrClosed},
		{"lease expired", hostapi.ErrCodeLeaseExpired, "", agenthost.ErrClosed},
		{"cursor expired", hostapi.ErrCodeNotFound, `{"reason":"transcript_cursor_expired"}`, agenthost.ErrTranscriptCursorExpired},
		{"subagent missing", hostapi.ErrCodeNotFound, `{"reason":"subagent_not_found"}`, agenthost.ErrNoSuchSubAgent},
		{"reasonless not found", hostapi.ErrCodeNotFound, "", agenthost.ErrNoSuchSubAgent},
		{"malformed reason is not call missing", hostapi.ErrCodeNotFound, `{`, agenthost.ErrNoSuchSubAgent},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			we := hostapi.NewError(tc.code, "wire detail")
			we.Data = json.RawMessage(tc.data)
			got := mapTranscriptError(we)
			if !errors.Is(got, tc.want) {
				t.Fatalf("mapTranscriptError = %v, want errors.Is(%v)", got, tc.want)
			}
			var back *hostapi.WireError
			if !errors.As(got, &back) || back.Code != tc.code || back.Message != "wire detail" {
				t.Fatalf("mapped error lost WireError: %v", got)
			}
			if errors.Is(got, agenthost.ErrNoSuchCall) {
				t.Fatal("transcript NOT_FOUND collapsed into ErrNoSuchCall")
			}
		})
	}

	for _, code := range []int{hostapi.CodeInvalidParams, hostapi.ErrCodeBusy, hostapi.ErrCodeConflict, hostapi.ErrCodeInternalTimeout, hostapi.ErrCodeDeadline, hostapi.ErrCodeCancelled, 1999} {
		we := hostapi.NewError(code, "preserved")
		if got := mapTranscriptError(we); got != error(we) {
			t.Errorf("code %d mapped to %v, want original pointer", code, got)
		}
	}
	unknownReason := hostapi.NewErrorData(hostapi.ErrCodeNotFound, "future", map[string]string{"reason": "future_reason"})
	if got := mapTranscriptError(unknownReason); got != error(unknownReason) {
		t.Fatalf("unknown NOT_FOUND reason = %v, want original error", got)
	}
	if got := mapTranscriptError(nil); got != nil {
		t.Fatalf("nil mapped to %v", got)
	}
	plain := errors.New("transport")
	if got := mapTranscriptError(plain); got != plain {
		t.Fatalf("plain error = %v, want original", got)
	}
}

func TestMapTranscriptErrorLocalPreflightAndCancellation(t *testing.T) {
	preflight := fmt.Errorf("request rejected before write: %w", hostapi.ErrPayloadTooLarge)
	got := mapTranscriptError(preflight)
	if !errors.Is(got, agenthost.ErrTranscriptTooLarge) || !errors.Is(got, hostapi.ErrPayloadTooLarge) || !strings.Contains(got.Error(), "request rejected") {
		t.Fatalf("local preflight mapping = %v", got)
	}
	if got := mapTranscriptError(context.Canceled); got != context.Canceled {
		t.Fatalf("Canceled mapped to %#v", got)
	}
	wrappedDeadline := fmt.Errorf("client wait: %w", context.DeadlineExceeded)
	if got := mapTranscriptError(wrappedDeadline); got != wrappedDeadline {
		t.Fatalf("wrapped DeadlineExceeded = %#v, want the original wrapped error preserved", got)
	}
}

func TestRemoteSubAgentTranscriptLocalPreflightIsTooLarge(t *testing.T) {
	stub := newRPCStub(t)
	stub.mu.Lock()
	stub.hello.Limits.MaxFrameBytes = 128
	stub.mu.Unlock()
	h := newStubHost(t, stub)
	_, err := h.SubAgentTranscript(context.Background(), "captured-session", strings.Repeat("i", 256), agentcore.SubAgentTranscriptQuery{})
	if !errors.Is(err, agenthost.ErrTranscriptTooLarge) || !errors.Is(err, hostapi.ErrPayloadTooLarge) {
		t.Fatalf("preflight error = %v, want both transcript and hostapi payload sentinels", err)
	}
	if n := len(stub.requests(hostapi.MethodSessionSubagentTranscript)); n != 0 {
		t.Fatalf("preflight sent %d transcript requests, want 0", n)
	}
}

func TestRemoteSubAgentTranscriptWireErrorMapping(t *testing.T) {
	stub := newRPCStub(t)
	h := newStubHost(t, stub)
	stub.on(hostapi.MethodSessionSubagentTranscript, func(json.RawMessage) (any, *hostapi.WireError) {
		return nil, hostapi.NewErrorData(hostapi.ErrCodeNotFound, "expired", map[string]string{"reason": hostapi.SubAgentReasonCursorExpired})
	})
	_, err := h.SubAgentTranscript(context.Background(), "sess-1", "job-1", agentcore.SubAgentTranscriptQuery{})
	if !errors.Is(err, agenthost.ErrTranscriptCursorExpired) || errors.Is(err, agenthost.ErrNoSuchCall) {
		t.Fatalf("remote error = %v, want cursor-expired only", err)
	}
	var we *hostapi.WireError
	if !errors.As(err, &we) || we.Code != hostapi.ErrCodeNotFound {
		t.Fatalf("remote mapped error lost wire details: %v", err)
	}
}

func TestRemoteSubAgentTranscriptCancelDropsLateResponse(t *testing.T) {
	stub := newRPCStub(t)
	h := newStubHost(t, stub)
	arrived := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	var releaseOnce sync.Once
	stub.on(hostapi.MethodSessionSubagentTranscript, func(json.RawMessage) (any, *hostapi.WireError) {
		once.Do(func() { close(arrived) })
		<-release // request context is deliberately not used by the server
		return hostapi.WireSubAgentTranscriptResult{ID: "late", Blocks: []hostapi.WireSubAgentTranscriptBlock{}}, nil
	})
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := h.SubAgentTranscript(ctx, "captured-session", "job-1", agentcore.SubAgentTranscriptQuery{})
		done <- err
	}()
	select {
	case <-arrived:
	case <-time.After(5 * time.Second):
		t.Fatal("server did not receive transcript request")
	}
	cancel()
	select {
	case err := <-done:
		if err != context.Canceled {
			t.Fatalf("cancel returned %v, want exact context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancel did not stop the local wait")
	}
	// The HTTP answer arrives after the waiter was forgotten. A later RPC must
	// still work, proving the late response cannot complete or corrupt it.
	releaseOnce.Do(func() { close(release) })
	stub.on(hostapi.MethodSessionSubagentTranscript, func(json.RawMessage) (any, *hostapi.WireError) {
		return hostapi.WireSubAgentTranscriptResult{ID: "next", Blocks: []hostapi.WireSubAgentTranscriptBlock{}}, nil
	})
	next, err := h.SubAgentTranscript(context.Background(), "captured-session", "job-next", agentcore.SubAgentTranscriptQuery{})
	if err != nil || next.ID != "next" {
		t.Fatalf("request after late response = (%+v, %v)", next, err)
	}
}

// remoteTranscriptFactory adds the optional method to each real minired script
// host without modifying the shared scriptHost/factory definitions.
type remoteTranscriptFactory struct {
	inner *scriptFactory
	mu    sync.Mutex
	rows  []hostapi.WireSubAgentTranscriptParams
}

func (f *remoteTranscriptFactory) NewSession(ctx context.Context, cfg hostmanager.SessionConfig) (agenthost.Host, error) {
	base, err := f.inner.NewSession(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return &remoteTranscriptSessionHost{Host: base, factory: f}, nil
}

func (f *remoteTranscriptFactory) requests() []hostapi.WireSubAgentTranscriptParams {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]hostapi.WireSubAgentTranscriptParams(nil), f.rows...)
}

type remoteTranscriptSessionHost struct {
	agenthost.Host
	factory *remoteTranscriptFactory
}

func (h *remoteTranscriptSessionHost) SubAgentTranscript(_ context.Context, sessionID, id string, q agentcore.SubAgentTranscriptQuery) (agentcore.SubAgentTranscriptSnapshot, error) {
	h.factory.mu.Lock()
	h.factory.rows = append(h.factory.rows, hostapi.WireSubAgentTranscriptParams{SessionID: sessionID, ID: id, WatchID: q.WatchID, Release: q.Release, PinSeq: q.PinSeq})
	h.factory.mu.Unlock()
	return agentcore.SubAgentTranscriptSnapshot{ID: id, Blocks: []agentcore.SubAgentTranscriptBlock{}}, nil
}

func TestRemoteSubAgentTranscriptOldSessionUnsupported(t *testing.T) {
	m := newMinired(t)
	c := m.connect(m.ownerTok)
	h := mustOpenHost(t, c, Options{Cwd: m.cwd})
	oldSID := h.sessionIDValue()
	_, err := h.SubAgentTranscript(context.Background(), oldSID, "job-old", agentcore.SubAgentTranscriptQuery{})
	if !errors.Is(err, agenthost.ErrTranscriptUnsupported) {
		t.Fatalf("host without optional transcript = %v, want ErrTranscriptUnsupported", err)
	}
	var we *hostapi.WireError
	if !errors.As(err, &we) || we.Code != hostapi.ErrCodeUnsupported {
		t.Fatalf("unsupported error lost wire shape: %v", err)
	}
}

func TestRemoteSubAgentTranscriptOldSessionReleaseAfterSwitch(t *testing.T) {
	factory := &remoteTranscriptFactory{}
	m := newMinired(t, func(cfg *hostmanager.Config) {
		factory.inner = cfg.Factory.(*scriptFactory)
		cfg.Factory = factory
	})
	c := m.connect(m.ownerTok)
	h := mustOpenHost(t, c, Options{Cwd: m.cwd})
	oldSID := h.sessionIDValue()
	if _, err := h.NewSession(context.Background()); err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	newSID := h.sessionIDValue()
	if oldSID == newSID {
		t.Fatal("session switch did not change session id")
	}
	if _, err := h.SubAgentTranscript(context.Background(), oldSID, "job-old", agentcore.SubAgentTranscriptQuery{WatchID: "watch-old", Release: true, PinSeq: 8}); err != nil {
		t.Fatalf("old-session Release: %v", err)
	}
	rows := factory.requests()
	if len(rows) != 1 || rows[0].SessionID != oldSID || !rows[0].Release || rows[0].WatchID != "watch-old" || rows[0].PinSeq != 8 {
		t.Fatalf("transcript calls = %+v, want old-session release", rows)
	}
	if rows[0].SessionID == newSID {
		t.Fatal("old-session Release was redirected to the new session")
	}
}

func TestRemoteSubAgentTranscriptLeaseRetryReusesCapturedSession(t *testing.T) {
	stub := newRPCStub(t)
	h := newStubHost(t, stub)
	h.recordLease()
	var calls int
	stub.on(hostapi.MethodHello, func(raw json.RawMessage) (any, *hostapi.WireError) {
		var p hostapi.WireHelloParams
		_ = json.Unmarshal(raw, &p)
		stub.mu.Lock()
		stub.hello.LeaseID = "lease-renewed"
		stub.mu.Unlock()
		return stub.hello, nil
	})
	stub.on(hostapi.MethodSessionResume, func(raw json.RawMessage) (any, *hostapi.WireError) {
		return hostapi.WireResumeResult{Role: hostapi.RoleOwner, State: hostapi.WireState{}, Epoch: "epoch-renewed", History: &hostapi.WireMessageList{}, Replay: []hostapi.WireEvent{}}, nil
	})
	stub.on(hostapi.MethodSessionSubagentTranscript, func(raw json.RawMessage) (any, *hostapi.WireError) {
		calls++
		p := decodeTranscriptParams(t, raw)
		if p.SessionID != "captured-old" || !p.Release || p.PinSeq != 31 {
			t.Fatalf("retry params = %+v", p)
		}
		if calls == 1 {
			return nil, hostapi.NewError(hostapi.ErrCodeLeaseExpired, "lost")
		}
		return hostapi.WireSubAgentTranscriptResult{ID: p.ID, Blocks: []hostapi.WireSubAgentTranscriptBlock{}}, nil
	})
	h.mu.Lock()
	h.sessionID = "new-current"
	h.mu.Unlock()
	_, err := h.SubAgentTranscript(context.Background(), "captured-old", "job-old", agentcore.SubAgentTranscriptQuery{Release: true, PinSeq: 31})
	if err != nil {
		t.Fatalf("lease retry transcript: %v", err)
	}
	if calls != 2 {
		t.Fatalf("transcript calls = %d, want first attempt + retry", calls)
	}
	if got := h.sessionIDValue(); got != "new-current" {
		t.Fatalf("lease retry changed active session to %q", got)
	}
}
