// This file implements the schema-vs-golden validator (spec-host-standard-
// interface §4.9.13, TC-PROTO-001/TC-PROTO-015): every golden example must be
// valid JSON whose shape decodes into the DTO named by the schema, and every
// method in MethodTable must round-trip representative params/results.
package hostapi

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// goldenExample pairs a schema type name with a JSON example.
type goldenExample struct {
	Type string
	JSON string
}

// goldenExamples covers the frozen DTO set at least once per family. The
// validator checks that each example has valid JSON and decodes into the named
// hostapi type with no unknown top-level fields, catching drift between the
// schema table and the actual struct tags.
func goldenExamples() []goldenExample {
	return []goldenExample{
		{"WireHelloParams", `{"version":2,"token":"t","client":"attach","leaseId":"l1"}`},
		{"WireHelloResult", `{"version":2,"minVersion":2,"pid":123,"startedAt":"2026-01-02T03:04:05Z","leaseId":"l1","leaseTtlMs":60000,"capabilities":["events.seq"],"limits":{"maxFrameBytes":33554432},"transport":"socket"}`},
		{"WireSessionIDParams", `{"sessionId":"s1"}`},
		{"WireSessionCreateParams", `{"cwd":"/tmp","model":"m","title":"t","clientRequestID":"cid-1","subscribe":true}`},
		{"WireSessionListParams", `{"limit":50}`},
		{"WireSessionResumeParams", `{"sessionId":"s1","mode":"owner","afterSeq":0,"includeHistory":true,"maxBytes":8192,"subscribe":true}`},
		{"WireSessionDetachParams", `{"sessionId":"s1","reason":"bye"}`},
		{"WireClientDetachParams", `{"reason":"bye"}`},
		{"WireSessionHistoryParams", `{"sessionId":"s1","offset":0,"limitMessages":200,"maxBytes":4194304,"snapshotId":"snap-1"}`},
		{"WireSessionReportParams", `{"sessionId":"s1","kind":"status","reset":false}`},
		{"WireSkillSelection", `{"name":"weather","args":["Beijing"]}`},
		{"WirePromptParams", `{"sessionId":"s1","text":"hi","content":[{"type":"text","text":"hi"}],"display":"hi","skills":[{"name":"weather","args":[]}],"clientPromptID":"p1"}`},
		{"WireSessionSetModelParams", `{"sessionId":"s1","model":"gpt-4o"}`},
		{"WireSessionSetThinkingParams", `{"sessionId":"s1","thinking":"high"}`},
		{"WireSessionSetMCPParams", `{"sessionId":"s1","name":"mcp1","on":true}`},
		{"WireSkillDetailParams", `{"sessionId":"s1","name":"weather"}`},
		{"WireComposePromptParams", `{"sessionId":"s1","prompt":"$SKILL","skills":[{"name":"weather","args":[]}]}`},
		{"WireSessionInvokeParams", `{"sessionId":"s1","line":"/status"}`},
		{"WireEventTicketParams", `{"sessionId":"s1","subscriptionId":"sub-1","ttlMs":600000}`},
		{"WireIssueTokenParams", `{"role":"observer","capabilities":["events.seq"],"sessionIds":["s1"],"ttlMs":60000}`},
		{"WireToolAttachParams", `{"sessionId":"s1","callId":"c1"}`},
		{"WireToolInputParams", `{"sessionId":"s1","attachmentId":"a1","inputSeq":1,"input":{"k":true}}`},
		{"WireToolDetachParams", `{"sessionId":"s1","attachmentId":"a1"}`},

		{"WireHostStatus", `{"pid":1,"build":"dev","startedAt":"2026-01-02T03:04:05Z","sessions":2,"socket":"/tmp/h.sock","daemon":true}`},
		{"WireEventTicket", `{"ticket":"tk","expiresAt":"2026-01-02T03:04:05Z","sessionId":"s1","subscriptionId":"sub-1","role":"owner"}`},
		{"WireIssueTokenResult", `{"token":"tok","expiresAt":"2026-01-02T03:04:05Z"}`},
		{"WireDetachResult", `{"ok":true,"detached":1,"watching":0}`},
		{"WireSessionDetachResult", `{"ok":true}`},
		{"WireShutdownResult", `{"ok":true,"timedOut":false}`},
		{"WireCreateResult", `{"session":{"id":"s1","createdAt":"2026-01-02T03:04:05Z","updatedAt":"2026-01-02T03:04:05Z"},"state":{"snapshot":{"rev":1,"session":{"id":"s1","createdAt":"2026-01-02T03:04:05Z","updatedAt":"2026-01-02T03:04:05Z"},"model":{"id":"m","thinking":"off","budget":{}},"usage":{},"tools":[],"skills":[],"mcp":[],"trust":{"enabled":true,"found":false,"decision":"undecided","sessionTrusted":false,"alwaysApproved":false},"busy":false,"running":false,"inputQueueable":true,"compactOwnsKeyboard":false,"shellBusy":false,"operation":"","gate":{},"reload":{"inProgress":false,"summary":[],"at":"2026-01-02T03:04:05Z"}},"subAgents":[],"subAgentsVersion":0,"rev":1,"resumeHint":""},"epoch":"e1","replay":[],"replayFrom":0,"replayTo":0}`},
		{"WireResumeResult", `{"role":"owner","state":{"snapshot":{"rev":1,"session":{"id":"s1","createdAt":"2026-01-02T03:04:05Z","updatedAt":"2026-01-02T03:04:05Z"},"model":{"id":"m","thinking":"off","budget":{}},"usage":{},"tools":[],"skills":[],"mcp":[],"trust":{"enabled":true,"found":false,"decision":"undecided","sessionTrusted":false,"alwaysApproved":false},"busy":false,"running":false,"inputQueueable":true,"compactOwnsKeyboard":false,"shellBusy":false,"operation":"","gate":{},"reload":{"inProgress":false,"summary":[],"at":"2026-01-02T03:04:05Z"}},"subAgents":[],"subAgentsVersion":0,"rev":1,"resumeHint":""},"epoch":"e1","history":[],"historyNextOffset":0,"historyComplete":true,"historySnapshotId":"snap-1","replay":[],"replayFrom":0,"replayTo":0,"eventsTruncated":false}`},
		{"WireCommandsResult", `{"commands":[{"name":"status","description":"show status"}]}`},
		{"WireListSessionsResult", `{"sessions":[{"id":"s1","cwd":"/tmp","model":"m","preview":"hi","updatedAt":"2026-01-02T03:04:05Z"}]}`},
		{"WireListModelsResult", `{"models":[{"provider":"openai","id":"gpt-4o","label":"GPT-4o"}]}`},
		{"WireListSkillsResult", `{"skills":[{"name":"weather","description":"forecast"}]}`},
		{"WireSkillDetailResult", `{"skill":{"name":"weather","body":"# weather","params":[{"index":0,"rest":false,"default":"","placeholder":"city"}]}}`},
		{"WireReportResult", `{"text":"all good"}`},
		{"WireSubmitResult", `{"state":"started","runId":"r1"}`},
		{"WireSetResult", `{"snapshot":{"rev":2,"session":{"id":"s1","createdAt":"2026-01-02T03:04:05Z","updatedAt":"2026-01-02T03:04:05Z"},"model":{"id":"m","thinking":"high","budget":{}},"usage":{},"tools":[],"skills":[],"mcp":[],"trust":{"enabled":true,"found":false,"decision":"undecided","sessionTrusted":false,"alwaysApproved":false},"busy":false,"running":false,"inputQueueable":true,"compactOwnsKeyboard":false,"shellBusy":false,"operation":"","gate":{},"reload":{"inProgress":false,"summary":[],"at":"2026-01-02T03:04:05Z"}},"text":"thinking: high"}`},
		{"WireFetchResult", `{"models":[],"text":"fetched"}`},
		{"WireCompactResult", `{"applied":true,"noOp":false,"summary":"compacted","event":{"reason":"manual","tokensBefore":100,"tokensAfter":40,"summarizedCount":5,"keptCount":2,"attempt":1,"retrying":false}}`},
		{"WireRebuildResult", `{"summary":"rebuilt","body":"# summary"}`},
		{"WireReloadResult", `{"summary":["reloaded"],"skills":[{"name":"weather","params":[]}],"removed":[]}`},
		{"WireOutcome", `{"text":"status text","action":true}`},
		{"WireCloseResult", `{"ok":true,"resumeHint":"pigo -c s1"}`},
		{"WireCancelResult", `{"cancelled":true,"running":false,"operation":"run","runId":"r1"}`},

		{"WireMessage", `{"role":"assistant","content":[{"type":"text","text":"hi"}],"timestamp":1700000000000,"model":"m"}`},
		{"WireAssistantMessage", `{"role":"assistant","content":[{"type":"text","text":"hi"}],"timestamp":1700000000000}`},
		{"WireToolResult", `{"role":"toolResult","toolCallId":"c1","toolName":"bash","content":[{"type":"text","text":"ok"}],"isError":false,"timestamp":1700000000000}`},
		{"WireAskRequest", `{"sessionId":"s1","requestId":"req-1","questions":[{"question":"Q?","options":["a"],"multi":false}],"timeoutMs":300000}`},
		{"WireAskResponse", `{"answers":[{"selected":["a"],"text":""}]}`},
		{"WirePermissionRequest", `{"sessionId":"s1","requestId":"req-2","callId":"c1","toolName":"bash","summary":"run ls","cwd":"/tmp","timeoutMs":60000}`},
		{"WirePermissionResponse", `{"allow":true,"always":false}`},
		{"WireToolAttachment", `{"attachmentId":"a1","callId":"c1","closed":false}`},
		{"WireToolView", `{"kind":"progress","text":"50%"}`},
		{"WireToolInput", `{"attachmentId":"a1","inputSeq":1,"input":{"answer":"yes"}}`},
		{"WireToolInputResult", `{"ok":true}`},
		{"WireHistoryPage", `{"messages":[{"role":"user","content":[{"type":"text","text":"hi"}],"timestamp":1700000000000}],"nextOffset":1,"complete":true,"snapshotId":"snap-1"}`},
		{"WireEvent", `{"type":"text.delta","sessionId":"s1","epoch":"e1","seq":1,"runId":"r1","data":{"delta":"hi"}}`},
		{"WireRunStartedData", `{"prompt":"hi","runId":"r1"}`},
		{"WireTextDeltaData", `{"delta":"hi"}`},
		{"WireThinkingDeltaData", `{"text":"plan"}`},
		{"WireTurnEndData", `{"message":{"role":"assistant","content":[],"timestamp":1700000000000},"results":[]}`},
		{"WireToolStartData", `{"id":"c1","name":"bash","input":{"command":"ls"},"rawArgs":"{\"command\":\"ls\"}"}`},
		{"WireToolEndData", `{"id":"c1","ok":true,"result":"ok","details":{"exitCode":0}}`},
		{"WireSubAgentProgressData", `{"id":"sa1","desc":"scan","activity":"reading","tokens":10,"blocks":[{"seq":1,"kind":"text","detail":"..."}]}`},
		{"WireSubAgentEndData", `{"id":"sa1"}`},
		{"WireCompactionStartData", `{"attempt":1,"reason":"auto","tokensBefore":100}`},
		{"WireDoneData", `{"error":{"code":1019,"message":"run failed"}}`},
		{"WireNoticeData", `{"rev":3,"text":"hook blocked prompt"}`},
		{"WireQueuedPrompt", `{"id":1,"text":"next","display":"next","content":[{"type":"text","text":"next"}]}`},
		{"WireQueueUpdateData", `{"rev":4,"items":[{"id":1,"text":"next","display":"next","content":[]}]}`},
		{"WireReloadNoticeData", `{"rev":5,"text":"reloaded"}`},
		{"WireSessionClosedData", `{"reason":"closed","sessionId":"s1"}`},
		{"WireStateChangedData", `{"rev":6}`},
		{"WireResyncRequiredData", `{"sessionId":"s1","lastSeq":10,"reason":"overflow"}`},
		{"WireStreamReadyData", `{"epoch":"e1","fromSeq":1,"lastSeq":10,"eventsTruncated":false,"subscriptionId":"sub-1"}`},
		{"WireToolViewData", `{"attachmentId":"a1","callId":"c1","viewSeq":2,"kind":"text","text":"50%"}`},
		{"WireToolClosedData", `{"attachmentId":"a1","callId":"c1","reason":"ended"}`},
		{"WireServerShutdownData", `{"reason":"shutdown"}`},
		{"WireCompactionEvent", `{"reason":"manual","tokensBefore":100,"tokensAfter":40,"summarizedCount":5,"keptCount":2,"attempt":1,"retrying":false}`},
		{"WireTelemetryEvent", `{"turns":2,"toolDurationsMs":{"bash":{"count":1,"totalMs":12}},"truncationCount":0,"compactionCount":1,"contextUtilization":0.5,"contextTokens":1000,"contextWindow":2000}`},
		{"WirePartial", `{"runId":"r1","userPrompt":"hi","text":"ans","thinking":"","tools":[{"id":"c1","name":"bash","status":"running","input":{"command":"ls"},"rawArgs":"{}"}]}`},
		{"WireSnapshot", `{"rev":1,"session":{"id":"s1","createdAt":"2026-01-02T03:04:05Z","updatedAt":"2026-01-02T03:04:05Z"},"model":{"id":"m","thinking":"off","budget":{}},"usage":{},"tools":[],"skills":[],"mcp":[],"trust":{"enabled":true,"found":false,"decision":"undecided","sessionTrusted":false,"alwaysApproved":false},"busy":false,"running":false,"inputQueueable":true,"compactOwnsKeyboard":false,"shellBusy":false,"operation":"","gate":{},"reload":{"inProgress":false,"summary":[],"at":"2026-01-02T03:04:05Z"}}`},
		{"WireState", `{"snapshot":{"rev":1,"session":{"id":"s1","createdAt":"2026-01-02T03:04:05Z","updatedAt":"2026-01-02T03:04:05Z"},"model":{"id":"m","thinking":"off","budget":{}},"usage":{},"tools":[],"skills":[],"mcp":[],"trust":{"enabled":true,"found":false,"decision":"undecided","sessionTrusted":false,"alwaysApproved":false},"busy":false,"running":false,"inputQueueable":true,"compactOwnsKeyboard":false,"shellBusy":false,"operation":"","gate":{},"reload":{"inProgress":false,"summary":[],"at":"2026-01-02T03:04:05Z"}},"subAgents":[],"subAgentsVersion":0,"rev":1,"resumeHint":""}`},
		{"WireSessionView", `{"snapshot":{"rev":1,"session":{"id":"s1","createdAt":"2026-01-02T03:04:05Z","updatedAt":"2026-01-02T03:04:05Z"},"model":{"id":"m","thinking":"off","budget":{}},"usage":{},"tools":[],"skills":[],"mcp":[],"trust":{"enabled":true,"found":false,"decision":"undecided","sessionTrusted":false,"alwaysApproved":false},"busy":false,"running":false,"inputQueueable":true,"compactOwnsKeyboard":false,"shellBusy":false,"operation":"","gate":{},"reload":{"inProgress":false,"summary":[],"at":"2026-01-02T03:04:05Z"}},"history":[],"historyComplete":true,"subAgents":[],"subAgentsVersion":0}`},
		{"WireTrustInfo", `{"enabled":true,"found":true,"decision":"trusted","sessionTrusted":false,"alwaysApproved":false}`},
		{"WireSkillInfo", `{"name":"weather","params":[{"index":0,"placeholder":"city"}]}`},
		{"WireSkillParam", `{"index":0,"rest":false,"default":"","placeholder":"city"}`},
		{"WireSkillRef", `{"name":"weather","description":"forecast"}`},
		{"WireModelInfo", `{"id":"gpt-4o","provider":"openai","thinking":"high","budget":{"loopWindow":128000,"inputBudget":100000,"triggerPoint":90000,"reserve":10000,"fraction":0.8}}`},
		{"WireBudgetInfo", `{"loopWindow":128000,"inputBudget":100000,"triggerPoint":90000,"reserve":10000,"fraction":0.8}`},
		{"WireSessionInfo", `{"id":"s1","cwd":"/tmp","model":"m","provider":"openai","title":"t","createdAt":"2026-01-02T03:04:05Z","updatedAt":"2026-01-02T03:04:05Z"}`},
		{"WireToolInfo", `{"name":"bash","description":"run shell"}`},
		{"WireUsageInfo", `{"known":true,"measured":true,"used":100,"provider":100,"appended":0,"compactions":0}`},
		{"WireCompactionInfo", `{"reason":"auto","before":100,"after":40,"at":"2026-01-02T03:04:05Z"}`},
		{"WireServerStatus", `{"name":"mcp1","active":true,"tools":3}`},
		{"WireGateSnapshot", `{"active":false}`},
		{"WireReloadState", `{"inProgress":false,"summary":[],"at":"2026-01-02T03:04:05Z"}`},
		{"WireCommandInfo", `{"name":"status","description":"show status"}`},
		{"WireModelChoice", `{"provider":"openai","id":"gpt-4o","label":"GPT-4o"}`},
		{"WireSessionSummary", `{"id":"s1","cwd":"/tmp","model":"m","preview":"hi","updatedAt":"2026-01-02T03:04:05Z"}`},
		{"WireComposedPrompt", `{"prompt":"hi","used":["weather"],"missing":[]}`},
		{"WireSubAgentSnapshot", `{"id":"sa1","desc":"scan","tokens":10,"blocks":[],"startedAt":"2026-01-02T03:04:05Z"}`},
		{"WireSubAgentBlock", `{"seq":1,"kind":"text","detail":"..."}`},
		{"WireToolTiming", `{"count":2,"totalMs":30}`},
		{"WireContent", `{"type":"toolCall","toolCallId":"c1","name":"bash","arguments":{"command":"ls"}}`},
		{"WireTokenUsage", `{"inputTokens":10,"outputTokens":20}`},
		{"WireUserInstructionBlock", `{"summary":"asked for tests","verbatim":["run tests"]}`},
		{"WireAskQuestion", `{"question":"Q?","options":[],"multi":false}`},
		{"WireAskAnswer", `{"selected":[],"text":"free"}`},
		{"WireError", `{"code":1003,"message":"busy"}`},
		{"WireHTTPInfo", `{"addr":"127.0.0.1:8080","scheme":"https","tls":true}`},
		{"WirePartialTool", `{"id":"c1","name":"bash","status":"running","input":{"command":"ls"},"rawArgs":"{}"}`},
		{"MethodSpec", `{"method":"hello","params":"WireHelloParams","result":"WireHelloResult"}`},
		{"EventSpec", `{"type":"text.delta","data":"WireTextDeltaData"}`},
		{"ErrorCodeSpec", `{"code":1003,"name":"ERR_BUSY"}`},
		{"Request", `{"jsonrpc":"2.0","id":"1","method":"session.state","params":{"sessionId":"s1"}}`},
		{"Response", `{"jsonrpc":"2.0","id":"1","result":{"ok":true}}`},
		{"Notification", `{"jsonrpc":"2.0","method":"event","params":{"type":"text.delta"}}`},
		{"Limits", `{"maxFrameBytes":33554432,"maxReplayEvents":4096,"maxReplayBytes":8388608,"maxSubscriberEvents":4096,"maxSubscriberBytes":8388608,"maxHistoryPageBytes":4194304,"maxInlineImageBytes":8388608,"maxInlineImages":4,"maxHistorySnapshots":32,"maxDetailsBytes":262144,"permissionTimeoutMs":60000,"askTimeoutMs":300000,"batch":64,"leaseTtlMs":60000,"sessionIdleTtlMs":300000,"subTtlMs":30000}`},
		{"Schema", `{"version":2,"minVersion":2,"methods":[],"events":[],"controlEvents":[],"errorCodes":[],"capabilities":[],"limits":{"maxFrameBytes":33554432}}`},
	}
}

