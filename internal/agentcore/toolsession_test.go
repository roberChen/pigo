package agentcore

// Tests for the tool-interaction types (toolsession.go): the tool-facing
// channel interface, the wiring port the executor holds, the claimed-session
// carrier, and the ErrDetached sentinel whose authoritative definition lives
// here.

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
)

// fakeToolSession is a minimal ToolSession used to exercise the holder. It is
// not a broker: nothing here delimits, conflates or blocks.
type fakeToolSession struct {
	attached bool
	sent     []ToolView
	detached chan struct{}
}

func (f *fakeToolSession) Attached() bool { return f.attached }

func (f *fakeToolSession) Send(v ToolView) { f.sent = append(f.sent, v) }

func (f *fakeToolSession) Recv(ctx context.Context) (ToolInput, error) {
	return ToolInput{}, ErrDetached
}

func (f *fakeToolSession) Detached() <-chan struct{} { return f.detached }

func (f *fakeToolSession) WaitAttached(ctx context.Context, d time.Duration) bool {
	return f.attached
}

var _ ToolSession = (*fakeToolSession)(nil)

// fakeToolCallAttachment is a minimal ToolCallAttachment: it only counts the
// calls the executor would make.
type fakeToolCallAttachment struct {
	wrapped bool
	updates int
	ends    int
}

func (f *fakeToolCallAttachment) Wrap(ctx context.Context) context.Context {
	f.wrapped = true
	return ctx
}

func (f *fakeToolCallAttachment) OnUpdate(partial AgentToolResult) { f.updates++ }

func (f *fakeToolCallAttachment) End() { f.ends++ }

var _ ToolCallAttachment = (*fakeToolCallAttachment)(nil)

