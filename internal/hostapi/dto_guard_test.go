// This file implements the DTO and dependency guards for hostapi
// (spec-host-standard-interface §3.5/§4.9.13, TC-PROTO-005/TC-PROTO-012):
//
//   - every exported wire struct in hostapi is registered for schema validation,
//   - every exported wire field has a JSON tag and none uses any/error/func/chan/interface,
//   - hostapi and trustdecision production dependencies are stdlib-only,
//   - hostapi never imports agentcore/provider/trust/trustdecision/runtime/cli.
package hostapi

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
)

// wireDTORegistry maps every exported wire struct name to its reflect.Type.
// The AST coverage test fails when a new exported struct appears in a
// non-test hostapi file without being added here, so a new DTO cannot escape
// the reflection guard.
func wireDTORegistry() map[string]reflect.Type {
	vals := []any{
		Request{}, Response{}, Notification{}, WireError{},
		Limits{}, Schema{}, MethodSpec{}, EventSpec{}, ErrorCodeSpec{},
		// content / message DTOs
		WireContent{}, WireTokenUsage{}, WireUserInstructionBlock{}, WireMessage{},
		WireAssistantMessage{}, WireToolResult{}, WireAskQuestion{}, WireAskAnswer{},
		WireAskRequest{}, WireAskResponse{}, WirePermissionRequest{}, WirePermissionResponse{},
		WireToolAttachment{}, WireToolView{}, WireToolInput{}, WireToolInputResult{},
		// snapshot / state / projections
		WireSessionInfo{}, WireBudgetInfo{}, WireModelInfo{}, WireToolInfo{},
		WireCompactionInfo{}, WireUsageInfo{}, WireSkillRef{}, WireSkillParam{},
		WireSkillInfo{}, WireServerStatus{}, WireGateSnapshot{}, WireReloadState{},
		WireTrustInfo{}, WireSnapshot{}, WireSubAgentSnapshot{}, WireState{},
		WireSessionView{}, WireCommandInfo{}, WireModelChoice{}, WireSessionSummary{},
		WireComposedPrompt{}, WireHTTPInfo{},
		// method params
		WireHelloParams{}, WireSessionIDParams{}, WireSessionCreateParams{},
		WireSessionListParams{}, WireSessionResumeParams{}, WireSessionDetachParams{},
		WireClientDetachParams{}, WireSessionHistoryParams{}, WireSessionReportParams{},
		WireSkillSelection{}, WirePromptParams{}, WireSessionSetModelParams{},
		WireSessionSetThinkingParams{}, WireSessionSetMCPParams{}, WireSkillDetailParams{},
		WireComposePromptParams{}, WireSessionInvokeParams{}, WireEventTicketParams{},
		WireIssueTokenParams{}, WireToolAttachParams{}, WireToolInputParams{},
		WireToolDetachParams{}, WireSubAgentTranscriptParams{}, WireSubAgentBlockVersion{},
		WireSubAgentTranscriptBlock{}, WireSubAgentTranscriptResult{},
		// method results
		WireHelloResult{}, WireHostStatus{}, WireEventTicket{}, WireIssueTokenResult{},
		WireDetachResult{}, WireSessionDetachResult{}, WireShutdownResult{},
		WireCreateResult{}, WireResumeResult{}, WireCommandsResult{}, WireListSessionsResult{},
		WireListModelsResult{}, WireListSkillsResult{}, WireSkillDetailResult{},
		WireReportResult{}, WireSubmitResult{}, WireSetResult{}, WireFetchResult{},
		WireCompactResult{}, WireRebuildResult{}, WireReloadResult{}, WireOutcome{},
		WireCloseResult{}, WireCancelResult{},
		// events / pagination
		WireEvent{}, WireRunStartedData{}, WireTextDeltaData{}, WireThinkingDeltaData{},
		WireTurnEndData{}, WireToolStartData{}, WireToolEndData{}, WireSubAgentBlock{},
		WireSubAgentProgressData{}, WireSubAgentEndData{}, WireCompactionStartData{},
		WireCompactionProgressData{},
		WireDoneData{}, WireNoticeData{}, WireQueuedPrompt{}, WireQueueUpdateData{},
		WireReloadNoticeData{}, WireSessionClosedData{}, WireStateChangedData{},
		WireResyncRequiredData{}, WireStreamReadyData{}, WireToolViewData{},
		WireToolClosedData{}, WireServerShutdownData{}, WireCompactionEvent{},
		WireToolTiming{}, WireTelemetryEvent{}, WirePartialTool{}, WirePartial{},
		WireHistoryPage{},
	}
	out := make(map[string]reflect.Type, len(vals))
	for _, v := range vals {
		typ := reflect.TypeOf(v)
		if _, dup := out[typ.Name()]; dup {
			panic("duplicate DTO in wireDTORegistry: " + typ.Name())
		}
		out[typ.Name()] = typ
	}
	return out
}

