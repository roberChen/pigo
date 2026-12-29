// This file implements the logging lifecycle test matrix: the discard default,
// Configure/Close, per-process directory naming and permissions, level
// filtering, PIGO_LOG_LEVEL, root validation, context logger propagation and the
// ConfigureForTest restore contract. It also holds the helpers the other test
// files in this package share.
package logging

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/processlock"
)

// readLines returns every JSONL line in dir's part files, oldest part first.
func readLines(t *testing.T, dir string) []string {
	t.Helper()
	parts := listParts(t, dir)
	var lines []string
	for _, n := range parts {
		data, err := os.ReadFile(filepath.Join(dir, PartFileName(n)))
		if err != nil {
			t.Fatalf("read part %d: %v", n, err)
		}
		text := strings.TrimSuffix(string(data), "\n")
		if text == "" {
			continue
		}
		lines = append(lines, strings.Split(text, "\n")...)
	}
	return lines
}

// listParts returns the part numbers in dir, ascending.
func listParts(t *testing.T, dir string) []int {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir %s: %v", dir, err)
	}
	var parts []int
	for _, e := range entries {
		if n, ok := parsePartNumber(e.Name()); ok {
			parts = append(parts, n)
		}
	}
	sort.Ints(parts)
	return parts
}

// decodeLine parses one JSONL record.
func decodeLine(t *testing.T, line string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(line), &m); err != nil {
		t.Fatalf("invalid JSON record: %v\n%s", err, line)
	}
	return m
}

// readRecords decodes every record in dir.
func readRecords(t *testing.T, dir string) []map[string]any {
	t.Helper()
	lines := readLines(t, dir)
	out := make([]map[string]any, len(lines))
	for i, line := range lines {
		out[i] = decodeLine(t, line)
	}
	return out
}

func wantString(t *testing.T, m map[string]any, key, want string) {
	t.Helper()
	got, ok := m[key].(string)
	if !ok {
		t.Fatalf("field %q is %T, want string (%v)", key, m[key], m)
	}
	if got != want {
		t.Fatalf("field %q = %q, want %q", key, got, want)
	}
}

func wantNumber(t *testing.T, m map[string]any, key string, want float64) {
	t.Helper()
	got, ok := m[key].(float64)
	if !ok {
		t.Fatalf("field %q is %T, want number (%v)", key, m[key], m)
	}
	if got != want {
		t.Fatalf("field %q = %v, want %v", key, got, want)
	}
}

func TestUnconfiguredIsDiscard(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PIGO_HOME", home)

	if got := RootDir(); got != "" {
		t.Fatalf("RootDir before Configure = %q, want empty", got)
	}
	if got := ProcessDir(); got != "" {
		t.Fatalf("ProcessDir before Configure = %q, want empty", got)
	}
	logger := Logger("subagent")
	if logger == nil {
		t.Fatal("Logger returned nil before Configure")
	}
	logger.Debug("dropped")
	logger.Info("dropped", "session_id", "s-1")
	logger.Error("dropped", "error", errors.New("boom"))
	if L() == nil {
		t.Fatal("L returned nil before Configure")
	}
	L().Warn("dropped")

	// The context logger with nothing installed is discard, never nil.
	if ctxLogger := FromContext(context.Background()); ctxLogger == nil {
		t.Fatal("FromContext returned nil")
	} else {
		ctxLogger.Info("dropped")
	}
	if FromContext(nil) == nil {
		t.Fatal("FromContext(nil) returned nil")
	}

	// Nothing created anywhere under PIGO_HOME: the default log root is only
	// touched by an explicit Configure.
	entries, err := os.ReadDir(home)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("unconfigured logging created %v", entries)
	}

	if err := Close(); err != nil {
		t.Fatalf("Close before Configure: %v", err)
	}
}

func TestDefaultDirHonoursPigoHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PIGO_HOME", home)
	if got, want := DefaultDir(), filepath.Join(home, "logs"); got != want {
		t.Fatalf("DefaultDir = %q, want %q", got, want)
	}
}

