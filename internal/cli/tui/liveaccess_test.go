package tui

// This file is the field-access gate: the TUI must never reach for the session
// or the live runtime state, because neither is a field it can see any more.
// Both moved behind the host in the tui/host split, and the whole point of the
// split is that the front-end reads projections (Snapshot, Commands, Skills,
// SessionView) instead of walking the objects the host owns.
//
// The gate is a go/types scan, not a grep, because the word "session" is also a
// package name: a naive `sel.Sel.Name == "session"` (or an ast.Inspect over every
// identifier) must not be allowed to misfire on a qualified reference like
// session.SessionHeader. Only a resolved *field* selection counts, which is what
// types.Info.Selections can tell apart: a package qualifier is not recorded
// there at all, and a method call is recorded as types.MethodVal.

import (
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// tuiFieldHits type-checks the tui package's non-test sources (plus any extra
// in-memory files, which is how the controls below prove the scan works) and
// returns every resolved field selection whose name is in names, formatted as
// "file:line: name".
//
// It fails the test when the package does not type-check: an unresolved type
// would silently hide the very selection the gate looks for, so a green gate has
// to mean the scan was complete.
func tuiFieldHits(t *testing.T, names []string, extra map[string]string) (hits []string, files int) {
	t.Helper()
	want := make(map[string]bool, len(names))
	for _, n := range names {
		want[n] = true
	}

	lookup := exportDataLookup(t)
	fset := token.NewFileSet()
	var parsed []*ast.File
	sources := map[string]string{}

	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read package dir: %v", err)
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		sources[name] = string(src)
	}
	for name, src := range extra {
		sources[name] = src
	}
	fileNames := make([]string, 0, len(sources))
	for name := range sources {
		fileNames = append(fileNames, name)
	}
	sort.Strings(fileNames)
	for _, name := range fileNames {
		f, err := parser.ParseFile(fset, name, sources[name], 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		parsed = append(parsed, f)
	}
	if len(parsed) == 0 {
		t.Fatal("no source files scanned: the gate would be vacuous")
	}

	info := &types.Info{Selections: make(map[*ast.SelectorExpr]*types.Selection)}
	var typeErrs []string
	conf := types.Config{
		Importer: importer.ForCompiler(fset, "gc", lookup),
		Error: func(err error) {
			typeErrs = append(typeErrs, err.Error())
		},
	}
	if _, err := conf.Check("github.com/roberChen/pigo/internal/cli/tui", fset, parsed, info); err != nil && len(typeErrs) == 0 {
		typeErrs = append(typeErrs, err.Error())
	}
	if len(typeErrs) > 0 {
		limit := min(len(typeErrs), 5)
		t.Fatalf("the package did not type-check (%d errors, first %d shown); the gate cannot be trusted:\n%s",
			len(typeErrs), limit, strings.Join(typeErrs[:limit], "\n"))
	}

	for sel, selection := range info.Selections {
		// Only a field counts. A qualified identifier (session.SessionHeader) has
		// no selection at all, and a method (x.session()) is MethodVal.
		if selection.Kind() != types.FieldVal || !want[sel.Sel.Name] {
			continue
		}
		pos := fset.Position(sel.Sel.Pos())
		hits = append(hits, fmt.Sprintf("%s:%d: %s", filepath.Base(pos.Filename), pos.Line, sel.Sel.Name))
	}
	sort.Strings(hits)
	return hits, len(parsed)
}

// exportDataLookup resolves each imported package to the export data the go
// command already built, so the type-checker sees the real dependency types
// without re-checking them from source. A package with no export data (the go
// tool unavailable, a cold cache that cannot be built) fails the test rather
// than degrading: a partially resolved package would make the gate lie.
func exportDataLookup(t *testing.T) func(path string) (io.ReadCloser, error) {
	t.Helper()
	out, err := exec.Command("go", "list", "-export", "-deps", "-f", "{{.ImportPath}}\t{{.Export}}", "./").Output()
	if err != nil {
		msg := ""
		if ee, ok := err.(*exec.ExitError); ok {
			msg = string(ee.Stderr)
		}
		t.Fatalf("go list -export: %v\n%s", err, msg)
	}
	exports := make(map[string]string)
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		path, file, ok := strings.Cut(line, "\t")
		if ok && file != "" {
			exports[path] = file
		}
	}
	return func(path string) (io.ReadCloser, error) {
		file, ok := exports[path]
		if !ok {
			return nil, fmt.Errorf("no export data for %q", path)
		}
		return os.Open(file)
	}
}

