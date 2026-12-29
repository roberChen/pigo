// This file implements the startup-cleanup concurrency regression: a fresh
// process directory created by another starting process must not be swept before
// that process has acquired its owner lock.
package logging

import (
	"os"
	"path/filepath"
	"testing"
)

func TestStartCleanupPreservesFreshProcessDir(t *testing.T) {
	root := t.TempDir()
	fresh := filepath.Join(root, "p-999999-1-r0")
	if err := os.Mkdir(fresh, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := ConfigureForTest(t, Options{Dir: root}); err != nil {
		t.Fatalf("ConfigureForTest: %v", err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatalf("startup cleanup removed a fresh peer process directory: %v", err)
	}
}

func TestHandleLastOpenedRootClearedOnClose(t *testing.T) {
	root1, root2 := t.TempDir(), t.TempDir()
	h1, _, err := Open(Options{Dir: root1})
	if err != nil {
		t.Fatal(err)
	}
	if got := LastOpenedRootDir(); got != root1 {
		t.Fatalf("last opened root = %q, want %q", got, root1)
	}
	h2, _, err := Open(Options{Dir: root2})
	if err != nil {
		t.Fatal(err)
	}
	if err := h1.Close(); err != nil {
		t.Fatal(err)
	}
	if got := LastOpenedRootDir(); got != root2 {
		t.Fatalf("closing older handle cleared newer root: %q, want %q", got, root2)
	}
	if err := h2.Close(); err != nil {
		t.Fatal(err)
	}
	if got := LastOpenedRootDir(); got != "" {
		t.Fatalf("last opened root after close = %q, want empty", got)
	}
}

func TestLastOpenedRootSameDirOlderCloseDoesNotClear(t *testing.T) {
	root := t.TempDir()
	h1, _, err := Open(Options{Dir: root})
	if err != nil {
		t.Fatal(err)
	}
	h2, _, err := Open(Options{Dir: root})
	if err != nil {
		t.Fatal(err)
	}
	if err := h1.Close(); err != nil {
		t.Fatal(err)
	}
	if got := LastOpenedRootDir(); got != root {
		t.Fatalf("older same-root close cleared newer handle root: %q, want %q", got, root)
	}
	if err := h2.Close(); err != nil {
		t.Fatal(err)
	}
	if got := LastOpenedRootDir(); got != "" {
		t.Fatalf("last root after final close = %q, want empty", got)
	}
}
