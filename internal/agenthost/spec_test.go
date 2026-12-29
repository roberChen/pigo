package agenthost

// Tests for the construction input (spec.go): Spec carries the eighteen
// required harness fields, the optional ones (including the pre-allocated
// SessionID), and exactly eight test-only function fields; Graces has the two
// duration limits; and QueueBarrierPhase has its three phases.

import (
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
)

// specRequiredFields is the eighteen-field harness input that mirrors the
// driver's own options one for one.
var specRequiredFields = []string{
	"Model",
	"ProviderName",
	"Provider",
	"BaseURL",
	"APIKey",
	"Protocol",
	"ThinkingLevel",
	"Tools",
	"SysPrompt",
	"ResumeID",
	"Approve",
	"Skills",
	"Plugins",
	"MCP",
	"ConfigPrompts",
	"CliPrompts",
	"NoPromptTemplates",
	"Reloader",
}

// specOptionalFields are the fields with a default (and the policy/trust
// construction inputs added by spec-host-standard-interface, plus the
// pre-allocated SessionID of a manager-owned fresh session).
var specOptionalFields = []string{
	"SessionStore",
	"Graces",
	"ContextWindow",
	"Cwd",
	"Trust",
	"Approver",
	"PermissionTimeout",
	"AskTimeout",
	"DenySideEffects",
	"OnSnapshotChanged",
	"SessionID",
	"SubAgentDelivery",
	"MaxIdleAutoRuns",
}

// specTestOnlyFields are the eight test hooks. Graces is deliberately not among
// them: it is a production field whose zero value means the default.
var specTestOnlyFields = []string{
	"QueueBarrier",
	"EmitBarrier",
	"ShellFinishBarrier",
	"ReportBarrier",
	"ReloadBarrier",
	"JobShutdownBarrier",
	"CommandCommitBarrier",
	"PolicyRebuildBarrier",
}

// specProductionFuncFields are the production callbacks (not test barriers)
// that are function-typed fields on Spec.
var specProductionFuncFields = []string{
	"OnSnapshotChanged",
	"OwnerAttached",
	"OwnerWake",
}