// TestNoSessionFieldAccess is the gate for the session aggregate: after the host
// split the TUI has no session field to read (P3 removed it), and reaching for
// one again would be reaching around the host's projections. Zero hits is the
// contract.
func TestNoSessionFieldAccess(t *testing.T) {
	hits, files := tuiFieldHits(t, []string{"session"}, nil)
	if files == 0 {
		t.Fatal("scanned no files")
	}
	if len(hits) > 0 {
		t.Errorf("the TUI reads a session field again, which the host split removed:\n  %s",
			strings.Join(hits, "\n  "))
	}
}

// TestNoLiveFieldAccess is the same gate for the live runtime state (the
// *cli.LiveConfig the front-end used to hold). P3 3a0 established it; it is
// re-checked here so a later round cannot reintroduce the field quietly.
func TestNoLiveFieldAccess(t *testing.T) {
	hits, files := tuiFieldHits(t, []string{"live"}, nil)
	if files == 0 {
		t.Fatal("scanned no files")
	}
	if len(hits) > 0 {
		t.Errorf("the TUI reads a live runtime field again, which the host split removed:\n  %s",
			strings.Join(hits, "\n  "))
	}
}

// TestFieldAccessGateDetectsAField is the positive control: a struct with both
// fields, read through a selector, must be reported. Without it the two gates
// above would also pass on a scanner that never finds anything.
func TestFieldAccessGateDetectsAField(t *testing.T) {
	probe := `package tui

type gateProbe struct {
	session int
	live    string
}

func gateProbeRead(p *gateProbe) (int, string) { return p.session, p.live }
`
	hits, files := tuiFieldHits(t, []string{"session", "live"}, map[string]string{"zz_gate_probe.go": probe})
	if files == 0 {
		t.Fatal("scanned no files")
	}
	joined := strings.Join(hits, "\n")
	for _, want := range []string{"zz_gate_probe.go:8: session", "zz_gate_probe.go:8: live"} {
		if !strings.Contains(joined, want) {
			t.Errorf("the gate missed %q; hits:\n  %s", want, joined)
		}
	}
}

// TestFieldAccessGateIgnoresNonFieldSelectors is the negative control: the two
// constructs a name-based test would misfire on must not be reported. A method
// named `session` would trip a naive `sel.Sel.Name == "session"` (it is a
// MethodVal, not a field); a qualified reference through a package named
// `session` would trip a walk over every identifier — and it also proves the
// import resolves, so the scan stays complete with such a package in scope.
func TestFieldAccessGateIgnoresNonFieldSelectors(t *testing.T) {
	probe := `package tui

import "github.com/roberChen/pigo/internal/session"

// gateQualifiedReference uses the session package: its selector's Sel.Name is
// SessionHeader, and the qualifier itself is not a selection at all.
func gateQualifiedReference(h session.SessionHeader) string { return h.ID }

type gateMethodProbe struct{}

func (gateMethodProbe) session() {}

func gateMethodCall() { gateMethodProbe{}.session() }
`
	hits, _ := tuiFieldHits(t, []string{"session", "live"}, map[string]string{"zz_gate_neg.go": probe})
	if len(hits) > 0 {
		t.Errorf("the gate reported a non-field selector as a field access:\n  %s", strings.Join(hits, "\n  "))
	}
}
