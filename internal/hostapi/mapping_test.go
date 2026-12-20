// This file implements the mapping guards of §3.5/§4.3/§4.4
// (TC-PROTO-006): every concrete agenthost.Host method and every
// agenthost.Event type must have a wire mapping or be on the explicit
// local-only whitelist, and every mapped wire method/event must exist in the
// frozen tables.
//
// The test parses agenthost's source with go/ast instead of importing it, so
// hostapi's production closure stays stdlib-only and the guard also sees types
// the host package exposes only through its sealed interface.
package hostapi

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// agenthostDir is the sibling package directory. Tests run in the hostapi
// package directory, so the relative path is stable.
const agenthostDir = "../agenthost"

// TestHostMethodMappingComplete cross-checks the Host interface against the
// method map and the local-only whitelist.
func TestHostMethodMappingComplete(t *testing.T) {
	methods := agenthostHostMethods(t)
	if len(methods) == 0 {
		t.Fatal("parsed no methods from agenthost.Host; the AST scan is broken")
	}

	local := map[string]bool{}
	for _, name := range LocalOnlyHostMethods {
		local[name] = true
	}
	// The local-only whitelist is frozen (§3.5). Anything beyond these four
	// names must be exposed on the wire or justified by an ADR change.
	frozen := map[string]bool{
		"Skills":             true,
		"HistorySnapshot":    true,
		"ClearSessionGrants": true,
		"SetDenySideEffects": true,
	}
	for name := range local {
		if !frozen[name] {
			t.Errorf("LocalOnlyHostMethods contains %q, which is not in the frozen §3.5 whitelist", name)
		}
	}
	for name := range frozen {
		if !local[name] {
			t.Errorf("frozen local-only method %q missing from LocalOnlyHostMethods", name)
		}
	}

	for _, m := range methods {
		wire, mapped := HostMethodWireMap[m]
		isLocal := local[m]
		switch {
		case mapped && isLocal:
			t.Errorf("Host method %q is both mapped to %q and local-only", m, wire)
		case !mapped && !isLocal:
			t.Errorf("Host method %q has neither a wire mapping nor a local-only whitelist entry", m)
		case mapped:
			if wire == MethodEvent {
				// Events is the notification stream (method:"event"), not an RPC.
				break
			}
			if _, ok := MethodByName(wire); !ok {
				t.Errorf("Host method %q maps to unknown wire method %q", m, wire)
				break
			}
			// A mapped method must not be a reverse request.
			spec, _ := MethodByName(wire)
			if spec.Reverse {
				t.Errorf("Host method %q maps to reverse request %q", m, wire)
			}
		}
	}

	// SetDenySideEffects must have no wire target at all: it is a local seam
	// that must never become a remote policy control.
	if _, ok := HostMethodWireMap["SetDenySideEffects"]; ok {
		t.Error("SetDenySideEffects must not appear in HostMethodWireMap")
	}
	for _, spec := range MethodTable {
		if strings.Contains(strings.ToLower(spec.Method), "deny") {
			t.Errorf("wire method %q exposes deny-side-effect control", spec.Method)
		}
	}

	// CloseResult / CancelDetailed have explicit wire results (§4.3).
	if got := HostMethodWireMap["ResumeHintBeforeClose"]; got != MethodSessionClose {
		t.Errorf("ResumeHintBeforeClose maps to %q, want %q", got, MethodSessionClose)
	}
	if got := HostMethodWireMap["CloseResult"]; got != MethodSessionClose {
		t.Errorf("CloseResult maps to %q, want %q", got, MethodSessionClose)
	}
	if got := HostMethodWireMap["CancelDetailed"]; got != MethodSessionCancel {
		t.Errorf("CancelDetailed maps to %q, want %q", got, MethodSessionCancel)
	}
	if !hasMethod(MethodSessionClose) || !hasMethod(MethodSessionCancel) {
		t.Error("session.close/session.cancel missing from MethodTable")
	}
}

func hasMethod(method string) bool {
	_, ok := MethodByName(method)
	return ok
}