// TestP1_SpecFields counts Spec's fields rather than trusting the compiler: a
// field added or dropped would still compile, so the count and the names are the
// only guard.
func TestP1_SpecFields(t *testing.T) {
	typ := reflect.TypeOf(Spec{})

	t.Run("field count", func(t *testing.T) {
		if got := typ.NumField(); got != 41 {
			t.Fatalf("Spec has %d fields, want 41 (18 required + 13 optional + 8 test-only + 2 production callbacks)", got)
		}
		total := len(specRequiredFields) + len(specOptionalFields) + len(specTestOnlyFields)
		if total != 39 {
			t.Fatalf("the value-field lists add up to %d, want 39 (plus 2 production callbacks)", total)
		}
	})

	t.Run("no unexpected fields", func(t *testing.T) {
		declared := map[string]bool{}
		for i := 0; i < typ.NumField(); i++ {
			declared[typ.Field(i).Name] = true
		}
		expected := map[string]bool{}
		for _, group := range [][]string{specRequiredFields, specOptionalFields, specTestOnlyFields} {
			for _, name := range group {
				if expected[name] {
					t.Fatalf("field %s is listed in two groups", name)
				}
				expected[name] = true
			}
		}
		for _, name := range specProductionFuncFields {
			expected[name] = true
		}
		var extra, missing []string
		for name := range declared {
			if !expected[name] {
				extra = append(extra, name)
			}
		}
		for name := range expected {
			if !declared[name] {
				missing = append(missing, name)
			}
		}
		sort.Strings(extra)
		sort.Strings(missing)
		if len(missing) > 0 {
			t.Fatalf("Spec is missing fields: %v", missing)
		}
		if len(extra) > 0 {
			t.Fatalf("Spec has undeclared fields: %v", extra)
		}
	})

	t.Run("required fields keep their types", func(t *testing.T) {
		// Spot-check the fields whose type a migration could plausibly get
		// wrong: the reloader is the host's own narrow interface, and the
		// thinking level is agentcore's enum.
		if f, _ := typ.FieldByName("Reloader"); f.Type != reflect.TypeOf((*Reloader)(nil)).Elem() {
			t.Fatalf("Spec.Reloader is %s, want the agenthost.Reloader interface", f.Type)
		}
		if f, _ := typ.FieldByName("ThinkingLevel"); f.Type != reflect.TypeOf(agentcore.ThinkingLevel("")) {
			t.Fatalf("Spec.ThinkingLevel is %s, want agentcore.ThinkingLevel", f.Type)
		}
		if f, _ := typ.FieldByName("Tools"); f.Type != reflect.TypeOf([]agentcore.AgentTool(nil)) {
			t.Fatalf("Spec.Tools is %s, want []agentcore.AgentTool", f.Type)
		}
		for _, name := range specRequiredFields {
			f, ok := typ.FieldByName(name)
			if !ok {
				t.Fatalf("Spec has no %s", name)
			}
			if f.Type.Kind() == reflect.Func {
				t.Fatalf("required field %s is a function: the seven test hooks are the only func fields", name)
			}
		}
	})

	t.Run("test-only fields are functions", func(t *testing.T) {
		for _, name := range specTestOnlyFields {
			f, ok := typ.FieldByName(name)
			if !ok {
				t.Fatalf("Spec has no %s", name)
			}
			if f.Type.Kind() != reflect.Func {
				t.Fatalf("Spec.%s is %s, want a function", name, f.Type)
			}
		}
		// The converse is the real guard: a stray function field would mean a hook
		// nobody documented, and Graces must not be counted here. OnSnapshotChanged
		// is the one production callback; every other func field must be a test hook.
		var funcFields []string
		for i := 0; i < typ.NumField(); i++ {
			if typ.Field(i).Type.Kind() == reflect.Func {
				funcFields = append(funcFields, typ.Field(i).Name)
			}
		}
		sort.Strings(funcFields)
		want := append(append([]string(nil), specTestOnlyFields...), specProductionFuncFields...)
		sort.Strings(want)
		if !reflect.DeepEqual(funcFields, want) {
			t.Fatalf("Spec's function fields = %v, want exactly %v", funcFields, want)
		}
		// The zero value must leave every hook nil, so production never trips a
		// barrier by accident.
		zero := reflect.ValueOf(Spec{})
		for _, name := range specTestOnlyFields {
			if v := zero.FieldByName(name); !v.IsNil() {
				t.Fatalf("Spec{}.%s is non-nil: production must leave the hooks unset", name)
			}
		}
	})

	t.Run("test-only hook signatures", func(t *testing.T) {
		phaseChecks := []struct {
			field string
			kind  string
		}{
			{"ReportBarrier", "phase"},
			{"ReloadBarrier", "phase"},
			{"JobShutdownBarrier", "phase"},
			{"PolicyRebuildBarrier", "phase"},
		}
		for _, check := range phaseChecks {
			f, _ := typ.FieldByName(check.field)
			want := reflect.TypeOf(func(string) {})
			if f.Type != want {
				t.Fatalf("Spec.%s is %s, want func(string) (the %s stop)", check.field, f.Type, check.kind)
			}
		}
		queue, _ := typ.FieldByName("QueueBarrier")
		if want := reflect.TypeOf(func(QueueBarrierPhase) {}); queue.Type != want {
			t.Fatalf("Spec.QueueBarrier is %s, want func(QueueBarrierPhase)", queue.Type)
		}
		for _, name := range []string{"EmitBarrier", "ShellFinishBarrier", "CommandCommitBarrier"} {
			f, _ := typ.FieldByName(name)
			if want := reflect.TypeOf(func() {}); f.Type != want {
				t.Fatalf("Spec.%s is %s, want func()", name, f.Type)
			}
		}
	})

	t.Run("optional fields", func(t *testing.T) {
		for _, name := range specOptionalFields {
			f, ok := typ.FieldByName(name)
			if !ok {
				t.Fatalf("Spec has no optional field %s", name)
			}
			switch name {
			case "SessionStore":
				if f.Type != reflect.TypeOf((*SessionStore)(nil)).Elem() {
					t.Fatalf("Spec.SessionStore is %s, want the SessionStore interface", f.Type)
				}
			case "ContextWindow":
				if f.Type.Kind() != reflect.Int {
					t.Fatalf("Spec.ContextWindow is %s, want int", f.Type)
				}
			case "Graces":
				if f.Type != reflect.TypeOf(Graces{}) {
					t.Fatalf("Spec.Graces is %s, want Graces", f.Type)
				}
			case "SessionID":
				if f.Type.Kind() != reflect.String {
					t.Fatalf("Spec.SessionID is %s, want string", f.Type)
				}
			}
		}
	})

	t.Run("Graces", func(t *testing.T) {
		graces := reflect.TypeOf(Graces{})
		if graces.NumField() != 2 {
			t.Fatalf("Graces has %d fields, want 2 (Job, Shell)", graces.NumField())
		}
		for _, name := range []string{"Job", "Shell"} {
			f, ok := graces.FieldByName(name)
			if !ok {
				t.Fatalf("Graces has no %s field", name)
			}
			if f.Type != reflect.TypeOf(time.Duration(0)) {
				t.Fatalf("Graces.%s is %s, want time.Duration", name, f.Type)
			}
		}
		// The zero value is the documented default, so a driver that does not
		// care never has to set one.
		var zero Graces
		if zero.Job != 0 || zero.Shell != 0 {
			t.Fatalf("Graces zero value = %+v, want both limits unset", zero)
		}
	})

	t.Run("QueueBarrierPhase", func(t *testing.T) {
		typ := reflect.TypeOf(QueueBarrierPhase(0))
		if typ.Kind() != reflect.Int {
			t.Fatalf("QueueBarrierPhase is %s, want an int-based enum", typ.Kind())
		}
		if BarrierBeforeEnqueue != 0 {
			t.Fatalf("BarrierBeforeEnqueue = %d, want the zero value", BarrierBeforeEnqueue)
		}
		if BarrierBeforeDrainSnapshot != 1 {
			t.Fatalf("BarrierBeforeDrainSnapshot = %d, want 1", BarrierBeforeDrainSnapshot)
		}
		if BarrierBeforeFollowUpWait != 2 {
			t.Fatalf("BarrierBeforeFollowUpWait = %d, want 2", BarrierBeforeFollowUpWait)
		}
		if BarrierBeforeEnqueue == BarrierBeforeDrainSnapshot ||
			BarrierBeforeEnqueue == BarrierBeforeFollowUpWait ||
			BarrierBeforeDrainSnapshot == BarrierBeforeFollowUpWait {
			t.Fatal("the three barrier phases must be distinct")
		}
		var zero QueueBarrierPhase
		if zero != BarrierBeforeEnqueue {
			t.Fatal("the zero QueueBarrierPhase must be BarrierBeforeEnqueue")
		}
	})
}