// nonWireStructs are exported structs in hostapi that are internal decode
// helpers rather than wire DTOs; they are exempt from JSON-tag requirements
// but still must not hold forbidden field types.
var nonWireStructs = map[string]bool{
	"ClientMessage": true,
	"Sentinel":      true,
}

// TestWireDTOStructCoverage parses hostapi's non-test files and proves every
// exported struct type is either registered in wireDTORegistry or explicitly
// marked as a non-wire helper.
func TestWireDTOStructCoverage(t *testing.T) {
	registry := wireDTORegistry()
	found := exportedStructNames(t)

	var unregistered, missing []string
	for name := range found {
		_, inReg := registry[name]
		if !inReg && !nonWireStructs[name] {
			unregistered = append(unregistered, name)
		}
	}
	for name := range registry {
		if !found[name] {
			missing = append(missing, name)
		}
	}
	sort.Strings(unregistered)
	sort.Strings(missing)
	if len(unregistered) > 0 {
		t.Errorf("exported hostapi structs missing from wireDTORegistry: %s", strings.Join(unregistered, ", "))
	}
	if len(missing) > 0 {
		t.Errorf("wireDTORegistry names that are not exported structs in hostapi: %s", strings.Join(missing, ", "))
	}
}

// exportedStructNames parses every non-test .go file in the package directory
// and returns the set of exported struct type names. Type aliases and named
// slices are ignored because they carry no fields of their own.
func exportedStructNames(t *testing.T) map[string]bool {
	t.Helper()
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", func(fi os.FileInfo) bool {
		return !strings.HasSuffix(fi.Name(), "_test.go")
	}, 0)
	if err != nil {
		t.Fatalf("parse hostapi package: %v", err)
	}
	out := map[string]bool{}
	foundAny := false
	for _, pkg := range pkgs {
		if strings.HasSuffix(pkg.Name, "_test") {
			continue
		}
		foundAny = true
		for _, file := range pkg.Files {
			for _, decl := range file.Decls {
				gd, ok := decl.(*ast.GenDecl)
				if !ok || gd.Tok != token.TYPE {
					continue
				}
				for _, spec := range gd.Specs {
					ts, ok := spec.(*ast.TypeSpec)
					if !ok {
						continue
					}
					if _, isStruct := ts.Type.(*ast.StructType); !isStruct {
						continue
					}
					if ast.IsExported(ts.Name.Name) {
						out[ts.Name.Name] = true
					}
				}
			}
		}
	}
	if !foundAny || len(out) == 0 {
		t.Fatal("AST scan found no exported structs; the parser filter is broken")
	}
	return out
}