func TestConfigureWritesJSONLRecords(t *testing.T) {
	dir := t.TempDir()
	if err := ConfigureForTest(t, Options{
		Dir:       dir,
		Level:     slog.LevelDebug,
		Component: "pigo",
	}); err != nil {
		t.Fatalf("ConfigureForTest: %v", err)
	}
	if got := RootDir(); got != dir {
		t.Fatalf("RootDir = %q, want %q", got, dir)
	}
	pdir := ProcessDir()
	if pdir == "" {
		t.Fatal("ProcessDir is empty after Configure")
	}
	if parent := filepath.Dir(pdir); parent != dir {
		t.Fatalf("process dir %q is not under %q", pdir, dir)
	}
	base := filepath.Base(pdir)
	wantPrefix := fmt.Sprintf("p-%d-", os.Getpid())
	if !strings.HasPrefix(base, wantPrefix) || !strings.HasSuffix(base, "-r0") {
		t.Fatalf("process dir name %q, want %s<nanos>-r0", base, wantPrefix)
	}

	logger := Logger("subagent")
	logger.Debug("run started",
		"session_id", "s-1",
		"duration_ms", 42,
		"retryable", true,
		"ratio", 0.5,
	)
	logger.WithGroup("req").With("tool_call_id", "call_1").Warn("slow attempt", "attempt", 2)
	// An empty component falls back to Options.Component.
	Logger("").Info("root component")

	if err := Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if RootDir() != "" || ProcessDir() != "" {
		t.Fatal("Close did not return to the unconfigured state")
	}

	lines := readLines(t, pdir)
	if len(lines) != 3 {
		t.Fatalf("got %d records, want 3:\n%s", len(lines), strings.Join(lines, "\n"))
	}
	for _, line := range lines {
		if len(line) > MaxRecordBytes {
			t.Fatalf("record is %d bytes, over the %d cap", len(line), MaxRecordBytes)
		}
	}

	first := decodeLine(t, lines[0])
	wantString(t, first, "msg", "run started")
	wantString(t, first, "level", "debug")
	wantString(t, first, "component", "subagent")
	wantString(t, first, "session_id", "s-1")
	wantNumber(t, first, "duration_ms", 42)
	wantNumber(t, first, "ratio", 0.5)
	wantNumber(t, first, "pid", float64(os.Getpid()))
	wantNumber(t, first, "seq", 1)
	if b, ok := first["retryable"].(bool); !ok || !b {
		t.Fatalf("retryable = %v, want true", first["retryable"])
	}
	if ts, ok := first["time"].(string); !ok {
		t.Fatalf("time is %T, want string", first["time"])
	} else if _, err := time.Parse(time.RFC3339Nano, ts); err != nil {
		t.Fatalf("time %q is not RFC3339Nano: %v", ts, err)
	}

	second := decodeLine(t, lines[1])
	wantString(t, second, "msg", "slow attempt")
	wantString(t, second, "level", "warn")
	wantNumber(t, second, "seq", 2)
	req := subField(t, second, "req")
	wantString(t, req, "tool_call_id", "call_1")
	wantNumber(t, req, "attempt", 2)

	third := decodeLine(t, lines[2])
	wantString(t, third, "component", "pigo")
	wantNumber(t, third, "seq", 3)
}

func TestDefaultDirUsedWhenOptionsDirEmpty(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PIGO_HOME", home)
	if err := ConfigureForTest(t, Options{}); err != nil {
		t.Fatalf("ConfigureForTest: %v", err)
	}
	wantRoot := filepath.Join(home, "logs")
	if got := RootDir(); got != wantRoot {
		t.Fatalf("RootDir = %q, want %q", got, wantRoot)
	}
	if got := filepath.Dir(ProcessDir()); got != wantRoot {
		t.Fatalf("ProcessDir not under default root: %q", got)
	}
}

func TestConfigureCreatesNestedRoot(t *testing.T) {
	root := filepath.Join(t.TempDir(), "deep", "nested", "logs")
	if err := ConfigureForTest(t, Options{Dir: root}); err != nil {
		t.Fatalf("ConfigureForTest: %v", err)
	}
	info, err := os.Stat(root)
	if err != nil {
		t.Fatalf("Stat root: %v", err)
	}
	if !info.IsDir() {
		t.Fatal("root is not a directory")
	}
	if runtime.GOOS != "windows" {
		if perm := info.Mode().Perm(); perm != 0o700 {
			t.Fatalf("root mode = %o, want 700", perm)
		}
	}
}

func TestConfigurePermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits do not apply on Windows")
	}
	dir := t.TempDir()
	if err := ConfigureForTest(t, Options{Dir: dir}); err != nil {
		t.Fatalf("ConfigureForTest: %v", err)
	}
	pdir := ProcessDir()
	Logger("perm").Info("hello", "k", "v")
	if err := Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	if info, err := os.Stat(pdir); err != nil {
		t.Fatalf("Stat process dir: %v", err)
	} else if perm := info.Mode().Perm(); perm != 0o700 {
		t.Fatalf("process dir mode = %o, want 700", perm)
	}
	for _, name := range []string{PartFileName(1), processlock.LockFileName, processlock.MetaFileName} {
		info, err := os.Stat(filepath.Join(pdir, name))
		if err != nil {
			t.Fatalf("Stat %s: %v", name, err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("%s mode = %o, want 600", name, perm)
		}
	}
}

func TestLevelFiltering(t *testing.T) {
	dir := t.TempDir()
	if err := ConfigureForTest(t, Options{Dir: dir, Level: slog.LevelWarn}); err != nil {
		t.Fatalf("ConfigureForTest: %v", err)
	}
	pdir := ProcessDir()
	logger := Logger("levels")
	if logger.Enabled(context.Background(), slog.LevelInfo) {
		t.Fatal("info enabled at warn level")
	}
	if !logger.Enabled(context.Background(), slog.LevelError) {
		t.Fatal("error disabled at warn level")
	}
	logger.Debug("d")
	logger.Info("i")
	logger.Warn("w")
	logger.Error("e")
	if err := Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	records := readRecords(t, pdir)
	if len(records) != 2 {
		t.Fatalf("got %d records, want 2", len(records))
	}
	wantString(t, records[0], "msg", "w")
	wantString(t, records[1], "msg", "e")
	wantString(t, records[0], "level", "warn")
	wantString(t, records[1], "level", "error")
	// seq is dense over written records only.
	wantNumber(t, records[0], "seq", 1)
	wantNumber(t, records[1], "seq", 2)
}

func TestPigoLogLevelEnvDefault(t *testing.T) {
	t.Setenv(LogLevelEnv, "debug")
	dir := t.TempDir()
	if err := ConfigureForTest(t, Options{Dir: dir}); err != nil {
		t.Fatalf("ConfigureForTest: %v", err)
	}
	pdir := ProcessDir()
	Logger("env").Debug("visible")
	if err := Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	records := readRecords(t, pdir)
	if len(records) != 1 || records[0]["msg"] != "visible" {
		t.Fatalf("debug record not written from %s: %v", LogLevelEnv, records)
	}
}

func TestLevelFromString(t *testing.T) {
	cases := []struct {
		in   string
		want slog.Level
		ok   bool
	}{
		{"", slog.LevelInfo, true},
		{"debug", slog.LevelDebug, true},
		{"DEBUG", slog.LevelDebug, true},
		{" info ", slog.LevelInfo, true},
		{"warn", slog.LevelWarn, true},
		{"warning", slog.LevelWarn, true},
		{"error", slog.LevelError, true},
		{"trace", slog.LevelInfo, false},
		{"42", slog.LevelInfo, false},
	}
	for _, tc := range cases {
		got, ok := LevelFromString(tc.in)
		if got != tc.want || ok != tc.ok {
			t.Errorf("LevelFromString(%q) = (%v, %v), want (%v, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

func TestConfigureForTestRestoresPrevious(t *testing.T) {
	outer := t.TempDir()
	if err := ConfigureForTest(t, Options{Dir: outer, Component: "outer"}); err != nil {
		t.Fatalf("ConfigureForTest outer: %v", err)
	}
	outerDir := ProcessDir()

	inner := t.TempDir()
	func() {
		sub := &fakeT{}
		if err := ConfigureForTest(sub, Options{Dir: inner, Component: "inner"}); err != nil {
			t.Fatalf("ConfigureForTest inner: %v", err)
		}
		if got := RootDir(); got != inner {
			t.Fatalf("inner RootDir = %q, want %q", got, inner)
		}
		Logger("").Info("inner record")
		sub.runCleanup()
	}()

	if got := RootDir(); got != outer {
		t.Fatalf("root not restored: %q, want %q", got, outer)
	}
	if got := ProcessDir(); got != outerDir {
		t.Fatalf("process dir not restored: %q, want %q", got, outerDir)
	}
	Logger("").Info("outer record")
	if err := Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if RootDir() != "" {
		t.Fatal("still configured after Close")
	}

	innerFile := filepath.Join(inner, filepath.Base(mustProcessDir(t, inner)), PartFileName(1))
	if _, err := os.Stat(innerFile); err != nil {
		t.Fatalf("inner record file missing: %v", err)
	}
	outerRecords := readRecords(t, outerDir)
	if len(outerRecords) != 1 || outerRecords[0]["msg"] != "outer record" {
		t.Fatalf("outer records = %v", outerRecords)
	}
	wantString(t, outerRecords[0], "component", "outer")
}

// fakeT is a minimal TestCleanup so the restore contract can be exercised
// without ending a real test.
type fakeT struct{ cleanups []func() }

func (f *fakeT) Cleanup(fn func()) { f.cleanups = append(f.cleanups, fn) }

func (f *fakeT) runCleanup() {
	for i := len(f.cleanups) - 1; i >= 0; i-- {
		f.cleanups[i]()
	}
}

// mustProcessDir finds the single p-* directory under root.
func mustProcessDir(t *testing.T, root string) string {
	t.Helper()
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatalf("ReadDir %s: %v", root, err)
	}
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), "p-") {
			return e.Name()
		}
	}
	t.Fatalf("no process dir under %s", root)
	return ""
}