// decodeByName decodes raw JSON into the named DTO using the registry.
func decodeByName(t *testing.T, name string, raw []byte) error {
	t.Helper()
	typ, ok := wireDTORegistry()[name]
	if !ok {
		t.Fatalf("golden names %q which is not a registered DTO", name)
	}
	ptr := reflectNew(typ)
	return json.Unmarshal(raw, ptr.Interface())
}

// TestGoldenExamplesMatchSchema validates every golden example against its
// named hostapi DTO and asserts no unknown top-level fields appear (so the
// example cannot drift from the struct tags).
func TestGoldenExamplesMatchSchema(t *testing.T) {
	examples := goldenExamples()
	if len(examples) < 100 {
		t.Fatalf("golden examples = %d, expected broad DTO coverage", len(examples))
	}
	seen := map[string]bool{}
	for _, ex := range examples {
		if seen[ex.Type] {
			t.Errorf("duplicate golden example for %q", ex.Type)
		}
		seen[ex.Type] = true
		if !json.Valid([]byte(ex.JSON)) {
			t.Errorf("%s: golden JSON is invalid: %s", ex.Type, ex.JSON)
			continue
		}
		if _, ok := wireDTORegistry()[ex.Type]; !ok {
			t.Errorf("%s: no registered DTO of this name", ex.Type)
			continue
		}
		typ := wireDTORegistry()[ex.Type]
		ptr := reflectNew(typ)
		dec := json.NewDecoder(strings.NewReader(ex.JSON))
		dec.DisallowUnknownFields()
		if err := dec.Decode(ptr.Interface()); err != nil {
			t.Errorf("%s: golden example does not decode cleanly (unknown field or type mismatch): %v\nexample: %s", ex.Type, err, ex.JSON)
		}
	}
	// Every registered DTO must have at least one golden example (§4.9.13).
	registry := wireDTORegistry()
	for name := range registry {
		if !seen[name] {
			t.Errorf("registered DTO %q has no golden example in goldenExamples()", name)
		}
	}
}