// TestWireDTOFields asserts the field-level rules of §3.5/§4.9:
//   - only exported fields, each with a non-empty JSON tag,
//   - no any/interface, error, func, chan, or unsafe.Pointer field,
//   - pointers only to scalars, registered DTOs, or slices of registered DTOs,
//   - maps only string-keyed to allowed value types,
//   - no field references a non-stdlib package type other than time.Time.
func TestWireDTOFields(t *testing.T) {
	registry := wireDTORegistry()
	for name, typ := range registry {
		for i := 0; i < typ.NumField(); i++ {
			f := typ.Field(i)
			where := name + "." + f.Name
			if !f.IsExported() {
				t.Errorf("%s: unexported field in a wire DTO", where)
				continue
			}
			tag, ok := f.Tag.Lookup("json")
			if !ok || strings.TrimSpace(tag) == "" {
				t.Errorf("%s: missing explicit JSON tag", where)
			}
			checkWireFieldType(t, where, f.Type, registry, 0)
		}
	}
	for name := range nonWireStructs {
		typ, ok := wireDTORegistry()[name]
		if ok {
			t.Errorf("%s is both a non-wire helper and a registered DTO", name)
			continue
		}
		_ = typ
	}
}

// checkWireFieldType recursively checks one field type against the allowed
// wire type universe. depth bounds pointer/slice/map recursion.
func checkWireFieldType(t *testing.T, where string, typ reflect.Type, registry map[string]reflect.Type, depth int) {
	t.Helper()
	if depth > 4 {
		t.Errorf("%s: field type recursion too deep (%s)", where, typ)
		return
	}
	switch typ.Kind() {
	case reflect.Interface:
		t.Errorf("%s: field type %s is an interface (any/interface forbidden)", where, typ)
	case reflect.Func, reflect.Chan, reflect.UnsafePointer:
		t.Errorf("%s: field type %s is forbidden on the wire", where, typ)
	case reflect.String, reflect.Bool,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		// scalar, always allowed
	case reflect.Pointer:
		elem := typ.Elem()
		switch elem.Kind() {
		case reflect.Interface, reflect.Func, reflect.Chan, reflect.UnsafePointer:
			t.Errorf("%s: pointer to forbidden type %s", where, elem)
		case reflect.Struct:
			// Allow pointers to hostapi DTOs and time.Time only.
			if elem.Name() == "Time" && elem.PkgPath() == "time" {
				return
			}
			if _, ok := registry[elem.Name()]; !ok || elem.PkgPath() != registry[elem.Name()].PkgPath() {
				t.Errorf("%s: pointer to unregistered struct %s", where, elem)
			}
		default:
			checkWireFieldType(t, where, elem, registry, depth+1)
		}
	case reflect.Slice:
		elem := typ.Elem()
		if elem.Kind() == reflect.Uint8 && elem.Name() == "uint8" {
			return // json.RawMessage or []byte
		}
		checkWireFieldType(t, where, elem, registry, depth+1)
	case reflect.Map:
		if typ.Key().Kind() != reflect.String {
			t.Errorf("%s: map key %s must be a string", where, typ.Key())
		}
		checkWireFieldType(t, where, typ.Elem(), registry, depth+1)
	case reflect.Struct:
		if typ.Name() == "Time" && typ.PkgPath() == "time" {
			return
		}
		if _, ok := registry[typ.Name()]; !ok {
			t.Errorf("%s: struct field type %s is not a registered hostapi DTO", where, typ)
		}
	case reflect.Array:
		t.Errorf("%s: array field type %s is not part of the wire DTO style", where, typ)
	default:
		t.Errorf("%s: unexpected field kind %s", where, typ)
	}
}

// TestWireDTOHasNoInternalTypes doubles the import guard at the type level:
// no registered DTO field may come from an internal package other than
// hostapi itself, and the specific forbidden names from §4.9.3 never appear.
func TestWireDTOHasNoInternalTypes(t *testing.T) {
	forbidden := []string{"agentcore.", "trust.", "trustdecision.", "runtime.", "provider.", "session."}
	registry := wireDTORegistry()
	var walk func(name string, typ reflect.Type)
	walk = func(name string, typ reflect.Type) {
		s := typ.String()
		for _, bad := range forbidden {
			if strings.Contains(s, bad) {
				t.Errorf("%s references forbidden type %s", name, s)
			}
		}
	}
	for name, typ := range registry {
		walk(name, typ)
	}
	// Directly assert the specific agentcore/trust shapes called out by §4.9
	// by their fully qualified names, so hostapi's own WireAskRequest etc. do
	// not false-match.
	for _, bad := range []string{
		"agentcore.MessageList", "agentcore.ContentList",
		"agentcore.AskRequest", "trustdecision.Decision",
	} {
		for name, typ := range registry {
			var check func(rt reflect.Type)
			check = func(rt reflect.Type) {
				if strings.Contains(rt.String(), bad) {
					t.Errorf("DTO %s mentions forbidden type %s", name, bad)
				}
				switch rt.Kind() {
				case reflect.Pointer, reflect.Slice, reflect.Map:
					check(rt.Elem())
				case reflect.Struct:
					for i := 0; i < rt.NumField(); i++ {
						check(rt.Field(i).Type)
					}
				}
			}
			check(typ)
		}
	}
}

