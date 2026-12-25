package plugin

// Tests for the cancellable plugin build (spec-acp-osc §4.1): DiscoverContext and
// LoadContext bound the handshake with the caller's context, and a cancelled
// caller aborts the whole build — closing the plugins that already loaded —
// instead of being treated as one more broken plugin to skip.
//
// The plugins here are shell scripts that speak the handshake directly, so the
// tests need no Go toolchain and no network; the fast script writes a marker on
// the shutdown notification it receives from Plugin.Close, which is how the test
// observes that the manager really closed it.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// fastPluginScript answers the initialize handshake immediately and touches
// marker when it receives the shutdown notification.
func fastPluginScript(marker string) string {
	return `#!/bin/sh
while IFS= read -r line; do
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":1,"result":{"name":"fast","version":"1","tools":[]}}\n' ;;
    *'"method":"shutdown"'*)
      : > "` + marker + `" ;;
  esac
done
`
}

// slowPluginScript never answers initialize: it consumes stdin and answers
// nothing, so the handshake can only end through the caller's context. It exits
// as soon as stdin closes, which keeps the test fast when Close tears the pipe
// down.
func slowPluginScript() string {
	return `#!/bin/sh
while IFS= read -r line; do
  :
done
`
}

// writeScript writes an executable shell script named name under dir.
func writeScript(t *testing.T, dir, name, src string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake plugins are shell scripts (unix-only)")
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(src), 0o755); err != nil {
		t.Fatalf("write script %s: %v", name, err)
	}
	return path
}

// waitMarker waits for a marker file the fast plugin writes when it shuts down.
func waitMarker(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the plugin was not shut down: marker %s never appeared", path)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// TestLoadContextCancelledDuringHandshake pins the single-plugin half: a
// cancelled context aborts the initialize handshake with the context's error
// (not the timeout, and not a wrapped protocol error) and closes the child.
func TestLoadContextCancelledDuringHandshake(t *testing.T) {
	dir := t.TempDir()
	path := writeScript(t, dir, "slow", slowPluginScript())

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()

	start := time.Now()
	p, err := LoadContext(ctx, path, nil, nil)
	elapsed := time.Since(start)
	if p != nil {
		t.Fatalf("LoadContext returned a plugin (%v) although it was cancelled", p.Manifest.Name)
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("LoadContext error = %v, want context.Canceled", err)
	}
	if elapsed > 10*time.Second {
		t.Fatalf("LoadContext took %s; the handshake was not bounded by the caller's context", elapsed)
	}
}

// TestLoadContextPrefersTheCallersContext pins that the handshake timeout stays
// initTimeout but is clamped by ctx: a caller context that expires first is
// reported as the caller's error.
func TestLoadContextPrefersTheCallersContext(t *testing.T) {
	dir := t.TempDir()
	path := writeScript(t, dir, "slow", slowPluginScript())

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := LoadContext(ctx, path, nil, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("LoadContext error = %v, want context.DeadlineExceeded", err)
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("LoadContext took %s, want it bounded by the caller's deadline", elapsed)
	}
}

// TestDiscoverContextCancelledAbortsAndClosesLoaded pins the manager half: the
// first plugin loads, the second hangs, the context expires — and DiscoverContext
// returns the context error with the already-loaded plugin closed (its shutdown
// notification is delivered), rather than returning a half-loaded manager.
func TestDiscoverContextCancelledAbortsAndClosesLoaded(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(t.TempDir(), "fast-closed")
	writeScript(t, dir, "aaa-fast", fastPluginScript(marker))
	writeScript(t, dir, "bbb-slow", slowPluginScript())

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	start := time.Now()
	m, err := DiscoverContext(ctx, dir, nil, nil)
	elapsed := time.Since(start)
	if m != nil {
		t.Fatalf("DiscoverContext returned a manager (%d plugins) although the build was cancelled", len(m.Plugins()))
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("DiscoverContext error = %v, want context.DeadlineExceeded", err)
	}
	if elapsed > 10*time.Second {
		t.Fatalf("DiscoverContext took %s; the per-plugin handshake was not bounded by ctx", elapsed)
	}
	waitMarker(t, marker)
}

// TestDiscoverContextAlreadyCancelled pins the cheapest case: a cancelled context
// loads nothing at all.
func TestDiscoverContextAlreadyCancelled(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(t.TempDir(), "never")
	writeScript(t, dir, "aaa-fast", fastPluginScript(marker))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	m, err := DiscoverContext(ctx, dir, nil, nil)
	if m != nil {
		t.Fatalf("DiscoverContext returned a manager for a cancelled context")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("DiscoverContext error = %v, want context.Canceled", err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a plugin was loaded (and shut down) although the context was already cancelled")
	}
}

// TestDiscoverStillFaultTolerantWithoutCancellation is the guard that the
// cancellation handling did not change fault tolerance: an uncancelled call
// still skips a broken plugin and keeps the good one.
func TestDiscoverStillFaultTolerantWithoutCancellation(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(t.TempDir(), "fast-closed")
	writeScript(t, dir, "aaa-fast", fastPluginScript(marker))
	writeScript(t, dir, "zzz-bad", "#!/bin/sh\nexit 0\n")

	m, err := DiscoverContext(context.Background(), dir, nil, nil)
	if err != nil {
		t.Fatalf("DiscoverContext: %v", err)
	}
	defer func() { _ = m.Close() }()
	if len(m.Plugins()) != 1 || m.Plugins()[0].Manifest.Name != "fast" {
		t.Fatalf("loaded plugins = %d (names %v), want the one good plugin", len(m.Plugins()), pluginNames(m))
	}
}

// pluginNames is a tiny helper for failure messages.
func pluginNames(m *Manager) []string {
	var out []string
	for _, p := range m.Plugins() {
		out = append(out, p.Manifest.Name)
	}
	return out
}
