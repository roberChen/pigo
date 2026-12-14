package agenthost

// Tests for the reload seam (spec.go): the Reloader interface has the two
// methods the host drives, the exported adapter tolerates a nil wrapped
// reloader, and a failing reload surfaces as an error instead of a nil
// dereference.

import (
	"reflect"
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/cli/run"
)

// Compile-time proof that the adapter is a Reloader.
var _ Reloader = NewRunReloader(nil)

// TestP1_ReloaderAdapter pins the nil handling that makes the failure paths
// safe: (*run.Reloader).Reload returns a nil result alongside its error on
// every failure path, so an adapter that dereferenced the result would panic
// exactly where a test wants to assert the error.
func TestP1_ReloaderAdapter(t *testing.T) {
	t.Run("interface method set", func(t *testing.T) {
		typ := reflect.TypeOf((*Reloader)(nil)).Elem()
		if typ.Kind() != reflect.Interface {
			t.Fatalf("Reloader is %s, want an interface", typ.Kind())
		}
		if typ.NumMethod() != 2 {
			t.Fatalf("Reloader has %d methods, want 2 (Changed, Reload)", typ.NumMethod())
		}
		changed, ok := typ.MethodByName("Changed")
		if !ok {
			t.Fatal("Reloader has no Changed method")
		}
		if changed.Type.NumIn() != 0 || changed.Type.NumOut() != 1 || changed.Type.Out(0).Kind() != reflect.Bool {
			t.Fatalf("Changed signature = %s, want func() bool", changed.Type)
		}
		reload, ok := typ.MethodByName("Reload")
		if !ok {
			t.Fatal("Reloader has no Reload method")
		}
		if reload.Type.NumIn() != 0 || reload.Type.NumOut() != 2 {
			t.Fatalf("Reload signature = %s, want func() (ReloadOutcome, error)", reload.Type)
		}
		if reload.Type.Out(0) != reflect.TypeOf(ReloadOutcome{}) {
			t.Fatalf("Reload's first result is %s, want ReloadOutcome", reload.Type.Out(0))
		}
		if reload.Type.Out(1) != reflect.TypeOf((*error)(nil)).Elem() {
			t.Fatalf("Reload's second result is %s, want error", reload.Type.Out(1))
		}
		// No context: a reload is not cancellable, because the driver closes the
		// old MCP connections and the memory store before it returns.
		if reload.Type.NumIn() != 0 {
			t.Fatal("Reloader.Reload must not take a context")
		}
	})

	t.Run("nil wrapped reloader", func(t *testing.T) {
		r := NewRunReloader(nil)
		if r == nil {
			t.Fatal("NewRunReloader(nil) returned a nil Reloader")
		}
		if r.Changed() {
			t.Fatal("Changed() on a nil wrapped reloader reported a change")
		}
		out, err := r.Reload()
		if err == nil {
			t.Fatal("Reload() on a nil wrapped reloader returned no error")
		}
		if !strings.Contains(err.Error(), "reload") {
			t.Fatalf("Reload() error = %q, want it to name the reload", err)
		}
		// The zero outcome comes back intact: no field was touched.
		if !reflect.DeepEqual(out, ReloadOutcome{}) {
			t.Fatalf("Reload() outcome = %+v, want the zero ReloadOutcome", out)
		}
	})

	t.Run("empty wrapped reloader", func(t *testing.T) {
		// A reloader with no loader and nothing watched is the failure shape a
		// driver produces when reloading is not wired: Reload returns (nil, err).
		// The adapter must turn that into an error, not a nil dereference.
		adapter := NewRunReloader(run.NewReloader(nil, nil))
		if adapter.Changed() {
			t.Fatal("Changed() reported a change for a reloader with nothing watched")
		}
		out, err := adapter.Reload()
		if err == nil {
			t.Fatal("Reload() returned no error for an unwired reloader")
		}
		if !reflect.DeepEqual(out, ReloadOutcome{}) {
			t.Fatalf("Reload() outcome = %+v, want the zero ReloadOutcome", out)
		}
	})
}