// TestGoldenFilesOnDisk loads testdata/golden/*.json and validates them the
// same way, so external golden files stay in lockstep with the schema.
func TestGoldenFilesOnDisk(t *testing.T) {
	dir := filepath.Join("testdata", "golden")
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			t.Skip("no testdata/golden directory")
		}
		t.Fatalf("read golden dir: %v", err)
	}
	if len(entries) == 0 {
		t.Fatal("testdata/golden exists but is empty")
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatalf("read golden %s: %v", e.Name(), err)
		}
		var doc struct {
			Type string          `json:"type"`
			Body json.RawMessage `json:"body"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Errorf("golden %s is not a {type, body} envelope: %v", e.Name(), err)
			continue
		}
		if _, ok := wireDTORegistry()[doc.Type]; !ok {
			t.Errorf("golden %s names unknown DTO %q", e.Name(), doc.Type)
			continue
		}
		ptr := reflectNew(wireDTORegistry()[doc.Type])
		dec := json.NewDecoder(strings.NewReader(string(doc.Body)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(ptr.Interface()); err != nil {
			t.Errorf("golden %s (%s) failed schema decode: %v", e.Name(), doc.Type, err)
		}
	}
}

// TestMethodTableRoundTrip exercises every method's params and result type by
// marshaling the zero value and decoding it back, proving the types are
// JSON-serializable and stable (TC-PROTO-001).
func TestMethodTableRoundTrip(t *testing.T) {
	registry := wireDTORegistry()
	for _, m := range MethodTable {
		for _, field := range []struct{ label, name string }{
			{"params", m.Params},
			{"result", m.Result},
		} {
			if field.name == "" {
				continue
			}
			typ, ok := registry[field.name]
			if !ok {
				t.Errorf("method %s %s type %q is not in the DTO registry", m.Method, field.label, field.name)
				continue
			}
			val := reflectNew(typ)
			raw, err := json.Marshal(val.Interface())
			if err != nil {
				t.Errorf("method %s %s (%s) does not marshal: %v", m.Method, field.label, field.name, err)
				continue
			}
			into := reflectNew(typ)
			if err := json.Unmarshal(raw, into.Interface()); err != nil {
				t.Errorf("method %s %s (%s) does not round-trip: %v", m.Method, field.label, field.name, err)
			}
		}
	}
}

// TestSchemaJSONIsStable checks the schema document marshals without error and
// round-trips through its own struct.
func TestSchemaJSONIsStable(t *testing.T) {
	schema := BuildSchema()
	raw, err := json.Marshal(schema)
	if err != nil {
		t.Fatalf("marshal schema: %v", err)
	}
	var back Schema
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatalf("unmarshal schema: %v", err)
	}
	if back.Version != schema.Version || len(back.Methods) != len(schema.Methods) {
		t.Fatalf("schema round-trip drifted: %+v", back)
	}
}
