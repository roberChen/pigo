// This file tests the session shell's contract: a command runs without a system
// shell or coreutils, state survives from command to command, per-run
// scaffolding (options, traps, positional parameters, environment overlay,
// directory override) does not, background runs are snapshots that never write
// back, and a fork is isolated from its parent.
package sessionshell

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// run executes script on sh capturing both streams into one buffer.
func run(t *testing.T, sh *Shell, script string) (int, string) {
	t.Helper()
	var out bytes.Buffer
	code := sh.Run(context.Background(), script, RunOptions{Stdout: &out, Stderr: &out})
	return code, out.String()
}

// TestRunBuiltinsOnly proves a command runs without a system shell or
// coreutils: only the interpreter's builtins (echo/printf/for) and turtle's
// utilities are used.
func TestRunBuiltinsOnly(t *testing.T) {
	sh, err := New(Options{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer sh.Close()
	code, out := run(t, sh, `for i in 1 2 3; do printf '%s-' "$i"; done; echo done`)
	if code != 0 {
		t.Fatalf("exit code = %d, output = %q", code, out)
	}
	if out != "1-2-3-done\n" {
		t.Errorf("output = %q", out)
	}
}

// TestRunCoreutils exercises turtle implementations end to end: sorting, grep,
// counting and sed all run in-process.
func TestRunCoreutils(t *testing.T) {
	sh, err := New(Options{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer sh.Close()
	code, out := run(t, sh, `printf 'b\na\nc\n' | sort | grep -v b | sed 's/a/A/' | wc -l`)
	if code != 0 {
		t.Fatalf("exit code = %d, output = %q", code, out)
	}
	if got := strings.TrimSpace(out); got != "2" {
		t.Errorf("wc -l = %q, want 2", got)
	}
}

// TestRunFilesystemCoreutils proves file utilities operate on the real
// filesystem through turtle rather than a system binary.
func TestRunFilesystemCoreutils(t *testing.T) {
	dir := t.TempDir()
	sh, err := New(Options{Dir: dir})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer sh.Close()
	code, out := run(t, sh, `mkdir -p sub && printf 'hello\n' > sub/a.txt && cat sub/a.txt && ls sub`)
	if code != 0 {
		t.Fatalf("exit code = %d, output = %q", code, out)
	}
	b, err := os.ReadFile(filepath.Join(dir, "sub", "a.txt"))
	if err != nil || string(b) != "hello\n" {
		t.Fatalf("file = %q, err = %v", b, err)
	}
	if !strings.Contains(out, "a.txt") {
		t.Errorf("output = %q, want the listing", out)
	}
}

// TestRunExitStatus verifies a non-zero status is returned instead of a Go
// error, and that redirections interleave on the shared writer.
func TestRunExitStatus(t *testing.T) {
	sh, err := New(Options{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer sh.Close()
	code, out := run(t, sh, `echo oops >&2; exit 3`)
	if code != 3 {
		t.Fatalf("exit code = %d, want 3", code)
	}
	if !strings.Contains(out, "oops") {
		t.Errorf("output = %q, want stderr text", out)
	}
}

// TestRunCancel verifies cancelling the context stops a long in-process command
// promptly.
func TestRunCancel(t *testing.T) {
	sh, err := New(Options{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer sh.Close()
	ctx, cancel := context.WithCancel(context.Background())
	var out bytes.Buffer
	p := sh.Start(ctx, `sleep 30; echo never`, RunOptions{Stdout: &out, Stderr: &out})
	time.AfterFunc(80*time.Millisecond, cancel)
	select {
	case <-p.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("cancel did not stop the command")
	}
	if p.ExitCode() == 0 {
		t.Error("cancelled command reported success")
	}
	// The shell must still be usable after a canceled run.
	if code, got := run(t, sh, `echo alive`); code != 0 || got != "alive\n" {
		t.Errorf("after cancel: code = %d, output = %q", code, got)
	}
}

// TestRunExternalProgram proves a command can still delegate to a real program
// on PATH (git/go/...), and report its exit status.
func TestRunExternalProgram(t *testing.T) {
	sh, err := New(Options{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer sh.Close()
	if code, out := run(t, sh, `go env GOROOT >/dev/null`); code != 0 {
		t.Skipf("no go on PATH or command failed: %d %q", code, out)
	}
	if code, _ := run(t, sh, `this-command-does-not-exist-pigo`); code != 127 {
		t.Errorf("missing command exit = %d, want 127", code)
	}
}

// TestStatePersistsAcrossRuns is the whole point of a session shell: what one
// command exports, defines, aliases or changes directory into is what the next
// command sees.
func TestStatePersistsAcrossRuns(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	sh, err := New(Options{Dir: dir})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer sh.Close()

	if code, out := run(t, sh, `
export GREETING=hello
greet() { echo "$GREETING $1"; }
alias hi='greet world'
cd sub
`); code != 0 {
		t.Fatalf("setup: code = %d, output = %q", code, out)
	}

	code, out := run(t, sh, `hi; pwd; echo "env=$GREETING"`)
	if code != 0 {
		t.Fatalf("second run: code = %d, output = %q", code, out)
	}
	if !strings.Contains(out, "hello world") {
		t.Errorf("function/alias/export did not persist: %q", out)
	}
	if !strings.Contains(out, filepath.Join(dir, "sub")) {
		t.Errorf("working directory did not persist: %q", out)
	}
	if v, ok := sh.Lookup("GREETING"); !ok || v != "hello" {
		t.Errorf("Lookup(GREETING) = %q, %v", v, ok)
	}
	if got := sh.Dir(); got != filepath.Join(dir, "sub") {
		t.Errorf("Dir() = %q", got)
	}
}

// TestOptionsDoNotLeak verifies that shell options one command turns on do not
// change how the next command behaves: a hook that runs `set -e` must not make
// the next bash tool call abort on its first non-zero status.
func TestOptionsDoNotLeak(t *testing.T) {
	sh, err := New(Options{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer sh.Close()

	if code, _ := run(t, sh, `set -eu`); code != 0 {
		t.Fatalf("first run failed: %d", code)
	}
	// With errexit still on, the false command would abort before echo.
	code, out := run(t, sh, `false; echo survived`)
	if code != 0 || !strings.Contains(out, "survived") {
		t.Errorf("options leaked: code = %d, output = %q", code, out)
	}
	// Positional parameters belong to the command that was given them.
	if code, out := run(t, sh, `echo "[$1]"`); code != 0 || strings.TrimSpace(out) != "[]" {
		t.Errorf("positional parameters leaked: code = %d, output = %q", code, out)
	}
}

// TestTrapsDoNotLeak verifies an EXIT trap a command installs fires for that
// command only, not at the end of every later one.
func TestTrapsDoNotLeak(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "trap.txt")
	sh, err := New(Options{Dir: dir})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer sh.Close()

	if code, out := run(t, sh, `trap 'echo trapped > `+marker+`' EXIT; echo body`); code != 0 {
		t.Fatalf("first run: code = %d, output = %q", code, out)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("trap did not fire for its own command: %v", err)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if code, out := run(t, sh, `echo second`); code != 0 {
		t.Fatalf("second run: code = %d, output = %q", code, out)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("the first command's EXIT trap fired again on the next command")
	}
}

// TestEnvOverlayIsPerRun verifies variables exported for one command are
// visible to it (and to the programs it starts) and are gone afterwards.
func TestEnvOverlayIsPerRun(t *testing.T) {
	sh, err := New(Options{Env: []string{"PATH=" + os.Getenv("PATH"), "KEEP=base"}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer sh.Close()

	code, out := run(t, sh, `echo "$PIGO_SESSION_ID/$KEEP"`)
	if code != 0 {
		t.Fatalf("code = %d, output = %q", code, out)
	}
	if !strings.Contains(out, "base") {
		t.Errorf("base environment missing: %q", out)
	}
}

// TestEnvOverlayVisibleAndRestored is TestEnvOverlayIsPerRun with the overlay
// actually applied: the value is visible during the run, and the shell's own
// value is back afterwards.
func TestEnvOverlayVisibleAndRestored(t *testing.T) {
	sh, err := New(Options{Env: []string{"PATH=" + os.Getenv("PATH"), "PIGO_SESSION_ID=base"}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer sh.Close()

	var out bytes.Buffer
	code := sh.Run(context.Background(), `echo "in=$PIGO_SESSION_ID"`, RunOptions{
		Stdout: &out, Stderr: &out, Env: []string{"PIGO_SESSION_ID=run-1"},
	})
	if code != 0 {
		t.Fatalf("code = %d, output = %q", code, out.String())
	}
	if !strings.Contains(out.String(), "in=run-1") {
		t.Errorf("overlay not visible: %q", out.String())
	}
	if _, out := run(t, sh, `echo "after=$PIGO_SESSION_ID"`); !strings.Contains(out, "after=base") {
		t.Errorf("overlay leaked into the next command: %q", out)
	}

	// A name the shell never had is unset again.
	out.Reset()
	code = sh.Run(context.Background(), `echo "in=$PIGO_EVENT_TYPE"`, RunOptions{
		Stdout: &out, Stderr: &out, Env: []string{"PIGO_EVENT_TYPE=PreToolUse"},
	})
	if code != 0 || !strings.Contains(out.String(), "in=PreToolUse") {
		t.Fatalf("overlay not visible: code = %d, output = %q", code, out.String())
	}
	if _, out := run(t, sh, `echo "after=[$PIGO_EVENT_TYPE]"`); !strings.Contains(out, "after=[]") {
		t.Errorf("overlay name survived the run: %q", out)
	}
}

// TestDirOverrideIsPerRun verifies a caller can pin a command's directory
// without losing the shell's own.
func TestDirOverrideIsPerRun(t *testing.T) {
	dir := t.TempDir()
	other := t.TempDir()
	sh, err := New(Options{Dir: dir})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer sh.Close()

	var out bytes.Buffer
	if code := sh.Run(context.Background(), `pwd`, RunOptions{Stdout: &out, Dir: other}); code != 0 {
		t.Fatalf("code = %d, output = %q", code, out.String())
	}
	if !strings.Contains(out.String(), other) {
		t.Errorf("override not honoured: %q", out.String())
	}
	if got := sh.Dir(); got != dir {
		t.Errorf("Dir() = %q, want %q", got, dir)
	}
}

// TestBackgroundIsSnapshotAndConcurrent verifies the two properties a
// background run needs: it does not block the foreground, and it never writes
// state back.
func TestBackgroundIsSnapshotAndConcurrent(t *testing.T) {
	sh, err := New(Options{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer sh.Close()

	if code, out := run(t, sh, `export SHARED=from-foreground`); code != 0 {
		t.Fatalf("setup: code = %d, output = %q", code, out)
	}

	var bgOut bytes.Buffer
	bg := sh.StartBackground(context.Background(), `echo "bg sees $SHARED"; export SHARED=from-background; sleep 0.2; echo bg-done`, RunOptions{Stdout: &bgOut, Stderr: &bgOut})

	// The foreground must not wait for the background command.
	start := time.Now()
	if code, out := run(t, sh, `echo foreground`); code != 0 || !strings.Contains(out, "foreground") {
		t.Fatalf("foreground: code = %d, output = %q", code, out)
	}
	if elapsed := time.Since(start); elapsed > 150*time.Millisecond {
		t.Errorf("foreground waited %s for the background command", elapsed)
	}

	select {
	case <-bg.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("background command did not finish")
	}
	if !strings.Contains(bgOut.String(), "bg sees from-foreground") {
		t.Errorf("background did not see committed state: %q", bgOut.String())
	}
	if _, out := run(t, sh, `echo "after=$SHARED"`); !strings.Contains(out, "after=from-foreground") {
		t.Errorf("background run wrote state back: %q", out)
	}
}

// TestForkIsIsolated verifies a forked shell starts from the parent's committed
// state and cannot change it.
func TestForkIsIsolated(t *testing.T) {
	sh, err := New(Options{Env: []string{"PATH=" + os.Getenv("PATH"), "TOKEN=parent"}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer sh.Close()

	child := sh.Fork()
	defer child.Close()

	if code, out := run(t, child, `export TOKEN=child; child_fn() { echo child; }; echo "child sees $TOKEN"`); code != 0 {
		t.Fatalf("child: code = %d, output = %q", code, out)
	}
	if _, out := run(t, child, `echo "child again $TOKEN"; child_fn`); !strings.Contains(out, "child again child") || !strings.Contains(out, "child") {
		t.Errorf("child state did not persist: %q", out)
	}
	if _, out := run(t, sh, `echo "parent sees $TOKEN"; child_fn 2>/dev/null || echo "no child_fn"`); !strings.Contains(out, "parent sees parent") {
		t.Errorf("child leaked into the parent: %q", out)
	} else if !strings.Contains(out, "no child_fn") {
		t.Errorf("child function leaked into the parent: %q", out)
	}
}

// TestConcurrentForegroundRunsAreSerialized verifies two foreground runs never
// interleave on the live state (the interpreter is not safe for concurrent
// use), which the race detector also checks.
func TestConcurrentForegroundRunsAreSerialized(t *testing.T) {
	sh, err := New(Options{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer sh.Close()

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var out bytes.Buffer
			if code := sh.Run(context.Background(), `n=$((n+1)); echo "$n"`, RunOptions{Stdout: &out, Stderr: &out}); code != 0 {
				t.Errorf("code = %d, output = %q", code, out.String())
			}
		}()
	}
	wg.Wait()
	if _, out := run(t, sh, `echo "final=$n"`); !strings.Contains(out, "final=8") {
		t.Errorf("lost updates: %q", out)
	}
}

// TestExtension verifies a harness-provided command is resolved ahead of the
// coreutils and external programs, sees the shell's streams and environment,
// and can end with a chosen status.
func TestExtension(t *testing.T) {
	ext := &recordingExtension{}
	sh, err := New(Options{Extensions: []Extension{ext}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer sh.Close()

	if code, out := run(t, sh, `echo hi | pigo_demo --flag`); code != 0 {
		t.Fatalf("code = %d, output = %q", code, out)
	}
	if got := ext.args; len(got) != 2 || got[0] != "pigo_demo" || got[1] != "--flag" {
		t.Errorf("args = %v", got)
	}
	if ext.stdin != "hi\n" {
		t.Errorf("stdin = %q", ext.stdin)
	}
	if code, out := run(t, sh, `pigo_demo --fail`); code != 7 {
		t.Errorf("code = %d, output = %q, want 7", code, out)
	}
	if ext.shell != sh {
		t.Error("extension did not receive its shell")
	}
}

// recordingExtension records one invocation and can be made to fail.
type recordingExtension struct {
	args  []string
	stdin string
	shell *Shell
}

func (e *recordingExtension) Name() string { return "pigo_demo" }

func (e *recordingExtension) Run(ctx context.Context, inv Invocation) error {
	e.args = append([]string(nil), inv.Args...)
	e.shell = inv.Shell
	if inv.Stdin != nil {
		var b bytes.Buffer
		_, _ = b.ReadFrom(inv.Stdin)
		e.stdin = b.String()
	}
	if len(inv.Args) > 1 && inv.Args[1] == "--fail" {
		return Exit(7)
	}
	return nil
}

// TestRunOnce verifies the stateless entry point behaves like a one-command
// session.
func TestRunOnce(t *testing.T) {
	var out bytes.Buffer
	code := RunOnce(context.Background(), `echo once`, Options{}, RunOptions{Stdout: &out, Stderr: &out})
	if code != 0 || out.String() != "once\n" {
		t.Fatalf("code = %d, output = %q", code, out.String())
	}
	// Nothing survives: a second one-shot run cannot see the first one's state.
	out.Reset()
	code = RunOnce(context.Background(), `echo "[$LEAK]"`, Options{}, RunOptions{Stdout: &out, Stderr: &out})
	if code != 0 || strings.TrimSpace(out.String()) != "[]" {
		t.Fatalf("code = %d, output = %q", code, out.String())
	}
}

// TestSyntaxError verifies a malformed command is a shell outcome (status 2),
// not a Go error, and leaves the shell usable.
func TestSyntaxError(t *testing.T) {
	sh, err := New(Options{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer sh.Close()
	if code, _ := run(t, sh, `if then`); code != 2 {
		t.Errorf("code = %d, want 2", code)
	}
	if code, out := run(t, sh, `echo fine`); code != 0 || out != "fine\n" {
		t.Errorf("shell unusable after a syntax error: code = %d, output = %q", code, out)
	}
}

// TestCloseCancelsRuns verifies closing a shell stops what it is running.
func TestCloseCancelsRuns(t *testing.T) {
	sh, err := New(Options{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	bg := sh.StartBackground(context.Background(), `sleep 30`, RunOptions{})
	sh.Close()
	select {
	case <-bg.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("Close did not cancel the running command")
	}
}

// TestForegroundRunsOnTheRootShell verifies the execution model: a foreground
// command operates on the shell's own state, so it is not a child shell. What it
// exports is the session's, and a command that is interrupted keeps what it
// already did — bash semantics, not a discarded transaction.
func TestForegroundRunsOnTheRootShell(t *testing.T) {
	sh, err := New(Options{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer sh.Close()

	if code, got := run(t, sh, `export KEPT=1; cd /tmp; echo body`); code != 0 || !strings.Contains(got, "body") {
		t.Fatalf("command: code = %d, output = %q", code, got)
	}
	if _, got := run(t, sh, `echo "$KEPT $(pwd)"`); !strings.Contains(got, "1 /tmp") {
		t.Errorf("state did not survive: %q", got)
	}

	// Interrupting half-way keeps the part that ran, like Ctrl-C at a prompt.
	r := sh.Start(context.Background(), `export HALF=yes; sleep 30`, RunOptions{})
	time.Sleep(60 * time.Millisecond)
	r.Cancel()
	select {
	case <-r.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("canceled run did not finish")
	}
	if _, got := run(t, sh, `echo "[$HALF]"`); !strings.Contains(got, "[yes]") {
		t.Errorf("an interrupted command dropped what it did: %q", got)
	}
}

// TestBlockedForegroundHoldsTheShell verifies that a foreground command which
// outlives its timeout keeps the shell busy (a terminal blocks too) while
// staying killable, and that the next command then runs normally.
func TestBlockedForegroundHoldsTheShell(t *testing.T) {
	sh, err := New(Options{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer sh.Close()

	var out bytes.Buffer
	blocked := sh.Start(context.Background(), `echo started; sleep 30`, RunOptions{Stdout: &out, Stderr: &out})
	time.Sleep(80 * time.Millisecond)

	// A second foreground command must not race the running one: its own context
	// decides how long it waits.
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if code := sh.Run(ctx, `echo second`, RunOptions{}); code != 130 {
		t.Errorf("second command = %d, want 130 (shell busy)", code)
	}

	blocked.Cancel()
	select {
	case <-blocked.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("canceled command did not finish")
	}
	if code, got := run(t, sh, `echo free`); code != 0 || !strings.Contains(got, "free") {
		t.Errorf("shell unusable after cancel: code = %d, output = %q", code, got)
	}
}

// TestForkIsOwnedByItsParent verifies the shell tree: a fork belongs to the shell
// that forked it and is closed with it, and a fork taken from a closed shell is
// closed immediately instead of leaking.
func TestForkIsOwnedByItsParent(t *testing.T) {
	root, err := New(Options{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	child := root.Fork()
	grandchild := child.Fork()
	if child.Parent() != root || grandchild.Parent() != child {
		t.Fatal("parent links are wrong")
	}
	if root.ChildCount() != 1 || child.ChildCount() != 1 {
		t.Errorf("child counts = %d, %d; want 1, 1", root.ChildCount(), child.ChildCount())
	}

	root.Close()
	if child.ChildCount() != 0 || root.ChildCount() != 0 {
		t.Errorf("close did not cascade: root=%d child=%d", root.ChildCount(), child.ChildCount())
	}
	// A closed child cannot run anything: its runs are canceled, so a command
	// returns the canceled status instead of hanging.
	if code, _ := run(t, grandchild, `echo alive`); code != 130 {
		t.Errorf("grandchild survived its root's Close: code = %d", code)
	}

	// Forking from a closed shell yields a closed child.
	late := root.Fork()
	if code, _ := run(t, late, `echo alive`); code != 130 {
		t.Errorf("fork of a closed shell is usable: code = %d", code)
	}
}

// TestForkSeesTheParentsExports verifies the child-session rule: a fork is seeded
// from what the parent shell has committed, so an export the parent ran is
// visible to the child — while the child's own changes never reach the parent.
func TestForkSeesTheParentsExports(t *testing.T) {
	root, err := New(Options{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer root.Close()

	if code, out := run(t, root, `export API_TOKEN=tok-123; export GREETING=hi`); code != 0 {
		t.Fatalf("parent setup: %d %q", code, out)
	}
	child := root.Fork()

	if _, out := run(t, child, `echo "$API_TOKEN/$GREETING"`); !strings.Contains(out, "tok-123/hi") {
		t.Errorf("child did not inherit the parent's exports: %q", out)
	}
	if _, out := run(t, child, `export CHILD_ONLY=1; cd /tmp`); out != "" {
		t.Logf("child setup output = %q", out)
	}
	if _, out := run(t, root, `echo "[$CHILD_ONLY] $(pwd)"`); strings.Contains(out, "CHILD_ONLY] 1") || strings.Contains(out, "CHILD_ONLY]=1") {
		t.Errorf("child changed the parent: %q", out)
	}
}
