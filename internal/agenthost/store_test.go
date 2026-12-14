package agenthost

// Tests for the session persistence port (store.go): the interface is exactly
// the seven methods the host uses, *session.Store satisfies it, and the two
// methods that are deliberately absent stay absent.

import (
	"reflect"
	"sort"
	"testing"

	"github.com/roberChen/pigo/internal/session"
)

// Compile-time proof that the production store is a SessionStore.
var _ SessionStore = (*session.Store)(nil)

// TestP1_StoreInterface pins the narrow interface. The method count is the
// guard: a widened interface would still compile against *session.Store while
// making a fake for the failure paths harder to write.
func TestP1_StoreInterface(t *testing.T) {
	typ := reflect.TypeOf((*SessionStore)(nil)).Elem()
	if typ.Kind() != reflect.Interface {
		t.Fatalf("SessionStore is %s, want an interface", typ.Kind())
	}

	want := []string{
		"AppendBranch",
		"AppendCompactedContext",
		"Exists",
		"LoadEntries",
		"LoadPath",
		"Save",
		"Summaries",
	}
	if typ.NumMethod() != 7 {
		t.Fatalf("SessionStore has %d methods, want 7", typ.NumMethod())
	}
	got := make([]string, 0, typ.NumMethod())
	for i := 0; i < typ.NumMethod(); i++ {
		got = append(got, typ.Method(i).Name)
	}
	sort.Strings(got)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("SessionStore methods = %v\nwant %v", got, want)
	}

	// Load returns a flat message list instead of the active-leaf path a resume
	// needs, and SaveEntries is never used by the host. Neither may appear.
	for _, forbidden := range []string{"Load", "SaveEntries", "LoadHeader"} {
		if _, ok := typ.MethodByName(forbidden); ok {
			t.Fatalf("SessionStore must not have %s", forbidden)
		}
	}
	// The two path readers are the ones a resume and a cursor recompute need.
	for _, required := range []string{"LoadPath", "LoadEntries"} {
		if _, ok := typ.MethodByName(required); !ok {
			t.Fatalf("SessionStore must have %s", required)
		}
	}

	// Every method's signature must match *session.Store's, up to the receiver.
	// (The compile-time assertion above proves assignability; this pins each
	// method so a changed signature cannot hide behind a renamed twin.)
	store := reflect.TypeOf(&session.Store{})
	for i := 0; i < typ.NumMethod(); i++ {
		m := typ.Method(i)
		concrete, ok := store.MethodByName(m.Name)
		if !ok {
			t.Fatalf("*session.Store has no %s method", m.Name)
		}
		if m.Type.NumIn()+1 != concrete.Type.NumIn() {
			t.Fatalf("%s: interface takes %d parameters, *session.Store takes %d",
				m.Name, m.Type.NumIn(), concrete.Type.NumIn()-1)
		}
		for p := 0; p < m.Type.NumIn(); p++ {
			if m.Type.In(p) != concrete.Type.In(p+1) {
				t.Fatalf("%s: parameter %d is %s on the interface, %s on *session.Store",
					m.Name, p, m.Type.In(p), concrete.Type.In(p+1))
			}
		}
		if m.Type.NumOut() != concrete.Type.NumOut() {
			t.Fatalf("%s: interface returns %d values, *session.Store returns %d",
				m.Name, m.Type.NumOut(), concrete.Type.NumOut())
		}
		for r := 0; r < m.Type.NumOut(); r++ {
			if m.Type.Out(r) != concrete.Type.Out(r) {
				t.Fatalf("%s: result %d is %s on the interface, %s on *session.Store",
					m.Name, r, m.Type.Out(r), concrete.Type.Out(r))
			}
		}
		if m.Type.IsVariadic() != concrete.Type.IsVariadic() {
			t.Fatalf("%s: variadic mismatch between the interface and *session.Store", m.Name)
		}
	}
}
