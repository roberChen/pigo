// This file tests the host's single-instance lock (spec-host-standard-interface
// §5.1, TC-SOCK-010): concurrent starts on one state directory elect exactly one
// host, a stale lock file never blocks a start, and a completed shutdown
// releases the lock so the next start succeeds.
package hostserver

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostpath"
)

// newTestServer builds an unstarted Server on dir.
func newTestServer(t *testing.T, dir string, mutate ...func(*Config)) *Server {
	t.Helper()
	cfg := Config{
		Dir:         dir,
		SpecFactory: &testFactory{},
		SessionsDir: t.TempDir(),
		StartupCwd:  t.TempDir(),
		Build:       "test",
	}
	for _, m := range mutate {
		m(&cfg)
	}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	return srv
}

// TestConcurrentListenElectsOneHost pins TC-SOCK-010 under concurrency: several
// hosts racing on one state directory produce exactly one winner, and the
// losers report ErrAlreadyRunning without disturbing the winner's endpoint.
func TestConcurrentListenElectsOneHost(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	dir := t.TempDir()
	const n = 8
	srvs := make([]*Server, n)
	for i := range srvs {
		srvs[i] = newTestServer(t, dir)
	}
	start := make(chan struct{})
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			errs[i] = srvs[i].Listen()
		}(i)
	}
	close(start)
	wg.Wait()

	winner := -1
	for i, err := range errs {
		if err == nil {
			if winner != -1 {
				t.Fatalf("Listen succeeded twice (hosts %d and %d)", winner, i)
			}
			winner = i
			continue
		}
		var running *ErrAlreadyRunning
		if !errors.As(err, &running) {
			t.Fatalf("loser %d error = %v, want *ErrAlreadyRunning", i, err)
		}
	}
	if winner == -1 {
		t.Fatal("no host won the state directory")
	}

	// The winner's socket is usable: it accepts and answers a hello.
	win := srvs[winner]
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- win.Serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-served:
		case <-time.After(15 * time.Second):
			t.Errorf("Serve did not return")
		}
	})
	waitFor(t, "the winner to accept", func() bool { return hostpath.Probe(win.Socket(), 100*time.Millisecond) })
	c := dialHost(t, win.Socket())
	if res := c.hello(tokenOf(t, dir)); res["leaseId"] == nil {
		t.Fatalf("hello against the winner returned %v", res)
	}
	// The losers must not have removed or replaced the winner's state files.
	if _, err := os.Stat(StatePath(dir)); err != nil {
		t.Fatalf("state file missing after the losers failed: %v", err)
	}
}

// TestStaleLockFileDoesNotBlockStart pins the crash story: a lock file left
// behind by a dead host carries no OS lock, so the next start claims the
// directory normally.
func TestStaleLockFileDoesNotBlockStart(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	dir := t.TempDir()
	if err := os.WriteFile(LockPath(dir), []byte("stale\n"), 0o600); err != nil {
		t.Fatalf("seed stale lock file: %v", err)
	}
	srv := newTestServer(t, dir)
	if err := srv.Listen(); err != nil {
		t.Fatalf("Listen with a stale lock file: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ctx) }()
	cancel()
	select {
	case <-served:
	case <-time.After(15 * time.Second):
		t.Fatal("Serve did not return")
	}
}

// TestHeldLockRefusesStartAndCleanupReleasesIt pins the serialization: a held
// lock answers ErrAlreadyRunning without touching the endpoint, and a completed
// shutdown removes the lock file and releases the lock so the next start works.
func TestHeldLockRefusesStartAndCleanupReleasesIt(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	dir := t.TempDir()

	// An external holder (another process in production) blocks startup.
	held, err := hostpath.Lock(dir)
	if err != nil {
		t.Fatalf("hostpath.Lock: %v", err)
	}
	blocked := newTestServer(t, dir)
	err = blocked.Listen()
	var running *ErrAlreadyRunning
	if !errors.As(err, &running) {
		t.Fatalf("Listen while the lock is held = %v, want *ErrAlreadyRunning", err)
	}
	if _, statErr := os.Stat(SocketPath(dir)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("a refused start touched the endpoint: stat err %v", statErr)
	}
	if err := held.Release(); err != nil {
		t.Fatalf("release: %v", err)
	}
	// Release is idempotent.
	if err := held.Release(); err != nil {
		t.Fatalf("second release: %v", err)
	}

	// A real host starts, serves, shuts down; its cleanup removes the lock file.
	first := newTestServer(t, dir)
	if err := first.Listen(); err != nil {
		t.Fatalf("Listen after release: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- first.Serve(ctx) }()
	waitFor(t, "the first host to accept", func() bool { return hostpath.Probe(first.Socket(), 100*time.Millisecond) })
	cancel()
	select {
	case <-served:
	case <-time.After(15 * time.Second):
		t.Fatal("first Serve did not return")
	}
	if _, err := os.Stat(LockPath(dir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lock file survived cleanup: %v", err)
	}

	// A second host starts on the same directory right away and answers.
	second := newTestServer(t, dir)
	if err := second.Listen(); err != nil {
		t.Fatalf("second Listen: %v", err)
	}
	ctx2, cancel2 := context.WithCancel(context.Background())
	served2 := make(chan error, 1)
	go func() { served2 <- second.Serve(ctx2) }()
	t.Cleanup(func() {
		cancel2()
		select {
		case <-served2:
		case <-time.After(15 * time.Second):
			t.Errorf("second Serve did not return")
		}
	})
	waitFor(t, "the second host to accept", func() bool { return hostpath.Probe(second.Socket(), 100*time.Millisecond) })
	c := dialHost(t, second.Socket())
	if res := c.hello(tokenOf(t, dir)); res["leaseId"] == nil {
		t.Fatalf("hello against the second host returned %v", res)
	}
	if res := resultOf(t, c.call("c-1", hostapi.MethodHostStatus, nil)); res["pid"] == nil {
		t.Fatalf("host.status against the second host = %v", res)
	}
}