// TestP1_ToolSessionTypes proves the tool-side interaction surface is complete
// and shaped exactly as the spec fixes it: five ToolSession methods (no Attach),
// three ToolCallAttachment methods, the two frame types, the holder's claimed
// semantics, and the sentinel's definition living in this package.
func TestP1_ToolSessionTypes(t *testing.T) {
	t.Run("ErrDetached", func(t *testing.T) {
		if ErrDetached == nil {
			t.Fatal("ErrDetached is nil")
		}
		if got := ErrDetached.Error(); got != "tool session detached" {
			t.Fatalf("ErrDetached = %q, want %q", got, "tool session detached")
		}
		if !strings.Contains(ErrDetached.Error(), "detached") {
			t.Fatalf("ErrDetached message %q does not mention detach", ErrDetached.Error())
		}
		// The message must not carry the host's package prefix: the whole point
		// of defining it here is that a tool matches it without importing the
		// host.
		if strings.Contains(ErrDetached.Error(), "agenthost") {
			t.Fatalf("ErrDetached belongs to agentcore, not the host: %q", ErrDetached.Error())
		}
	})

	t.Run("ToolSession method set", func(t *testing.T) {
		typ := reflect.TypeOf((*ToolSession)(nil)).Elem()
		if typ.Kind() != reflect.Interface {
			t.Fatalf("ToolSession is %s, want an interface", typ.Kind())
		}
		got := interfaceMethodNames(typ)
		want := []string{"Attached", "Detached", "Recv", "Send", "WaitAttached"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("ToolSession methods = %v, want %v", got, want)
		}
		if typ.NumMethod() != 5 {
			t.Fatalf("ToolSession has %d methods, want exactly 5", typ.NumMethod())
		}
		// Attach is ToolAttachment's job (host side); the tool session never has
		// one, and adding it would let a tool re-attach itself.
		if _, ok := typ.MethodByName("Attach"); ok {
			t.Fatal("ToolSession must not have an Attach method")
		}
		// Send has no error return: there is no "send failed" branch for a tool
		// to handle.
		send, ok := typ.MethodByName("Send")
		if !ok {
			t.Fatal("ToolSession has no Send")
		}
		if send.Type.NumOut() != 0 || send.Type.NumIn() != 1 {
			t.Fatalf("Send signature = %s, want func(ToolView)", send.Type)
		}
		if send.Type.In(0) != reflect.TypeOf(ToolView{}) {
			t.Fatalf("Send parameter = %s, want ToolView", send.Type.In(0))
		}
		recv, ok := typ.MethodByName("Recv")
		if !ok {
			t.Fatal("ToolSession has no Recv")
		}
		if recv.Type.NumOut() != 2 ||
			recv.Type.Out(0) != reflect.TypeOf(ToolInput{}) ||
			recv.Type.Out(1) != reflect.TypeOf((*error)(nil)).Elem() {
			t.Fatalf("Recv signature = %s, want func(context.Context) (ToolInput, error)", recv.Type)
		}
		wait, ok := typ.MethodByName("WaitAttached")
		if !ok {
			t.Fatal("ToolSession has no WaitAttached")
		}
		if wait.Type.NumIn() != 2 || wait.Type.In(1) != reflect.TypeOf(time.Duration(0)) ||
			wait.Type.NumOut() != 1 || wait.Type.Out(0) != reflect.TypeOf(true) {
			t.Fatalf("WaitAttached signature = %s, want func(context.Context, time.Duration) bool", wait.Type)
		}
	})

	t.Run("ToolCallAttachment method set", func(t *testing.T) {
		typ := reflect.TypeOf((*ToolCallAttachment)(nil)).Elem()
		if typ.Kind() != reflect.Interface {
			t.Fatalf("ToolCallAttachment is %s, want an interface", typ.Kind())
		}
		got := interfaceMethodNames(typ)
		want := []string{"End", "OnUpdate", "Wrap"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("ToolCallAttachment methods = %v, want %v", got, want)
		}
		wrap, _ := typ.MethodByName("Wrap")
		if wrap.Type.NumIn() != 1 || wrap.Type.In(0) != reflect.TypeOf((*context.Context)(nil)).Elem() ||
			wrap.Type.NumOut() != 1 || wrap.Type.Out(0) != reflect.TypeOf((*context.Context)(nil)).Elem() {
			t.Fatalf("Wrap signature = %s, want func(context.Context) context.Context", wrap.Type)
		}
		update, _ := typ.MethodByName("OnUpdate")
		if update.Type.NumIn() != 1 || update.Type.In(0) != reflect.TypeOf(AgentToolResult{}) {
			t.Fatalf("OnUpdate signature = %s, want func(AgentToolResult)", update.Type)
		}
		end, _ := typ.MethodByName("End")
		if end.Type.NumIn() != 0 || end.Type.NumOut() != 0 {
			t.Fatalf("End signature = %s, want func()", end.Type)
		}
	})

	t.Run("frame types", func(t *testing.T) {
		view := reflect.TypeOf(ToolView{})
		if view.NumField() != 4 {
			t.Fatalf("ToolView has %d fields, want 4 (Kind, Text, Data, Focus)", view.NumField())
		}
		for _, name := range []string{"Kind", "Text", "Data", "Focus"} {
			if _, ok := view.FieldByName(name); !ok {
				t.Fatalf("ToolView has no %s field", name)
			}
		}
		if f, _ := view.FieldByName("Kind"); f.Type.Kind() != reflect.String {
			t.Fatalf("ToolView.Kind is %s, want string", f.Type)
		}
		if f, _ := view.FieldByName("Text"); f.Type.Kind() != reflect.String {
			t.Fatalf("ToolView.Text is %s, want string", f.Type)
		}
		if f, _ := view.FieldByName("Data"); f.Type.Kind() != reflect.Interface {
			t.Fatalf("ToolView.Data is %s, want any", f.Type)
		}
		if f, _ := view.FieldByName("Focus"); f.Type.Kind() != reflect.Bool {
			t.Fatalf("ToolView.Focus is %s, want bool", f.Type)
		}

		input := reflect.TypeOf(ToolInput{})
		if input.NumField() != 2 {
			t.Fatalf("ToolInput has %d fields, want 2 (Kind, Data)", input.NumField())
		}
		kindField, ok := input.FieldByName("Kind")
		if !ok || kindField.Type.Kind() != reflect.String {
			t.Fatalf("ToolInput.Kind = %+v, want string", kindField)
		}
		dataField, ok := input.FieldByName("Data")
		if !ok || dataField.Type.Kind() != reflect.Interface {
			t.Fatalf("ToolInput.Data = %+v, want any", dataField)
		}

		// Data is opaque and carries Go values in-process: a []byte must survive
		// untouched, which is what lets a "key" input be raw bytes rather than a
		// base64 string.
		raw := []byte{0x03}
		in := ToolInput{Kind: "key", Data: raw}
		if got, ok := in.Data.([]byte); !ok || len(got) != 1 || got[0] != 0x03 {
			t.Fatalf("ToolInput.Data lost the raw bytes: %#v", in.Data)
		}
	})

	t.Run("holder claimed semantics", func(t *testing.T) {
		inner := &fakeToolSession{attached: true, detached: make(chan struct{})}
		holder := NewToolSessionHolder(inner)
		if holder.Claimed() {
			t.Fatal("a fresh holder must not be claimed")
		}

		ctx := WithToolSession(context.Background(), holder)
		if holder.Claimed() {
			t.Fatal("WithToolSession alone must not claim the session")
		}
		got, ok := ToolSessionFromContext(ctx)
		if !ok {
			t.Fatal("ToolSessionFromContext found no session in an injected context")
		}
		if got.Attached() != inner.attached {
			t.Fatal("ToolSessionFromContext did not delegate to the inner session")
		}
		if holder.Claimed() {
			t.Fatal("ToolSessionFromContext must not claim the session: probing is not sending")
		}
		// Sending is what claims the session.
		got.Send(ToolView{Kind: "k", Text: "first"})
		if !holder.Claimed() {
			t.Fatal("Send through the tool-side session must mark the session claimed")
		}
		if len(inner.sent) != 1 || inner.sent[0].Text != "first" {
			t.Fatalf("inner session received %+v, want the sent view", inner.sent)
		}
		// A second lookup keeps reporting the same session and stays claimed.
		again, ok := ToolSessionFromContext(ctx)
		if !ok || again.Attached() != inner.attached || !holder.Claimed() {
			t.Fatal("a second lookup must be idempotent")
		}
	})

	t.Run("context without a session", func(t *testing.T) {
		if s, ok := ToolSessionFromContext(context.Background()); ok || s != nil {
			t.Fatalf("bare context returned (%v, %v), want (nil, false)", s, ok)
		}
		// A holder wrapping nothing registers nothing: ok == false must send the
		// tool down its non-interactive path rather than to a nil session.
		empty := NewToolSessionHolder(nil)
		if s, ok := ToolSessionFromContext(WithToolSession(context.Background(), empty)); ok || s != nil {
			t.Fatalf("nil inner session returned (%v, %v), want (nil, false)", s, ok)
		}
		if empty.Claimed() {
			t.Fatal("a holder with no inner session must not report claimed")
		}
		// A nil holder leaves the context unchanged instead of panicking.
		if ctx := WithToolSession(context.Background(), nil); ctx == nil {
			t.Fatal("WithToolSession(ctx, nil) returned a nil context")
		}
		var nilHolder *ToolSessionHolder
		if nilHolder.Claimed() {
			t.Fatal("a nil holder must report unclaimed")
		}
	})

	t.Run("ToolAttachment stays in the host", func(t *testing.T) {
		// The front-end attachment type must not exist in agentcore: it is the
		// host's side of the channel, and putting it here would drag the host's
		// shape into the leaf package.
		for _, name := range declaredTypeNames(t, ".") {
			if name == "ToolAttachment" || name == "ToolViewFrame" {
				t.Fatalf("agentcore must not declare %q (it belongs to the host)", name)
			}
		}
	})
}

// interfaceMethodNames returns the sorted method names of an interface type.
func interfaceMethodNames(typ reflect.Type) []string {
	names := make([]string, 0, typ.NumMethod())
	for i := 0; i < typ.NumMethod(); i++ {
		names = append(names, typ.Method(i).Name)
	}
	sort.Strings(names)
	return names
}

// declaredTypeNames parses the package's non-test files and returns every
// top-level type name they declare.
func declaredTypeNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read package dir %s: %v", dir, err)
	}
	fset := token.NewFileSet()
	var names []string
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.TYPE {
				continue
			}
			for _, spec := range gen.Specs {
				if ts, ok := spec.(*ast.TypeSpec); ok {
					names = append(names, ts.Name.Name)
				}
			}
		}
	}
	sort.Strings(names)
	return names
}
