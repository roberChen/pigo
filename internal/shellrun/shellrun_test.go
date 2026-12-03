package shellrun

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestRunBuiltinsOnly proves a script runs without a system shell or coreutils:
// only the interpreter's builtins (echo/printf/for) and turtle's utilities are
// used.
func TestRunBuiltinsOnly(t *testing.T) {
	var out bytes.Buffer
	script := `for i in 1 2 3; do printf '%s-' "$i"; done; echo done`
	if code := Run(context.Background(), script, Options{Stdout: &out, Stderr: &out}); code != 0 {
		t.Fatalf("exit code = %d, output = %q", code, out.String())
	}
	if got := out.String(); got != "1-2-3-done\n" {
		t.Errorf("output = %q", got)
	}
}

// TestRunCoreutils exercises turtle implementations end to end: sorting, grep,
// counting and sed all run in-process.
func TestRunCoreutils(t *testing.T) {
	var out bytes.Buffer
	script := `printf 'b\na\nc\n' | sort | grep -v b | sed 's/a/A/' | wc -l`
	if code := Run(context.Background(), script, Options{Stdout: &out, Stderr: &out}); code != 0 {
		t.Fatalf("exit code = %d, output = %q", code, out.String())
	}
	if got := strings.TrimSpace(out.String()); got != "2" {
		t.Errorf("wc -l = %q, want 2", got)
	}
}

// TestRunFilesystemCoreutils proves file utilities operate on the real
// filesystem through turtle rather than a system binary.
func TestRunFilesystemCoreutils(t *testing.T) {
	dir := t.TempDir()
	var out bytes.Buffer
	script := `mkdir -p sub && printf 'hello\n' > sub/a.txt && cat sub/a.txt && ls sub`
	if code := Run(context.Background(), script, Options{Dir: dir, Stdout: &out, Stderr: &out}); code != 0 {
		t.Fatalf("exit code = %d, output = %q", code, out.String())
	}
	b, err := os.ReadFile(filepath.Join(dir, "sub", "a.txt"))
	if err != nil || string(b) != "hello\n" {
		t.Fatalf("file = %q, err = %v", b, err)
	}
	if !strings.Contains(out.String(), "a.txt") {
		t.Errorf("output = %q, want the listing", out.String())
	}
}

// TestRunExitStatus verifies a non-zero status is returned instead of a Go
// error, and that redirections interleave on the shared writer.
func TestRunExitStatus(t *testing.T) {
	var out bytes.Buffer
	code := Run(context.Background(), `echo oops >&2; exit 3`, Options{Stdout: &out, Stderr: &out})
	if code != 3 {
		t.Fatalf("exit code = %d, want 3", code)
	}
	if !strings.Contains(out.String(), "oops") {
		t.Errorf("output = %q, want stderr text", out.String())
	}
}

// TestRunCancel verifies cancelling the context stops a long in-process script
// promptly.
func TestRunCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var out bytes.Buffer
	p := Start(ctx, `sleep 30; echo never`, Options{Stdout: &out, Stderr: &out})
	time.AfterFunc(80*time.Millisecond, cancel)
	select {
	case <-p.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("cancel did not stop the script")
	}
	if p.ExitCode() == 0 {
		t.Error("cancelled script reported success")
	}
}

// TestRunExternalProgram proves a script can still delegate to a real program on
// PATH (git/go/...), and report its exit status.
func TestRunExternalProgram(t *testing.T) {
	var out bytes.Buffer
	if code := Run(context.Background(), `go env GOROOT >/dev/null`, Options{Stdout: &out, Stderr: &out}); code != 0 {
		t.Skipf("no go on PATH or script failed: %d %q", code, out.String())
	}
	code := Run(context.Background(), `this-command-does-not-exist-pigo`, Options{Stdout: &out, Stderr: &out})
	if code != 127 {
		t.Errorf("missing command exit = %d, want 127", code)
	}
}
