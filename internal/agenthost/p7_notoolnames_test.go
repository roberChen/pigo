package agenthost

// TestP7_NoToolNames is the mechanical half of D19 (spec-tui-host-split §9): the
// host must not branch on a tool's name. It knows the {Kind, Text, Data} shape
// and nothing else.
//
// A grep would be worthless here: a raw string, a constant defined elsewhere in
// the package, or a concatenation all hide a tool name from a text search. So
// the guard parses every production file of this package with go/ast and checks
// two things:
//
//	① structural (primary): no `x.Name == "..."` / `x.ToolName == "..."` /
//	  `switch call.Name { case "..." }`. This is the substance of D19 — "the
//	  host does not look at tool names" — rather than "the host may not contain
//	  these words".
//	② a narrow literal denylist (secondary): names that can only be tool names,
//	  never a slash command, in a string literal or in an untyped string
//	  constant. "mcp" and "terminal" are deliberately absent: /mcp is a command
//	  the dispatch table must name, and "terminal" is the example view Kind.
//
// The scope is internal/agenthost only: internal/agentcore's selfDescribingTools
// is a legitimate cross-tool policy list, not a behaviour branch, and including
// it would fail on day one.
//
// Comments are never scanned (ast.BasicLit does not carry them) and the match is
// an exact name, never a substring. Named-type enumerations such as
// `OpMCP Operation = "mcp"` are exempt — a value of its own named type cannot be
// compared against a tool name by ① either.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// toolNameDenylist is the narrow set of identifiers that can only name a tool.
// "mcp" (a slash command the dispatch table must carry) and "terminal" (the
// example Kind in §4.9) are not here on purpose: both would be false positives,
// and ① already catches an actual `call.Name == "mcp"` branch.
var toolNameDenylist = map[string]bool{
	"bash":          true,
	"bash_output":   true,
	"kill_bash":     true,
	"bash_jobs":     true,
	"read":          true,
	"view_image":    true,
	"write":         true,
	"edit":          true,
	"multiedit":     true,
	"grep":          true,
	"find":          true,
	"webfetch":      true,
	"websearch":     true,
	"todo":          true,
	"task":          true,
	"task_output":   true,
	"memory_search": true,
}

// nameSelectors are the selector names ① forbids comparing against a string: a
// tool call's own Name, or the ToolName field of an event carrying one.
var nameSelectors = map[string]bool{"Name": true, "ToolName": true}

// stringConsts collects the package's untyped (or plain `string`) string
// constants so an indirection like `const killName = "bash"` is caught where the
// ident is used, and strings that fold together ("ba" + "sh") are caught where
// they are written. Names declared with their own named type (an enumeration
// such as `OpMCP Operation = "mcp"`) are exempt: they cannot be compared with a
// tool name by ① either.
func stringConsts(files []*ast.File) (map[string]string, map[token.Pos]bool) {
	consts := map[string]string{}
	exempt := map[token.Pos]bool{}

	// Two passes so a constant defined in terms of another (`const b = a`) still
	// resolves; string constants rarely chain deeper than that.
	for pass := 0; pass < 3; pass++ {
		for _, f := range files {
			for _, decl := range f.Decls {
				gen, ok := decl.(*ast.GenDecl)
				if !ok || gen.Tok != token.CONST {
					continue
				}
				for _, spec := range gen.Specs {
					vs, ok := spec.(*ast.ValueSpec)
					if !ok {
						continue
					}
					if isNamedEnumType(vs.Type) {
						// Exempt: remember every position inside its values so the
						// literal scan below skips them too.
						for _, v := range vs.Values {
							exemptNodes(v, exempt)
						}
						continue
					}
					for i, name := range vs.Names {
						if i >= len(vs.Values) {
							continue
						}
						if s, ok := foldString(vs.Values[i], consts); ok {
							consts[name.Name] = s
						}
					}
				}
			}
		}
	}
	return consts, exempt
}

