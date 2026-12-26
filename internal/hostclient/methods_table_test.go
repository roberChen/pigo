// This file tests every typed method wrapper in methods.go against the scripted
// host (spec-host-standard-interface §4.3, §4.9): each wrapper must call the
// method it names, send exactly the params the caller supplied (nothing invented,
// no option silently dropped), decode the host's result into the typed DTO, and
// pass a wire error through unchanged. The multi-page history loop and the
// per-call idempotency key get their own tests because they are the two places
// where a wrapper does more than encode and decode.
package hostclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/hostapi"
)

// jsonObject decodes a raw params payload as a generic object for comparison.
func jsonObject(t *testing.T, raw json.RawMessage) map[string]any {
	t.Helper()
	if len(raw) == 0 {
		return map[string]any{}
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode params %s: %v", raw, err)
	}
	if out == nil {
		out = map[string]any{}
	}
	return out
}

// methodCase is one wrapper under test.
type methodCase struct {
	name   string
	method string
	// call runs the wrapper and returns whatever the test's verify wants to see.
	call func(ctx context.Context, c *Client) (any, error)
	// wantParams is the exact params object the wrapper must send. Nil means "the
	// method takes no params"; use checkParams for a value the client mints.
	wantParams map[string]any
	// checkParams, when set, replaces the wantParams comparison.
	checkParams func(t *testing.T, got map[string]any)
	// result is the raw JSON the host answers with.
	result string
	verify func(t *testing.T, got any)
}

// ptrBool / ptrUint64 build the optional wire params the wrappers take.
func ptrBool(b bool) *bool       { return &b }
func ptrUint64(v uint64) *uint64 { return &v }

// runMethodCase drives one table entry against a fresh scripted host.
func runMethodCase(t *testing.T, tc methodCase) {
	t.Helper()
	h, dir := newScriptedHost(t)
	var captured receivedFrame
	answered := false
	h.on(tc.method, func(c *scriptedConn, f frame) {
		captured = receivedFrame{Conn: c, F: f}
		answered = true
		if tc.result == "" {
			c.respondRaw(f, json.RawMessage(`null`))
			return
		}
		c.respondRaw(f, json.RawMessage(tc.result))
	})
	c := connectScripted(t, dir)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	got, err := tc.call(ctx, c)
	if err != nil {
		t.Fatalf("%s: %v", tc.name, err)
	}
	if !answered {
		t.Fatalf("%s: the host never received %s (saw %v)", tc.name, tc.method, h.methodsSeen())
	}
	if captured.F.Method != tc.method {
		t.Fatalf("wrapper called %q, want %q", captured.F.Method, tc.method)
	}
	params := jsonObject(t, captured.F.Params)
	switch {
	case tc.checkParams != nil:
		tc.checkParams(t, params)
	case tc.wantParams == nil:
		if len(params) != 0 {
			t.Fatalf("params = %v, want none", params)
		}
	default:
		if !reflect.DeepEqual(params, tc.wantParams) {
			t.Fatalf("params = %v, want %v", params, tc.wantParams)
		}
	}
	if tc.verify != nil {
		tc.verify(t, got)
	}
}

