// This file holds the concurrency, queue, cancellation and backpressure
// contract tests (spec-host-standard-interface §4.3, §4.5, §4.6, §4.7, §4.10,
// TC-CONC-001..018): queueing while a run is in flight, maintenance busy
// windows, the cancel result matrix, idempotency under concurrency, slow
// subscriber overflow without blocking the run, parallel close, lease expiry
// during a turn, the concurrent RPC race mix and pending reverse requests.
//
// The tests assert only observable values: wire results, wire frames, the
// manager's counters and the scripted host's recorded calls.
package hostmanager

import (
	"context"
	"encoding/json"
	"errors"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
)

// promptCall submits one prompt and returns the typed wire result.
func promptCall(t *testing.T, f *fixture, lease, sessionID, clientPromptID string, p hostapi.WirePromptParams) hostapi.WireSubmitResult {
	t.Helper()
	p.SessionID = sessionID
	p.ClientPromptID = clientPromptID
	res := f.mustCall(lease, hostapi.MethodSessionPrompt, p)
	out, ok := res.(hostapi.WireSubmitResult)
	if !ok {
		t.Fatalf("prompt returned %T", res)
	}
	return out
}

// TestPromptQueuesWhileRunningAndCarriesQueueID is TC-CONC-001: a prompt sent
// while a run is in flight answers state=queued with the queue id instead of
// ERR_BUSY, and the queue.update frames republish the whole pending list with
// its content intact.
func TestPromptQueuesWhileRunningAndCarriesQueueID(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	host := f.factory.last()
	sub, _ := f.m.Subscription(created.SubscriptionID)

	// First prompt starts a run.
	host.script(func(h *fakeHost) {
		h.submitResult = agenthost.SubmitResult{State: agenthost.SubmitStarted, RunID: "run-1"}
	})
	first := promptCall(t, f, lease, id, "p-1", hostapi.WirePromptParams{Text: "first"})
	if first.State != hostapi.SubmitStateStarted || first.RunID != "run-1" {
		t.Fatalf("first prompt = %+v, want started run-1", first)
	}
	emitAndWait(t, f, id, host, agenthost.RunStarted{RunID: "run-1", Prompt: "first"})

	// A second prompt while the run is active queues instead of failing.
	host.script(func(h *fakeHost) {
		h.submitResult = agenthost.SubmitResult{State: agenthost.SubmitQueued, QueueID: 42}
	})
	second := promptCall(t, f, lease, id, "p-2", hostapi.WirePromptParams{Text: "second"})
	if second.State != hostapi.SubmitStateQueued {
		t.Fatalf("queued prompt state = %q, want queued (never ERR_BUSY while running)", second.State)
	}
	if second.QueueID != 42 {
		t.Fatalf("queued prompt queueId = %d, want 42", second.QueueID)
	}
	if second.RunID != "" {
		t.Fatalf("queued prompt carried runId %q, want omitted", second.RunID)
	}

	// The host publishes the pending list: content and display survive.
	emitAndWait(t, f, id, host, agenthost.QueueUpdate{Rev: 7, Items: []agenthost.QueuedPrompt{
		{ID: 42, Text: "second", Display: "second (shown)", Content: agentcore.ContentList{agentcore.NewTextContent("second")}},
	}})
	frame := drainUntilType(t, sub, hostapi.EventTypeQueueUpdate, "")
	var data hostapi.WireQueueUpdateData
	eventData(t, frame, &data)
	if data.Rev != 7 {
		t.Fatalf("queue.update rev = %d, want 7", data.Rev)
	}
	if len(data.Items) != 1 {
		t.Fatalf("queue.update items = %d, want 1", len(data.Items))
	}
	it := data.Items[0]
	if it.ID != 42 || it.Text != "second" || it.Display != "second (shown)" {
		t.Fatalf("queue item = %+v", it)
	}
	if len(it.Content) != 1 || it.Content[0].Type != agentcore.ContentTypeText || it.Content[0].Text != "second" {
		t.Fatalf("queue item content = %+v, want the structured block preserved", it.Content)
	}
}

// TestQueuedPromptsRunInOrderAndQueueShrinks is TC-CONC-002 (and the host half
// of TC-TUI-005's "完成后自动执行"): two queued prompts
// start in queue order, each queue.update names the items still waiting, and the
// drained queue serializes as an empty array rather than null.
func TestQueuedPromptsRunInOrderAndQueueShrinks(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	host := f.factory.last()
	sub, ok := f.m.Subscription(created.SubscriptionID)
	if !ok {
		t.Fatal("subscription missing")
	}

	host.script(func(h *fakeHost) {
		h.submitResult = agenthost.SubmitResult{State: agenthost.SubmitStarted, RunID: "run-0"}
	})
	promptCall(t, f, lease, id, "p-0", hostapi.WirePromptParams{Text: "zero"})
	emitAndWait(t, f, id, host, agenthost.RunStarted{RunID: "run-0", Prompt: "zero"})

	host.script(func(h *fakeHost) {
		h.submitResult = agenthost.SubmitResult{State: agenthost.SubmitQueued, QueueID: 1}
	})
	a := promptCall(t, f, lease, id, "p-a", hostapi.WirePromptParams{Text: "A"})
	host.script(func(h *fakeHost) {
		h.submitResult = agenthost.SubmitResult{State: agenthost.SubmitQueued, QueueID: 2}
	})
	b := promptCall(t, f, lease, id, "p-b", hostapi.WirePromptParams{Text: "B"})
	if a.QueueID != 1 || b.QueueID != 2 {
		t.Fatalf("queue ids = %d,%d, want 1,2 (allocated in submit order)", a.QueueID, b.QueueID)
	}

	queueItems := []*hostapi.WireQueueUpdateData{}
	waitQueue := func() {
		frame := drainUntilType(t, sub, hostapi.EventTypeQueueUpdate, "")
		var d hostapi.WireQueueUpdateData
		eventData(t, frame, &d)
		queueItems = append(queueItems, &d)
	}

	// Both queued; the run of run-0 ends and A starts.
	emitAndWait(t, f, id, host, agenthost.QueueUpdate{Rev: 2, Items: []agenthost.QueuedPrompt{
		{ID: 1, Text: "A", Display: "A"}, {ID: 2, Text: "B", Display: "B"},
	}})
	waitQueue()
	emitAndWait(t, f, id, host, agenthost.Done{RunID: "run-0"})
	emitAndWait(t, f, id, host, agenthost.RunStarted{RunID: "run-a", Prompt: "A"})
	emitAndWait(t, f, id, host, agenthost.QueueUpdate{Rev: 3, Items: []agenthost.QueuedPrompt{
		{ID: 2, Text: "B", Display: "B"},
	}})
	waitQueue()
	emitAndWait(t, f, id, host, agenthost.Done{RunID: "run-a"})
	emitAndWait(t, f, id, host, agenthost.RunStarted{RunID: "run-b", Prompt: "B"})
	emitAndWait(t, f, id, host, agenthost.QueueUpdate{Rev: 4, Items: nil})
	waitQueue()

	if len(queueItems) != 3 {
		t.Fatalf("queue.update frames = %d, want 3", len(queueItems))
	}
	if got := idsOf(queueItems[0].Items); len(got) != 2 || got[0] != 1 || got[1] != 2 {
		t.Fatalf("first queue.update ids = %v, want [1 2]", got)
	}
	if got := idsOf(queueItems[1].Items); len(got) != 1 || got[0] != 2 {
		t.Fatalf("after A started queue.update ids = %v, want [2]", got)
	}
	if queueItems[2].Items == nil || len(queueItems[2].Items) != 0 {
		t.Fatalf("drained queue.update items = %#v, want an empty non-nil array", queueItems[2].Items)
	}
	// The empty array must serialize as [] rather than null.
	raw, err := json.Marshal(queueItems[2])
	if err != nil {
		t.Fatalf("marshal drained queue.update: %v", err)
	}
	if !strings.Contains(string(raw), `"items":[]`) {
		t.Fatalf("drained queue.update JSON = %s, want \"items\":[]", raw)
	}

	// The queued prompts started in order, one run.started each.
	rr := resumeResult(t, f, lease, hostapi.WireSessionResumeParams{
		SessionID: id, Mode: hostapi.ResumeModeOwner, AfterSeq: ptrUint64(0),
		IncludeHistory: ptrBool(false), Subscribe: ptrBool(false),
	})
	var runs []string
	for _, ev := range rr.Replay {
		if ev.Type == hostapi.EventTypeRunStarted {
			var d hostapi.WireRunStartedData
			eventData(t, &ev, &d)
			runs = append(runs, d.Prompt)
		}
	}
	if len(runs) != 3 || runs[0] != "zero" || runs[1] != "A" || runs[2] != "B" {
		t.Fatalf("started runs = %v, want [zero A B]", runs)
	}
}

