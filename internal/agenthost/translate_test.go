package agenthost

// Tests for translate.go in this phase: the file documents the translation
// table and defines nothing, so the only guard it needs is that the package
// still exports no Translate function. The table's behaviour is covered when the
// translation itself lands.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestP1_TranslateComment proves translate.go stayed a documentation file: it
// declares no function (an exported Translate would freeze a public API the
// spec never defined), and no other file in the package declares a Translate
// function either.
func TestP1_TranslateComment(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "translate.go", nil, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse translate.go: %v", err)
	}

	// It must document something: the table lives in the comment, so a file with
	// no comment is not the translation table.
	var text strings.Builder
	for _, group := range file.Comments {
		text.WriteString(group.Text())
	}
	if strings.TrimSpace(text.String()) == "" {
		t.Fatal("translate.go has no doc comment")
	}
	if !strings.Contains(text.String(), "ToolEnd") {
		t.Fatal("translate.go does not document the translation table")
	}

	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok {
			t.Fatalf("translate.go declares the function %s; this phase only documents the table", fn.Name.Name)
		}
	}

	// Nothing in the package may be called Translate: the spec fixes no such
	// signature, so defining one now would settle a public API by accident.
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read package dir: %v", err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := parser.ParseFile(fset, filepath.Join(".", name), nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, decl := range src.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if d.Name.Name == "Translate" {
					t.Fatalf("%s declares Translate; the translation seam is not a public function in this phase", name)
				}
			case *ast.GenDecl:
				if d.Tok != token.TYPE && d.Tok != token.VAR && d.Tok != token.CONST {
					continue
				}
				for _, spec := range d.Specs {
					if ts, ok := spec.(*ast.TypeSpec); ok && ts.Name.Name == "Translate" {
						t.Fatalf("%s declares the type Translate", name)
					}
				}
			}
		}
	}
}
