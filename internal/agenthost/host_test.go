package agenthost

// Tests for the command face (host.go): *agentHost satisfies Host, and the
// interface's method set is exactly the thirty-six methods of the spec.
//
// The phase-1 skeleton assertions (a nil binding, panic stubs for every method)
// were replaced when the migration landed the assembly in P3: New now assembles
// a session and publishes its first snapshot, and the stubs give way
// method-by-method. What survives is the shape guard — the interface does not
// grow, shrink or gain a Prompter() accessor.

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
)

// Compile-time proof that the implementation satisfies the contract.
var _ Host = (*agentHost)(nil)

// hostMethodNames is the interface's method set as fixed by the spec: five
// projections and the history snapshot, five reports and the session view, the
// session/execution methods plus the close/cancel result seams, three
// maintenance methods, ten configuration methods, the two local policy seams,
// the tool attachment, and the event channel.
var hostMethodNames = []string{
	"AttachTool",
	"Cancel",
	"CancelDetailed",
	"ClearSessionGrants",
	"Close",
	"CloseResult",
	"Commands",
	"Compact",
	"ComposePrompt",
	"Events",
	"FetchModels",
	"HistorySnapshot",
	"Invoke",
	"ListModels",
	"ListSessions",
	"ListSkills",
	"MemoryReport",
	"NewSession",
	"PerfReport",
	"Rebuild",
	"Reload",
	"Resume",
	"ResumeHint",
	"ResumeHintBeforeClose",
	"SessionReport",
	"SessionView",
	"SetDenySideEffects",
	"SetMCP",
	"SetModel",
	"SetThinking",
	"SkillDetail",
	"Skills",
	"Snapshot",
	"StatusReport",
	"SubAgentsSnapshot",
	"Submit",
}

// TestP1_HostImplemented proves the host is constructible, that its interface is
// exactly the spec's method set, and that the phase's stubs are wired the way
// the spec fixes them.
func TestP1_HostImplemented(t *testing.T) {
	t.Run("interface method set", func(t *testing.T) {
		typ := reflect.TypeOf((*Host)(nil)).Elem()
		if typ.Kind() != reflect.Interface {
			t.Fatalf("Host is %s, want an interface", typ.Kind())
		}
		if typ.NumMethod() != 36 {
			t.Fatalf("Host has %d methods, want 36", typ.NumMethod())
		}
		got := make([]string, 0, typ.NumMethod())
		for i := 0; i < typ.NumMethod(); i++ {
			got = append(got, typ.Method(i).Name)
		}
		sort.Strings(got)
		if !reflect.DeepEqual(got, hostMethodNames) {
			t.Fatalf("Host methods = %v\nwant %v", got, hostMethodNames)
		}
		// The interface must not grow a Prompter() accessor: the reverse request
		// face is one-way, so there is nothing for a front-end to read back.
		if _, ok := typ.MethodByName("Prompter"); ok {
			t.Fatal("Host must not expose Prompter()")
		}
		// The implementation is the only one.
		impl := reflect.TypeOf((*agentHost)(nil))
		if !impl.Implements(typ) {
			t.Fatal("*agentHost does not implement Host")
		}
	})

	t.Run("New assembles a session and publishes", func(t *testing.T) {
		t.Setenv("PIGO_HOME", t.TempDir())
		h, err := New(Spec{}, nil)
		if err != nil {
			t.Fatalf("New(Spec{}, nil) returned error %v", err)
		}
		if h == nil {
			t.Fatal("New returned a nil Host")
		}
		hh, ok := h.(*agentHost)
		if !ok {
			t.Fatalf("New returned %T, want *agentHost", h)
		}

		// The five channels are mandatory: a nil drop would make every Close
		// panic, and a nil events channel would leave a front-end waiting on
		// nothing.
		if hh.events == nil {
			t.Fatal("events channel is nil")
		}
		if got := cap(hh.events); got != 64 {
			t.Fatalf("events capacity = %d, want 64", got)
		}
		if hh.txSignal == nil {
			t.Fatal("txSignal channel is nil")
		}
		if got := cap(hh.txSignal); got != 1 {
			t.Fatalf("txSignal capacity = %d, want 1", got)
		}
		if hh.stopDrain == nil || hh.drained == nil {
			t.Fatal("stopDrain/drained channels must be created")
		}
		if hh.drop == nil {
			t.Fatal("drop channel is nil")
		}
		if got := cap(hh.drop); got != 0 {
			t.Fatalf("drop capacity = %d, want an unbuffered channel", got)
		}

		// New assembles and publishes: the snapshot is readable at once, the
		// binding exists, and the five channels start empty.
		if got := len(hh.events); got != 0 {
			t.Fatalf("len(events) = %d right after New, want 0", got)
		}
		if len(hh.txq) != 0 {
			t.Fatalf("txq has %d frames right after New, want 0", len(hh.txq))
		}
		// New assembles and publishes once, so the revision counter has moved
		// exactly once and the published snapshot carries that revision.
		if hh.rev != 1 {
			t.Fatalf("rev = %d right after New, want 1 (the initial snapshot publish)", hh.rev)
		}
		if got := hh.Snapshot().Rev; got != hh.rev {
			t.Fatalf("Snapshot.Rev = %d, want the counter value %d", got, hh.rev)
		}
		select {
		case <-hh.stopDrain:
			t.Fatal("stopDrain was closed by New")
		case <-hh.drained:
			t.Fatal("drained was closed by New")
		case <-hh.drop:
			t.Fatal("drop was closed by New")
		default:
		}
		if hh.binding == nil {
			t.Fatal("New did not assemble a binding")
		}
		if hh.desired.Load() == nil || hh.applied.Load() == nil {
			t.Fatal("New must publish both the desired and the applied generation")
		}
		if hh.snapshot.Load() == nil {
			t.Fatal("New must publish the first snapshot")
		}
		if got := h.Snapshot().Operation; got != OpIdle {
			t.Fatalf("Snapshot().Operation = %q, want idle", got)
		}
		if !h.Snapshot().InputQueueable {
			t.Fatal("idle must be input-queueable")
		}
	})

	t.Run("prompter is kept", func(t *testing.T) {
		t.Setenv("PIGO_HOME", t.TempDir())
		p := &fakePrompter{}
		h, err := New(Spec{Model: "m"}, p)
		if err != nil {
			t.Fatalf("New returned error %v", err)
		}
		hh := h.(*agentHost)
		if hh.prompter != p {
			t.Fatal("New did not keep the prompter it was given")
		}
		if hh.spec.Model != "m" {
			t.Fatalf("spec.Model = %q, want %q", hh.spec.Model, "m")
		}
	})

	t.Run("Events returns the created channel", func(t *testing.T) {
		t.Setenv("PIGO_HOME", t.TempDir())
		h, err := New(Spec{}, nil)
		if err != nil {
			t.Fatalf("New returned error %v", err)
		}
		ch := h.Events()
		if ch == nil {
			t.Fatal("Events() returned a nil channel")
		}
		if got := cap(ch); got != 64 {
			t.Fatalf("Events() channel capacity = %d, want 64", got)
		}
		// A frame sent on the channel is the same channel every time: Events is
		// not a fresh view per call.
		if h.Events() != ch {
			t.Fatal("Events() returned a different channel on a second call")
		}
	})

	t.Run("AttachTool reports no such call", func(t *testing.T) {
		t.Setenv("PIGO_HOME", t.TempDir())
		h, err := New(Spec{}, nil)
		if err != nil {
			t.Fatalf("New returned error %v", err)
		}
		att, err := h.AttachTool("call-1")
		if !isErr(err, ErrNoSuchCall) {
			t.Fatalf("AttachTool error = %v, want ErrNoSuchCall", err)
		}
		if att.Views != nil || att.Send != nil || att.Detach != nil {
			t.Fatalf("AttachTool returned a non-zero attachment on failure: %+v", att)
		}
		if _, err := h.AttachTool(""); !isErr(err, ErrNoSuchCall) {
			t.Fatalf("AttachTool(\"\") error = %v, want ErrNoSuchCall", err)
		}
	})
}