// idsOf projects queue items onto their ids.
func idsOf(items []hostapi.WireQueuedPrompt) []uint64 {
	out := make([]uint64, 0, len(items))
	for _, it := range items {
		out = append(out, it.ID)
	}
	return out
}

// TestMaintenanceWindowRefusesPromptAndConfigurers is TC-CONC-003/006: while the
// host is in a maintenance operation every starter and configurer answers
// ERR_BUSY, and neither the queue nor the published Rev moves.
func TestMaintenanceWindowRefusesPromptAndConfigurers(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	host := f.factory.last()
	sub, _ := f.m.Subscription(created.SubscriptionID)
	hub := liveSession(t, f, id).hub

	before := stateOf(t, f, lease, id)
	host.script(func(h *fakeHost) {
		h.submitErr = agenthost.ErrBusy
		h.setErr = agenthost.ErrBusy
		h.setMCPErr = agenthost.ErrBusy
		h.compactErr = agenthost.ErrBusy
		h.rebuildErr = agenthost.ErrBusy
		h.reloadErr = agenthost.ErrBusy
		h.fetchErr = agenthost.ErrBusy
	})

	calls := []struct {
		name   string
		method string
		params any
	}{
		{"prompt", hostapi.MethodSessionPrompt, hostapi.WirePromptParams{SessionID: id, Text: "x", ClientPromptID: "p-1"}},
		{"setModel", hostapi.MethodSessionSetModel, hostapi.WireSessionSetModelParams{SessionID: id, Model: "m2"}},
		{"setThinking", hostapi.MethodSessionSetThinking, hostapi.WireSessionSetThinkingParams{SessionID: id, Thinking: hostapi.ThinkingHigh}},
		{"setMCP", hostapi.MethodSessionSetMCP, hostapi.WireSessionSetMCPParams{SessionID: id, Name: "srv", On: true}},
		{"compact", hostapi.MethodSessionCompact, hostapi.WireSessionIDParams{SessionID: id}},
		{"rebuild", hostapi.MethodSessionRebuild, hostapi.WireSessionIDParams{SessionID: id}},
		{"reload", hostapi.MethodSessionReload, hostapi.WireSessionIDParams{SessionID: id}},
		{"fetchModels", hostapi.MethodSessionFetchModels, hostapi.WireSessionIDParams{SessionID: id}},
	}
	for _, tc := range calls {
		_, err := f.call(lease, tc.method, tc.params)
		if got := errCodeOf(t, err); got != hostapi.ErrCodeBusy {
			t.Fatalf("%s in a maintenance window: code = %d, want ERR_BUSY (%d)", tc.name, got, hostapi.ErrCodeBusy)
		}
	}

	// No run started, no queue update, no Rev moved.
	if seq := hub.Seq(); seq != 0 {
		t.Fatalf("maintenance refusals produced %d sequenced events, want 0", seq)
	}
	if frames := drainAvailable(t, sub); len(frames) != 0 {
		t.Fatalf("maintenance refusals emitted frames: %v", eventTypes(frames))
	}
	after := stateOf(t, f, lease, id)
	if after.Rev != before.Rev {
		t.Fatalf("maintenance refusals moved the snapshot rev from %d to %d", before.Rev, after.Rev)
	}
	if after.Snapshot.Pending != nil || after.Snapshot.Model.ID != before.Snapshot.Model.ID {
		t.Fatalf("a refused setModel changed the configuration: %+v", after.Snapshot)
	}
	// The host itself answered busy. What must not happen is the refusal being
	// remembered as the prompt's idempotent answer: once the window closes, the
	// retry with the same clientPromptID runs for real.
	windowClosed := host.submitRequests()
	host.script(func(h *fakeHost) {
		h.submitErr = nil
		h.submitResult = agenthost.SubmitResult{State: agenthost.SubmitStarted, RunID: "run-after"}
	})
	retry := promptCall(t, f, lease, id, "p-1", hostapi.WirePromptParams{Text: "x"})
	if retry.State != hostapi.SubmitStateStarted || retry.RunID != "run-after" {
		t.Fatalf("retry after the maintenance window = %+v, want started run-after", retry)
	}
	if got := len(host.submitRequests()); got != len(windowClosed)+1 {
		t.Fatalf("submits = %d, want %d (one more after the window closed)", got, len(windowClosed)+1)
	}
}

// TestAwaitingReloadAnswersAndStartsOnce is TC-CONC-004: a prompt that lands in
// an auto-reload window answers awaiting_reload (no queue id), the reload later
// starts it under the original prompt, exactly once.
func TestAwaitingReloadAnswersAndStartsOnce(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	host := f.factory.last()

	host.script(func(h *fakeHost) {
		h.submitResult = agenthost.SubmitResult{State: agenthost.SubmitAwaitingReload}
	})
	res := promptCall(t, f, lease, id, "p-reload", hostapi.WirePromptParams{Text: "after reload"})
	if res.State != hostapi.SubmitStateAwaitingReload {
		t.Fatalf("state = %q, want %q", res.State, hostapi.SubmitStateAwaitingReload)
	}
	if res.QueueID != 0 || res.RunID != "" {
		t.Fatalf("awaiting_reload carried queueId=%d runId=%q, want both omitted", res.QueueID, res.RunID)
	}

	// The same clientPromptID replays the same answer without a second submit.
	again := promptCall(t, f, lease, id, "p-reload", hostapi.WirePromptParams{Text: "after reload"})
	if again != res {
		t.Fatalf("idempotent replay = %+v, want %+v", again, res)
	}
	if reqs := host.submitRequests(); len(reqs) != 1 {
		t.Fatalf("host saw %d submits, want 1", len(reqs))
	}

	// The reload completes and starts the held prompt once. A merged pending
	// prompt produces no queue.update (it never joins the queue, §4.3).
	emitAndWait(t, f, id, host, agenthost.RunStarted{RunID: "run-r", Prompt: "after reload"})
	emitAndWait(t, f, id, host, agenthost.Done{RunID: "run-r"})

	rr := resumeResult(t, f, lease, hostapi.WireSessionResumeParams{
		SessionID: id, Mode: hostapi.ResumeModeOwner, AfterSeq: ptrUint64(0),
		IncludeHistory: ptrBool(false), Subscribe: ptrBool(false),
	})
	starts, queueUpdates := 0, 0
	for _, ev := range rr.Replay {
		switch ev.Type {
		case hostapi.EventTypeRunStarted:
			starts++
		case hostapi.EventTypeQueueUpdate:
			queueUpdates++
		}
	}
	if starts != 1 {
		t.Fatalf("run.started frames = %d, want exactly 1", starts)
	}
	if queueUpdates != 0 {
		t.Fatalf("awaiting_reload produced %d queue.update frames, want 0", queueUpdates)
	}
}

// TestSetModelWhileRunningIsPublishedAsPending is TC-CONC-005: a setModel in
// flight succeeds, the applied generation is unchanged and the new one shows up
// as Snapshot.Pending on the wire; the same holds for setThinking.
func TestSetModelWhileRunningIsPublishedAsPending(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	host := f.factory.last()
	host.script(func(h *fakeHost) {
		h.pendingSet = true
		h.snap.Running = true
		h.snap.Busy = true
		h.snap.Operation = agenthost.OpPrompt
	})

	res := f.mustCall(lease, hostapi.MethodSessionSetModel, hostapi.WireSessionSetModelParams{
		SessionID: id, Model: "next-model",
	}).(hostapi.WireSetResult)
	if res.Snapshot.Model.ID != "fake-model" {
		t.Fatalf("applied model = %q, want the old generation while the run streams", res.Snapshot.Model.ID)
	}
	if res.Snapshot.Pending == nil || res.Snapshot.Pending.ID != "next-model" {
		t.Fatalf("snapshot.pending = %+v, want next-model", res.Snapshot.Pending)
	}

	think := f.mustCall(lease, hostapi.MethodSessionSetThinking, hostapi.WireSessionSetThinkingParams{
		SessionID: id, Thinking: hostapi.ThinkingHigh,
	}).(hostapi.WireSetResult)
	if think.Snapshot.Pending == nil || think.Snapshot.Pending.Thinking != hostapi.ThinkingHigh {
		t.Fatalf("snapshot.pending after setThinking = %+v, want thinking=high", think.Snapshot.Pending)
	}

	// The authoritative state agrees with the setter's response.
	st := stateOf(t, f, lease, id)
	if st.Snapshot.Pending == nil || st.Snapshot.Pending.ID != "next-model" {
		t.Fatalf("session.state pending = %+v, want next-model", st.Snapshot.Pending)
	}
	if st.Snapshot.Model.ID != "fake-model" {
		t.Fatalf("session.state applied model = %q, want the old generation", st.Snapshot.Model.ID)
	}
}