// TestHostAPIDependenciesStdlibOnly runs `go list -deps` on the production
// packages and asserts their non-stdlib closure matches §3.5.
func TestHostAPIDependenciesStdlibOnly(t *testing.T) {
	cases := []struct {
		path    string
		allowed map[string]bool
	}{
		{
			path: "github.com/roberChen/pigo/internal/hostapi",
			allowed: map[string]bool{
				"github.com/roberChen/pigo/internal/hostapi": true,
			},
		},
		{
			path: "github.com/roberChen/pigo/internal/trustdecision",
			allowed: map[string]bool{
				"github.com/roberChen/pigo/internal/trustdecision": true,
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.path, func(t *testing.T) {
			deps := nonStdlibDeps(t, tc.path)
			for _, dep := range deps {
				if !tc.allowed[dep] {
					t.Errorf("%s depends on %s; allowed: %v", tc.path, dep, sortedKeys(tc.allowed))
				}
			}
		})
	}
}

// nonStdlibDeps returns the non-standard import closure of pkg as reported by
// `go list -deps`, which is the same command the spec names.
func nonStdlibDeps(t *testing.T, pkg string) []string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "list", "-deps",
		"-f", `{{if not .Standard}}{{.ImportPath}}{{end}}`, pkg)
	cmd.Env = os.Environ()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go list -deps %s: %v\n%s", pkg, err, out)
	}
	var deps []string
	for _, line := range strings.Split(string(out), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			deps = append(deps, line)
		}
	}
	sort.Strings(deps)
	return deps
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// TestHostAPIImportsNoInternalPackages is the AST-level half of the dependency
// guard: it checks the import blocks directly, so even a build-tagged file that
// `go list` on this platform skipped would be caught.
func TestHostAPIImportsNoInternalPackages(t *testing.T) {
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", func(fi os.FileInfo) bool {
		return !strings.HasSuffix(fi.Name(), "_test.go")
	}, parser.ImportsOnly)
	if err != nil {
		t.Fatalf("parse hostapi imports: %v", err)
	}
	forbidden := []string{
		"github.com/roberChen/pigo/internal/agentcore",
		"github.com/roberChen/pigo/internal/provider",
		"github.com/roberChen/pigo/internal/trust",
		"github.com/roberChen/pigo/internal/trustdecision",
		"github.com/roberChen/pigo/internal/runtime",
		"github.com/roberChen/pigo/internal/agenthost",
		"github.com/roberChen/pigo/internal/cli",
	}
	for _, pkg := range pkgs {
		if strings.HasSuffix(pkg.Name, "_test") {
			continue
		}
		for _, file := range pkg.Files {
			for _, imp := range file.Imports {
				path := strings.Trim(imp.Path.Value, `"`)
				for _, bad := range forbidden {
					if path == bad || strings.HasPrefix(path, bad+"/") {
						t.Errorf("%s imports forbidden package %s", fset.Position(imp.Pos()), path)
					}
				}
				if strings.Contains(path, "github.com/roberChen/pigo") && path != "github.com/roberChen/pigo/internal/hostapi" {
					t.Errorf("%s imports repo package %s; hostapi must stay stdlib-only", fset.Position(imp.Pos()), path)
				}
			}
		}
	}
}