// fakePrompter is a Prompter that answers nothing; New only stores it.
type fakePrompter struct{}

func (fakePrompter) Ask(ctx context.Context, req agentcore.AskRequest) (agentcore.AskResponse, error) {
	return agentcore.AskResponse{}, nil
}

// panicMessage runs fn and returns the recovered panic value as text, or "" when
// fn returned normally.
func panicMessage(fn func()) (msg string) {
	defer func() {
		if r := recover(); r != nil {
			msg = fmt.Sprint(r)
		}
	}()
	fn()
	return msg
}

// isErr reports whether err matches target.
func isErr(err, target error) bool {
	if err == nil || target == nil {
		return false
	}
	return errors.Is(err, target)
}

// TestP3_RunWithoutProviderReportsAFailure pins the guard in pump: a host whose
// model never resolved a provider (no credentials, or a host assembled without
// one) must end the run with an explanatory Done error. The alternative is a nil
// dereference inside the stream adapter on the run goroutine, which takes the
// whole process down instead of reporting one failed turn.
func TestP3_RunWithoutProviderReportsAFailure(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	h, err := New(Spec{Model: "no-such-model", ProviderName: "no-such-provider"}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })

	done := make(chan Event, 8)
	go func() {
		for ev := range h.Events() {
			if _, ok := ev.(Done); ok {
				done <- ev
				return
			}
		}
	}()

	res, err := h.Submit(context.Background(), SubmitRequest{Raw: "hello"})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if res.State != SubmitStarted {
		t.Fatalf("Submit state = %v, want SubmitStarted", res.State)
	}
	select {
	case ev := <-done:
		d, ok := ev.(Done)
		if !ok {
			t.Fatalf("frame = %T, want Done", ev)
		}
		if d.Err == nil {
			t.Fatal("a run with no provider must report an error")
		}
		if !strings.Contains(d.Err.Error(), "no provider configured") {
			t.Errorf("Done error = %q, want it to name the missing provider", d.Err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the run never finished")
	}
}