// TestCancelResultMatrixAndIdleIdempotence is TC-CONC-007/008/009: the cancel
// answer names the operation that was actually stopped (run, compact-attempt,
// rebuild) and reports running=true/cancelled=false for the operations that are
// not cancellable (reload, mcp, fetch); an idle or repeated cancel answers
// cancelled=false without error and without producing an event.
func TestCancelResultMatrixAndIdleIdempotence(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	host := f.factory.last()
	hub := liveSession(t, f, id).hub

	// Idle: nothing is cancelled, nothing happens.
	idle := f.mustCall(lease, hostapi.MethodSessionCancel, hostapi.WireSessionIDParams{SessionID: id}).(hostapi.WireCancelResult)
	if idle.Cancelled || idle.Running || idle.Operation != "" || idle.RunID != "" {
		t.Fatalf("idle cancel = %+v, want all-zero", idle)
	}
	if seq := hub.Seq(); seq != 0 {
		t.Fatalf("idle cancel produced %d sequenced events, want 0", seq)
	}
	// Idempotent: a second idle cancel answers the same and still emits nothing.
	again := f.mustCall(lease, hostapi.MethodSessionCancel, hostapi.WireSessionIDParams{SessionID: id}).(hostapi.WireCancelResult)
	if again != idle {
		t.Fatalf("second idle cancel = %+v, want %+v", again, idle)
	}
	if seq := hub.Seq(); seq != 0 {
		t.Fatalf("second idle cancel produced %d sequenced events, want 0", seq)
	}

	cases := []struct {
		name string
		host agenthost.CancelResult
		want hostapi.WireCancelResult
	}{
		{
			name: "run",
			host: agenthost.CancelResult{Stopped: true, Running: true, Operation: agenthost.CancelOpRun, RunID: "r1"},
			want: hostapi.WireCancelResult{Cancelled: true, Running: true, Operation: hostapi.CancelOpRun, RunID: "r1"},
		},
		{
			name: "compact-attempt",
			host: agenthost.CancelResult{Stopped: true, Operation: agenthost.CancelOpCompactAttempt},
			want: hostapi.WireCancelResult{Cancelled: true, Operation: hostapi.CancelOpCompactAttempt},
		},
		{
			name: "rebuild",
			host: agenthost.CancelResult{Stopped: true, Operation: agenthost.CancelOpRebuild},
			want: hostapi.WireCancelResult{Cancelled: true, Operation: hostapi.CancelOpRebuild},
		},
		{
			name: "reload not cancellable",
			host: agenthost.CancelResult{Stopped: false, Running: true, Operation: agenthost.CancelOpReload},
			want: hostapi.WireCancelResult{Cancelled: false, Running: true, Operation: hostapi.CancelOpReload},
		},
		{
			name: "mcp not cancellable",
			host: agenthost.CancelResult{Stopped: false, Running: true, Operation: agenthost.CancelOpMCP},
			want: hostapi.WireCancelResult{Cancelled: false, Running: true, Operation: hostapi.CancelOpMCP},
		},
		{
			name: "fetch not cancellable",
			host: agenthost.CancelResult{Stopped: false, Running: true, Operation: agenthost.CancelOpFetch},
			want: hostapi.WireCancelResult{Cancelled: false, Running: true, Operation: hostapi.CancelOpFetch},
		},
	}
	for _, tc := range cases {
		host.script(func(h *fakeHost) { h.cancelRes = tc.host })
		got := f.mustCall(lease, hostapi.MethodSessionCancel, hostapi.WireSessionIDParams{SessionID: id}).(hostapi.WireCancelResult)
		if got != tc.want {
			t.Fatalf("%s cancel = %+v, want %+v", tc.name, got, tc.want)
		}
	}
	if seq := hub.Seq(); seq != 0 {
		t.Fatalf("cancel results produced %d sequenced events, want 0", seq)
	}
}

// TestPromptIdempotencyFingerprintCoversTheWholePayload is the payload half of
// TC-CONC-010: the idempotency fingerprint covers text, content, display and
// skills, so two prompts that differ only in their structured content (or only
// in the display) are a conflict, while an identical payload is executed once.
func TestPromptIdempotencyFingerprintCoversTheWholePayload(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	host := f.factory.last()
	host.script(func(h *fakeHost) {
		h.submitResult = agenthost.SubmitResult{State: agenthost.SubmitStarted, RunID: "r1"}
	})

	payload := hostapi.WirePromptParams{
		Text:    "hello",
		Display: "hello (displayed)",
		Content: hostapi.WireContentList{{Type: agentcore.ContentTypeText, Text: "hello"}},
	}
	first := promptCall(t, f, lease, id, "p-payload", payload)
	if first.State != hostapi.SubmitStateStarted {
		t.Fatalf("first prompt = %+v", first)
	}

	// Same id, same payload: the cached answer, no second submit.
	same := promptCall(t, f, lease, id, "p-payload", payload)
	if same != first {
		t.Fatalf("replayed prompt = %+v, want %+v", same, first)
	}
	if reqs := host.submitRequests(); len(reqs) != 1 {
		t.Fatalf("host saw %d submits, want 1", len(reqs))
	}

	// Each field alone is enough to change the payload.
	variants := []struct {
		name   string
		mutate func(*hostapi.WirePromptParams)
	}{
		{"content", func(p *hostapi.WirePromptParams) {
			p.Content = hostapi.WireContentList{{Type: agentcore.ContentTypeText, Text: "different"}}
		}},
		{"display", func(p *hostapi.WirePromptParams) { p.Display = "hello (other display)" }},
		{"text", func(p *hostapi.WirePromptParams) { p.Text = "different" }},
		{"skills", func(p *hostapi.WirePromptParams) {
			p.Skills = []hostapi.WireSkillSelection{{Name: "review"}}
		}},
	}
	for _, v := range variants {
		changed := payload
		v.mutate(&changed)
		_, err := f.call(lease, hostapi.MethodSessionPrompt, func() hostapi.WirePromptParams {
			changed.SessionID = id
			changed.ClientPromptID = "p-payload"
			return changed
		}())
		if got := errCodeOf(t, err); got != hostapi.ErrCodeConflict {
			t.Fatalf("only the %s changed with the same clientPromptID: code = %d, want ERR_CONFLICT (%d)",
				v.name, got, hostapi.ErrCodeConflict)
		}
		if reqs := host.submitRequests(); len(reqs) != 1 {
			t.Fatalf("the %s conflict still reached the host: %d submits", v.name, len(reqs))
		}
	}
}