// agenthostHostMethods parses internal/agenthost for `type Host interface` and
// returns its method names.
func agenthostHostMethods(t *testing.T) []string {
	t.Helper()
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, agenthostDir, func(fi os.FileInfo) bool {
		return !strings.HasSuffix(fi.Name(), "_test.go")
	}, 0)
	if err != nil {
		t.Fatalf("parse agenthost: %v", err)
	}
	var out []string
	for _, pkg := range pkgs {
		if strings.HasSuffix(pkg.Name, "_test") {
			continue
		}
		for _, file := range pkg.Files {
			for _, decl := range file.Decls {
				gd, ok := decl.(*ast.GenDecl)
				if !ok || gd.Tok != token.TYPE {
					continue
				}
				for _, spec := range gd.Specs {
					ts, ok := spec.(*ast.TypeSpec)
					if !ok || ts.Name.Name != "Host" {
						continue
					}
					it, ok := ts.Type.(*ast.InterfaceType)
					if !ok {
						continue
					}
					for _, field := range it.Methods.List {
						for _, name := range field.Names {
							out = append(out, name.Name)
						}
					}
				}
			}
		}
	}
	sort.Strings(out)
	return out
}

// TestHostEventMappingComplete cross-checks every concrete agenthost.Event
// type (all types with an `isHostEvent()` method) against HostEventTypeMap and
// LocalEventTypes.
func TestHostEventMappingComplete(t *testing.T) {
	events := agenthostEventTypes(t)
	if len(events) == 0 {
		t.Fatal("parsed no agenthost.Event implementations; the AST scan is broken")
	}

	// ViewChanged is the documented internal-only event (§D14). It may not be
	// present yet in the source before P2 lands; it is still pinned in
	// LocalEventTypes only, never in HostEventTypeMap.
	if HostEventTypeMap["ViewChanged"] != "" {
		t.Error("ViewChanged must not map to a wire event type")
	}
	if !LocalEventTypes["ViewChanged"] {
		t.Error("ViewChanged missing from LocalEventTypes")
	}

	for _, ev := range events {
		wire, mapped := HostEventTypeMap[ev]
		local := LocalEventTypes[ev]
		switch {
		case mapped && local:
			t.Errorf("event %q is both mapped to %q and local-only", ev, wire)
		case !mapped && !local:
			t.Errorf("agenthost event %q has neither a wire mapping nor a local-only entry", ev)
		case mapped:
			if !SequencedEventTypes[wire] && !ControlEventTypes[wire] {
				t.Errorf("event %q maps to unknown wire event type %q", ev, wire)
			}
		}
	}
	// Every mapped wire event type carries a data DTO.
	for ev, wire := range HostEventTypeMap {
		if SequencedEventTypes[wire] && EventDataTypes[wire] == "" {
			t.Errorf("event %q → %q has no event data DTO", ev, wire)
		}
		if ControlEventTypes[wire] && ControlDataTypes[wire] == "" {
			t.Errorf("event %q → %q has no control data DTO", ev, wire)
		}
	}
}

// agenthostEventTypes parses internal/agenthost for methods named isHostEvent
// and returns the receiver type names.
func agenthostEventTypes(t *testing.T) []string {
	t.Helper()
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, agenthostDir, func(fi os.FileInfo) bool {
		return !strings.HasSuffix(fi.Name(), "_test.go")
	}, 0)
	if err != nil {
		t.Fatalf("parse agenthost: %v", err)
	}
	seen := map[string]bool{}
	for _, pkg := range pkgs {
		if strings.HasSuffix(pkg.Name, "_test") {
			continue
		}
		for _, file := range pkg.Files {
			for _, decl := range file.Decls {
				fd, ok := decl.(*ast.FuncDecl)
				if !ok || fd.Name.Name != "isHostEvent" || fd.Recv == nil || len(fd.Recv.List) == 0 {
					continue
				}
				typ := fd.Recv.List[0].Type
				if star, ok := typ.(*ast.StarExpr); ok {
					typ = star.X
				}
				if ident, ok := typ.(*ast.Ident); ok {
					seen[ident.Name] = true
				}
			}
		}
	}
	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// TestSchemaTablesConsistent checks the frozen tables exposed by /v2/schema:
