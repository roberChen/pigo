package agenthost

// Tests for the snapshot DTOs and the result types (snapshot.go, outcome.go):
// the snapshot's sixteen fields, the eleven operations, the on-demand skill
// value, and the shapes a front-end keys off. A field added or renamed here
// would still compile, so the counts and names are the guard.

import (
	"reflect"
	"sort"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/runtime"
	"github.com/roberChen/pigo/internal/trust"
)

// snapshotFields is the §6 snapshot plus the host-owned Rev, in the spec's order.
var snapshotFields = []string{
	"Rev",
	"Session",
	"Model",
	"Pending",
	"Usage",
	"Tools",
	"Skills",
	"MCP",
	"Trust",
	"Busy",
	"Running",
	"InputQueueable",
	"CompactOwnsKeyboard",
	"ShellBusy",
	"Operation",
	"Gate",
	"Reload",
}

// TestP1_SnapshotShape pins the snapshot's fields and the DTOs beside it.
func TestP1_SnapshotShape(t *testing.T) {
	t.Run("snapshot fields", func(t *testing.T) {
		typ := reflect.TypeOf(Snapshot{})
		if typ.NumField() != 17 {
			t.Fatalf("Snapshot has %d fields, want 17", typ.NumField())
		}
		got := structFieldNames(typ)
		want := append([]string(nil), snapshotFields...)
		sort.Strings(want)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("Snapshot fields = %v\nwant %v", got, want)
		}
		// Pending is a field of the snapshot, not a type of its own: it is the
		// desired configuration, allocated fresh per publish.
		pending, _ := typ.FieldByName("Pending")
		if pending.Type != reflect.TypeOf((*ModelInfo)(nil)) {
			t.Fatalf("Snapshot.Pending is %s, want *ModelInfo", pending.Type)
		}
		if _, isType := any(ModelInfo{}).(interface{ Pending() }); isType {
			t.Fatal("ModelInfo must not grow a Pending method")
		}
		// The four predicates are plain bools, derived from Operation and
		// published atomically with it.
		for _, name := range []string{"Busy", "Running", "InputQueueable", "CompactOwnsKeyboard", "ShellBusy"} {
			f, ok := typ.FieldByName(name)
			if !ok {
				t.Fatalf("Snapshot has no %s field", name)
			}
			if f.Type.Kind() != reflect.Bool {
				t.Fatalf("Snapshot.%s is %s, want bool", name, f.Type)
			}
		}
		if f, _ := typ.FieldByName("Tools"); f.Type != reflect.TypeOf([]ToolInfo(nil)) {
			t.Fatalf("Snapshot.Tools is %s, want []ToolInfo", f.Type)
		}
		// Snapshot.Skills is the lightweight projection, never the full body.
		if f, _ := typ.FieldByName("Skills"); f.Type != reflect.TypeOf([]SkillRef(nil)) {
			t.Fatalf("Snapshot.Skills is %s, want []SkillRef", f.Type)
		}
		if f, _ := typ.FieldByName("MCP"); f.Type != reflect.TypeOf([]ServerStatus(nil)) {
			t.Fatalf("Snapshot.MCP is %s, want []ServerStatus", f.Type)
		}
		if f, _ := typ.FieldByName("Gate"); f.Type != reflect.TypeOf(GateSnapshot{}) {
			t.Fatalf("Snapshot.Gate is %s, want GateSnapshot", f.Type)
		}
		if f, _ := typ.FieldByName("Reload"); f.Type != reflect.TypeOf(ReloadState{}) {
			t.Fatalf("Snapshot.Reload is %s, want ReloadState", f.Type)
		}
	})

	t.Run("SessionView", func(t *testing.T) {
		typ := reflect.TypeOf(SessionView{})
		if typ.NumField() != 2 {
			t.Fatalf("SessionView has %d fields, want 2 (Snapshot, History)", typ.NumField())
		}
		if f, ok := typ.FieldByName("History"); !ok || f.Type != reflect.TypeOf(agentcore.MessageList(nil)) {
			t.Fatalf("SessionView.History = %+v, want agentcore.MessageList", f)
		}
		if _, ok := typ.FieldByName("InputHistory"); ok {
			t.Fatal("SessionView must not carry an InputHistory: input belongs to the UI")
		}
	})

	t.Run("operations", func(t *testing.T) {
		ops := map[string]Operation{
			"idle":             OpIdle,
			"prompt":           OpPrompt,
			"auto-compact":     OpAutoCompact,
			"compact-attempt":  OpCompactAttempt,
			"attempts-between": OpAttemptsBetween,
			"reload":           OpReload,
			"auto-reload":      OpAutoReload,
			"rebuild":          OpRebuild,
			"mcp":              OpMCP,
			"fetch":            OpFetch,
			"new-resume":       OpNewResume,
		}
		if len(ops) != 11 {
			t.Fatalf("the host has %d operations, want 11", len(ops))
		}
		seen := map[Operation]string{}
		for want, op := range ops {
			if string(op) != want {
				t.Fatalf("Operation %q = %q", want, string(op))
			}
			if other, dup := seen[op]; dup {
				t.Fatalf("Operation %q and %q share the value %q", want, other, string(op))
			}
			seen[op] = want
		}
		if reflect.TypeOf(OpIdle).Kind() != reflect.String {
			t.Fatalf("Operation is %s, want a string type", reflect.TypeOf(OpIdle).Kind())
		}
	})

	t.Run("ModelInfo and budget", func(t *testing.T) {
		model := reflect.TypeOf(ModelInfo{})
		if got := structFieldNames(model); !reflect.DeepEqual(got, []string{"Budget", "ID", "Protocol", "Provider", "Thinking"}) {
			t.Fatalf("ModelInfo fields = %v", got)
		}
		if f, _ := model.FieldByName("Thinking"); f.Type != reflect.TypeOf(agentcore.ThinkingLevel("")) {
			t.Fatalf("ModelInfo.Thinking is %s, want agentcore.ThinkingLevel", f.Type)
		}
		budget := reflect.TypeOf(BudgetInfo{})
		if budget.NumField() != 9 {
			t.Fatalf("BudgetInfo has %d fields, want 9", budget.NumField())
		}
		for _, name := range []string{
			"LoopWindow", "LimitsSource", "FallbackInUse", "InputBudget",
			"TriggerPoint", "Reserve", "Fraction", "TriggerSource", "TriggerDetail",
		} {
			if _, ok := budget.FieldByName(name); !ok {
				t.Fatalf("BudgetInfo has no %s field", name)
			}
		}
	})

	t.Run("UsageInfo", func(t *testing.T) {
		usage := reflect.TypeOf(UsageInfo{})
		for _, name := range []string{"Known", "Measured", "Used", "Provider", "Appended", "Compactions"} {
			f, ok := usage.FieldByName(name)
			if !ok {
				t.Fatalf("UsageInfo has no %s field", name)
			}
			if f.Type.Kind() != reflect.Bool && f.Type.Kind() != reflect.Int {
				t.Fatalf("UsageInfo.%s is %s, want bool or int", name, f.Type)
			}
		}
		last, ok := usage.FieldByName("LastCompaction")
		if !ok {
			t.Fatal("UsageInfo has no LastCompaction field")
		}
		if last.Type != reflect.TypeOf((*CompactionInfo)(nil)) {
			t.Fatalf("UsageInfo.LastCompaction is %s, want *CompactionInfo", last.Type)
		}
		if _, ok := usage.FieldByName("Streaming"); ok {
			t.Fatal("UsageInfo must not stream: the per-token delta stays in the UI")
		}
		if f, _ := usage.FieldByName("Known"); f.Type.Kind() != reflect.Bool {
			t.Fatalf("UsageInfo.Known is %s, want bool", f.Type)
		}
	})

	t.Run("skills are fetched on demand", func(t *testing.T) {
		info := reflect.TypeOf(SkillInfo{})
		if info.NumField() != 3 {
			t.Fatalf("SkillInfo has %d fields, want 3 (SkillRef, Body, Params)", info.NumField())
		}
		// The lightweight reference is embedded, so a caller reads Name straight
		// off a SkillInfo.
		ref, ok := info.FieldByName("SkillRef")
		if !ok || !ref.Anonymous {
			t.Fatalf("SkillInfo.SkillRef = %+v, want an embedded SkillRef", ref)
		}
		if f, _ := info.FieldByName("Body"); f.Type.Kind() != reflect.String {
			t.Fatalf("SkillInfo.Body is %s, want string", f.Type)
		}
		if f, _ := info.FieldByName("Params"); f.Type != reflect.TypeOf([]SkillParam(nil)) {
			t.Fatalf("SkillInfo.Params is %s, want []SkillParam", f.Type)
		}
		// SkillRef carries no body: the snapshot must never clone skill text.
		refType := reflect.TypeOf(SkillRef{})
		if _, ok := refType.FieldByName("Body"); ok {
			t.Fatal("SkillRef must not carry a Body")
		}
		for _, name := range []string{"Name", "Description", "Builtin", "DisableModelInvocation", "Hint"} {
			if _, ok := refType.FieldByName(name); !ok {
				t.Fatalf("SkillRef has no %s field", name)
			}
		}
	})

	t.Run("SkillParam.Syntax matches the runtime", func(t *testing.T) {
		param := reflect.TypeOf(SkillParam{})
		if param.NumField() != 3 {
			t.Fatalf("SkillParam has %d fields, want 3 (Index, Rest, Default)", param.NumField())
		}
		if _, ok := param.MethodByName("Syntax"); !ok {
			t.Fatal("SkillParam has no Syntax method")
		}
		cases := []SkillParam{
			{Index: 1},
			{Index: 3},
			{Rest: true},
			{Index: 2, Default: "x"},
			{Rest: true, Default: "all"},
		}
		for _, p := range cases {
			want := runtime.SkillParam{Index: p.Index, Rest: p.Rest, Default: p.Default}.Syntax()
			if got := p.Syntax(); got != want {
				t.Fatalf("SkillParam%+v.Syntax() = %q, want the runtime's %q", p, got, want)
			}
		}
	})

	t.Run("trust and gate", func(t *testing.T) {
		info := reflect.TypeOf(TrustInfo{})
		if info.NumField() != 5 {
			t.Fatalf("TrustInfo has %d fields, want 5 (Enabled, Found, Decision, SessionTrusted, AlwaysApproved)", info.NumField())
		}
		decision, ok := info.FieldByName("Decision")
		if !ok {
			t.Fatal("TrustInfo has no Decision field")
		}
		if decision.Type != reflect.TypeOf(trust.Decision(0)) {
			t.Fatalf("TrustInfo.Decision is %s, want trust.Decision", decision.Type)
		}
		for _, name := range []string{"SessionTrusted", "AlwaysApproved"} {
			f, ok := info.FieldByName(name)
			if !ok {
				t.Fatalf("TrustInfo has no %s field", name)
			}
			if f.Type.Kind() != reflect.Bool {
				t.Fatalf("TrustInfo.%s is %s, want bool", name, f.Type)
			}
		}
		// The tri-state stays the trust package's own enum: a host-local copy
		// would let the two drift.
		if _, ok := info.FieldByName("Path"); ok {
			t.Fatal("TrustInfo must not carry a Path")
		}

		gate := reflect.TypeOf(GateSnapshot{})
		if got := structFieldNames(gate); !reflect.DeepEqual(got, []string{"Active", "Attempt", "Automatic", "LastErr"}) {
			t.Fatalf("GateSnapshot fields = %v", got)
		}
		reload := reflect.TypeOf(ReloadState{})
		if got := structFieldNames(reload); !reflect.DeepEqual(got, []string{"At", "InProgress", "LastErr", "Summary"}) {
			t.Fatalf("ReloadState fields = %v", got)
		}
		// LastErr is text, not an error: a snapshot holds no live object.
		if f, _ := gate.FieldByName("LastErr"); f.Type.Kind() != reflect.String {
			t.Fatalf("GateSnapshot.LastErr is %s, want string", f.Type)
		}
	})

	t.Run("remaining DTOs", func(t *testing.T) {
		checks := []struct {
			typ    reflect.Type
			fields []string
		}{
			{reflect.TypeOf(SessionInfo{}), []string{"CreatedAt", "Cwd", "ID", "IsSubAgent", "UpdatedAt"}},
			{reflect.TypeOf(ToolInfo{}), []string{"Description", "Name"}},
			{reflect.TypeOf(ServerStatus{}), []string{"Active", "Error", "Name", "Tools"}},
			{reflect.TypeOf(CompactionInfo{}), []string{"After", "At", "Before", "Reason"}},
			{reflect.TypeOf(SkillSelection{}), []string{"Args", "Name"}},
			{reflect.TypeOf(ComposedPrompt{}), []string{"Missing", "Prompt", "Used"}},
			{reflect.TypeOf(SubAgentSnapshot{}), []string{"Activity", "Blocks", "Desc", "ID", "StartedAt", "Tokens"}},
			{reflect.TypeOf(CommandInfo{}), []string{"ArgumentHint", "Description", "Name", "SourceLabel", "TUIOnly", "TierLabel"}},
			{reflect.TypeOf(ModelChoice{}), []string{"ID", "Label", "Provider"}},
			{reflect.TypeOf(SessionSummary{}), []string{"Cwd", "ID", "Model", "Preview", "UpdatedAt"}},
		}
		for _, check := range checks {
			got := structFieldNames(check.typ)
			if !reflect.DeepEqual(got, check.fields) {
				t.Fatalf("%s fields = %v, want %v", check.typ.Name(), got, check.fields)
			}
		}
		// CommandInfo carries no alias list: runtime.SlashCommand has none.
		if _, ok := reflect.TypeOf(CommandInfo{}).FieldByName("Aliases"); ok {
			t.Fatal("CommandInfo must not carry Aliases")
		}
		// ServerStatus keeps the MCP manager's field names so a mechanical rename
		// during migration cannot change the meaning.
		for _, name := range []string{"Name", "Active", "Tools", "Error"} {
			if _, ok := reflect.TypeOf(ServerStatus{}).FieldByName(name); !ok {
				t.Fatalf("ServerStatus has no %s field", name)
			}
		}
	})

	t.Run("ToolInfo has no Enabled flag", func(t *testing.T) {
		if _, ok := reflect.TypeOf(ToolInfo{}).FieldByName("Enabled"); ok {
			t.Fatal("ToolInfo must not carry Enabled: agenttool has no enabled/disabled concept")
		}
	})
}

