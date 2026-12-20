// This file implements the hostwire dependency guard (spec-host-standard-
// interface §3.5, TC-PROTO-012): hostwire may only import hostapi, agentcore,
// trustdecision and the standard library.
package hostwire

import (
	"context"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"sort"
	"strings"
	"testing"
	"time"
)

// allowedHostwireImport reports whether path is permitted in hostwire's
// production closure.
func allowedHostwireImport(path string) bool {
	switch path {
	case "github.com/roberChen/pigo/internal/hostapi",
		"github.com/roberChen/pigo/internal/agentcore",
		"github.com/roberChen/pigo/internal/trustdecision",
		"github.com/roberChen/pigo/internal/hostwire":
		return true
	}
	// Standard library: the first path segment has no dot.
	first := path
	if i := strings.Index(path, "/"); i >= 0 {
		first = path[:i]
	}
	return !strings.Contains(first, ".")
}

// hostwireProductionImports returns the direct production imports of this
// package, read from the non-test source files (not TestImports).
func hostwireProductionImports(t *testing.T) []string {
	t.Helper()
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", func(fi os.FileInfo) bool {
		return !strings.HasSuffix(fi.Name(), "_test.go")
	}, parser.ImportsOnly)
	if err != nil {
		t.Fatalf("parse hostwire: %v", err)
	}
	seen := map[string]bool{}
	for _, pkg := range pkgs {
		if strings.HasSuffix(pkg.Name, "_test") {
			continue
		}
		for _, file := range pkg.Files {
			for _, imp := range file.Imports {
				seen[strings.Trim(imp.Path.Value, `"`)] = true
			}
		}
	}
	out := make([]string, 0, len(seen))
	for path := range seen {
		out = append(out, path)
	}
	sort.Strings(out)
	return out
}

// TestHostwireDependencyClosure runs `go list -deps` on hostwire and asserts
// every non-stdlib dependency is on the §3.5 allow-list.
func TestHostwireDependencyClosure(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "list", "-deps",
		"-f", `{{if not .Standard}}{{.ImportPath}}{{end}}`,
		"github.com/roberChen/pigo/internal/hostwire")
	cmd.Env = os.Environ()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go list -deps hostwire: %v\n%s", err, out)
	}
	var deps []string
	for _, line := range strings.Split(string(out), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			deps = append(deps, line)
			if !allowedHostwireImport(line) {
				t.Errorf("hostwire dependency closure contains %s, which is not allowed", line)
			}
		}
	}
	if len(deps) == 0 {
		t.Fatal("go list -deps hostwire reported no dependencies; the guard is not running")
	}
	// Every allowed internal dependency must actually be present, proving the
	// allow-list describes the real closure.
	for _, want := range []string{
		"github.com/roberChen/pigo/internal/hostapi",
		"github.com/roberChen/pigo/internal/agentcore",
		"github.com/roberChen/pigo/internal/trustdecision",
	} {
		found := false
		for _, dep := range deps {
			if dep == want {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("expected dependency %s missing from hostwire closure", want)
		}
	}
}

// TestHostwireDependencySelfCheck proves the predicate rejects the packages
// §3.5 forbids, so a broken allow-list cannot silently pass the closure test.
func TestHostwireDependencySelfCheck(t *testing.T) {
	forbidden := []string{
		"github.com/roberChen/pigo/internal/trust",
		"github.com/roberChen/pigo/internal/provider",
		"github.com/roberChen/pigo/internal/runtime",
		"github.com/roberChen/pigo/internal/agenthost",
		"github.com/roberChen/pigo/internal/hostmanager",
		"github.com/roberChen/pigo/internal/hostserver",
		"github.com/roberChen/pigo/internal/hosthttp",
		"github.com/roberChen/pigo/internal/hostclient",
		"github.com/roberChen/pigo/internal/cli/run",
		"github.com/roberChen/pigo/internal/agenttool",
		"charm.land/bubbletea/v2",
	}
	for _, path := range forbidden {
		if allowedHostwireImport(path) {
			t.Errorf("allowedHostwireImport(%q) = true, want false", path)
		}
	}
	for _, path := range []string{
		"encoding/json",
		"fmt",
		"github.com/roberChen/pigo/internal/hostapi",
		"github.com/roberChen/pigo/internal/agentcore",
		"github.com/roberChen/pigo/internal/trustdecision",
	} {
		if !allowedHostwireImport(path) {
			t.Errorf("allowedHostwireImport(%q) = false, want true", path)
		}
	}
}