// TestTypedWrappersSendTheRightMethodParamsAndDecodeTheResult is the wrapper
// table: every typed method in methods.go appears once.
func TestTypedWrappersSendTheRightMethodParamsAndDecodeTheResult(t *testing.T) {
	cases := []methodCase{
		{
			name: "ServerStatus", method: hostapi.MethodHostStatus, result: `{"pid":4242,"build":"b1","startedAt":"2023-11-14T22:13:20Z","sessions":3,"socket":"/tmp/s.sock","daemon":true}`,
			call: func(ctx context.Context, c *Client) (any, error) { return c.ServerStatus(ctx) },
			verify: func(t *testing.T, got any) {
				st := got.(hostapi.WireHostStatus)
				if st.PID != 4242 || st.Sessions != 3 || st.Socket != "/tmp/s.sock" || !st.Daemon || st.Build != "b1" {
					t.Fatalf("ServerStatus = %+v", st)
				}
				if st.StartedAt.IsZero() {
					t.Fatal("startedAt was not decoded")
				}
			},
		},
		{
			name: "Shutdown-clean", method: hostapi.MethodHostShutdown, result: `{"ok":true}`,
			call: func(ctx context.Context, c *Client) (any, error) { return c.Shutdown(ctx) },
			verify: func(t *testing.T, got any) {
				if res := got.(hostapi.WireShutdownResult); !res.OK || res.TimedOut || res.Error != nil {
					t.Fatalf("Shutdown = %+v", res)
				}
			},
		},
		{
			name: "Shutdown-partial", method: hostapi.MethodHostShutdown, result: `{"ok":false,"timedOut":true,"error":{"code":1008,"message":"close timed out"}}`,
			call: func(ctx context.Context, c *Client) (any, error) { return c.Shutdown(ctx) },
			verify: func(t *testing.T, got any) {
				res := got.(hostapi.WireShutdownResult)
				if res.OK || !res.TimedOut || res.Error == nil || res.Error.Code != hostapi.ErrCodeDeadline {
					t.Fatalf("Shutdown partial = %+v", res)
				}
			},
		},
		{
			name: "Detach", method: hostapi.MethodClientDetach, wantParams: map[string]any{"reason": "detached"},
			result: `{"ok":true,"detached":2,"watching":1}`,
			call:   func(ctx context.Context, c *Client) (any, error) { return c.Detach(ctx) },
			verify: func(t *testing.T, got any) {
				res := got.(hostapi.WireDetachResult)
				if !res.OK || res.Detached != 2 || res.Watching != 1 {
					t.Fatalf("Detach = %+v", res)
				}
			},
		},
		{
			name: "CreateSession", method: hostapi.MethodSessionCreate,
			wantParams: map[string]any{
				"cwd": "/work", "model": "m1", "title": "T", "clientRequestID": "req-1", "subscribe": false,
			},
			result: `{"session":{"id":"s-1","cwd":"/work","model":"m1"},"epoch":"e-1","subscriptionId":"sub-1","replayFrom":0,"replayTo":0,"replay":[]}`,
			call: func(ctx context.Context, c *Client) (any, error) {
				return c.CreateSession(ctx, CreateOptions{
					Cwd: "/work", Model: "m1", Title: "T", ClientRequestID: "req-1", Subscribe: ptrBool(false),
				})
			},
			verify: func(t *testing.T, got any) {
				res := got.(hostapi.WireCreateResult)
				if res.Session.ID != "s-1" || res.Session.Cwd != "/work" || res.Session.Model != "m1" {
					t.Fatalf("CreateSession session = %+v", res.Session)
				}
				if res.Epoch != "e-1" || res.SubscriptionID != "sub-1" {
					t.Fatalf("CreateSession = %+v", res)
				}
			},
		},
		{
			name: "CreateSession-omits-unset-options", method: hostapi.MethodSessionCreate,
			wantParams: map[string]any{"cwd": "/work"},
			result:     `{"session":{"id":"s-2","cwd":"/work"}}`,
			call: func(ctx context.Context, c *Client) (any, error) {
				return c.CreateSession(ctx, CreateOptions{Cwd: "/work"})
			},
			verify: func(t *testing.T, got any) {
				if res := got.(hostapi.WireCreateResult); res.Session.ID != "s-2" {
					t.Fatalf("CreateSession = %+v", res)
				}
			},
		},
		{
			name: "Resume", method: hostapi.MethodSessionResume,
			wantParams: map[string]any{
				"sessionId": "s-1", "mode": "observer", "afterSeq": float64(5),
				"includeHistory": true, "maxBytes": float64(1024), "subscribe": true,
			},
			result: `{"role":"observer","epoch":"e-2","subscriptionId":"sub-2"}`,
			call: func(ctx context.Context, c *Client) (any, error) {
				return c.Resume(ctx, "", hostapi.WireSessionResumeParams{
					SessionID: "s-1", Mode: hostapi.ResumeModeObserver, AfterSeq: ptrUint64(5),
					IncludeHistory: ptrBool(true), MaxBytes: 1024, Subscribe: ptrBool(true),
				})
			},
			verify: func(t *testing.T, got any) {
				res := got.(hostapi.WireResumeResult)
				if res.Role != hostapi.RoleObserver || res.Epoch != "e-2" || res.SubscriptionID != "sub-2" {
					t.Fatalf("Resume = %+v", res)
				}
			},
		},
		{
			name: "Resume-fills-the-session-id", method: hostapi.MethodSessionResume,
			wantParams: map[string]any{"sessionId": "s-9"},
			result:     `{"role":"owner","epoch":"e-3"}`,
			call: func(ctx context.Context, c *Client) (any, error) {
				return c.Resume(ctx, "s-9", hostapi.WireSessionResumeParams{})
			},
			verify: func(t *testing.T, got any) {
				if res := got.(hostapi.WireResumeResult); res.Role != hostapi.RoleOwner {
					t.Fatalf("Resume = %+v", res)
				}
			},
		},
		{
			name: "ResumeSession", method: hostapi.MethodSessionResume,
			wantParams: map[string]any{"sessionId": "s-1", "mode": "auto", "subscribe": true},
			result:     `{"role":"owner","epoch":"e-4"}`,
			call:       func(ctx context.Context, c *Client) (any, error) { return c.ResumeSession(ctx, "s-1") },
			verify: func(t *testing.T, got any) {
				if res := got.(hostapi.WireResumeResult); res.Role != hostapi.RoleOwner || res.Epoch != "e-4" {
					t.Fatalf("ResumeSession = %+v", res)
				}
			},
		},
		{
			name: "HistoryPage", method: hostapi.MethodSessionHistory,
			wantParams: map[string]any{
				"sessionId": "s-1", "snapshotId": "snap-1", "offset": float64(2),
				"limitMessages": float64(50), "maxBytes": float64(4096),
			},
			result: `{"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}],"nextOffset":3,"complete":false,"snapshotId":"snap-1"}`,
			call: func(ctx context.Context, c *Client) (any, error) {
				return c.HistoryPage(ctx, hostapi.WireSessionHistoryParams{
					SessionID: "s-1", SnapshotID: "snap-1", Offset: 2, LimitMessages: 50, MaxBytes: 4096,
				})
			},
			verify: func(t *testing.T, got any) {
				page := got.(hostapi.WireHistoryPage)
				if len(page.Messages) != 1 || page.Messages[0].Role != "user" || page.Messages[0].Content[0].Text != "hi" {
					t.Fatalf("HistoryPage = %+v", page)
				}
				if page.NextOffset != 3 || page.Complete || page.SnapshotID != "snap-1" {
					t.Fatalf("HistoryPage paging = %+v", page)
				}
			},
		},
		{
			name: "SubAgentTranscript", method: hostapi.MethodSessionSubagentTranscript,
			wantParams: map[string]any{
				"sessionId": "s-1", "id": "job-1", "rev": float64(7), "instance": float64(2),
				"known":  []any{map[string]any{"seq": float64(3), "rev": float64(8), "textLen": float64(12)}},
				"cursor": "cur-1", "pageBytes": float64(65536), "watchId": "watch-1",
				"pin": true, "release": true, "pinSeq": float64(9),
			},
			result: `{"id":"job-1","instance":2,"description":"inspect","activity":"reading","tokens":12,"startedAt":"2023-11-14T22:13:20Z","rev":8,"done":true,"resync":true,"blocks":[{"seq":3,"rev":8,"kind":"text","text":"full","omitted":true,"omittedReason":"quota","liveCapped":true}],"hasMore":true,"nextCursor":"cur-2","pinned":true}`,
			call: func(ctx context.Context, c *Client) (any, error) {
				return c.SubAgentTranscript(ctx, hostapi.WireSubAgentTranscriptParams{
					SessionID: "s-1", ID: "job-1", Rev: 7, Instance: 2,
					Known:  []hostapi.WireSubAgentBlockVersion{{Seq: 3, Rev: 8, TextLen: 12}},
					Cursor: "cur-1", PageBytes: 65536, WatchID: "watch-1", Pin: true, Release: true, PinSeq: 9,
				})
			},
			verify: func(t *testing.T, got any) {
				res := got.(hostapi.WireSubAgentTranscriptResult)
				if res.ID != "job-1" || res.Instance != 2 || res.Rev != 8 || !res.Done || !res.Resync || !res.HasMore || !res.Pinned || res.NextCursor != "cur-2" {
					t.Fatalf("SubAgentTranscript = %+v", res)
				}
				if len(res.Blocks) != 1 || res.Blocks[0].Text != "full" || !res.Blocks[0].Omitted || !res.Blocks[0].LiveCapped || res.StartedAt.IsZero() {
					t.Fatalf("SubAgentTranscript block/time = %+v / %v", res.Blocks, res.StartedAt)
				}
			},
		},
		{
			name: "ListSessions", method: hostapi.MethodSessionList,
			wantParams: map[string]any{"limit": float64(25)},
			result:     `{"sessions":[{"id":"s-1","cwd":"/w","model":"m","preview":"hello","updatedAt":"2023-11-14T22:13:20Z"}]}`,
			call:       func(ctx context.Context, c *Client) (any, error) { return c.ListSessions(ctx, 25) },
			verify: func(t *testing.T, got any) {
				rows := got.([]hostapi.WireSessionSummary)
				if len(rows) != 1 || rows[0].ID != "s-1" || rows[0].Preview != "hello" || rows[0].UpdatedAt.IsZero() {
					t.Fatalf("ListSessions = %+v", rows)
				}
			},
		},
		{
			name: "ListSessions-default-limit", method: hostapi.MethodSessionList,
			wantParams: nil,
			result:     `{"sessions":[]}`,
			call:       func(ctx context.Context, c *Client) (any, error) { return c.ListSessions(ctx, 0) },
			verify: func(t *testing.T, got any) {
				if rows := got.([]hostapi.WireSessionSummary); len(rows) != 0 {
					t.Fatalf("ListSessions = %+v", rows)
				}
			},
		},
		{
			name: "SessionState", method: hostapi.MethodSessionState,
			wantParams: map[string]any{"sessionId": "s-1"},
			result:     `{"snapshot":{"rev":2,"running":true,"busy":true,"session":{"id":"s-1","cwd":"/w"}},"rev":2,"resumeHint":"pigo --resume s-1"}`,
			call:       func(ctx context.Context, c *Client) (any, error) { return c.SessionState(ctx, "s-1") },
			verify: func(t *testing.T, got any) {
				st := got.(hostapi.WireState)
				if st.Rev != 2 || !st.Snapshot.Running || !st.Snapshot.Busy || st.ResumeHint != "pigo --resume s-1" {
					t.Fatalf("SessionState = %+v", st)
				}
			},
		},
		{
			name: "SubmitPrompt", method: hostapi.MethodSessionPrompt,
			checkParams: func(t *testing.T, got map[string]any) {
				if got["sessionId"] != "s-1" || got["text"] != "hello" {
					t.Fatalf("SubmitPrompt params = %v", got)
				}
				id, _ := got["clientPromptID"].(string)
				if len(id) != 32 {
					t.Fatalf("SubmitPrompt clientPromptID = %q, want a minted 32-char id", id)
				}
			},
			result: `{"state":"started","runId":"r-1"}`,
			call:   func(ctx context.Context, c *Client) (any, error) { return c.SubmitPrompt(ctx, "s-1", "hello") },
			verify: func(t *testing.T, got any) {
				res := got.(hostapi.WireSubmitResult)
				if res.State != hostapi.SubmitStateStarted || res.RunID != "r-1" {
					t.Fatalf("SubmitPrompt = %+v", res)
				}
			},
		},
		{
			name: "SubmitPromptParams", method: hostapi.MethodSessionPrompt,
			wantParams: map[string]any{
				"sessionId": "s-1", "text": "t", "display": "D",
				"content":        []any{map[string]any{"type": "text", "text": "x"}},
				"skills":         []any{map[string]any{"name": "sk", "args": []any{"a"}}},
				"clientPromptID": "fixed-1",
			},
			result: `{"state":"queued","queueId":3}`,
			call: func(ctx context.Context, c *Client) (any, error) {
				return c.SubmitPromptParams(ctx, hostapi.WirePromptParams{
					SessionID: "s-1", Text: "t", Display: "D",
					Content:        hostapi.WireContentList{{Type: "text", Text: "x"}},
					Skills:         []hostapi.WireSkillSelection{{Name: "sk", Args: []string{"a"}}},
					ClientPromptID: "fixed-1",
				})
			},
			verify: func(t *testing.T, got any) {
				res := got.(hostapi.WireSubmitResult)
				if res.State != hostapi.SubmitStateQueued || res.QueueID != 3 {
					t.Fatalf("SubmitPromptParams = %+v", res)
				}
			},
		},
		{
			name: "Cancel", method: hostapi.MethodSessionCancel,
			wantParams: map[string]any{"sessionId": "s-1"},
			result:     `{"cancelled":true,"running":false,"operation":"run","runId":"r-1"}`,
			call:       func(ctx context.Context, c *Client) (any, error) { return c.Cancel(ctx, "s-1") },
			verify: func(t *testing.T, got any) {
				res := got.(hostapi.WireCancelResult)
				if !res.Cancelled || res.Running || res.Operation != hostapi.CancelOpRun || res.RunID != "r-1" {
					t.Fatalf("Cancel = %+v", res)
				}
			},
		},
		{
			name: "SetModel", method: hostapi.MethodSessionSetModel,
			wantParams: map[string]any{"sessionId": "s-1", "model": "m2"},
			result:     `{"snapshot":{"rev":5,"model":{"id":"m2","thinking":"high"}},"text":"switched"}`,
			call:       func(ctx context.Context, c *Client) (any, error) { return c.SetModel(ctx, "s-1", "m2") },
			verify: func(t *testing.T, got any) {
				res := got.(hostapi.WireSetResult)
				if res.Text != "switched" || res.Snapshot.Rev != 5 || res.Snapshot.Model.ID != "m2" {
					t.Fatalf("SetModel = %+v", res)
				}
			},
		},
		{
			name: "SetThinking", method: hostapi.MethodSessionSetThinking,
			wantParams: map[string]any{"sessionId": "s-1", "thinking": "high"},
			result:     `{"snapshot":{"rev":6},"text":"thinking high"}`,
			call: func(ctx context.Context, c *Client) (any, error) {
				return c.SetThinking(ctx, "s-1", hostapi.ThinkingHigh)
			},
			verify: func(t *testing.T, got any) {
				if res := got.(hostapi.WireSetResult); res.Snapshot.Rev != 6 {
					t.Fatalf("SetThinking = %+v", res)
				}
			},
		},
		{
			name: "SetMCP", method: hostapi.MethodSessionSetMCP,
			wantParams: map[string]any{"sessionId": "s-1", "name": "github", "on": true},
			result:     `{"snapshot":{"rev":7},"text":"mcp github on"}`,
			call:       func(ctx context.Context, c *Client) (any, error) { return c.SetMCP(ctx, "s-1", "github", true) },
			verify: func(t *testing.T, got any) {
				if res := got.(hostapi.WireSetResult); res.Text != "mcp github on" {
					t.Fatalf("SetMCP = %+v", res)
				}
			},
		},
		{
			name: "CloseSession", method: hostapi.MethodSessionClose,
			wantParams: map[string]any{"sessionId": "s-1"},
			result:     `{"ok":true,"resumeHint":"pigo --resume s-1","saveWarning":{"code":1020,"message":"disk full"}}`,
			call:       func(ctx context.Context, c *Client) (any, error) { return c.CloseSession(ctx, "s-1") },
			verify: func(t *testing.T, got any) {
				res := got.(hostapi.WireCloseResult)
				if !res.OK || res.ResumeHint != "pigo --resume s-1" {
					t.Fatalf("CloseSession = %+v", res)
				}
				if res.SaveWarning == nil || res.SaveWarning.Code != hostapi.ErrCodePersistFailed {
					t.Fatalf("CloseSession saveWarning = %+v", res.SaveWarning)
				}
			},
		},
		{
			name: "DetachSession", method: hostapi.MethodSessionDetach,
			wantParams: map[string]any{"sessionId": "s-1", "reason": "user"},
			result:     `{"ok":true}`,
			call:       func(ctx context.Context, c *Client) (any, error) { return c.DetachSession(ctx, "s-1", "user") },
			verify: func(t *testing.T, got any) {
				if res := got.(hostapi.WireSessionDetachResult); !res.OK {
					t.Fatalf("DetachSession = %+v", res)
				}
			},
		},
		{
			name: "Invoke", method: hostapi.MethodSessionInvoke,
			wantParams: map[string]any{"sessionId": "s-1", "line": "/status"},
			result:     `{"text":"status text","prompt":"p","action":true}`,
			call:       func(ctx context.Context, c *Client) (any, error) { return c.Invoke(ctx, "s-1", "/status") },
			verify: func(t *testing.T, got any) {
				res := got.(hostapi.WireOutcome)
				if res.Text != "status text" || res.Prompt != "p" || !res.Action {
					t.Fatalf("Invoke = %+v", res)
				}
			},
		},
		{
			name: "Compact", method: hostapi.MethodSessionCompact,
			wantParams: map[string]any{"sessionId": "s-1"},
			result:     `{"applied":true,"summary":"compacted","event":{"tokensBefore":100,"tokensAfter":40}}`,
			call:       func(ctx context.Context, c *Client) (any, error) { return c.Compact(ctx, "s-1") },
			verify: func(t *testing.T, got any) {
				res := got.(hostapi.WireCompactResult)
				if !res.Applied || res.Summary != "compacted" || res.Event == nil || res.Event.TokensAfter != 40 {
					t.Fatalf("Compact = %+v", res)
				}
			},
		},
		{
			name: "Rebuild", method: hostapi.MethodSessionRebuild,
			wantParams: map[string]any{"sessionId": "s-1"},
			result:     `{"summary":"rebuild","body":"body"}`,
			call:       func(ctx context.Context, c *Client) (any, error) { return c.Rebuild(ctx, "s-1") },
			verify: func(t *testing.T, got any) {
				if res := got.(hostapi.WireRebuildResult); res.Summary != "rebuild" || res.Body != "body" {
					t.Fatalf("Rebuild = %+v", res)
				}
			},
		},
		{
			name: "Reload", method: hostapi.MethodSessionReload,
			wantParams: map[string]any{"sessionId": "s-1"},
			result:     `{"summary":["a"],"skills":[],"removed":["x"],"viewOmitted":true}`,
			call:       func(ctx context.Context, c *Client) (any, error) { return c.Reload(ctx, "s-1") },
			verify: func(t *testing.T, got any) {
				res := got.(hostapi.WireReloadResult)
				if !res.ViewOmitted || res.View != nil || len(res.Removed) != 1 || res.Removed[0] != "x" {
					t.Fatalf("Reload = %+v", res)
				}
			},
		},
		{
			name: "ListModels", method: hostapi.MethodSessionListModels,
			wantParams: map[string]any{"sessionId": "s-1"},
			result:     `{"models":[{"provider":"openai","id":"m1","label":"M1"}]}`,
			call:       func(ctx context.Context, c *Client) (any, error) { return c.ListModels(ctx, "s-1") },
			verify: func(t *testing.T, got any) {
				models := got.([]hostapi.WireModelChoice)
				if len(models) != 1 || models[0].Provider != "openai" || models[0].ID != "m1" {
					t.Fatalf("ListModels = %+v", models)
				}
			},
		},
		{
			name: "Report", method: hostapi.MethodSessionReport,
			wantParams: map[string]any{"sessionId": "s-1", "kind": "perf", "reset": true},
			result:     `{"text":"perf report"}`,
			call: func(ctx context.Context, c *Client) (any, error) {
				return c.Report(ctx, "s-1", hostapi.ReportKindPerf, true)
			},
			verify: func(t *testing.T, got any) {
				if res := got.(hostapi.WireReportResult); res.Text != "perf report" {
					t.Fatalf("Report = %+v", res)
				}
			},
		},
		{
			name: "Report-omits-reset-false", method: hostapi.MethodSessionReport,
			wantParams: map[string]any{"sessionId": "s-1", "kind": "status"},
			result:     `{"text":"status report"}`,
			call: func(ctx context.Context, c *Client) (any, error) {
				return c.Report(ctx, "s-1", hostapi.ReportKindStatus, false)
			},
			verify: func(t *testing.T, got any) {
				if res := got.(hostapi.WireReportResult); res.Text != "status report" {
					t.Fatalf("Report = %+v", res)
				}
			},
		},
		{
			name: "Commands", method: hostapi.MethodSessionCommands,
			wantParams: map[string]any{"sessionId": "s-1"},
			result:     `{"commands":[{"name":"status","description":"d","argumentHint":"[x]","tuiOnly":true}]}`,
			call:       func(ctx context.Context, c *Client) (any, error) { return c.Commands(ctx, "s-1") },
			verify: func(t *testing.T, got any) {
				cmds := got.([]hostapi.WireCommandInfo)
				if len(cmds) != 1 || cmds[0].Name != "status" || cmds[0].ArgumentHint != "[x]" || !cmds[0].TUIOnly {
					t.Fatalf("Commands = %+v", cmds)
				}
			},
		},
		{
			name: "SessionView", method: hostapi.MethodSessionView,
			wantParams: map[string]any{"sessionId": "s-1"},
			result:     `{"snapshot":{"rev":3},"history":[{"role":"user","content":[{"type":"text","text":"q"}]}],"historyComplete":true,"subAgents":[],"subAgentsVersion":1}`,
			call:       func(ctx context.Context, c *Client) (any, error) { return c.SessionView(ctx, "s-1") },
			verify: func(t *testing.T, got any) {
				view := got.(hostapi.WireSessionView)
				if view.Snapshot.Rev != 3 || !view.HistoryComplete || len(view.History) != 1 || view.SubAgentsVersion != 1 {
					t.Fatalf("SessionView = %+v", view)
				}
			},
		},
		{
			name: "AttachTool", method: hostapi.MethodToolAttach,
			wantParams: map[string]any{"sessionId": "s-1", "callId": "c7"},
			result:     `{"attachmentId":"a-1","callId":"c7","closed":false}`,
			call: func(ctx context.Context, c *Client) (any, error) {
				return c.AttachTool(ctx, "s-1", "c7")
			},
			verify: func(t *testing.T, got any) {
				att := got.(hostapi.WireToolAttachment)
				if att.AttachmentID != "a-1" || att.CallID != "c7" || att.Closed {
					t.Fatalf("AttachTool = %+v", att)
				}
			},
		},
		{
			name: "ToolInput", method: hostapi.MethodToolInput,
			wantParams: map[string]any{
				"sessionId": "s-1", "attachmentId": "a-1", "inputSeq": float64(2),
				"input": map[string]any{"kind": "key"},
			},
			result: `{"ok":true,"duplicate":true}`,
			call: func(ctx context.Context, c *Client) (any, error) {
				return c.ToolInput(ctx, hostapi.WireToolInputParams{
					SessionID: "s-1", AttachmentID: "a-1", InputSeq: 2,
					Input: json.RawMessage(`{"kind":"key"}`),
				})
			},
			verify: func(t *testing.T, got any) {
				res := got.(hostapi.WireToolInputResult)
				if !res.OK || !res.Duplicate {
					t.Fatalf("ToolInput = %+v, want ok+duplicate", res)
				}
			},
		},
		{
			name: "DetachTool", method: hostapi.MethodToolDetach,
			wantParams: map[string]any{"sessionId": "s-1", "attachmentId": "a-1"},
			result:     `{"ok":true}`,
			call: func(ctx context.Context, c *Client) (any, error) {
				return c.DetachTool(ctx, "s-1", "a-1")
			},
			verify: func(t *testing.T, got any) {
				if res := got.(hostapi.WireToolInputResult); !res.OK {
					t.Fatalf("DetachTool = %+v", res)
				}
			},
		},
		{
			name: "ListSkills", method: hostapi.MethodSessionListSkills,
			wantParams: map[string]any{"sessionId": "s-1"},
			result:     `{"skills":[{"name":"sk","description":"d","builtin":true,"hint":"h"}]}`,
			call:       func(ctx context.Context, c *Client) (any, error) { return c.ListSkills(ctx, "s-1") },
			verify: func(t *testing.T, got any) {
				skills := got.([]hostapi.WireSkillRef)
				if len(skills) != 1 || skills[0].Name != "sk" || !skills[0].Builtin || skills[0].Hint != "h" {
					t.Fatalf("ListSkills = %+v", skills)
				}
			},
		},
		{
			name: "SkillDetail", method: hostapi.MethodSessionSkillDetail,
			wantParams: map[string]any{"sessionId": "s-1", "name": "sk"},
			result:     `{"skill":{"name":"sk","body":"body","params":[{"index":1,"rest":true,"default":"d","placeholder":"<x>"}]}}`,
			call:       func(ctx context.Context, c *Client) (any, error) { return c.SkillDetail(ctx, "s-1", "sk") },
			verify: func(t *testing.T, got any) {
				info := got.(hostapi.WireSkillInfo)
				if info.Name != "sk" || info.Body != "body" || len(info.Params) != 1 || info.Params[0].Placeholder != "<x>" || !info.Params[0].Rest {
					t.Fatalf("SkillDetail = %+v", info)
				}
			},
		},
		{
			name: "ComposePrompt", method: hostapi.MethodSessionComposePrompt,
			wantParams: map[string]any{
				"sessionId": "s-1", "prompt": "/sk hi",
				"skills": []any{map[string]any{"name": "sk", "args": []any{"a"}}},
			},
			result: `{"prompt":"rendered","used":["sk"],"missing":["other"]}`,
			call: func(ctx context.Context, c *Client) (any, error) {
				return c.ComposePrompt(ctx, hostapi.WireComposePromptParams{
					SessionID: "s-1", Prompt: "/sk hi",
					Skills: []hostapi.WireSkillSelection{{Name: "sk", Args: []string{"a"}}},
				})
			},
			verify: func(t *testing.T, got any) {
				comp := got.(hostapi.WireComposedPrompt)
				if comp.Prompt != "rendered" || len(comp.Used) != 1 || comp.Used[0] != "sk" || len(comp.Missing) != 1 || comp.Missing[0] != "other" {
					t.Fatalf("ComposePrompt = %+v", comp)
				}
			},
		},
		{
			name: "FetchModels", method: hostapi.MethodSessionFetchModels,
			wantParams: map[string]any{"sessionId": "s-1"},
			result:     `{"models":[{"provider":"openai","id":"m1","label":"M1"}],"text":"fetched"}`,
			call:       func(ctx context.Context, c *Client) (any, error) { return c.FetchModels(ctx, "s-1") },
			verify: func(t *testing.T, got any) {
				res := got.(hostapi.WireFetchResult)
				if res.Text != "fetched" || len(res.Models) != 1 || res.Models[0].ID != "m1" {
					t.Fatalf("FetchModels = %+v", res)
				}
			},
		},
		{
			name: "IssueEventTicket", method: hostapi.MethodHostIssueEventTicket,
			wantParams: map[string]any{"sessionId": "s-1", "subscriptionId": "sub-1", "ttlMs": float64(60000)},
			result:     `{"ticket":"tok-1","expiresAt":"2023-11-14T22:13:20Z","sessionId":"s-1","subscriptionId":"sub-1","role":"owner"}`,
			call: func(ctx context.Context, c *Client) (any, error) {
				return c.IssueEventTicket(ctx, hostapi.WireEventTicketParams{
					SessionID: "s-1", SubscriptionID: "sub-1", TTLMs: 60000,
				})
			},
			verify: func(t *testing.T, got any) {
				tk := got.(hostapi.WireEventTicket)
				if tk.Ticket != "tok-1" || tk.SessionID != "s-1" || tk.SubscriptionID != "sub-1" || tk.Role != "owner" || tk.ExpiresAt.IsZero() {
					t.Fatalf("IssueEventTicket = %+v", tk)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { runMethodCase(t, tc) })
	}
}

// TestWrapperPassesWireErrorsThrough pins §4.5 for the typed layer: a host error
// is returned as *hostapi.WireError with its code, message and data intact and
// matches the §4.5 sentinel, not flattened into a string.
func TestWrapperPassesWireErrorsThrough(t *testing.T) {
	h, dir := newScriptedHost(t)
	h.on(hostapi.MethodSessionList, func(c *scriptedConn, f frame) {
		c.respondError(f.ID, hostapi.NewErrorData(hostapi.ErrCodeForbidden, "cwd not allowed", map[string]string{"cwd": "/etc"}))
	})
	h.on(hostapi.MethodSessionPrompt, func(c *scriptedConn, f frame) {
		c.respondError(f.ID, hostapi.NewError(hostapi.ErrCodeBusy, "session is busy"))
	})
	c := connectScripted(t, dir)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_, err := c.ListSessions(ctx, 0)
	var werr *hostapi.WireError
	if !errors.As(err, &werr) {
		t.Fatalf("ListSessions error = %v (%T), want *hostapi.WireError", err, err)
	}
	if werr.Code != hostapi.ErrCodeForbidden || werr.Message != "cwd not allowed" || string(werr.Data) != `{"cwd":"/etc"}` {
		t.Fatalf("wire error = %+v", werr)
	}
	if !errors.Is(err, hostapi.ErrForbidden) {
		t.Fatalf("errors.Is(err, ErrForbidden) = false for %v", err)
	}

	if _, err := c.SubmitPrompt(ctx, "s-1", "hi"); !errors.Is(err, hostapi.ErrBusy) {
		t.Fatalf("SubmitPrompt error = %v, want ERR_BUSY", err)
	}
}

// TestSubmitPromptMintsAFreshClientPromptIDPerCall pins the idempotency key
// contract (§4.9.5): the wrapper mints one per call and never reuses it, while a
// caller-supplied id is sent unchanged so a retry stays idempotent.
func TestSubmitPromptMintsAFreshClientPromptIDPerCall(t *testing.T) {
	h, dir := newScriptedHost(t)
	var ids []string
	h.on(hostapi.MethodSessionPrompt, func(c *scriptedConn, f frame) {
		var p hostapi.WirePromptParams
		if err := unmarshalRaw(f.Params, &p); err != nil {
			t.Errorf("decode prompt params: %v", err)
		}
		ids = append(ids, p.ClientPromptID)
		c.respond(f, hostapi.WireSubmitResult{State: hostapi.SubmitStateStarted, RunID: "r"})
	})
	c := connectScripted(t, dir)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if _, err := c.SubmitPrompt(ctx, "s-1", "one"); err != nil {
		t.Fatalf("SubmitPrompt one: %v", err)
	}
	if _, err := c.SubmitPrompt(ctx, "s-1", "one"); err != nil {
		t.Fatalf("SubmitPrompt two: %v", err)
	}
	if _, err := c.SubmitPromptParams(ctx, hostapi.WirePromptParams{SessionID: "s-1", Text: "retry", ClientPromptID: "caller-key"}); err != nil {
		t.Fatalf("SubmitPromptParams: %v", err)
	}
	if _, err := c.SubmitPromptParams(ctx, hostapi.WirePromptParams{SessionID: "s-1", Text: "minted"}); err != nil {
		t.Fatalf("SubmitPromptParams minted: %v", err)
	}
	if len(ids) != 4 {
		t.Fatalf("host saw %d prompts, want 4", len(ids))
	}
	if ids[0] == "" || ids[1] == "" {
		t.Fatalf("minted ids = %q, %q; want non-empty", ids[0], ids[1])
	}
	if ids[0] == ids[1] {
		t.Fatalf("two SubmitPrompt calls reused the idempotency key %q", ids[0])
	}
	if ids[2] != "caller-key" {
		t.Fatalf("caller-supplied clientPromptID = %q, want it sent unchanged", ids[2])
	}
	if ids[3] == "" || ids[3] == ids[0] || ids[3] == ids[1] {
		t.Fatalf("an empty clientPromptID was not minted afresh: %q", ids[3])
	}
}

// TestFetchHistoryPagesWithOneSnapshot pins the paging loop: the first request
// opens a snapshot, every later page names the same snapshot id and advances the
// offset, and the messages come back concatenated in order.
func TestFetchHistoryPagesWithOneSnapshot(t *testing.T) {
	h, dir := newScriptedHost(t)
	var pages []hostapi.WireSessionHistoryParams
	h.on(hostapi.MethodSessionHistory, func(c *scriptedConn, f frame) {
		var p hostapi.WireSessionHistoryParams
		if err := unmarshalRaw(f.Params, &p); err != nil {
			t.Errorf("decode history params: %v", err)
		}
		pages = append(pages, p)
		switch len(pages) {
		case 1:
			c.respondRaw(f, json.RawMessage(`{"messages":[{"role":"user","content":[{"type":"text","text":"q1"}]},{"role":"assistant","content":[{"type":"text","text":"a1"}]}],"nextOffset":2,"complete":false,"snapshotId":"snap-1"}`))
		case 2:
			c.respondRaw(f, json.RawMessage(`{"messages":[{"role":"user","content":[{"type":"text","text":"q2"}]}],"nextOffset":3,"complete":false,"snapshotId":"snap-1"}`))
		default:
			c.respondRaw(f, json.RawMessage(`{"messages":[{"role":"assistant","content":[{"type":"text","text":"a2"}]}],"nextOffset":4,"complete":true,"snapshotId":"snap-1"}`))
		}
	})
	c := connectScripted(t, dir)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	msgs, err := c.FetchHistory(ctx, "s-1")
	if err != nil {
		t.Fatalf("FetchHistory: %v", err)
	}
	if len(pages) != 3 {
		t.Fatalf("host saw %d history pages, want 3", len(pages))
	}
	if pages[0].SnapshotID != "" || pages[0].Offset != 0 {
		t.Fatalf("first page = %+v, want no snapshot id and offset 0", pages[0])
	}
	for i, p := range pages {
		if p.SessionID != "s-1" {
			t.Fatalf("page %d session = %q", i, p.SessionID)
		}
		if i > 0 && p.SnapshotID != "snap-1" {
			t.Fatalf("page %d snapshot = %q, want the first page's snapshot id", i, p.SnapshotID)
		}
	}
	if pages[1].Offset != 2 || pages[2].Offset != 3 {
		t.Fatalf("page offsets = %d, %d; want 2 then 3", pages[1].Offset, pages[2].Offset)
	}
	var texts []string
	for _, m := range msgs {
		texts = append(texts, m.Content[0].Text)
	}
	if got := strings.Join(texts, ","); got != "q1,a1,q2,a2" {
		t.Fatalf("FetchHistory messages = %q, want the pages concatenated in order", got)
	}
}

// TestFetchHistoryRejectsAStalledHost pins the loop's own bounds: a host that
// answers complete=false without advancing the offset (or never completes) is an
// error, not an infinite loop in the client.
func TestFetchHistoryRejectsAStalledHost(t *testing.T) {
	t.Run("no-progress", func(t *testing.T) {
		h, dir := newScriptedHost(t)
		h.on(hostapi.MethodSessionHistory, func(c *scriptedConn, f frame) {
			c.respondRaw(f, json.RawMessage(`{"messages":[],"nextOffset":0,"complete":false,"snapshotId":"snap-1"}`))
		})
		c := connectScripted(t, dir)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := c.FetchHistory(ctx, "s-1")
		if err == nil || !strings.Contains(err.Error(), "no progress") {
			t.Fatalf("FetchHistory error = %v, want a no-progress error", err)
		}
	})
	t.Run("never-completes", func(t *testing.T) {
		h, dir := newScriptedHost(t)
		n := 0
		h.on(hostapi.MethodSessionHistory, func(c *scriptedConn, f frame) {
			n++
			c.respondRaw(f, json.RawMessage(fmt.Sprintf(`{"messages":[],"nextOffset":%d,"complete":false,"snapshotId":"snap-1"}`, n)))
		})
		c := connectScripted(t, dir)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, err := c.FetchHistory(ctx, "s-1")
		if err == nil || !strings.Contains(err.Error(), "did not complete") {
			t.Fatalf("FetchHistory error = %v, want the page-count bound", err)
		}
		if n != maxHistoryPages {
			t.Fatalf("FetchHistory requested %d pages, want %d (the bound)", n, maxHistoryPages)
		}
	})
}