func TestConfigureForTestRequiresHandle(t *testing.T) {
	if err := ConfigureForTest(nil, Options{Dir: t.TempDir()}); err == nil {
		t.Fatal("ConfigureForTest accepted a nil handle")
	}
}

func TestConfigureRejectsUnsafeRoots(t *testing.T) {
	t.Run("regular file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "not-a-dir")
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		if err := ConfigureForTest(t, Options{Dir: path}); err == nil {
			t.Fatal("Configure accepted a regular file as the log root")
		}
		if RootDir() != "" {
			t.Fatal("failed Configure changed the configured state")
		}
	})
	t.Run("symlink", func(t *testing.T) {
		real := t.TempDir()
		link := filepath.Join(t.TempDir(), "logs-link")
		if err := os.Symlink(real, link); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		if err := ConfigureForTest(t, Options{Dir: link}); err == nil {
			t.Fatal("Configure accepted a symlinked log root")
		}
		entries, err := os.ReadDir(real)
		if err != nil {
			t.Fatalf("ReadDir: %v", err)
		}
		if len(entries) != 0 {
			t.Fatalf("failed Configure created %v in the link target", entries)
		}
	})
	t.Run("no home", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("HOME is not how Windows resolves the user home")
		}
		t.Setenv("PIGO_HOME", "")
		t.Setenv("HOME", "")
		if err := ConfigureForTest(t, Options{}); err == nil {
			t.Fatal("Configure succeeded without any log directory")
		}
	})
}

