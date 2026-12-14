package agenthost

// Tests for the configuration groupings (config.go) and their publication
// pointers: turnConfig is the ten-field configuration one run executes under,
// binding is the fourteen-field session grouping a re-assembly replaces, and
// desired/applied are atomic whole-pointer swaps whose ResponseMeta is minted
// per run.

import (
	"reflect"
	"sort"
	"sync/atomic"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/cli/run"
)

// turnConfigFields is the §4.7 configuration, in the spec's order.
var turnConfigFields = []string{
	"ProviderName",
	"Model",
	"BaseURL",
	"Protocol",
	"Provider",
	"Thinking",
	"Shell",
	"Plan",
	"Fetched",
	"FetchedAt",
}

// bindingFields is the §4.7 session grouping, in the spec's order.
var bindingFields = []string{
	"header",
	"agentCtx",
	"reg",
	"tools",
	"skills",
	"memoryRoot",
	"hookDeps",
	"dispatcher",
	"slashReg",
	"telemetry",
	"onEvent",
	"curLeaf",
	"persisted",
	"compacted",
}

// TestP1_TurnConfigPublish proves the two groupings are complete and that the
// publish pointers behave the way the concurrency contract needs.
func TestP1_TurnConfigPublish(t *testing.T) {
	t.Run("turnConfig fields", func(t *testing.T) {
		typ := reflect.TypeOf(turnConfig{})
		if typ.NumField() != 10 {
			t.Fatalf("turnConfig has %d fields, want 10", typ.NumField())
		}
		got := structFieldNames(typ)
		want := append([]string(nil), turnConfigFields...)
		sort.Strings(want)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("turnConfig fields = %v\nwant %v", got, want)
		}

		// The context budget lives in Plan.ContextWindow, not in a field of its
		// own: two stored copies of the same number would drift.
		if _, ok := typ.FieldByName("ContextWindow"); ok {
			t.Fatal("turnConfig must not carry its own ContextWindow: it is Plan.ContextWindow")
		}

		// ResponseMeta must not be a turnConfig field. It lives in Plan, where
		// buildConfig nils it on the copied value and mints a fresh one per run;
		// a direct field would make it too easy to carry one accumulator across
		// runs.
		responseMeta := reflect.TypeOf((*agentcore.ResponseMeta)(nil))
		for i := 0; i < typ.NumField(); i++ {
			if typ.Field(i).Type == responseMeta {
				t.Fatalf("turnConfig.%s is a *ResponseMeta: it belongs in Plan, per-run", typ.Field(i).Name)
			}
		}
		planField, _ := typ.FieldByName("Plan")
		if planField.Type != reflect.TypeOf(run.CompactionPlan{}) {
			t.Fatalf("turnConfig.Plan is %s, want run.CompactionPlan", planField.Type)
		}
		if _, ok := planField.Type.FieldByName("ResponseMeta"); !ok {
			t.Fatal("run.CompactionPlan has no ResponseMeta field: the per-run accumulator has no home")
		}
		if _, ok := planField.Type.FieldByName("ContextWindow"); !ok {
			t.Fatal("run.CompactionPlan has no ContextWindow field")
		}

		// Spot-check the fields a projection reads.
		if f, _ := typ.FieldByName("Thinking"); f.Type != reflect.TypeOf(agentcore.ThinkingLevel("")) {
			t.Fatalf("turnConfig.Thinking is %s, want agentcore.ThinkingLevel", f.Type)
		}
		if f, _ := typ.FieldByName("Fetched"); f.Type != reflect.TypeOf([]ModelChoice(nil)) {
			t.Fatalf("turnConfig.Fetched is %s, want []ModelChoice", f.Type)
		}
	})

	t.Run("binding fields", func(t *testing.T) {
		typ := reflect.TypeOf(binding{})
		if typ.NumField() != 14 {
			t.Fatalf("binding has %d fields, want 14", typ.NumField())
		}
		got := structFieldNames(typ)
		want := append([]string(nil), bindingFields...)
		sort.Strings(want)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("binding fields = %v\nwant %v", got, want)
		}
		// The host-held shared fields are not part of a binding: re-assembly
		// must not replace the plugin manager, the MCP manager, the memory store,
		// the sub-agent jobs, the schedule or the reminders.
		for _, notHere := range []string{"plugins", "mcp", "memstore", "jobs", "schedule", "reminders"} {
			if _, ok := typ.FieldByName(notHere); ok {
				t.Fatalf("binding.%s must not be here: it is a host-held shared field", notHere)
			}
		}
		// The host's own published sources are not part of a binding either.
		for _, notHere := range []string{"toolsSnapshot", "mcpStatus", "shell", "bashJobs"} {
			if _, ok := typ.FieldByName(notHere); ok {
				t.Fatalf("binding.%s must not be here: it is a host-held projection source", notHere)
			}
		}
		// persisted is a count, not a flag: the cursor needs a length.
		if f, _ := typ.FieldByName("persisted"); f.Type.Kind() != reflect.Int {
			t.Fatalf("binding.persisted is %s, want int", f.Type)
		}
	})

	t.Run("desired and applied are atomic turnConfig pointers", func(t *testing.T) {
		want := reflect.TypeOf((*atomic.Pointer[turnConfig])(nil)).Elem()
		host := reflect.TypeOf(agentHost{})
		for _, name := range []string{"desired", "applied"} {
			f, ok := host.FieldByName(name)
			if !ok {
				t.Fatalf("agentHost has no %s field", name)
			}
			if f.Type != want {
				t.Fatalf("agentHost.%s is %s, want %s", name, f.Type, want)
			}
		}
	})

	t.Run("Store and Load hand back the same pointer", func(t *testing.T) {
		h := &agentHost{}
		tc := &turnConfig{ProviderName: "openai", Model: "gpt-x", Thinking: agentcore.ThinkingHigh}
		h.desired.Store(tc)

		if got := h.desired.Load(); got != tc {
			t.Fatalf("desired.Load() = %p, want the stored pointer %p", got, tc)
		}
		// The whole configuration swaps in one store: a reader never sees a half
		// updated turnConfig.
		if got := h.desired.Load().Model; got != "gpt-x" {
			t.Fatalf("desired.Load().Model = %q, want %q", got, "gpt-x")
		}
		// desired and applied are independent slots: publishing the target does
		// not publish the running configuration.
		if got := h.applied.Load(); got != nil {
			t.Fatalf("applied.Load() = %v, want nil while nothing was applied", got)
		}
		h.applied.Store(tc)
		if got := h.applied.Load(); got != tc {
			t.Fatal("applied.Load() did not return the stored pointer")
		}
	})

	t.Run("ResponseMeta is minted per run, not shared", func(t *testing.T) {
		first := turnConfig{Plan: run.CompactionPlan{ResponseMeta: agentcore.NewResponseMeta()}}
		second := turnConfig{Plan: run.CompactionPlan{ResponseMeta: agentcore.NewResponseMeta()}}
		if first.Plan.ResponseMeta == nil || second.Plan.ResponseMeta == nil {
			t.Fatal("NewResponseMeta returned nil")
		}
		if first.Plan.ResponseMeta == second.Plan.ResponseMeta {
			t.Fatal("two NewResponseMeta() calls handed back the same pointer: the accumulator would be shared across runs")
		}
		// Two configurations differing only in their per-run meta are still
		// distinct values with distinct pointers, which is what a per-run
		// accumulator needs.
		if reflect.ValueOf(first.Plan.ResponseMeta).Pointer() == reflect.ValueOf(second.Plan.ResponseMeta).Pointer() {
			t.Fatal("the two response metas point at the same object")
		}
	})

	t.Run("turnConfig value copy keeps the pointer", func(t *testing.T) {
		// This is why the publish path copies Plan and forces ResponseMeta to nil
		// before attaching a fresh one: a plain value copy would otherwise carry
		// the original's pointer into the run.
		original := turnConfig{Plan: run.CompactionPlan{ResponseMeta: agentcore.NewResponseMeta()}}
		copied := original
		if copied.Plan.ResponseMeta != original.Plan.ResponseMeta {
			t.Fatal("a value copy of turnConfig did not keep the Plan.ResponseMeta pointer")
		}
		copied.Plan.ResponseMeta = nil
		if original.Plan.ResponseMeta == nil {
			t.Fatal("nilling the copy's ResponseMeta cleared the original: Plan is not copied by value")
		}
	})
}