// TestControlCallsAreServedDuringAStreamingRun is TC-CONC-011: while a run
// streams, state/history/cancel/resume calls are served promptly and the event
// stream keeps flowing — no control request waits for the run to finish and
// nothing deadlocks.
func TestControlCallsAreServedDuringAStreamingRun(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	host := f.factory.last()
	host.script(func(h *fakeHost) {
		h.cancelRes = agenthost.CancelResult{Stopped: true, Running: true, Operation: agenthost.CancelOpRun, RunID: "r1"}
	})

	emitAndWait(t, f, id, host, agenthost.RunStarted{RunID: "r1", Prompt: "stream"})

	const deltas = 200
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		for i := 0; i < deltas; i++ {
			host.emit(agenthost.TextDelta{RunID: "r1", Delta: "x"})
		}
		host.emit(agenthost.Done{RunID: "r1"})
	}()

	type outcome struct {
		name string
		err  error
		code int
	}
	results := make(chan outcome, 32)
	var wg sync.WaitGroup
	calls := []struct {
		name    string
		run     func() (any, error)
		allowed []int
	}{
		{"state", func() (any, error) {
			return f.call(lease, hostapi.MethodSessionState, hostapi.WireSessionIDParams{SessionID: id})
		}, []int{0}},
		{"history", func() (any, error) {
			return f.call(lease, hostapi.MethodSessionHistory, hostapi.WireSessionHistoryParams{SessionID: id, LimitMessages: 10})
		}, []int{0}},
		{"cancel", func() (any, error) {
			return f.call(lease, hostapi.MethodSessionCancel, hostapi.WireSessionIDParams{SessionID: id})
		}, []int{0}},
		{"resume", func() (any, error) {
			return f.call(lease, hostapi.MethodSessionResume, hostapi.WireSessionResumeParams{
				SessionID: id, Mode: hostapi.ResumeModeOwner, AfterSeq: ptrUint64(0),
				IncludeHistory: ptrBool(false), Subscribe: ptrBool(false),
			})
		}, []int{0}},
		{"list", func() (any, error) {
			return f.call(lease, hostapi.MethodSessionList, hostapi.WireSessionListParams{})
		}, []int{0}},
	}
	for round := 0; round < 4; round++ {
		for _, c := range calls {
			wg.Add(1)
			go func(name string, run func() (any, error)) {
				defer wg.Done()
				_, err := run()
				code := 0
				if err != nil {
					var we *hostapi.WireError
					if errors.As(err, &we) {
						code = we.Code
					} else {
						code = -1
					}
				}
				results <- outcome{name: name, err: err, code: code}
			}(c.name, c.run)
		}
	}
	served := make(chan struct{})
	go func() {
		wg.Wait()
		close(results)
		close(served)
	}()

	select {
	case <-served:
	case <-time.After(5 * time.Second):
		t.Fatalf("control requests did not finish while the run was streaming (hub seq=%d)", sessionSeq(f, id))
	}
	for res := range results {
		if res.err != nil {
			t.Fatalf("%s during a streaming run: %v", res.name, res.err)
		}
	}
	<-writerDone
	waitFor(t, func() bool { return sessionSeq(f, id) == 1+deltas+1 })
	if got := sessionSeq(f, id); got != 1+deltas+1 {
		t.Fatalf("hub seq = %d, want all %d events published", got, 1+deltas+1)
	}
}

// TestOverflowRemovesOnlyTheSlowSubscriptionAndRecovers is TC-CONC-012: a
// subscriber that stops reading is dropped with resync.required{overflow}; the
// run keeps publishing, a second session's subscription is untouched, and a
// fresh resume on the same session recovers.
func TestOverflowRemovesOnlyTheSlowSubscriptionAndRecovers(t *testing.T) {
	limits := hostapi.DefaultLimits()
	limits.MaxSubscriberEvents = 3
	f := newFixture(t, func(c *Config) { c.Limits = limits })
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	slow, ok := f.m.Subscription(created.SubscriptionID)
	if !ok {
		t.Fatal("slow subscription missing")
	}
	host := f.factory.last()

	// A second session on the same lease, drained continuously.
	other := f.create(lease)
	otherHost := f.factory.last()
	otherSub, ok := f.m.Subscription(other.SubscriptionID)
	if !ok {
		t.Fatal("other session subscription missing")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var otherSeen atomic.Int64
	go func() {
		for {
			if _, err := otherSub.Next(ctx); err != nil {
				return
			}
			otherSeen.Add(1)
		}
	}()
	// Keep the other session busy so its subscription is not the one being
	// tested for overflow.
	for i := 0; i < 3; i++ {
		emitAndWait(t, f, other.Session.ID, otherHost, agenthost.TextDelta{RunID: "o1", Delta: "y"})
	}
	waitFor(t, func() bool { return otherSeen.Load() == 3 })

	// Overflow the slow subscriber: the host's emit never blocks.
	published := make(chan struct{})
	go func() {
		for i := 0; i < 8; i++ {
			host.emit(agenthost.TextDelta{RunID: "r1", Delta: "x"})
		}
		close(published)
	}()
	select {
	case <-published:
	case <-time.After(5 * time.Second):
		t.Fatal("the run blocked on a slow subscriber")
	}
	waitFor(t, func() bool { return sessionSeq(f, id) >= 8 })

	// The slow subscription was removed with resync.required{overflow}.
	frame := nextFrame(t, slow)
	if frame.Event == nil || frame.Event.Type != hostapi.EventTypeResyncRequired {
		t.Fatalf("slow subscription frame = %+v, want resync.required", frame.Event)
	}
	var data hostapi.WireResyncRequiredData
	eventData(t, frame.Event, &data)
	// The budget is 3 events, so seqs 1..3 fit and seq 4 is the one that broke
	// it: that is the seq named by the resync frame (§4.4 rule 3).
	if data.Reason != hostapi.ResyncOverflow || data.SessionID != id || data.LastSeq != 4 {
		t.Fatalf("resync data = %+v, want overflow at lastSeq 4", data)
	}
	if _, err := slow.Next(immediateCtx); !errors.Is(err, ErrSubscriptionEnded) {
		t.Fatalf("slow subscription after resync: %v, want ErrSubscriptionEnded", err)
	}
	if got := f.m.Stats().Overflow; got == 0 {
		t.Fatal("the overflow counter did not move")
	}

	// The other session's subscription kept receiving.
	for i := 0; i < 3; i++ {
		emitAndWait(t, f, other.Session.ID, otherHost, agenthost.TextDelta{RunID: "o1", Delta: "y"})
	}
	waitFor(t, func() bool { return otherSeen.Load() == 6 })

	// Re-resume recovers the stream from the last received seq.
	rec := resumeResult(t, f, lease, hostapi.WireSessionResumeParams{
		SessionID: id, Mode: hostapi.ResumeModeOwner, AfterSeq: ptrUint64(0),
		IncludeHistory: ptrBool(false), Subscribe: ptrBool(true),
	})
	if rec.EventsTruncated {
		t.Fatal("the ring still covers afterSeq=0: the recovery replay must be complete")
	}
	if len(rec.Replay) != 8 {
		t.Fatalf("recovery replay = %d frames, want 8", len(rec.Replay))
	}
	recovered, ok := f.m.Subscription(rec.SubscriptionID)
	if !ok {
		t.Fatal("recovery subscription missing")
	}
	emitAndWait(t, f, id, host, agenthost.TextDelta{RunID: "r1", Delta: "after"})
	next := nextFrame(t, recovered)
	if next.Event.Seq != 9 {
		t.Fatalf("recovered live frame seq = %d, want 9", next.Event.Seq)
	}
}

// TestSlowSubscriberReconnectConcatenatesTheFullText is TC-CONC-013: the text a
// client ends up with after an overflow and a re-resume is byte-identical to
// the run's text — nothing is lost silently.
func TestSlowSubscriberReconnectConcatenatesTheFullText(t *testing.T) {
	limits := hostapi.DefaultLimits()
	limits.MaxSubscriberEvents = 3
	f := newFixture(t, func(c *Config) { c.Limits = limits })
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	host := f.factory.last()
	sub, ok := f.m.Subscription(created.SubscriptionID)
	if !ok {
		t.Fatal("subscription missing")
	}

	emitAndWait(t, f, id, host, agenthost.RunStarted{RunID: "r1", Prompt: "type"})
	const full = "abcdefghij"
	// The client applies run.started, then reads the first two deltas and stalls.
	if start := nextFrame(t, sub); start.Event.Type != hostapi.EventTypeRunStarted || start.Event.Seq != 1 {
		t.Fatalf("first frame = %s seq %d, want run.started seq 1", start.Event.Type, start.Event.Seq)
	}
	var got strings.Builder
	var lastSeen uint64
	for i := 0; i < 2; i++ {
		emitAndWait(t, f, id, host, agenthost.TextDelta{RunID: "r1", Delta: string(full[i])})
		frame := nextFrame(t, sub)
		var d hostapi.WireTextDeltaData
		eventData(t, frame.Event, &d)
		got.WriteString(d.Delta)
		lastSeen = frame.Event.Seq
	}
	if lastSeen != 3 {
		t.Fatalf("last applied seq = %d, want 3 (run.started + two deltas)", lastSeen)
	}

	// The rest of the run overflows the stalled queue.
	for i := 2; i < len(full); i++ {
		host.emit(agenthost.TextDelta{RunID: "r1", Delta: string(full[i])})
	}
	waitFor(t, func() bool { return sessionSeq(f, id) >= 1+uint64(len(full)) })
	emitAndWait(t, f, id, host, agenthost.Done{RunID: "r1"})

	// The stalled stream ends with resync.required; the client reconnects with
	// the last seq it applied.
	frame, err := sub.Next(context.Background())
	if err != nil {
		t.Fatalf("stalled Next: %v", err)
	}
	if frame.Event.Type != hostapi.EventTypeResyncRequired {
		t.Fatalf("stalled stream frame = %q, want resync.required", frame.Event.Type)
	}
	rec := resumeResult(t, f, lease, hostapi.WireSessionResumeParams{
		SessionID: id, Mode: hostapi.ResumeModeOwner, AfterSeq: ptrUint64(lastSeen),
		IncludeHistory: ptrBool(false), Subscribe: ptrBool(false),
	})
	if rec.EventsTruncated {
		t.Fatal("the ring covers the gap: the recovery replay must be complete")
	}
	for _, ev := range rec.Replay {
		if ev.Type != hostapi.EventTypeTextDelta {
			continue
		}
		var d hostapi.WireTextDeltaData
		eventData(t, &ev, &d)
		got.WriteString(d.Delta)
	}
	if got.String() != full {
		t.Fatalf("concatenated text = %q, want %q (no delta may be lost silently)", got.String(), full)
	}
}

// TestParallelCloseFinalizesOnceAndAnswersIdentically is TC-CONC-014: parallel
// and repeated session.close calls run one finalization, all callers get the
// same result and session.closed is emitted exactly once.
func TestParallelCloseFinalizesOnceAndAnswersIdentically(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	host := f.factory.last()
	sub, _ := f.m.Subscription(created.SubscriptionID)
	host.script(func(h *fakeHost) {
		h.closeRes = agenthost.CloseResult{
			Closed: true, ResumeHint: "pigo --resume s", PersistErr: errors.New("disk full"),
		}
	})
	release := host.blockClose()

	const callers = 8
	type answer struct {
		res hostapi.WireCloseResult
		err error
	}
	answers := make(chan answer, callers)
	var wg sync.WaitGroup
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out, err := f.call(lease, hostapi.MethodSessionClose, hostapi.WireSessionIDParams{SessionID: id})
			if err != nil {
				answers <- answer{err: err}
				return
			}
			answers <- answer{res: out.(hostapi.WireCloseResult)}
		}()
	}
	// Let the callers pile up on the blocked finalizer, then release it.
	waitFor(t, func() bool { return host.closeCount() == 0 && f.m.session(id) != nil })
	time.Sleep(5 * time.Millisecond)
	release()
	wg.Wait()
	close(answers)

	var first *hostapi.WireCloseResult
	for a := range answers {
		if a.err != nil {
			t.Fatalf("concurrent close failed: %v", a.err)
		}
		if first == nil {
			cp := a.res
			first = &cp
			continue
		}
		if a.res != *first {
			t.Fatalf("concurrent close results differ: %+v vs %+v", a.res, *first)
		}
	}
	if first == nil || !first.OK || first.SaveWarning == nil || first.SaveWarning.Code != hostapi.ErrCodePersistFailed {
		t.Fatalf("close result = %+v, want ok with a 1020 saveWarning", first)
	}
	if got := host.closeCount(); got != 1 {
		t.Fatalf("host.Close ran %d times, want 1", got)
	}
	if got := f.m.Stats().Closed; got != 1 {
		t.Fatalf("closed counter = %d, want 1", got)
	}

	// Exactly one session.closed frame reached the stream.
	frames := drainUntilEnd(t, sub)
	closedCount := 0
	for _, fr := range frames {
		if fr.Event != nil && fr.Event.Type == hostapi.EventTypeSessionClosed {
			closedCount++
		}
	}
	if closedCount != 1 {
		t.Fatalf("session.closed frames = %d, want 1 (%v)", closedCount, eventTypes(frames))
	}

	// A late retry still answers the cached result, not ERR_CLOSED.
	out, err := f.call(lease, hostapi.MethodSessionClose, hostapi.WireSessionIDParams{SessionID: id})
	if err != nil {
		t.Fatalf("retry close: %v", err)
	}
	if out.(hostapi.WireCloseResult) != *first {
		t.Fatalf("retry close = %+v, want %+v", out, *first)
	}
}