func TestConfigureKeepsPreviousStateOnError(t *testing.T) {
	good := t.TempDir()
	if err := ConfigureForTest(t, Options{Dir: good}); err != nil {
		t.Fatalf("ConfigureForTest: %v", err)
	}
	before := ProcessDir()
	bad := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(bad, []byte("x"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if err := Configure(Options{Dir: bad}); err == nil {
		t.Fatal("Configure accepted a file as root")
	}
	if got := ProcessDir(); got != before {
		t.Fatalf("failed Configure replaced the live process dir: %q != %q", got, before)
	}
	Logger("keep").Info("still writing")
	if err := Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if records := readRecords(t, before); len(records) != 1 {
		t.Fatalf("expected the original writer to still work, got %v", records)
	}
}

func TestContextLoggerPropagation(t *testing.T) {
	dir := t.TempDir()
	if err := ConfigureForTest(t, Options{Dir: dir}); err != nil {
		t.Fatalf("ConfigureForTest: %v", err)
	}
	pdir := ProcessDir()

	base, err := os.MkdirTemp(t.TempDir(), "ctx")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	// A second, independent destination injected through the context.
	ctxWriter := newWriter(base, DefaultMaxBytes, DefaultMaxFiles)
	defer ctxWriter.Close()
	ctxLogger := slog.New(newJSONLHandler(ctxWriter, slog.LevelInfo, "injected"))

	ctx := WithLogger(context.Background(), ctxLogger)
	if got := FromContext(ctx); got != ctxLogger {
		t.Fatal("FromContext did not return the injected logger")
	}
	// Derived contexts keep it, and a later injection shadows the earlier one.
	child := context.WithValue(ctx, struct{ tag string }{"x"}, 1)
	if got := FromContext(child); got != ctxLogger {
		t.Fatal("derived context lost the logger")
	}
	shadowLogger := slog.New(newJSONLHandler(ctxWriter, slog.LevelInfo, "shadow"))
	shadow := WithLogger(ctx, shadowLogger)
	if got := FromContext(shadow); got != shadowLogger {
		t.Fatal("inner WithLogger did not shadow the outer one")
	}
	if got := FromContext(ctx); got != ctxLogger {
		t.Fatal("shadowing mutated the parent context")
	}

	// A nil logger becomes discard, not a panic.
	nilCtx := WithLogger(context.Background(), nil)
	if got := FromContext(nilCtx); got == nil {
		t.Fatal("WithLogger(nil) stored a nil logger")
	} else {
		got.Info("dropped")
	}

	// Resolve prefers the context logger and falls back to the process logger.
	if got := Resolve(ctx); got != ctxLogger {
		t.Fatal("Resolve ignored the context logger")
	}
	pm := logRecordCount(t, pdir)
	Resolve(context.Background()).Info("process logger record")
	Logger("pkg").Info("second process logger record")
	if err := Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := logRecordCount(t, pdir); got != pm+2 {
		t.Fatalf("Resolve fallback wrote %d records, want %d", got, pm+2)
	}

	// The injected logger wrote to its own destination, not the process one.
	lines := readLines(t, base)
	if len(lines) != 0 {
		t.Fatalf("injected logger unexpectedly wrote: %v", lines)
	}
	ctxLogger.Info("injected record")
	if lines := readLines(t, base); len(lines) != 1 {
		t.Fatalf("injected logger wrote %d records, want 1", len(lines))
	}
}

// logRecordCount counts valid JSONL lines in dir's part files.
func logRecordCount(t *testing.T, dir string) int {
	t.Helper()
	count := 0
	for _, line := range readLines(t, dir) {
		_ = decodeLine(t, line)
		count++
	}
	return count
}

func TestSeqIsDenseAcrossComponents(t *testing.T) {
	dir := t.TempDir()
	if err := ConfigureForTest(t, Options{Dir: dir}); err != nil {
		t.Fatalf("ConfigureForTest: %v", err)
	}
	pdir := ProcessDir()
	Logger("a").Info("one")
	Logger("b").Info("two")
	Logger("a").Info("three")
	if err := Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	records := readRecords(t, pdir)
	if len(records) != 3 {
		t.Fatalf("got %d records, want 3", len(records))
	}
	for i, r := range records {
		wantNumber(t, r, "seq", float64(i+1))
	}
	if records[1]["component"] != "b" {
		t.Fatalf("component = %v, want b", records[1]["component"])
	}
}

func TestProcessDirNameFormat(t *testing.T) {
	start := time.Unix(0, 1700000000123456789)
	if got, want := processDirName(4242, start, 0), "p-4242-1700000000123456789-r0"; got != want {
		t.Fatalf("processDirName = %q, want %q", got, want)
	}
	if got, want := processDirName(7, start, 12), "p-7-1700000000123456789-r12"; got != want {
		t.Fatalf("processDirName = %q, want %q", got, want)
	}
}

func TestPartFileNameParsing(t *testing.T) {
	for _, n := range []int{1, 2, 10, 999} {
		name := PartFileName(n)
		if name != "part-"+strconv.Itoa(n)+".jsonl" {
			t.Fatalf("PartFileName(%d) = %q", n, name)
		}
		got, ok := parsePartNumber(name)
		if !ok || got != n {
			t.Fatalf("parsePartNumber(%q) = (%d, %v), want (%d, true)", name, got, ok, n)
		}
	}
	for _, bad := range []string{"part-.jsonl", "part-x.jsonl", "part-0.jsonl", "part--1.jsonl", "other.jsonl", "part-1.jsonl.bak", "owner.lock"} {
		if n, ok := parsePartNumber(bad); ok {
			t.Fatalf("parsePartNumber(%q) = (%d, true), want rejected", bad, n)
		}
	}
}
