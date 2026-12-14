package agenthost

// Tests for the front-end half of the tool-interaction surface (interact.go):
// the frame and attachment types exist, their fields are the ones a front-end
// reads, Send takes agentcore.ToolInput, and the attachment lives in the host
// rather than in agentcore.

import (
	"reflect"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
)

// Compile-time proof that ToolAttachment.Send takes agentcore.ToolInput: a bare
// ToolInput is not a type in this package, and a different parameter type would
// fail to compile here.
var _ func(agentcore.ToolInput) error = ToolAttachment{}.Send

// Compile-time proof of the channel element type.
var _ <-chan ToolViewFrame = ToolAttachment{}.Views

// TestP1_InteractTypes checks the two host-side interaction types. The broker
// that fills them is a later phase; what this phase owes is the shape.
func TestP1_InteractTypes(t *testing.T) {
	t.Run("ToolViewFrame", func(t *testing.T) {
		typ := reflect.TypeOf(ToolViewFrame{})
		if typ.NumField() != 2 {
			t.Fatalf("ToolViewFrame has %d fields, want 2 (Seq, View)", typ.NumField())
		}
		seq, ok := typ.FieldByName("Seq")
		if !ok || seq.Type.Kind() != reflect.Uint64 {
			t.Fatalf("ToolViewFrame.Seq = %+v, want uint64", seq)
		}
		view, ok := typ.FieldByName("View")
		if !ok || view.Type != reflect.TypeOf(agentcore.ToolView{}) {
			t.Fatalf("ToolViewFrame.View = %+v, want agentcore.ToolView", view)
		}

		// Constructible with the two fields a front-end reads.
		frame := ToolViewFrame{
			Seq:  3,
			View: agentcore.ToolView{Kind: "terminal", Text: "$ ls", Data: map[string]any{"cols": 80}},
		}
		if frame.Seq != 3 {
			t.Fatalf("frame.Seq = %d, want 3", frame.Seq)
		}
		if frame.View.Kind != "terminal" || frame.View.Text != "$ ls" {
			t.Fatalf("frame.View = %+v, want the tool's own view", frame.View)
		}
		// The host moves Data without interpreting it: an arbitrary payload
		// survives untouched.
		if got, ok := frame.View.Data.(map[string]any)["cols"]; !ok || got != 80 {
			t.Fatalf("frame.View.Data lost the payload: %#v", frame.View.Data)
		}
	})

	t.Run("ToolAttachment", func(t *testing.T) {
		typ := reflect.TypeOf(ToolAttachment{})
		if typ.NumField() != 3 {
			t.Fatalf("ToolAttachment has %d fields, want 3 (Views, Send, Detach)", typ.NumField())
		}
		views, ok := typ.FieldByName("Views")
		if !ok {
			t.Fatal("ToolAttachment has no Views field")
		}
		wantViews := reflect.TypeOf((<-chan ToolViewFrame)(nil))
		if views.Type != wantViews {
			t.Fatalf("ToolAttachment.Views is %s, want %s", views.Type, wantViews)
		}
		send, ok := typ.FieldByName("Send")
		if !ok {
			t.Fatal("ToolAttachment has no Send field")
		}
		if want := reflect.TypeOf(func(agentcore.ToolInput) error { return nil }); send.Type != want {
			t.Fatalf("ToolAttachment.Send is %s, want func(agentcore.ToolInput) error", send.Type)
		}
		// The parameter must be agentcore's ToolInput, not a host-local copy of
		// the shape: the tool end of the channel is typed by agentcore.
		if got := send.Type.In(0); got != reflect.TypeOf(agentcore.ToolInput{}) {
			t.Fatalf("Send parameter is %s, want agentcore.ToolInput", got)
		}
		detach, ok := typ.FieldByName("Detach")
		if !ok {
			t.Fatal("ToolAttachment has no Detach field")
		}
		if want := reflect.TypeOf(func() {}); detach.Type != want {
			t.Fatalf("ToolAttachment.Detach is %s, want func()", detach.Type)
		}
	})

	t.Run("constructed attachment carries input verbatim", func(t *testing.T) {
		views := make(chan ToolViewFrame, 1)
		received := make(chan agentcore.ToolInput, 1)
		detached := false
		att := ToolAttachment{
			Views: views,
			Send: func(in agentcore.ToolInput) error {
				received <- in
				return nil
			},
			Detach: func() { detached = true },
		}

		views <- ToolViewFrame{Seq: 1, View: agentcore.ToolView{Text: "hello"}}
		frame := <-att.Views
		if frame.Seq != 1 || frame.View.Text != "hello" {
			t.Fatalf("frame = %+v, want the pushed view", frame)
		}

		// An input is a plain in-process value: a []byte payload comes out as the
		// same bytes, not a base64 string.
		want := agentcore.ToolInput{Kind: "key", Data: []byte{0x03}}
		if err := att.Send(want); err != nil {
			t.Fatalf("Send returned %v", err)
		}
		got := <-received
		if got.Kind != "key" {
			t.Fatalf("Send delivered Kind %q, want %q", got.Kind, "key")
		}
		if data, ok := got.Data.([]byte); !ok || len(data) != 1 || data[0] != 0x03 {
			t.Fatalf("Send delivered Data %#v, want the raw bytes", got.Data)
		}

		att.Detach()
		if !detached {
			t.Fatal("Detach did not run")
		}
	})

	t.Run("attachment belongs to the host", func(t *testing.T) {
		// ToolAttachment is the front-end's end of the channel and lives here;
		// agentcore owns only the tool's end (ToolSession).
		attachmentPkg := reflect.TypeOf(ToolAttachment{}).PkgPath()
		hostPkg := reflect.TypeOf(agentHost{}).PkgPath()
		if attachmentPkg != hostPkg {
			t.Fatalf("ToolAttachment is in %q, want the agenthost package %q", attachmentPkg, hostPkg)
		}
		framePkg := reflect.TypeOf(ToolViewFrame{}).PkgPath()
		if framePkg != hostPkg {
			t.Fatalf("ToolViewFrame is in %q, want the agenthost package %q", framePkg, hostPkg)
		}
		// And the tool-side types are in agentcore, not here.
		if got := reflect.TypeOf(agentcore.ToolView{}).PkgPath(); got == hostPkg {
			t.Fatalf("agentcore.ToolView resolves to %q", got)
		}
	})
}
