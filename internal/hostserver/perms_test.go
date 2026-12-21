// This file tests the on-disk permissions of a listening host
// (spec-host-standard-interface §5.1, §5.4, TC-SOCK-009): the state directory
// is owner-only, the unix socket and the token file are 0600, so no other local
// user can connect or read the bearer token. The transport implementation lives
// in internal/hostpath; this asserts the hostserver path actually applies it.
package hostserver

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/hostpath"
)

// TestListenCreatesOwnerOnlySocketTokenAndStateDir pins TC-SOCK-009: after
// Listen the socket file is 0600, the token file is 0600, and the state
// directory NewServer created is 0700. The directory is nested so it does not
// pre-exist with whatever mode t.TempDir() chose.
func TestListenCreatesOwnerOnlySocketTokenAndStateDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits are not portable to windows (named pipes use a DACL)")
	}
	t.Setenv("PIGO_HOME", t.TempDir())
	dir := filepath.Join(t.TempDir(), "state")
	srv := newTestServer(t, dir)
	if err := srv.Listen(); err != nil {
		t.Fatalf("Listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-served:
		case <-time.After(15 * time.Second):
			t.Errorf("Serve did not return")
		}
	})

	checkMode := func(path string, want os.FileMode) {
		t.Helper()
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat %s: %v", path, err)
		}
		if got := info.Mode().Perm(); got != want {
			t.Fatalf("%s mode = %04o, want %04o", path, got, want)
		}
	}
	checkMode(dir, 0o700)
	checkMode(srv.Socket(), 0o600)
	checkMode(hostpath.TokenPath(dir), 0o600)
	checkMode(hostpath.StatePath(dir), 0o600)
}