// TestP1_OutcomeTypes pins the result types and the submit state machine's
// values: the structured result rides on its own field so a front-end never
// re-parses Text, and SubmitQueued is the zero state.
func TestP1_OutcomeTypes(t *testing.T) {
	t.Run("SubmitState", func(t *testing.T) {
		if SubmitQueued != 0 {
			t.Fatalf("SubmitQueued = %d, want the zero value", SubmitQueued)
		}
		states := []SubmitState{SubmitQueued, SubmitStarted, SubmitAwaitingReload, SubmitRefused}
		seen := map[SubmitState]bool{}
		for i, s := range states {
			if seen[s] {
				t.Fatalf("SubmitState %d repeats a value", i)
			}
			seen[s] = true
			if int(s) != i {
				t.Fatalf("SubmitState #%d = %d, want %d", i, s, i)
			}
		}
	})

	t.Run("SubmitResult", func(t *testing.T) {
		typ := reflect.TypeOf(SubmitResult{})
		if got := structFieldNames(typ); !reflect.DeepEqual(got, []string{"QueueID", "RunID", "State"}) {
			t.Fatalf("SubmitResult fields = %v", got)
		}
		if f, _ := typ.FieldByName("QueueID"); f.Type.Kind() != reflect.Uint64 {
			t.Fatalf("SubmitResult.QueueID is %s, want uint64", f.Type)
		}
		if f, _ := typ.FieldByName("State"); f.Type != reflect.TypeOf(SubmitQueued) {
			t.Fatalf("SubmitResult.State is %s, want SubmitState", f.Type)
		}
	})

	t.Run("SubmitRequest", func(t *testing.T) {
		typ := reflect.TypeOf(SubmitRequest{})
		// NoQueue is the ACP seam (spec-acp-osc §4.1): a submit that must never be
		// parked in the host queue. It is the only field the contract gained; the
		// zero value keeps every existing caller's behaviour.
		if got := structFieldNames(typ); !reflect.DeepEqual(got, []string{"Content", "Display", "NoQueue", "Raw", "Skills"}) {
			t.Fatalf("SubmitRequest fields = %v", got)
		}
		if f, ok := typ.FieldByName("NoQueue"); !ok || f.Type.Kind() != reflect.Bool {
			t.Fatalf("SubmitRequest.NoQueue = %+v, want bool", f)
		}
		// Content is the optional structured-content pass-through for the wire
		// path (spec-host-standard-interface §3.3 item 5a). There is deliberately
		// no RawContent flag: non-empty Content selects the structured path, so
		// the local path still builds content from Raw and Skills.
		content, ok := typ.FieldByName("Content")
		if !ok || content.Type != reflect.TypeOf(agentcore.ContentList(nil)) {
			t.Fatalf("SubmitRequest.Content = %+v, want agentcore.ContentList", content)
		}
		if _, ok := typ.FieldByName("RawContent"); ok {
			t.Fatal("SubmitRequest must not carry RawContent: non-empty Content is the selector")
		}
	})

	t.Run("Outcome", func(t *testing.T) {
		typ := reflect.TypeOf(Outcome{})
		got := structFieldNames(typ)
		want := []string{"Action", "Compact", "Prompt", "Rebuild", "Reload", "Text"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("Outcome fields = %v, want %v", got, want)
		}
		// Only the structural results are pointers; the rest are values.
		for name, target := range map[string]reflect.Type{
			"Compact": reflect.TypeOf((*CompactResult)(nil)),
			"Rebuild": reflect.TypeOf((*RebuildResult)(nil)),
			"Reload":  reflect.TypeOf((*ReloadResult)(nil)),
		} {
			f, _ := typ.FieldByName(name)
			if f.Type != target {
				t.Fatalf("Outcome.%s is %s, want %s", name, f.Type, target)
			}
		}
		if _, ok := typ.FieldByName("Notices"); ok {
			t.Fatal("Outcome must not carry Notices")
		}
	})

	t.Run("result types", func(t *testing.T) {
		checks := []struct {
			typ    reflect.Type
			fields []string
		}{
			{reflect.TypeOf(SetResult{}), []string{"Snapshot", "Text"}},
			{reflect.TypeOf(FetchResult{}), []string{"Models", "Text"}},
			{reflect.TypeOf(CompactResult{}), []string{"Applied", "Event", "NoOp", "SaveWarning", "Summary"}},
			{reflect.TypeOf(RebuildResult{}), []string{"Body", "Summary"}},
			{reflect.TypeOf(ReloadResult{}), []string{"Removed", "Skills", "Summary", "View"}},
			{reflect.TypeOf(ShellResult{}), []string{"Text", "TimedOut"}},
			{reflect.TypeOf(SessionResult{}), []string{"PreviousSaveErr", "View"}},
			{reflect.TypeOf(ReloadOutcome{}), []string{"Env", "Hooks", "Settings", "Summary"}},
		}
		for _, check := range checks {
			got := structFieldNames(check.typ)
			if !reflect.DeepEqual(got, check.fields) {
				t.Fatalf("%s fields = %v, want %v", check.typ.Name(), got, check.fields)
			}
		}
		if f, _ := reflect.TypeOf(CompactResult{}).FieldByName("Event"); f.Type != reflect.TypeOf((*agentcore.CompactionEvent)(nil)) {
			t.Fatalf("CompactResult.Event is %s, want *agentcore.CompactionEvent", f.Type)
		}
		if f, _ := reflect.TypeOf(CompactResult{}).FieldByName("SaveWarning"); f.Type != reflect.TypeOf((*error)(nil)).Elem() {
			t.Fatalf("CompactResult.SaveWarning is %s, want error", f.Type)
		}
		if f, _ := reflect.TypeOf(SessionResult{}).FieldByName("PreviousSaveErr"); f.Type != reflect.TypeOf((*error)(nil)).Elem() {
			t.Fatalf("SessionResult.PreviousSaveErr is %s, want error", f.Type)
		}
	})
}