// method names are unique, every method is in MethodTable, event tables
// match the data-type maps, and the schema lists every method and limit.
func TestSchemaTablesConsistent(t *testing.T) {
	seen := map[string]bool{}
	for _, m := range MethodTable {
		if m.Method == "" {
			t.Error("MethodTable contains an empty method name")
		}
		if seen[m.Method] {
			t.Errorf("duplicate method in MethodTable: %q", m.Method)
		}
		seen[m.Method] = true
	}
	// Every Method* constant must appear in MethodTable (the event method is
	// a notification transport, not a request).
	for _, method := range allMethodConstants() {
		if method == MethodEvent {
			continue
		}
		if !seen[method] {
			t.Errorf("method constant %q missing from MethodTable", method)
		}
	}
	for method := range seen {
		if !isMethodConstant(method) {
			t.Errorf("MethodTable contains %q which is not a declared method constant", method)
		}
	}

	// Event tables: sequenced and control sets are disjoint and exactly cover
	// the data-type maps.
	for typ := range SequencedEventTypes {
		if ControlEventTypes[typ] {
			t.Errorf("event type %q is both sequenced and control", typ)
		}
		if EventDataTypes[typ] == "" {
			t.Errorf("sequenced event %q missing from EventDataTypes", typ)
		}
	}
	for typ := range EventDataTypes {
		if !SequencedEventTypes[typ] {
			t.Errorf("EventDataTypes has %q which is not a sequenced event type", typ)
		}
	}
	for typ := range ControlEventTypes {
		if ControlDataTypes[typ] == "" {
			t.Errorf("control event %q missing from ControlDataTypes", typ)
		}
	}
	for typ := range ControlDataTypes {
		if !ControlEventTypes[typ] {
			t.Errorf("ControlDataTypes has %q which is not a control event type", typ)
		}
	}

	schema := BuildSchema()
	if schema.Version != Version || schema.MinVersion != MinVersion {
		t.Errorf("schema version = %d/%d, want %d/%d", schema.Version, schema.MinVersion, Version, MinVersion)
	}
	if len(schema.Methods) != len(MethodTable) || len(schema.Events) != len(SequencedEventTypes) || len(schema.ControlTypes) != len(ControlEventTypes) {
		t.Errorf("schema sizes = %d methods, %d events, %d controls", len(schema.Methods), len(schema.Events), len(schema.ControlTypes))
	}
	if len(schema.ErrorCodes) != 25 {
		t.Errorf("schema error codes = %d, want 25", len(schema.ErrorCodes))
	}
	if len(schema.Capabilities) != len(AllCapabilityNames()) {
		t.Errorf("schema capabilities = %d, want %d", len(schema.Capabilities), len(AllCapabilityNames()))
	}
	if schema.Limits != DefaultLimits() {
		t.Error("schema limits differ from DefaultLimits()")
	}
	// Error codes are unique and each has a canonical name. JSON-RPC standard
	// codes are listed in the conventional parse→internal order, which is not
	// numerically ascending, so order is not asserted.
	seenCodes := map[int]bool{}
	for _, ec := range schema.ErrorCodes {
		if seenCodes[ec.Code] {
			t.Errorf("duplicate error code %d", ec.Code)
		}
		if ec.Name == "" || strings.HasPrefix(ec.Name, "CODE_") {
			t.Errorf("error code %d has no canonical name", ec.Code)
		}
		seenCodes[ec.Code] = true
	}
	// Every method spec names DTOs that exist in hostapi (checked via AST in
	// TestGoldenExamplesMatchSchema); at minimum a method with Result must
	// have a non-empty result type.
	for _, m := range schema.Methods {
		if m.Method != MethodHello && m.Result == "" {
			t.Errorf("method %q has no result type", m.Method)
		}
	}
}

// TestSchemaMethodParamsResultTypes checks that every params/result type name
// listed in MethodTable is a real exported struct in hostapi.
func TestSchemaMethodParamsResultTypes(t *testing.T) {
	structs := exportedStructNames(t)
	for _, m := range MethodTable {
		for _, field := range []struct{ label, name string }{
			{"params", m.Params},
			{"result", m.Result},
		} {
			if field.name == "" {
				continue
			}
			// Strip pointer/slice notation if any type uses it.
			base := strings.TrimLeft(field.name, "*")
			base = strings.TrimSuffix(base, "[]")
			if !structs[base] && !nonWireStructs[base] {
				t.Errorf("method %q %s type %q is not a hostapi struct", m.Method, field.label, field.name)
			}
		}
	}
}

// allMethodConstants returns every exported method constant declared in
// wire.go. It parses the source so a new const cannot be forgotten here.
func allMethodConstants() []string {
	return parseStringConsts("wire.go", "Method")
}

// isMethodConstant reports whether name is one such constant.
func isMethodConstant(name string) bool {
	for _, c := range allMethodConstants() {
		if c == name {
			return true
		}
	}
	return false
}

// parseStringConsts parses a non-test file in this package and returns the
// string values of exported constants whose name starts with prefix.
func parseStringConsts(file, prefix string) []string {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, filepath.Join(".", file), nil, 0)
	if err != nil {
		return nil
	}
	var out []string
	for _, decl := range f.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, name := range vs.Names {
				if !strings.HasPrefix(name.Name, prefix) || i >= len(vs.Values) {
					continue
				}
				lit, ok := vs.Values[i].(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					continue
				}
				out = append(out, strings.Trim(lit.Value, `"`))
			}
		}
	}
	return out
}