// TestGoroutinesReturnToBaselineAcrossSessionRounds is TC-CONC-015 and TC-LIFE-007
// (concurrency cleanup: no leaked goroutine/channel across session rounds):
// creating, running, streaming and closing sessions in a loop leaves no goroutine
// behind.
func TestGoroutinesReturnToBaselineAcrossSessionRounds(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	// One warm-up round so one-off runtime goroutines are not counted.
	warm := f.create(lease)
	f.mustCall(lease, hostapi.MethodSessionClose, hostapi.WireSessionIDParams{SessionID: warm.Session.ID})
	waitFor(t, func() bool { return f.m.session(warm.Session.ID) == nil })
	baseline := runtime.NumGoroutine()

	for round := 0; round < 8; round++ {
		created := f.create(lease)
		id := created.Session.ID
		host := f.factory.last()
		sub, ok := f.m.Subscription(created.SubscriptionID)
		if !ok {
			t.Fatalf("round %d: subscription missing", round)
		}
		host.script(func(h *fakeHost) {
			h.submitResult = agenthost.SubmitResult{State: agenthost.SubmitStarted, RunID: "r1"}
		})
		promptCall(t, f, lease, id, "p-1", hostapi.WirePromptParams{Text: "go"})
		emitAndWait(t, f, id, host, agenthost.RunStarted{RunID: "r1", Prompt: "go"})
		emitAndWait(t, f, id, host, agenthost.TextDelta{RunID: "r1", Delta: "x"})
		emitAndWait(t, f, id, host, agenthost.Done{RunID: "r1"})
		if frames := drain(t, sub, 3); len(frames) != 3 {
			t.Fatalf("round %d: frames = %d", round, len(frames))
		}
		// A fresh observer subscription that is never opened (the transport
		// dropped before draining) must not leak either.
		res := resumeResult(t, f, lease, hostapi.WireSessionResumeParams{
			SessionID: id, Mode: hostapi.ResumeModeObserver, IncludeHistory: ptrBool(false), Subscribe: ptrBool(true),
		})
		if res.SubscriptionID == "" {
			t.Fatalf("round %d: observer resume returned no subscription", round)
		}
		f.mustCall(lease, hostapi.MethodSessionClose, hostapi.WireSessionIDParams{SessionID: id})
		waitFor(t, func() bool { return f.m.session(id) == nil })
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		n := runtime.NumGoroutine()
		if n <= baseline+2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("goroutines = %d after 8 session rounds, baseline %d (leak)", n, baseline)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestLeaseExpiryDuringARunKeepsTheTurn is TC-CONC-016 for the HTTP transport
// (only an HTTP lease expires by idle TTL; a socket lease lives as long as its
// connection, §5.1): the owner lease expires while a turn is in flight; the
// session becomes ownerless, its grants are cleared and the deny policy stays
// on the host flag, but the turn is not cancelled and an observer can take over
// the view while the owner token waits for the run to end before claiming
// ownership. The local-policy leg of the test (a local owner sees
// denySideEffects=false) is asserted at the takeover below.
func TestLeaseExpiryDuringARunKeepsTheTurn(t *testing.T) {
	limits := hostapi.DefaultLimits()
	limits.LeaseTTLMs = 100
	f := newFixture(t, func(c *Config) {
		c.Limits = limits
		c.SweepInterval = 10 * time.Millisecond
		c.DenySideEffects = true
	})
	installDelivery(f)
	owner := f.hello(f.m.NewHTTPPrincipal("conn-http-run", hostapi.RoleOwner))
	created := f.create(owner)
	id := created.Session.ID
	host := f.factory.last()
	sub, _ := f.m.Subscription(created.SubscriptionID)

	host.script(func(h *fakeHost) {
		h.snap.Running = true
		h.snap.Busy = true
		h.snap.Operation = agenthost.OpPrompt
	})
	emitAndWait(t, f, id, host, agenthost.RunStarted{RunID: "r1", Prompt: "long"})
	grantsBefore := host.grantsCleared()

	// A reverse request is waiting for this owner when the lease expires.
	failed := make(chan error, 1)
	f.m.router.register(&pendingRequest{
		RequestID: "rq-lease-expiry",
		SessionID: id,
		LeaseID:   owner,
		Kind:      reverseKindPermission,
		CreatedAt: f.clock.Now(),
		resolve:   func(_ []byte, err error) { failed <- err },
	})

	// The lease goes idle past its TTL: the sweeper releases it.
	f.clock.Advance(200 * time.Millisecond)
	waitFor(t, func() bool { return liveSession(t, f, id).OwnerLease() == "" })

	// The turn was not cancelled: nothing closed the host.
	if got := host.closeCount(); got != 0 {
		t.Fatalf("the lease expiry closed the host %d times, want 0 (the run must continue)", got)
	}
	if s := f.m.session(id); s == nil {
		t.Fatal("the session disappeared on lease expiry")
	}
	// Grants were cleared and the deny policy fell back to the host flag (never
	// false for an ownerless session).
	if got := host.grantsCleared(); got <= grantsBefore {
		t.Fatalf("grant clears = %d, want more than %d", got, grantsBefore)
	}
	if trace := host.denyTrace(); len(trace) == 0 || trace[len(trace)-1] != true {
		t.Fatalf("deny trace after ownerless = %v, want the host flag (true)", trace)
	}
	// The released lease's subscription is told to resync.
	frame := nextFrame(t, sub)
	if frame.Event.Type != hostapi.EventTypeResyncRequired {
		t.Fatalf("released lease subscription got %q, want resync.required", frame.Event.Type)
	}
	var rd hostapi.WireResyncRequiredData
	eventData(t, frame.Event, &rd)
	if rd.Reason != hostapi.ResyncLeaseReleased {
		t.Fatalf("resync reason = %q, want %q", rd.Reason, hostapi.ResyncLeaseReleased)
	}

	// The lease's pending reverse request failed; it can never be answered.
	select {
	case err := <-failed:
		if err == nil {
			t.Fatal("the expired lease's pending reverse request was resolved without an error")
		}
	default:
		t.Fatal("the expired lease's pending reverse request was not failed")
	}
	if got := f.m.router.Pending(); got != 0 {
		t.Fatalf("pending reverse requests after lease expiry = %d, want 0", got)
	}

	// The old lease is gone; a reconnect mints a fresh one.
	fresh := f.hello(f.m.NewLocalPrincipal("conn-reconnect"))
	if fresh == owner {
		t.Fatal("a fresh hello reused the expired lease id")
	}
	if _, err := f.call(owner, hostapi.MethodSessionState, hostapi.WireSessionIDParams{SessionID: id}); errCodeOf(t, err) != hostapi.ErrCodeLeaseExpired {
		t.Fatalf("expired lease call: code = %d, want ERR_LEASE_EXPIRED", errCodeOf(t, err))
	}

	// An observer can attach to the running ownerless session; the owner token
	// cannot claim it until the run ends.
	obs := resumeResult(t, f, fresh, hostapi.WireSessionResumeParams{
		SessionID: id, Mode: hostapi.ResumeModeAuto, Subscribe: ptrBool(false),
	})
	if obs.Role != hostapi.RoleObserver {
		t.Fatalf("auto resume of a running ownerless session = %q, want observer", obs.Role)
	}
	claim := f.localLease()
	_, err := f.call(claim, hostapi.MethodSessionResume, hostapi.WireSessionResumeParams{
		SessionID: id, Mode: hostapi.ResumeModeOwner, Subscribe: ptrBool(false),
	})
	if got := errCodeOf(t, err); got != hostapi.ErrCodeBusy {
		t.Fatalf("owner claim of a running session: code = %d, want ERR_BUSY", got)
	}

	// Once the run finishes the owner token takes over and the policy switches
	// back to the local policy.
	host.script(func(h *fakeHost) {
		h.snap.Running = false
		h.snap.Busy = false
		h.snap.Operation = agenthost.OpIdle
	})
	emitAndWait(t, f, id, host, agenthost.Done{RunID: "r1"})
	grantsBeforeTakeover := host.grantsCleared()
	taken := resumeResult(t, f, claim, hostapi.WireSessionResumeParams{
		SessionID: id, Mode: hostapi.ResumeModeOwner, IncludeHistory: ptrBool(false), Subscribe: ptrBool(false),
	})
	if taken.Role != hostapi.RoleOwner {
		t.Fatalf("takeover role = %q, want owner", taken.Role)
	}
	if got := host.grantsCleared(); got <= grantsBeforeTakeover {
		t.Fatal("the takeover did not clear the previous owner's session grants")
	}
	if trace := host.denyTrace(); trace[len(trace)-1] != false {
		t.Fatalf("deny trace after a local takeover = %v, want trailing false", trace)
	}
}

// TestConcurrentPromptCancelResumeHistoryCloseRace is TC-CONC-017 (and TC-LIFE-007's
// concurrent cancel/close cleanup): many
// goroutines hit prompt/cancel/resume/history/state while events stream and the
// session is closed; the state machine stays consistent, no call hangs, and the
// close result keeps its saveWarning.
func TestConcurrentPromptCancelResumeHistoryCloseRace(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	host := f.factory.last()
	host.script(func(h *fakeHost) {
		h.cancelRes = agenthost.CancelResult{Stopped: true, Running: true, Operation: agenthost.CancelOpRun, RunID: "r1"}
		h.closeRes = agenthost.CloseResult{
			Closed: true, ResumeHint: "pigo --resume s", SaveWarning: errors.New("run-end save failed"),
		}
	})

	stop := make(chan struct{})
	var wg sync.WaitGroup
	// Event writer: keeps the hub busy until the readers are done.
	wg.Add(1)
	go func() {
		defer wg.Done()
		host.emit(agenthost.RunStarted{RunID: "r1", Prompt: "race"})
		for i := 0; i < 60; i++ {
			select {
			case <-stop:
				host.emit(agenthost.Done{RunID: "r1"})
				return
			default:
			}
			host.emit(agenthost.TextDelta{RunID: "r1", Delta: "x"})
		}
		host.emit(agenthost.Done{RunID: "r1"})
	}()

	errs := make(chan error, 256)
	var workers sync.WaitGroup
	// Readers: the only calls that can legally fail after the close are
	// ERR_NOT_FOUND and, while closing, ERR_CLOSED.
	for g := 0; g < 4; g++ {
		workers.Add(1)
		go func(g int) {
			defer workers.Done()
			for i := 0; i < 15; i++ {
				checks := []struct {
					method string
					params any
				}{
					{hostapi.MethodSessionState, hostapi.WireSessionIDParams{SessionID: id}},
					{hostapi.MethodSessionHistory, hostapi.WireSessionHistoryParams{SessionID: id, LimitMessages: 5}},
					{hostapi.MethodSessionResume, hostapi.WireSessionResumeParams{
						SessionID: id, Mode: hostapi.ResumeModeOwner, AfterSeq: ptrUint64(0),
						IncludeHistory: ptrBool(false), Subscribe: ptrBool(false),
					}},
					{hostapi.MethodSessionCancel, hostapi.WireSessionIDParams{SessionID: id}},
					{hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
						SessionID: id, Text: "x", ClientPromptID: "race-" + itoa(g) + "-" + itoa(i),
					}},
				}
				for _, c := range checks {
					if _, err := f.call(lease, c.method, c.params); err != nil {
						var we *hostapi.WireError
						if !errors.As(err, &we) {
							errs <- errors.New(c.method + ": non-wire error: " + err.Error())
							return
						}
						switch we.Code {
						case hostapi.ErrCodeNotFound, hostapi.ErrCodeClosed, hostapi.ErrCodeBusy, hostapi.ErrCodeForbidden:
						default:
							errs <- errors.New(c.method + ": unexpected code " + itoa(we.Code))
							return
						}
					}
				}
			}
		}(g)
	}

	done := make(chan struct{})
	go func() {
		workers.Wait()
		close(stop)
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the concurrent race mix did not finish (deadlock)")
	}
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return sessionSeq(f, id) >= 62 })

	// Close after the storm: the cached result keeps the saveWarning.
	out := f.mustCall(lease, hostapi.MethodSessionClose, hostapi.WireSessionIDParams{SessionID: id})
	cr := out.(hostapi.WireCloseResult)
	if !cr.OK || cr.SaveWarning == nil || cr.SaveWarning.Code != hostapi.ErrCodePersistFailed {
		t.Fatalf("close result after the race = %+v, want ok with saveWarning 1020", cr)
	}
	if cr.SaveWarning.Message == "" {
		t.Fatal("the saveWarning lost its message")
	}
	// And the id is gone from the registry: the state machine settled.
	if f.m.session(id) != nil {
		t.Fatal("the session is still registered after close")
	}
	_, err := f.call(lease, hostapi.MethodSessionState, hostapi.WireSessionIDParams{SessionID: id})
	if got := errCodeOf(t, err); got != hostapi.ErrCodeNotFound {
		t.Fatalf("state after close: code = %d, want ERR_NOT_FOUND", got)
	}
}

