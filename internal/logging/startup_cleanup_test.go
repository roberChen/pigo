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
