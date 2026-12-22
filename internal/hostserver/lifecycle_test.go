// This file tests the host's shutdown sequence on the transport side
// (spec-host-standard-interface §6.4, §10.11 TC-LIFE-001): a signal-path
// shutdown waits for every session to finish finalizing and persisting before
// Serve returns or the state directory is cleaned.
package hostserver

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostpath"
)

// TestSignalShutdownWaitsForSessionFinalization pins TC-LIFE-001 for the signal
// path (a cancelled Serve context, which is what SIGINT/SIGTERM does in
// `pigo serve`): Serve must not return and the state directory must not be
// cleaned while a session's Host.Close is still running; only once the
// finalization finished does Serve return and the footprint disappear.
func TestSignalShutdownWaitsForSessionFinalization(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	gate := make(chan struct{})
	entered := make(chan struct{}, 1)
	factory := &testFactory{closeGate: gate, closeEntered: entered}
	dir := t.TempDir()
	srv, err := NewServer(Config{
		Dir:         dir,
		SpecFactory: factory,
		SessionsDir: t.TempDir(),
		StartupCwd:  t.TempDir(),
		Build:       "test",
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := srv.Listen(); err != nil {
		t.Fatalf("Listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	servedDone := make(chan struct{})
	go func() {
		defer close(servedDone)
		served <- srv.Serve(ctx)
	}()
	defer func() {
		cancel()
		select {
		case <-servedDone:
		case <-time.After(15 * time.Second):
			t.Errorf("Serve did not return")
		}
	}()
	waitFor(t, "the host to accept", func() bool { return hostpath.Probe(srv.Socket(), 100*time.Millisecond) })

	c := dialHost(t, srv.Socket())
	c.hello(tokenOf(t, dir))
	created := resultOf(t, c.call("c-1", hostapi.MethodSessionCreate, map[string]any{"cwd": srv.cfg.StartupCwd}))
	if id, _ := created["session"].(map[string]any)["id"].(string); id == "" {
		t.Fatalf("create returned no session id: %v", created)
	}

	// The signal path: cancelling Serve's context runs the same shutdown as
	// host.shutdown.
	cancel()

	// The session's Host.Close started and is held open by the gate.
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("shutdown never reached Host.Close")
	}

	// While Host.Close is still running, Serve must not have returned and the
	// state file (the directory the finalizer proves itself through) must still
	// exist: removing it here would cut off the session's last write.
	select {
	case err := <-served:
		t.Fatalf("Serve returned (%v) while Host.Close was still running", err)
	case <-time.After(150 * time.Millisecond):
	}
	if _, err := os.Stat(StatePath(dir)); err != nil {
		t.Fatalf("state file removed while Host.Close was still running: %v", err)
	}
	if _, err := os.Stat(TokenPath(dir)); err != nil {
		t.Fatalf("token file removed while Host.Close was still running: %v", err)
	}

	// Let the finalizer finish: now Serve returns and the footprint is gone.
	close(gate)
	select {
	case err := <-served:
		if err != nil {
			t.Fatalf("Serve: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("Serve did not return after Host.Close finished")
	}
	for _, path := range hostpath.Footprint(dir) {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("footprint %s survived a completed shutdown (stat err %v)", path, err)
		}
	}
}

// TestSignalShutdownAlsoAnswersHostShutdownRPC keeps the other half honest: the
// host.shutdown RPC reply still reaches its client after the manager finished
// finalizing sessions (cleanup waits for the manager, then for the reply).
func TestSignalShutdownAlsoAnswersHostShutdownRPC(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	gate := make(chan struct{})
	entered := make(chan struct{}, 1)
	factory := &testFactory{closeGate: gate, closeEntered: entered}
	dir := t.TempDir()
	srv, err := NewServer(Config{Dir: dir, SpecFactory: factory, SessionsDir: t.TempDir(), StartupCwd: t.TempDir(), Build: "test"})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := srv.Listen(); err != nil {
		t.Fatalf("Listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ctx) }()
	_ = served
	waitFor(t, "the host to accept", func() bool { return hostpath.Probe(srv.Socket(), 100*time.Millisecond) })

	c := dialHost(t, srv.Socket())
	c.hello(tokenOf(t, dir))
	resultOf(t, c.call("c-1", hostapi.MethodSessionCreate, map[string]any{"cwd": srv.cfg.StartupCwd}))

	// Ask for shutdown while Host.Close is gated; the reply arrives only after the
	// gate opens.
	c.send(hostapi.NewRequest("s-1", hostapi.MethodHostShutdown, json.RawMessage(`{}`)))
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("host.shutdown never reached Host.Close")
	}
	close(gate)
	resp, _ := c.await("s-1", 15*time.Second)
	res := resultOf(t, resp)
	if ok, _ := res["ok"].(bool); !ok {
		t.Fatalf("host.shutdown result = %v, want ok", res)
	}
	select {
	case <-served:
	case <-time.After(15 * time.Second):
		t.Fatal("Serve did not return after host.shutdown")
	}
}