// itoa is a tiny int formatter for goroutine work (t.Fatalf is not allowed in a
// goroutine and fmt is not needed for the test's purpose).
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

// TestPendingReverseRequestsDoNotBlockAndConverge is TC-CONC-018 and the P3
// half of TC-PERM-023: a pending ask/permission record never blocks another RPC
// or the event stream, and every pending request converges to a failure on
// cancel, close, lease release and host shutdown.
func TestPendingReverseRequestsDoNotBlockAndConverge(t *testing.T) {
	f := newFixture(t)
	installDelivery(f)
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	host := f.factory.last()
	other := f.localLease()
	otherSession := f.create(other)

	// Register one pending reverse request on the router, the way the P4
	// delivery path will.
	var (
		mu       sync.Mutex
		resolved []error
	)
	register := func(requestID, leaseID, sessionID string) {
		mu.Lock()
		mu.Unlock()
		f.m.router.register(&pendingRequest{
			RequestID: requestID,
			SessionID: sessionID,
			LeaseID:   leaseID,
			Kind:      reverseKindPermission,
			CreatedAt: f.clock.Now(),
			resolve: func(_ []byte, err error) {
				mu.Lock()
				resolved = append(resolved, err)
				mu.Unlock()
			},
		})
	}
	resolvedCount := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(resolved)
	}

	register("rq-1", lease, id)
	if got := f.m.router.Pending(); got != 1 {
		t.Fatalf("pending = %d, want 1", got)
	}

	// Other RPCs and the event stream are served while the request waits.
	done := make(chan error, 1)
	go func() {
		for _, c := range []struct {
			lease  string
			method string
			params any
		}{
			{lease, hostapi.MethodSessionState, hostapi.WireSessionIDParams{SessionID: id}},
			{lease, hostapi.MethodSessionHistory, hostapi.WireSessionHistoryParams{SessionID: id, LimitMessages: 5}},
			{other, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
				SessionID: otherSession.Session.ID, Text: "other session", ClientPromptID: "p-other",
			}},
		} {
			if _, err := f.call(c.lease, c.method, c.params); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("an RPC failed while a reverse request was pending: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a pending reverse request blocked another RPC")
	}
	// The event stream is served too.
	emitAndWait(t, f, id, host, agenthost.TextDelta{RunID: "r1", Delta: "still flowing"})
	if sessionSeq(f, id) != 1 {
		t.Fatalf("events did not flow while a reverse request was pending (seq=%d)", sessionSeq(f, id))
	}

	// Unknown ids and cross-lease answers are ignored; the first real answer
	// wins and a second one is dropped.
	if f.m.router.Resolve("rq-nope", lease, []byte(`{}`), nil) {
		t.Fatal("an unknown request id was accepted")
	}
	if f.m.router.Resolve("rq-1", other, []byte(`{}`), nil) {
		t.Fatal("a cross-lease answer was accepted")
	}
	if !f.m.router.Resolve("rq-1", lease, []byte(`{"allow":false}`), nil) {
		t.Fatal("the owner's answer was rejected")
	}
	if f.m.router.Resolve("rq-1", lease, []byte(`{"allow":true}`), nil) {
		t.Fatal("a second answer for the same request was accepted")
	}
	if got := resolvedCount(); got != 1 {
		t.Fatalf("resolved = %d, want the first answer only", got)
	}

	// Cancel fails the session's pending requests.
	register("rq-cancel", lease, id)
	host.script(func(h *fakeHost) {
		h.cancelRes = agenthost.CancelResult{Stopped: true, Running: true, Operation: agenthost.CancelOpRun, RunID: "r1"}
	})
	f.mustCall(lease, hostapi.MethodSessionCancel, hostapi.WireSessionIDParams{SessionID: id})
	if got := f.m.router.Pending(); got != 0 {
		t.Fatalf("pending after cancel = %d, want 0", got)
	}
	if got := resolvedCount(); got != 2 {
		t.Fatalf("resolved after cancel = %d, want 2", got)
	}
	mu.Lock()
	if resolved[len(resolved)-1] == nil {
		t.Fatal("the cancelled request was resolved without an error")
	}
	mu.Unlock()

	// Lease release fails that lease's pending requests.
	register("rq-lease", other, otherSession.Session.ID)
	otherSub, ok := f.m.Subscription(otherSession.SubscriptionID)
	if !ok {
		t.Fatal("the other session's subscription is missing")
	}
	f.m.ReleaseLease(other)
	if got := f.m.router.Pending(); got != 0 {
		t.Fatalf("pending after lease release = %d, want 0", got)
	}
	if fr := nextFrame(t, otherSub); fr.Event.Type != hostapi.EventTypeResyncRequired {
		t.Fatalf("the released lease's subscription got %q, want resync.required", fr.Event.Type)
	}
	if got := resolvedCount(); got != 3 {
		t.Fatalf("resolved after lease release = %d, want 3", got)
	}

	// Close fails the session's remaining pending requests.
	register("rq-close", lease, id)
	res := f.mustCall(lease, hostapi.MethodSessionClose, hostapi.WireSessionIDParams{SessionID: id}).(hostapi.WireCloseResult)
	if !res.OK {
		t.Fatalf("close = %+v", res)
	}
	if got := f.m.router.Pending(); got != 0 {
		t.Fatalf("pending after close = %d, want 0", got)
	}
	if got := resolvedCount(); got != 4 {
		t.Fatalf("resolved after close = %d, want 4", got)
	}

	// Shutdown fails every remaining pending request of every lease.
	admin := f.localLease()
	live := f.create(admin)
	register("rq-shutdown", admin, live.Session.ID)
	if got := f.m.Shutdown(context.Background(), hostapi.ShutdownReasonShutdown).OK; !got {
		t.Fatal("shutdown reported not ok")
	}
	if got := f.m.router.Pending(); got != 0 {
		t.Fatalf("pending after shutdown = %d, want 0", got)
	}
	if got := resolvedCount(); got != 5 {
		t.Fatalf("resolved after shutdown = %d, want 5", got)
	}
}