// isNamedEnumType reports whether a const's explicit type makes it an
// enumeration rather than a plain string. No type at all, or the `string`
// builtin, is not exempt — those are scanned like any other literal.
func isNamedEnumType(t ast.Expr) bool {
	if t == nil {
		return false
	}
	switch v := t.(type) {
	case *ast.Ident:
		return v.Name != "string"
	case *ast.SelectorExpr:
		return v.Sel.Name != "string"
	default:
		return false
	}
}

// exemptNodes marks every position inside e, so the literal scan skips a named
// enumeration's values.
func exemptNodes(e ast.Expr, exempt map[token.Pos]bool) {
	ast.Inspect(e, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok {
			exempt[id.Pos()] = true
		}
		if lit, ok := n.(*ast.BasicLit); ok {
			exempt[lit.Pos()] = true
		}
		return true
	})
}

// foldString resolves an expression to a string value when it is a string
// literal, a known constant, a parenthesised form of one, or a concatenation of
// resolvable pieces. It reports false for anything else (a parameter, a field,
// a call), which is what keeps the structural check from firing on
// `if c.Name == name`.
func foldString(e ast.Expr, consts map[string]string) (string, bool) {
	switch v := e.(type) {
	case *ast.BasicLit:
		if v.Kind != token.STRING {
			return "", false
		}
		s, err := strconv.Unquote(v.Value)
		if err != nil {
			return "", false
		}
		return s, true
	case *ast.ParenExpr:
		return foldString(v.X, consts)
	case *ast.Ident:
		s, ok := consts[v.Name]
		return s, ok
	case *ast.BinaryExpr:
		if v.Op != token.ADD {
			return "", false
		}
		l, lok := foldString(v.X, consts)
		r, rok := foldString(v.Y, consts)
		if !lok || !rok {
			return "", false
		}
		return l + r, true
	default:
		return "", false
	}
}

// nameSelector returns the field name when e is `x.Name` or `x.ToolName`.
func nameSelector(e ast.Expr) (string, bool) {
	sel, ok := e.(*ast.SelectorExpr)
	if !ok {
		return "", false
	}
	if !nameSelectors[sel.Sel.Name] {
		return "", false
	}
	return sel.Sel.Name, true
}

// scanToolNameBranches reports the violations in one parsed file: the structural
// comparisons of ① and the denylist hits of ②.
func scanToolNameBranches(fset *token.FileSet, f *ast.File, consts map[string]string, exempt map[token.Pos]bool) []string {
	var out []string
	at := func(n ast.Node) string { return fset.Position(n.Pos()).String() }

	ast.Inspect(f, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.BinaryExpr:
			// ① name == "literal" and "literal" == name, for == and != alike.
			if node.Op != token.EQL && node.Op != token.NEQ {
				return true
			}
			for _, pair := range [][2]ast.Expr{{node.X, node.Y}, {node.Y, node.X}} {
				sel, ok := nameSelector(pair[0])
				if !ok {
					continue
				}
				if s, ok := foldString(pair[1], consts); ok {
					out = append(out, at(node)+": compares ."+sel+" with the string "+strconv.Quote(s))
				}
			}
		case *ast.SwitchStmt:
			// ① switch call.Name { case "literal": } — the tag is the selector and
			// the case expressions are strings.
			sel, ok := nameSelector(node.Tag)
			if !ok {
				return true
			}
			if node.Body == nil {
				return true
			}
			for _, stmt := range node.Body.List {
				cc, ok := stmt.(*ast.CaseClause)
				if !ok {
					continue
				}
				for _, e := range cc.List {
					if s, ok := foldString(e, consts); ok {
						out = append(out, at(cc)+": switches on ."+sel+" with the string case "+strconv.Quote(s))
					}
				}
			}
		case *ast.BasicLit:
			// ② the narrow denylist, on literals.
			if node.Kind != token.STRING || exempt[node.Pos()] {
				return true
			}
			if s, err := strconv.Unquote(node.Value); err == nil && toolNameDenylist[s] {
				out = append(out, at(node)+": names the tool "+strconv.Quote(s))
			}
		case *ast.Ident:
			// ② the narrow denylist, through an untyped string constant.
			if exempt[node.Pos()] {
				return true
			}
			if s, ok := consts[node.Name]; ok && toolNameDenylist[s] {
				out = append(out, at(node)+": uses the constant "+node.Name+" = "+strconv.Quote(s))
			}
		}
		return true
	})
	return out
}

