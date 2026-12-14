package agenthost

// Tests for the command face (host.go): *agentHost satisfies Host, the
// interface's method set is exactly the thirty-one methods of the spec, New
// builds the skeleton and its five channels without starting anything, and every
// method but AttachTool and Events is still a stub that panics by name.

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
)

// Compile-time proof that the implementation satisfies the contract.
var _ Host = (*agentHost)(nil)

// hostMethodNames is the interface's method set as fixed by the spec: five
// projections, five reports and the session view, six session/execution
// methods, three maintenance methods, ten configuration methods, the tool
// attachment, and the event channel.
var hostMethodNames = []string{
	"AttachTool",
	"Cancel",
	"Close",
	"Commands",
	"Compact",
	"ComposePrompt",
	"Events",
	"FetchModels",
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
		if typ.NumMethod() != 31 {
			t.Fatalf("Host has %d methods, want 31", typ.NumMethod())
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

	t.Run("New builds the skeleton", func(t *testing.T) {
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

		// Nothing may be produced or consumed yet: no dispatcher, no drainer.
		if got := len(hh.events); got != 0 {
			t.Fatalf("len(events) = %d right after New, want 0", got)
		}
		if len(hh.txq) != 0 {
			t.Fatalf("txq has %d frames right after New, want 0", len(hh.txq))
		}
		if hh.rev != 0 {
			t.Fatalf("rev = %d right after New, want 0", hh.rev)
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
		// The spec and prompter are kept as given.
		if hh.prompter != nil {
			t.Fatal("prompter was not kept as given")
		}
		if hh.binding != nil {
			t.Fatalf("binding = %v right after New, want nil", hh.binding)
		}
		if hh.desired.Load() != nil || hh.applied.Load() != nil {
			t.Fatal("desired/applied must be empty right after New")
		}
	})

	t.Run("prompter is kept", func(t *testing.T) {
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
		h, err := New(Spec{}, nil)
		if err != nil {
			t.Fatalf("New returned error %v", err)
		}
		att, err := h.AttachTool("call-1")
		if !isErr(err, ErrNoSuchCall) {
			t.Fatalf("AttachTool error = %v, want ErrNoSuchCall", err)
		}
		// AttachTool must not panic: it is the one method with real (if trivial)
		// behaviour in this phase, because nothing registers attachments yet and
		// "no such call" is the honest answer for an empty table.
		if att.Views != nil || att.Send != nil || att.Detach != nil {
			t.Fatalf("AttachTool returned a non-zero attachment on failure: %+v", att)
		}
		if _, err := h.AttachTool(""); !isErr(err, ErrNoSuchCall) {
			t.Fatalf("AttachTool(\"\") error = %v, want ErrNoSuchCall", err)
		}
	})

	t.Run("remaining methods are panic stubs", func(t *testing.T) {
		h, err := New(Spec{}, nil)
		if err != nil {
			t.Fatalf("New returned error %v", err)
		}
		hh := h.(*agentHost)

		stubs := []struct {
			name string
			call func()
		}{
			{"Snapshot", func() { hh.Snapshot() }},
			{"SubAgentsSnapshot", func() { hh.SubAgentsSnapshot() }},
			{"ResumeHint", func() { hh.ResumeHint() }},
			{"ResumeHintBeforeClose", func() { hh.ResumeHintBeforeClose() }},
			{"Commands", func() { hh.Commands() }},
			{"SessionView", func() { hh.SessionView() }},
			{"StatusReport", func() { hh.StatusReport() }},
			{"SessionReport", func() { hh.SessionReport() }},
			{"MemoryReport", func() { hh.MemoryReport() }},
			{"PerfReport", func() { hh.PerfReport(true) }},
			{"Submit", func() { hh.Submit(nil, SubmitRequest{Raw: "hi"}) }},
			{"Cancel", func() { hh.Cancel() }},
			{"NewSession", func() { hh.NewSession(nil) }},
			{"Resume", func() { hh.Resume(nil, "id") }},
			{"ListSessions", func() { hh.ListSessions(nil, 5) }},
			{"Close", func() { hh.Close(nil) }},
			{"Compact", func() { hh.Compact(nil) }},
			{"Rebuild", func() { hh.Rebuild(nil) }},
			{"Reload", func() { hh.Reload(nil) }},
			{"SetModel", func() { hh.SetModel(nil, "m") }},
			{"SetThinking", func() { hh.SetThinking(nil, agentcore.ThinkingHigh) }},
			{"SetMCP", func() { hh.SetMCP(nil, "srv", true) }},
			{"FetchModels", func() { hh.FetchModels(nil) }},
			{"ListModels", func() { hh.ListModels(nil) }},
			{"ListSkills", func() { hh.ListSkills() }},
			{"Skills", func() { hh.Skills() }},
			{"SkillDetail", func() { hh.SkillDetail("s") }},
			{"ComposePrompt", func() { hh.ComposePrompt("p", nil) }},
			{"Invoke", func() { hh.Invoke(nil, "/help") }},
		}
		if len(stubs)+2 != len(hostMethodNames) {
			t.Fatalf("stub table has %d entries; with AttachTool and Events the total must be %d",
				len(stubs), len(hostMethodNames))
		}
		seen := map[string]bool{"AttachTool": true, "Events": true}
		for _, stub := range stubs {
			if seen[stub.name] {
				t.Fatalf("method %s appears twice in the stub table", stub.name)
			}
			seen[stub.name] = true
			if got := panicMessage(stub.call); !strings.Contains(got, "not implemented before P3") {
				t.Fatalf("%s did not panic as a stub: got %q", stub.name, got)
			} else if !strings.Contains(got, stub.name) {
				t.Fatalf("%s panic message %q does not name the method", stub.name, got)
			}
		}
		// Every method of the interface is accounted for, either as a stub or as
		// one of the two implemented ones. This is what stops a method being
		// added to Host and silently left unimplemented-and-untested.
		for _, name := range hostMethodNames {
			if !seen[name] {
				t.Fatalf("Host method %s is neither a stub nor an implemented method", name)
			}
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
	return ""
}

// isErr reports whether err matches target.
func isErr(err, target error) bool {
	if err == nil || target == nil {
		return false
	}
	return errors.Is(err, target)
}