// TestApproverAndPrompterFailClosedWithoutBlocking is TC-CONC-018: with no
// reachable control stream (from P4 on the routing is live, so "unreachable"
// means the session has no owner or no live owner-role subscription) the
// manager's approver denies and its prompter errors, both immediately — no RPC
// or run ever waits for a client that cannot be reached (§4.7, TC-ASK-005).
func TestApproverAndPrompterFailClosedWithoutBlocking(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	cfg := f.factory.lastConfig()
	if cfg.Approver == nil || cfg.Prompter == nil {
		t.Fatal("the session config must carry the manager's approver and prompter")
	}
	// The session's owner releases its lease: nothing can answer a reverse
	// request for it any more, and the manager must fail closed at once rather
	// than queue a request on a stream that does not exist.
	f.m.ReleaseLease(lease)
	if got := liveSession(t, f, created.Session.ID).OwnerLease(); got != "" {
		t.Fatalf("the session is still owned by %q after the lease release", got)
	}

	type result struct {
		dec agenthost.PermissionDecision
		err error
	}
	permDone := make(chan result, 1)
	go func() {
		dec, err := cfg.Approver.ApproveTool(context.Background(), agenthost.PermissionRequest{
			CallID: "c1", ToolName: "bash", InputPreview: `{"command":"ls"}`, Cwd: f.cwd,
		})
		permDone <- result{dec, err}
	}()
	select {
	case got := <-permDone:
		if got.dec.Allow {
			t.Fatalf("approver decision = %+v, want deny with no control stream", got.dec)
		}
		// P4: a failure the operator did not cause carries an explanation the
		// model can read (TC-PERM-022), not a silent deny.
		if got.err == nil {
			t.Fatal("the approver denied without explaining why no client could be asked")
		}
		if !strings.Contains(got.err.Error(), "trust this project with /trust") {
			t.Fatalf("approver error = %q, want the actionable guidance of TC-PERM-022", got.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the approver blocked with no control stream")
	}

	askDone := make(chan error, 1)
	go func() {
		_, err := cfg.Prompter.Ask(context.Background(), agentcore.AskRequest{
			Questions: []agentcore.AskQuestion{{Question: "deploy?"}},
		})
		askDone <- err
	}()
	select {
	case err := <-askDone:
		if err == nil {
			t.Fatal("the prompter answered without a control stream; it must error")
		}
		if strings.Contains(err.Error(), "token") || strings.Contains(err.Error(), "goroutine") {
			t.Fatalf("prompter error = %q, want a bounded message with no internals", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the prompter blocked with no control stream")
	}
	if got := f.m.router.Pending(); got != 0 {
		t.Fatalf("pending reverse requests after two fail-closed calls = %d, want 0", got)
	}
}

// TestInFlightMaintenanceRefusesStartersButServesReaders is TC-CONC-003/006/008
// end to end: while a compaction is genuinely in flight (the host is blocked in
// Compact), starters and configurers answer ERR_BUSY, cancelling reports that
// the compact attempt was cancelled rather than the run, and reading the state
// still works — the maintenance window is not a global lock.
func TestInFlightMaintenanceRefusesStartersButServesReaders(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	host := f.factory.last()
	sub, ok := f.m.Subscription(created.SubscriptionID)
	if !ok {
		t.Fatal("subscription missing")
	}

	// A run is in flight when the compaction starts.
	host.script(func(h *fakeHost) {
		h.submitResult = agenthost.SubmitResult{State: agenthost.SubmitStarted, RunID: "r1"}
	})
	promptCall(t, f, lease, id, "p-1", hostapi.WirePromptParams{Text: "go"})
	emitAndWait(t, f, id, host, agenthost.RunStarted{RunID: "r1", Prompt: "go"})

	release := host.blockCompact()
	entered := make(chan struct{})
	var once sync.Once
	host.script(func(h *fakeHost) {
		h.onCompactEnter = func() { once.Do(func() { close(entered) }) }
		// The real host sets busy itself; the fake is scripted to match.
		h.submitErr = agenthost.ErrBusy
		h.setErr = agenthost.ErrBusy
		h.rebuildErr = agenthost.ErrBusy
		h.cancelRes = agenthost.CancelResult{
			Stopped: true, Running: true, Operation: agenthost.CancelOpCompactAttempt,
		}
	})
	compactDone := make(chan struct{})
	var compactErr error
	go func() {
		defer close(compactDone)
		_, compactErr = f.call(lease, hostapi.MethodSessionCompact, hostapi.WireSessionIDParams{SessionID: id})
	}()
	select {
	case <-entered:
	case <-time.After(frameTimeout):
		t.Fatal("Compact did not start")
	}

	// Starters and configurers are refused with ERR_BUSY.
	for _, c := range []struct {
		name   string
		method string
		params any
	}{
		{"prompt", hostapi.MethodSessionPrompt, hostapi.WirePromptParams{SessionID: id, Text: "q", ClientPromptID: "p-q"}},
		{"setModel", hostapi.MethodSessionSetModel, hostapi.WireSessionSetModelParams{SessionID: id, Model: "m2"}},
		{"rebuild", hostapi.MethodSessionRebuild, hostapi.WireSessionIDParams{SessionID: id}},
	} {
		_, err := f.call(lease, c.method, c.params)
		if got := errCodeOf(t, err); got != hostapi.ErrCodeBusy {
			t.Fatalf("%s during an in-flight compact: code = %d, want ERR_BUSY", c.name, got)
		}
	}

	// Readers are served: state, history and the live stream keep working.
	if st := stateOf(t, f, lease, id); st.ResumeHint == "" {
		t.Fatalf("state during compact = %+v, want the resume hint and snapshot", st)
	}
	historyResult(t, f, lease, hostapi.WireSessionHistoryParams{SessionID: id, LimitMessages: 5})
	emitAndWait(t, f, id, host, agenthost.TextDelta{RunID: "r1", Delta: "still streaming"})
	if fr := nextFrame(t, sub); fr.Event.Type != hostapi.EventTypeRunStarted {
		t.Fatalf("first streamed frame = %q, want the run.started queued before the compact", fr.Event.Type)
	}
	if fr := nextFrame(t, sub); fr.Event.Type != hostapi.EventTypeTextDelta {
		t.Fatalf("second streamed frame = %q, want the delta published during the compact", fr.Event.Type)
	}

	// Cancel names the compact attempt, not the run.
	cancelled := f.mustCall(lease, hostapi.MethodSessionCancel, hostapi.WireSessionIDParams{SessionID: id}).(hostapi.WireCancelResult)
	if !cancelled.Cancelled || cancelled.Operation != hostapi.CancelOpCompactAttempt {
		t.Fatalf("cancel during compact = %+v, want cancelled compact-attempt", cancelled)
	}

	release()
	select {
	case <-compactDone:
	case <-time.After(frameTimeout):
		t.Fatal("Compact did not return after its gate opened")
	}
	if compactErr != nil {
		t.Fatalf("compact failed after the gate opened: %v", compactErr)
	}

	// The window is over: prompts work again and the queue state moved on.
	host.script(func(h *fakeHost) {
		h.submitErr = nil
		h.submitResult = agenthost.SubmitResult{State: agenthost.SubmitStarted, RunID: "r2"}
	})
	next := promptCall(t, f, lease, id, "p-2", hostapi.WirePromptParams{Text: "after compact"})
	if next.State != hostapi.SubmitStateStarted || next.RunID != "r2" {
		t.Fatalf("prompt after the compact = %+v, want started r2", next)
	}
}

// TestSequentialBatchSemanticsKeepRunsConsistent is TC-CONC-019 at the manager
// boundary: a batch is executed strictly in input order by the transport, so
// what the manager owes is per-call atomicity — a cancel that lands before the
// run is observed running is an idle cancel rather than a half-started run, and
// the state after any prefix of the sequence is self-consistent.
func TestSequentialBatchSemanticsKeepRunsConsistent(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	host := f.factory.last()

	// The sequence a batch would carry: prompt, cancel, state — applied in order.
	host.script(func(h *fakeHost) {
		h.submitResult = agenthost.SubmitResult{State: agenthost.SubmitStarted, RunID: "r1"}
	})
	submitted := promptCall(t, f, lease, id, "p-batch", hostapi.WirePromptParams{Text: "batch"})
	if submitted.State != hostapi.SubmitStateStarted || submitted.RunID != "r1" {
		t.Fatalf("prompt in the sequence = %+v, want started r1", submitted)
	}

	// The run has been submitted but the host has not reported it running: the
	// cancel that follows is idle, not a cancellation of a half-started run.
	host.script(func(h *fakeHost) { h.cancelRes = agenthost.CancelResult{} })
	idle := f.mustCall(lease, hostapi.MethodSessionCancel, hostapi.WireSessionIDParams{SessionID: id}).(hostapi.WireCancelResult)
	if idle.Cancelled || idle.Running {
		t.Fatalf("cancel before the run reported running = %+v, want an idle cancel", idle)
	}
	if seq := sessionSeq(f, id); seq != 0 {
		t.Fatalf("the sequence produced %d events before the host reported the run, want 0", seq)
	}

	// No half-started run: the state is coherent and the run starts once.
	st := stateOf(t, f, lease, id)
	if st.Snapshot.Model.ID != "fake-model" {
		t.Fatalf("state after the sequence = %+v", st.Snapshot)
	}
	host.script(func(h *fakeHost) {
		h.snap.Running = true
		h.snap.Busy = true
		h.snap.Operation = agenthost.OpPrompt
	})
	emitAndWait(t, f, id, host, agenthost.RunStarted{RunID: "r1", Prompt: "batch"})
	if seq := sessionSeq(f, id); seq != 1 {
		t.Fatalf("run.started count = %d, want exactly 1", seq)
	}

	// A cancel sent after the run is running now names the run.
	host.script(func(h *fakeHost) {
		h.cancelRes = agenthost.CancelResult{Stopped: true, Running: true, Operation: agenthost.CancelOpRun, RunID: "r1"}
	})
	stopped := f.mustCall(lease, hostapi.MethodSessionCancel, hostapi.WireSessionIDParams{SessionID: id}).(hostapi.WireCancelResult)
	if !stopped.Cancelled || !stopped.Running || stopped.Operation != hostapi.CancelOpRun || stopped.RunID != "r1" {
		t.Fatalf("cancel of the running turn = %+v", stopped)
	}
	// The idempotent replay of the prompt inside the same sequence still names
	// the same run: no second start was created.
	again := promptCall(t, f, lease, id, "p-batch", hostapi.WirePromptParams{Text: "batch"})
	if again != submitted {
		t.Fatalf("replayed prompt = %+v, want %+v", again, submitted)
	}
	if reqs := host.submitRequests(); len(reqs) != 1 {
		t.Fatalf("the sequence submitted %d prompts, want 1", len(reqs))
	}
}