// productionGoFiles lists the package's non-test Go files.
func productionGoFiles(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read package dir: %v", err)
	}
	var files []string
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		files = append(files, filepath.Join(".", name))
	}
	if len(files) == 0 {
		t.Fatal("no production Go files found in internal/agenthost")
	}
	return files
}

// TestP7_NoToolNames enforces D19: no tool-name branch in the host.
func TestP7_NoToolNames(t *testing.T) {
	fset := token.NewFileSet()
	paths := productionGoFiles(t)
	files := make([]*ast.File, 0, len(paths))
	for _, p := range paths {
		f, err := parser.ParseFile(fset, p, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", p, err)
		}
		files = append(files, f)
	}

	consts, exempt := stringConsts(files)
	var findings []string
	for _, f := range files {
		findings = append(findings, scanToolNameBranches(fset, f, consts, exempt)...)
	}
	if len(findings) > 0 {
		t.Fatalf("the host must not branch on tool names (D19):\n  %s", strings.Join(findings, "\n  "))
	}

	// The guard must be able to fail. These snippets are parsed from source, not
	// taken from the package, so the check above cannot be satisfied by an
	// analyzer that never reports anything.
	cases := []struct {
		name string
		src  string
		want bool
	}{
		{"equality against a literal", `package p; func f(c Call) bool { return c.Name == "bash" }`, true},
		{"inequality against a literal", `package p; func f(c Call) bool { return c.ToolName != "read" }`, true},
		{"literal on the left", `package p; func f(c Call) bool { return "edit" == c.Name }`, true},
		{"switch on the call name", `package p; func f(c Call) { switch c.Name { case "grep": } }`, true},
		{"raw string literal", "package p\nfunc f(c Call) bool { return c.Name == `task` }", true},
		{"constant indirection", `package p; const n = "webfetch"; func f(c Call) bool { return c.Name == n }`, true},
		{"concatenation", `package p; func f(c Call) bool { return c.Name == "ba"+"sh" }`, true},
		{"untyped constant declaration", `package p; const toolKind = "bash"`, true},
		{"typed string constant declaration", `package p; const toolKind string = "bash"`, true},
		{"comparison against a parameter", `package p; func f(c Call, name string) bool { return c.Name == name }`, false},
		{"slash command dispatch", `package p; func f(cmd string) bool { return cmd == "mcp" }`, false},
		{"view kind", `package p; const terminalKind = "terminal"`, false},
		{"named type enumeration", `package p; type Op int; const OpBash Op = "bash"`, false},
		{"comment mentioning a tool", "package p\n// bash, read, edit\nfunc f() {}", false},
		{"substring, not a name", `package p; func f(s string) bool { return s == "bash_extra" }`, false},
	}
	for _, tc := range cases {
		t.Run("self-check: "+tc.name, func(t *testing.T) {
			sfset := token.NewFileSet()
			sf, err := parser.ParseFile(sfset, "snippet.go", tc.src, 0)
			if err != nil {
				t.Fatalf("parse snippet: %v", err)
			}
			c, ex := stringConsts([]*ast.File{sf})
			got := scanToolNameBranches(sfset, sf, c, ex)
			if tc.want && len(got) == 0 {
				t.Fatalf("the guard missed a violation:\n%s", tc.src)
			}
			if !tc.want && len(got) > 0 {
				t.Fatalf("the guard reported a false positive: %v\n%s", got, tc.src)
			}
		})
	}
}
