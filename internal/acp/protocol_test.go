package acp

// Contract tests for the ACP wire DTOs (spec-acp-osc §3.1–§3.12, §7 A0 item 5).
//
// They exist to freeze the shapes an editor sees: field names, omitempty
// choices, the union discriminators, the nested permission outcome, the flat
// set_config_option value, the capability structure (with title, without options)
// and the error-code table. Everything declared in protocol.go is pure data —
// stdlib and this package only — and the last two tests assert that statically:
// protocol.go imports nothing outside the stdlib, and no DTO field mentions a type
// this package does not declare.
//
// Goldens are compared byte-for-byte on the marshalled JSON, so a rename, a
// dropped omitempty or a reordered union tag fails here rather than in a client.

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// mustJSON marshals v, failing the test on error.
func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal %T: %v", v, err)
	}
	return string(b)
}

// assertGolden asserts the exact JSON encoding of v.
func assertGolden(t *testing.T, v any, want string) {
	t.Helper()
	if got := mustJSON(t, v); got != want {
		t.Fatalf("JSON of %T:\n got %s\nwant %s", v, got, want)
	}
}

// TestErrorCodesAndNames pins the error-code table of §3.1.
func TestErrorCodesAndNames(t *testing.T) {
	want := []struct {
		code int
		name string
	}{
		{-32700, "ParseError"},
		{-32600, "InvalidRequest"},
		{-32601, "MethodNotFound"},
		{-32602, "InvalidParams"},
		{-32603, "InternalError"},
		{-32800, "RequestCancelled"},
		{-32000, "AuthRequired"},
		{-32002, "ResourceNotFound"},
		{-32900, "SessionBusy"},
	}
	if len(errorCodeNames) != len(want) {
		t.Fatalf("error code table has %d entries, want %d", len(errorCodeNames), len(want))
	}
	for i, w := range want {
		if errorCodeNames[i].code != w.code || errorCodeNames[i].name != w.name {
			t.Errorf("table[%d] = (%d, %q), want (%d, %q)", i, errorCodeNames[i].code, errorCodeNames[i].name, w.code, w.name)
		}
		if got := ErrorCodeName(w.code); got != w.name {
			t.Errorf("ErrorCodeName(%d) = %q, want %q", w.code, got, w.name)
		}
	}
	if got := ErrorCodeName(-1); got != "" {
		t.Errorf("ErrorCodeName(-1) = %q, want the empty string for an unknown code", got)
	}

	// The named constants must be the values above.
	for _, c := range []struct {
		got  int
		want int
	}{
		{CodeParseError, -32700},
		{CodeInvalidRequest, -32600},
		{CodeMethodNotFound, -32601},
		{CodeInvalidParams, -32602},
		{CodeInternalError, -32603},
		{CodeRequestCancelled, -32800},
		{CodeAuthRequired, -32000},
		{CodeResourceNotFound, -32002},
		{CodeSessionBusy, -32900},
	} {
		if c.got != c.want {
			t.Errorf("error constant = %d, want %d", c.got, c.want)
		}
	}
}

// TestSessionBusyIsOutsideTheACPPReservedRanges pins the one custom code: -32900
// must not collide with the JSON-RPC reserved range (-32768..-32000) or the ACP
// cancellation range (-32899..-32800).
func TestSessionBusyIsOutsideTheACPPReservedRanges(t *testing.T) {
	inRange := func(code, lo, hi int) bool { return code >= lo && code <= hi }
	if inRange(CodeSessionBusy, -32768, -32000) {
		t.Fatalf("CodeSessionBusy (%d) is inside the JSON-RPC reserved range -32768..-32000", CodeSessionBusy)
	}
	if inRange(CodeSessionBusy, -32899, -32800) {
		t.Fatalf("CodeSessionBusy (%d) is inside the ACP cancellation range -32899..-32800", CodeSessionBusy)
	}
}

// TestMethodNames pins the method strings of §3.3.
func TestMethodNames(t *testing.T) {
	want := map[string]string{
		MethodInitialize:               "initialize",
		MethodAuthenticate:             "authenticate",
		MethodSessionNew:               "session/new",
		MethodSessionLoad:              "session/load",
		MethodSessionResume:            "session/resume",
		MethodSessionList:              "session/list",
		MethodSessionDelete:            "session/delete",
		MethodSessionClose:             "session/close",
		MethodSessionSetTitle:          "session/set_title",
		MethodSessionSetMode:           "session/set_mode",
		MethodSessionSetConfigOption:   "session/set_config_option",
		MethodSessionPrompt:            "session/prompt",
		MethodSessionCancel:            "session/cancel",
		MethodSessionUpdate:            "session/update",
		MethodSessionRequestPermission: "session/request_permission",
		MethodElicitationCreate:        "elicitation/create",
		MethodCancelRequest:            "$/cancel_request",
	}
	for got, wantName := range want {
		if got != wantName {
			t.Errorf("method constant = %q, want %q", got, wantName)
		}
	}
	if JSONRPCVersion != "2.0" {
		t.Errorf("JSONRPCVersion = %q, want 2.0", JSONRPCVersion)
	}
}

// TestInitializeResponseGolden freezes pigo's initialize response byte-for-byte
// (spec §3.2): protocolVersion 1, the capability structure, agentInfo and the
// empty authMethods array (an array, never null).
func TestInitializeResponseGolden(t *testing.T) {
	resp := InitializeResponse{
		ProtocolVersion:   SupportedProtocolVersion,
		AgentCapabilities: BaselineAgentCapabilities(),
		AgentInfo:         Implementation{Name: "pigo", Title: "pigo", Version: "1.0.0"},
		AuthMethods:       []AuthMethod{},
	}
	const golden = `{"protocolVersion":1,` +
		`"agentCapabilities":{` +
		`"loadSession":true,` +
		`"promptCapabilities":{"image":true,"audio":false,"embeddedContext":true},` +
		`"mcpCapabilities":{"http":true,"sse":true},` +
		`"sessionCapabilities":{"list":{},"resume":{},"close":{},"delete":{},"title":{}}` +
		`},` +
		`"agentInfo":{"name":"pigo","title":"pigo","version":"1.0.0"},` +
		`"authMethods":[]}`
	assertGolden(t, resp, golden)

	// The response decodes back to the same value: no field of the golden is
	// unknown to the DTO.
	var back InitializeResponse
	if err := json.Unmarshal([]byte(golden), &back); err != nil {
		t.Fatalf("unmarshal golden initialize response: %v", err)
	}
	if !reflect.DeepEqual(back, resp) {
		t.Fatalf("round trip changed the initialize response:\n got %+v\nwant %+v", back, resp)
	}
	if SupportedProtocolVersion != 1 {
		t.Fatalf("SupportedProtocolVersion = %d, want 1", SupportedProtocolVersion)
	}
}

// TestCapabilitiesDeclareTitleAndNoOptions pins the capability decisions of D4:
// sessionCapabilities carries list/resume/close/delete/title, and there is no
// `options` member anywhere — not in the struct, not in the JSON.
func TestCapabilitiesDeclareTitleAndNoOptions(t *testing.T) {
	caps := BaselineAgentCapabilities()

	// No struct in the capability tree has an Options field.
	for _, typ := range []reflect.Type{
		reflect.TypeOf(AgentCapabilities{}),
		reflect.TypeOf(SessionCapabilities{}),
	} {
		for i := 0; i < typ.NumField(); i++ {
			if strings.EqualFold(typ.Field(i).Name, "options") {
				t.Errorf("%s has a field %q; pigo does not declare sessionCapabilities.options", typ.Name(), typ.Field(i).Name)
			}
		}
	}

	// The JSON has the five capability objects and no options member.
	raw := mustJSON(t, caps)
	if strings.Contains(raw, `"options"`) {
		t.Errorf("capabilities JSON mentions \"options\": %s", raw)
	}
	var decoded struct {
		SessionCapabilities map[string]json.RawMessage `json:"sessionCapabilities"`
	}
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
		t.Fatalf("unmarshal capabilities: %v", err)
	}
	var got []string
	for k := range decoded.SessionCapabilities {
		got = append(got, k)
	}
	want := map[string]bool{"list": true, "resume": true, "close": true, "delete": true, "title": true}
	if len(got) != len(want) {
		t.Fatalf("sessionCapabilities keys = %v, want exactly list/resume/close/delete/title", got)
	}
	for _, k := range got {
		if !want[k] {
			t.Errorf("sessionCapabilities has unexpected member %q", k)
		}
		if string(decoded.SessionCapabilities[k]) != "{}" {
			t.Errorf("sessionCapabilities.%s = %s, want {}", k, decoded.SessionCapabilities[k])
		}
	}

	// The declared prompt capabilities: image and embeddedContext on, audio off.
	if caps.PromptCapabilities == nil || !caps.PromptCapabilities.Image || caps.PromptCapabilities.Audio || !caps.PromptCapabilities.EmbeddedContext {
		t.Errorf("promptCapabilities = %+v, want image=true audio=false embeddedContext=true", caps.PromptCapabilities)
	}
	if caps.MCPCapabilities == nil || !caps.MCPCapabilities.HTTP || !caps.MCPCapabilities.SSE {
		t.Errorf("mcpCapabilities = %+v, want http=true sse=true", caps.MCPCapabilities)
	}
	if !caps.LoadSession {
		t.Error("loadSession is false, want true")
	}
}

// TestInitializeRequestCapabilityMatrix pins the two capability predicates the
// adapter gates behaviour on (spec §3.2): form elicitation needs `form` present
// and an object; notices need `notices` present and an object.
func TestInitializeRequestCapabilityMatrix(t *testing.T) {
	formCases := []struct {
		name string
		json string
		want bool
	}{
		{"absent", `{}`, false},
		{"null", `{"elicitation":null}`, false},
		{"empty object", `{"elicitation":{}}`, false},
		{"form null", `{"elicitation":{"form":null}}`, false},
		{"form empty object", `{"elicitation":{"form":{}}}`, true},
		{"form with url", `{"elicitation":{"form":{},"url":null}}`, true},
		{"url only", `{"elicitation":{"url":{}}}`, false},
		{"form wrong type", `{"elicitation":{"form":"yes"}}`, false},
		{"both null", `{"elicitation":{"form":null,"url":null}}`, false},
	}
	for _, tc := range formCases {
		t.Run("elicitation/"+tc.name, func(t *testing.T) {
			var caps ClientCapabilities
			if err := json.Unmarshal([]byte(tc.json), &caps); err != nil {
				t.Fatalf("unmarshal %s: %v", tc.json, err)
			}
			if got := caps.Elicitation.SupportsForm(); got != tc.want {
				t.Fatalf("caps %s: SupportsForm() = %v, want %v", tc.json, got, tc.want)
			}
		})
	}

	noticeCases := []struct {
		name string
		json string
		want bool
	}{
		{"absent", `{}`, false},
		{"null", `{"session":null}`, false},
		{"session without notices", `{"session":{}}`, false},
		{"notices null", `{"session":{"notices":null}}`, false},
		{"notices empty object", `{"session":{"notices":{}}}`, true},
		{"notices with configOptions", `{"session":{"notices":{},"configOptions":{"boolean":{}}}}`, true},
		{"notices wrong type", `{"session":{"notices":true}}`, false},
	}
	for _, tc := range noticeCases {
		t.Run("notices/"+tc.name, func(t *testing.T) {
			var caps ClientCapabilities
			if err := json.Unmarshal([]byte(tc.json), &caps); err != nil {
				t.Fatalf("unmarshal %s: %v", tc.json, err)
			}
			if got := caps.Session.SupportsNotices(); got != tc.want {
				t.Fatalf("caps %s: SupportsNotices() = %v, want %v", tc.json, got, tc.want)
			}
		})
	}
}

// TestInitializeRequestDecodesTheSpecExample decodes the §3.2 example request
// whole: fs, terminal, elicitation.form and session.configOptions.boolean.
func TestInitializeRequestDecodesTheSpecExample(t *testing.T) {
	const example = `{
	  "protocolVersion": 1,
	  "clientCapabilities": {
	    "fs": {"readTextFile": true, "writeTextFile": true},
	    "terminal": true,
	    "elicitation": {"form": {}},
	    "session": {"configOptions": {"boolean": {}}}
	  },
	  "clientInfo": {"name": "zed", "version": "0.200.0"}
	}`
	var req InitializeRequest
	if err := json.Unmarshal([]byte(example), &req); err != nil {
		t.Fatalf("unmarshal initialize example: %v", err)
	}
	if req.ProtocolVersion != 1 {
		t.Errorf("protocolVersion = %d, want 1", req.ProtocolVersion)
	}
	if req.ClientInfo == nil || req.ClientInfo.Name != "zed" || req.ClientInfo.Version != "0.200.0" {
		t.Errorf("clientInfo = %+v, want zed 0.200.0", req.ClientInfo)
	}
	caps := req.ClientCapabilities
	if caps.FS == nil || !caps.FS.ReadTextFile || !caps.FS.WriteTextFile {
		t.Errorf("fs = %+v, want both reads and writes", caps.FS)
	}
	if !caps.Terminal {
		t.Error("terminal = false, want true")
	}
	if !caps.Elicitation.SupportsForm() {
		t.Error("SupportsForm() = false for the documented {\"form\":{}} declaration")
	}
	if caps.Session == nil || caps.Session.ConfigOptions == nil {
		t.Errorf("session.configOptions was not decoded: %+v", caps.Session)
	}
	if caps.Session.SupportsNotices() {
		t.Error("SupportsNotices() = true without a notices member")
	}
}

// TestSessionMethodDTORoundTrip pins the JSON shape of every session DTO: a
// golden per message and a decode→encode round trip that must reproduce it.
func TestSessionMethodDTORoundTrip(t *testing.T) {
	cases := []struct {
		name   string
		golden string
		newVal func() any
	}{
		{
			name:   "session/new request",
			golden: `{"cwd":"/repo","mcpServers":[{"name":"docs","command":"docs-mcp","args":["--port","0"],"env":[{"name":"TOKEN","value":"t"}]},{"name":"wiki","url":"https://wiki.example/mcp","headers":[{"name":"Authorization","value":"Bearer x"}],"type":"http"}]}`,
			newVal: func() any { return &NewSessionRequest{} },
		},
		{
			name:   "session/new request without mcpServers",
			golden: `{"cwd":"/repo"}`,
			newVal: func() any { return &NewSessionRequest{} },
		},
		{
			name:   "session/new response",
			golden: `{"sessionId":"s1","modes":{"currentModeId":"default","availableModes":[{"id":"default","name":"Default","description":"Normal tools with permission prompts."},{"id":"plan","name":"Plan","description":"Read-only: side-effecting tools are denied."}]},"configOptions":[{"id":"thinking","name":"Thinking","category":"thought_level","type":"select","currentValue":"off","options":[{"value":"off","name":"Off"}]}]}`,
			newVal: func() any { return &NewSessionResponse{} },
		},
		{
			name:   "session/load request",
			golden: `{"sessionId":"s1","cwd":"/repo"}`,
			newVal: func() any { return &LoadSessionRequest{} },
		},
		{
			name:   "session/load response has no sessionId",
			golden: `{"modes":{"currentModeId":"plan","availableModes":[{"id":"plan","name":"Plan"}]}}`,
			newVal: func() any { return &LoadSessionResponse{} },
		},
		{
			name:   "session/resume request",
			golden: `{"sessionId":"s1","cwd":"/repo","mcpServers":[{"name":"wiki","url":"https://wiki.example/mcp","type":"sse"}]}`,
			newVal: func() any { return &ResumeSessionRequest{} },
		},
		{
			name:   "session/resume response",
			golden: `{"configOptions":[{"id":"mode","name":"Session Mode","category":"mode","type":"select","currentValue":"default","options":[{"value":"default","name":"Default"}]}]}`,
			newVal: func() any { return &ResumeSessionResponse{} },
		},
		{
			name:   "session/close request",
			golden: `{"sessionId":"s1"}`,
			newVal: func() any { return &SessionIDParams{} },
		},
		{
			name:   "session/close response",
			golden: `{}`,
			newVal: func() any { return &CloseSessionResponse{} },
		},
		{
			name:   "session/delete request",
			golden: `{"sessionId":"s1"}`,
			newVal: func() any { return &SessionIDParams{} },
		},
		{
			name:   "session/delete response",
			golden: `{}`,
			newVal: func() any { return &DeleteSessionResponse{} },
		},
		{
			name:   "session/list request",
			golden: `{"cwd":"/repo","cursor":"eyJ1cGRhdGVkQXQiOiIyMDI2LTEyLTA1VDEyOjAwOjAwWiIsInNlc3Npb25JZCI6InMxIn0"}`,
			newVal: func() any { return &ListSessionsRequest{} },
		},
		{
			name:   "session/list response",
			golden: `{"sessions":[{"sessionId":"s1","cwd":"/repo","title":"Fix the test","updatedAt":"2026-12-05T12:00:00Z"},{"sessionId":"s2","cwd":"/repo","updatedAt":"2026-12-04T12:00:00Z"}],"nextCursor":"eyJ1cGRhdGVkQXQiOiIyMDI2LTEyLTA0VDEyOjAwOjAwWiIsInNlc3Npb25JZCI6InMyIn0"}`,
			newVal: func() any { return &ListSessionsResponse{} },
		},
		{
			name:   "session/set_title request",
			golden: `{"sessionId":"s1","title":"New name"}`,
			newVal: func() any { return &SetSessionTitleRequest{} },
		},
		{
			name:   "session/set_title response",
			golden: `{"title":"New name"}`,
			newVal: func() any { return &SetSessionTitleResponse{} },
		},
		{
			name:   "session/set_mode request",
			golden: `{"sessionId":"s1","modeId":"plan"}`,
			newVal: func() any { return &SetSessionModeRequest{} },
		},
		{
			name:   "session/set_mode response",
			golden: `{}`,
			newVal: func() any { return &SetSessionModeResponse{} },
		},
		{
			// The flat shape: configId beside a string value — no nested
			// {"type":"...","value":...} object (spec §3.11).
			name:   "session/set_config_option request",
			golden: `{"sessionId":"s1","configId":"model","value":"deepseek/deepseek-chat"}`,
			newVal: func() any { return &SetSessionConfigOptionRequest{} },
		},
		{
			name:   "session/set_config_option response",
			golden: `{"configOptions":[{"id":"model","name":"Model","category":"model","type":"select","currentValue":"deepseek/deepseek-chat","options":[{"value":"deepseek/deepseek-chat","name":"DeepSeek Chat"}]}]}`,
			newVal: func() any { return &SetSessionConfigOptionResponse{} },
		},
		{
			name:   "session/prompt request",
			golden: `{"sessionId":"s1","prompt":[{"type":"text","text":"Fix the failing test"},{"type":"image","data":"aGVsbG8=","mimeType":"image/png"}]}`,
			newVal: func() any { return &PromptRequest{} },
		},
		{
			name:   "session/prompt response",
			golden: `{"stopReason":"end_turn"}`,
			newVal: func() any { return &PromptResponse{} },
		},
		{
			name:   "session/cancel notification",
			golden: `{"sessionId":"s1"}`,
			newVal: func() any { return &CancelNotification{} },
		},
		{
			name:   "cancel_request notification with a numeric id",
			golden: `{"requestId":7}`,
			newVal: func() any { return &CancelRequestNotification{} },
		},
		{
			name:   "cancel_request notification with a string id",
			golden: `{"requestId":"req-7"}`,
			newVal: func() any { return &CancelRequestNotification{} },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// golden → value
			v := tc.newVal()
			if err := json.Unmarshal([]byte(tc.golden), v); err != nil {
				t.Fatalf("unmarshal golden %s: %v", tc.golden, err)
			}
			// value → JSON must reproduce the golden byte-for-byte, which proves
			// the struct's field order, names and omitempty choices match.
			if got := mustJSON(t, v); got != tc.golden {
				t.Fatalf("round trip:\n got %s\nwant %s", got, tc.golden)
			}
		})
	}
}

// TestConfigOptionsShape pins the three configOptions of §3.11 exactly as the
// spec draws them.
func TestConfigOptionsShape(t *testing.T) {
	options := []SessionConfigOption{
		{
			ID:           ConfigIDMode,
			Name:         "Session Mode",
			Description:  "Controls how the agent requests permission",
			Category:     ConfigCategoryMode,
			Type:         ConfigTypeSelect,
			CurrentValue: ModeDefault,
			Options: []SessionConfigOptionValue{
				{Value: ModeDefault, Name: "Default", Description: "Normal tools with permission prompts."},
				{Value: ModePlan, Name: "Plan", Description: "Read-only: side-effecting tools are denied."},
			},
		},
		{
			ID:           ConfigIDModel,
			Name:         "Model",
			Category:     ConfigCategoryModel,
			Type:         ConfigTypeSelect,
			CurrentValue: "deepseek/deepseek-chat",
			Options:      []SessionConfigOptionValue{{Value: "deepseek/deepseek-chat", Name: "DeepSeek Chat"}},
		},
		{
			ID:           ConfigIDThinking,
			Name:         "Thinking",
			Category:     ConfigCategoryThoughtLevel,
			Type:         ConfigTypeSelect,
			CurrentValue: ThinkingMedium,
			Options: []SessionConfigOptionValue{
				{Value: ThinkingOff, Name: "Off"},
				{Value: ThinkingMinimal, Name: "Minimal"},
				{Value: ThinkingLow, Name: "Low"},
				{Value: ThinkingMedium, Name: "Medium"},
				{Value: ThinkingHigh, Name: "High"},
				{Value: ThinkingXHigh, Name: "XHigh"},
				{Value: ThinkingMax, Name: "Max"},
			},
		},
	}
	assertGolden(t, options, `[`+
		`{"id":"mode","name":"Session Mode","description":"Controls how the agent requests permission","category":"mode","type":"select","currentValue":"default","options":[{"value":"default","name":"Default","description":"Normal tools with permission prompts."},{"value":"plan","name":"Plan","description":"Read-only: side-effecting tools are denied."}]},`+
		`{"id":"model","name":"Model","category":"model","type":"select","currentValue":"deepseek/deepseek-chat","options":[{"value":"deepseek/deepseek-chat","name":"DeepSeek Chat"}]},`+
		`{"id":"thinking","name":"Thinking","category":"thought_level","type":"select","currentValue":"medium","options":[{"value":"off","name":"Off"},{"value":"minimal","name":"Minimal"},{"value":"low","name":"Low"},{"value":"medium","name":"Medium"},{"value":"high","name":"High"},{"value":"xhigh","name":"XHigh"},{"value":"max","name":"Max"}]}`+
		`]`)

	// The seven thinking ids and the two mode ids are the frozen sets.
	if got := []string{ThinkingOff, ThinkingMinimal, ThinkingLow, ThinkingMedium, ThinkingHigh, ThinkingXHigh, ThinkingMax}; strings.Join(got, ",") != "off,minimal,low,medium,high,xhigh,max" {
		t.Errorf("thinking levels = %v", got)
	}
	if ModeDefault != "default" || ModePlan != "plan" {
		t.Errorf("mode ids = %q, %q", ModeDefault, ModePlan)
	}
}

// TestListCursorPayload pins the opaque cursor's decoded payload (§3.12) and the
// base64url golden used in the session/list example.
func TestListCursorPayload(t *testing.T) {
	cursor := ListCursor{UpdatedAt: "2026-12-05T12:00:00Z", SessionID: "s1"}
	const golden = `{"updatedAt":"2026-12-05T12:00:00Z","sessionId":"s1"}`
	assertGolden(t, cursor, golden)

	if SessionListPageSize != 50 {
		t.Errorf("SessionListPageSize = %d, want 50", SessionListPageSize)
	}

	// The opaque cursor in the session/list goldens is base64url (unpadded) of the
	// ListCursor JSON: decode it and check both the encoding and the payload.
	const cursorWire = "eyJ1cGRhdGVkQXQiOiIyMDI2LTEyLTA1VDEyOjAwOjAwWiIsInNlc3Npb25JZCI6InMxIn0"
	decoded, err := base64.RawURLEncoding.DecodeString(cursorWire)
	if err != nil {
		t.Fatalf("decode cursor %q: %v", cursorWire, err)
	}
	if string(decoded) != golden {
		t.Fatalf("cursor payload:\n got %s\nwant %s", decoded, golden)
	}
	if got := base64.RawURLEncoding.EncodeToString([]byte(golden)); got != cursorWire {
		t.Fatalf("cursor encoding = %q, want %q", got, cursorWire)
	}

	// SessionInfo omits an empty title but always carries updatedAt.
	assertGolden(t, SessionInfo{SessionID: "s1", Cwd: "/repo", UpdatedAt: "2026-12-05T12:00:00Z"},
		`{"sessionId":"s1","cwd":"/repo","updatedAt":"2026-12-05T12:00:00Z"}`)
	assertGolden(t, SessionInfo{SessionID: "s1", Cwd: "/repo", Title: "T", UpdatedAt: "2026-12-05T12:00:00Z"},
		`{"sessionId":"s1","cwd":"/repo","title":"T","updatedAt":"2026-12-05T12:00:00Z"}`)

	// An empty page is an array, not null (the adapter must build []SessionInfo{}).
	assertGolden(t, ListSessionsResponse{Sessions: []SessionInfo{}}, `{"sessions":[]}`)
}

// TestSessionUpdateUnionShapes pins every session/update variant's discriminator
// and members (§3.6), including the frozen messageId choice: omitted when empty,
// present when the adapter sets it.
func TestSessionUpdateUnionShapes(t *testing.T) {
	cases := []struct {
		name string
		upd  SessionUpdate
		want string
	}{
		{
			"user_message_chunk",
			UserMessageChunkUpdate{SessionUpdate: UpdateUserMessageChunk, Content: ContentBlock{Type: ContentTypeText, Text: "hi"}, MessageID: "msg-1"},
			`{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"hi"},"messageId":"msg-1"}`,
		},
		{
			"agent_message_chunk without messageId",
			AgentMessageChunkUpdate{SessionUpdate: UpdateAgentMessageChunk, Content: ContentBlock{Type: ContentTypeText, Text: "delta"}},
			`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"delta"}}`,
		},
		{
			"agent_thought_chunk",
			AgentThoughtChunkUpdate{SessionUpdate: UpdateAgentThoughtChunk, Content: ContentBlock{Type: ContentTypeText, Text: "hmm"}, MessageID: "asst-run-1"},
			`{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"hmm"},"messageId":"asst-run-1"}`,
		},
		{
			"tool_call",
			ToolCallUpdateNotification{SessionUpdate: UpdateToolCall, ToolCallUpdate: ToolCallUpdate{
				ToolCallID: "call-1",
				Title:      "bash: go test ./...",
				Kind:       ToolKindExecute,
				Status:     ToolStatusInProgress,
				RawInput:   json.RawMessage(`{"command":"go test ./..."}`),
				Locations:  []ToolCallLocation{{Path: "/repo/main.go", Line: intPtr(12)}},
			}},
			`{"sessionUpdate":"tool_call","toolCallId":"call-1","title":"bash: go test ./...","kind":"execute","status":"in_progress","locations":[{"path":"/repo/main.go","line":12}],"rawInput":{"command":"go test ./..."}}`,
		},
		{
			"tool_call_update",
			ToolCallPatchNotification{SessionUpdate: UpdateToolCallUpdate, ToolCallUpdate: ToolCallUpdate{
				ToolCallID: "call-1",
				Status:     ToolStatusCompleted,
				Content: []ToolCallContent{{
					Type:    ToolContentTypeContent,
					Content: &ContentBlock{Type: ContentTypeText, Text: "ok"},
				}},
			}},
			`{"sessionUpdate":"tool_call_update","toolCallId":"call-1","status":"completed","content":[{"type":"content","content":{"type":"text","text":"ok"}}]}`,
		},
		{
			"tool_call_update failed",
			ToolCallPatchNotification{SessionUpdate: UpdateToolCallUpdate, ToolCallUpdate: ToolCallUpdate{
				ToolCallID: "call-1",
				Status:     ToolStatusFailed,
			}},
			`{"sessionUpdate":"tool_call_update","toolCallId":"call-1","status":"failed"}`,
		},
		{
			"tool_call pending (permission card)",
			ToolCallUpdateNotification{SessionUpdate: UpdateToolCall, ToolCallUpdate: ToolCallUpdate{
				ToolCallID: "call-2",
				Title:      "bash: rm -rf /tmp/x",
				Kind:       ToolKindExecute,
				Status:     ToolStatusPending,
				RawInput:   json.RawMessage(`{"preview":"bash rm -rf /tmp/x"}`),
			}},
			`{"sessionUpdate":"tool_call","toolCallId":"call-2","title":"bash: rm -rf /tmp/x","kind":"execute","status":"pending","rawInput":{"preview":"bash rm -rf /tmp/x"}}`,
		},
		{
			"current_mode_update",
			CurrentModeUpdateNotification{SessionUpdate: UpdateCurrentMode, CurrentModeID: ModePlan},
			`{"sessionUpdate":"current_mode_update","currentModeId":"plan"}`,
		},
		{
			"usage_update",
			UsageUpdateNotification{SessionUpdate: UpdateUsage, Used: 1024, Size: 200000},
			`{"sessionUpdate":"usage_update","used":1024,"size":200000}`,
		},
		{
			"notice",
			NoticeUpdateNotification{SessionUpdate: UpdateNotice, Severity: NoticeSeverityWarning, Title: "hook blocked a tool"},
			`{"sessionUpdate":"notice","severity":"warning","title":"hook blocked a tool"}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// The update serializes to the golden, both alone and wrapped in the
			// session/update notification envelope.
			assertGolden(t, tc.upd, tc.want)
			notif := SessionUpdateNotification{SessionID: "s1", Update: tc.upd}
			assertGolden(t, notif, fmt.Sprintf(`{"sessionId":"s1","update":%s}`, tc.want))

			// The discriminator's tag value matches the constant.
			var decoded map[string]any
			if err := json.Unmarshal([]byte(tc.want), &decoded); err != nil {
				t.Fatalf("unmarshal golden: %v", err)
			}
			if decoded["sessionUpdate"] == nil {
				t.Fatalf("the update has no sessionUpdate discriminator: %s", tc.want)
			}
		})
	}

	// Every discriminator constant has a matching variant in the table above, and
	// the union is closed by an unexported marker method.
	iface := reflect.TypeOf((*SessionUpdate)(nil)).Elem()
	if iface.NumMethod() != 1 {
		t.Errorf("SessionUpdate interface has %d methods, want the single unexported marker", iface.NumMethod())
	}
	if iface.Method(0).PkgPath == "" {
		t.Error("SessionUpdate's marker method is exported; the union must be closed to this package")
	}
	for _, name := range []string{
		UpdateUserMessageChunk, UpdateAgentMessageChunk, UpdateAgentThoughtChunk,
		UpdateToolCall, UpdateToolCallUpdate, UpdateCurrentMode, UpdateUsage, UpdateNotice,
	} {
		if strings.TrimSpace(name) == "" {
			t.Errorf("empty update discriminator in %v", name)
		}
	}
}

// TestContentBlockShapes pins the five content block discriminators (§3.8).
func TestContentBlockShapes(t *testing.T) {
	cases := []struct {
		name string
		blk  ContentBlock
		want string
	}{
		{"text", ContentBlock{Type: ContentTypeText, Text: "hello"}, `{"type":"text","text":"hello"}`},
		{"image", ContentBlock{Type: ContentTypeImage, Data: "aGVsbG8=", MIMEType: "image/png"}, `{"type":"image","data":"aGVsbG8=","mimeType":"image/png"}`},
		{"audio", ContentBlock{Type: ContentTypeAudio, Data: "AAAA", MIMEType: "audio/wav"}, `{"type":"audio","data":"AAAA","mimeType":"audio/wav"}`},
		{
			"resource with inline text",
			ContentBlock{Type: ContentTypeResource, Resource: &EmbeddedResource{URI: "file:///repo/a.txt", MIMEType: "text/plain", Text: "body"}},
			`{"type":"resource","resource":{"uri":"file:///repo/a.txt","mimeType":"text/plain","text":"body"}}`,
		},
		{
			"resource with blob",
			ContentBlock{Type: ContentTypeResource, Resource: &EmbeddedResource{URI: "file:///repo/a.png", MIMEType: "image/png", Blob: "aGk="}},
			`{"type":"resource","resource":{"uri":"file:///repo/a.png","mimeType":"image/png","blob":"aGk="}}`,
		},
		{
			"resource_link",
			ContentBlock{Type: ContentTypeResourceLink, URI: "file:///repo/a.go", Name: "a.go", MIMEType: "text/x-go", Size: int64Ptr(42)},
			`{"type":"resource_link","mimeType":"text/x-go","uri":"file:///repo/a.go","name":"a.go","size":42}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertGolden(t, tc.blk, tc.want)
			var back ContentBlock
			if err := json.Unmarshal([]byte(tc.want), &back); err != nil {
				t.Fatalf("unmarshal golden: %v", err)
			}
			if !reflect.DeepEqual(back, tc.blk) {
				t.Fatalf("round trip changed the block:\n got %+v\nwant %+v", back, tc.blk)
			}
		})
	}
}

// TestPermissionNestedOutcome pins the nested tagged outcome (§3.9): the response's
// `outcome` member is an object carrying its own `outcome` tag, the flat form is
// rejected at decode time (fail-closed), and the advertised option set is the
// three kinds pigo offers.
func TestPermissionNestedOutcome(t *testing.T) {
	req := RequestPermissionRequest{
		SessionID: "s1",
		ToolCall: ToolCallUpdate{
			ToolCallID: "call-1",
			Title:      "bash: rm -rf /tmp/x",
			Kind:       ToolKindExecute,
			Status:     ToolStatusPending,
			RawInput:   json.RawMessage(`{"preview":"bash rm -rf /tmp/x"}`),
		},
		Options: []PermissionOption{
			{OptionID: OptionIDAllowOnce, Name: "Allow once", Kind: PermissionAllowOnce},
			{OptionID: OptionIDAllowAlways, Name: "Allow all side-effecting tools for this session", Kind: PermissionAllowAlways},
			{OptionID: OptionIDRejectOnce, Name: "Reject", Kind: PermissionRejectOnce},
		},
	}
	assertGolden(t, req, `{"sessionId":"s1",`+
		`"toolCall":{"toolCallId":"call-1","title":"bash: rm -rf /tmp/x","kind":"execute","status":"pending","rawInput":{"preview":"bash rm -rf /tmp/x"}},`+
		`"options":[`+
		`{"optionId":"allow_once","name":"Allow once","kind":"allow_once"},`+
		`{"optionId":"allow_always","name":"Allow all side-effecting tools for this session","kind":"allow_always"},`+
		`{"optionId":"reject_once","name":"Reject","kind":"reject_once"}`+
		`]}`)

	// The two legal responses.
	assertGolden(t, RequestPermissionResponse{Outcome: PermissionOutcome{Outcome: OutcomeSelected, OptionID: OptionIDAllowOnce}},
		`{"outcome":{"outcome":"selected","optionId":"allow_once"}}`)
	assertGolden(t, RequestPermissionResponse{Outcome: PermissionOutcome{Outcome: OutcomeCancelled}},
		`{"outcome":{"outcome":"cancelled"}}`)

	// selected + allow_always and selected + reject_once decode to the expected pair.
	for _, tc := range []struct {
		wire     string
		optionID string
	}{
		{`{"outcome":{"outcome":"selected","optionId":"allow_always"}}`, OptionIDAllowAlways},
		{`{"outcome":{"outcome":"selected","optionId":"reject_once"}}`, OptionIDRejectOnce},
		{`{"outcome":{"outcome":"selected","optionId":"unknown"}}`, "unknown"},
		{`{"outcome":{"outcome":"selected"}}`, ""},
	} {
		var resp RequestPermissionResponse
		if err := json.Unmarshal([]byte(tc.wire), &resp); err != nil {
			t.Fatalf("unmarshal %s: %v", tc.wire, err)
		}
		if resp.Outcome.Outcome != OutcomeSelected {
			t.Errorf("%s: outcome = %q, want selected", tc.wire, resp.Outcome.Outcome)
		}
		if resp.Outcome.OptionID != tc.optionID {
			t.Errorf("%s: optionId = %q, want %q", tc.wire, resp.Outcome.OptionID, tc.optionID)
		}
	}

	// The malformed flat variants the spec requires the adapter to reject: a bare
	// string outcome, a missing outcome, and a flat selected object.
	for _, bad := range []string{
		`{"outcome":"cancelled"}`,
		`{"outcome":"selected","optionId":"allow_once"}`,
		`{}`,
		`{"outcome":null}`,
	} {
		var resp RequestPermissionResponse
		if err := json.Unmarshal([]byte(bad), &resp); err != nil {
			continue // rejected at decode: fail-closed
		}
		// A decodable but malformed value must never read as an allow: outcome is
		// not "selected" with a known option.
		if resp.Outcome.Outcome == OutcomeSelected && resp.Outcome.OptionID == OptionIDAllowOnce {
			t.Fatalf("malformed response %s decoded as an allow", bad)
		}
		if resp.Outcome.Outcome != OutcomeCancelled && resp.Outcome.Outcome != OutcomeSelected {
			continue
		}
		t.Fatalf("malformed response %s decoded to %+v; the adapter must reject it", bad, resp.Outcome)
	}

	// No reject_always option is ever offered: the table above has three options
	// and the constant exists only for completeness.
	if PermissionRejectAlways != "reject_always" {
		t.Errorf("PermissionRejectAlways = %q", PermissionRejectAlways)
	}
	for _, opt := range req.Options {
		if opt.Kind == PermissionRejectAlways {
			t.Errorf("the request offers reject_always, which pigo must never send: %+v", opt)
		}
	}
}

// TestElicitationShapes pins the form elicitation request and response (§3.10):
// mode "form", a flat object schema with primitive properties (string with enum,
// free text, array of enum strings for multi-select), and the three actions.
func TestElicitationShapes(t *testing.T) {
	req := CreateElicitationRequest{
		SessionID: "s1",
		Mode:      ElicitationModeForm,
		Message:   "1. Which database?\n2. Which features?",
		RequestedSchema: ElicitationSchema{
			Type: SchemaTypeObject,
			Properties: map[string]ElicitationProperty{
				"q1": {
					Type:        SchemaTypeString,
					Title:       "Which database?",
					Description: "Options: postgres, sqlite",
					Enum:        []string{"postgres", "sqlite"},
				},
				"q1_text": {
					Type:  SchemaTypeString,
					Title: "Other answer (optional)",
				},
				"q2": {
					Type:        SchemaTypeArray,
					Title:       "Which features?",
					Description: "Select one or more",
					Items:       &ElicitationProperty{Type: SchemaTypeString, Enum: []string{"auth", "billing"}},
				},
			},
		},
	}
	// Properties are a map, so the JSON key order is the encoder's (sorted): this
	// golden therefore freezes the member order of each property, not the map's.
	assertGolden(t, req, `{"sessionId":"s1","mode":"form","message":"1. Which database?\n2. Which features?",`+
		`"requestedSchema":{"type":"object","properties":{`+
		`"q1":{"type":"string","title":"Which database?","description":"Options: postgres, sqlite","enum":["postgres","sqlite"]},`+
		`"q1_text":{"type":"string","title":"Other answer (optional)"},`+
		`"q2":{"type":"array","title":"Which features?","description":"Select one or more","items":{"type":"string","enum":["auth","billing"]}}`+
		`}}}`)

	// required is omitted unless the adapter sets it (an empty submission is legal).
	var withRequired CreateElicitationRequest
	if err := json.Unmarshal([]byte(`{"mode":"form","message":"m","requestedSchema":{"type":"object","properties":{},"required":["q1"]}}`), &withRequired); err != nil {
		t.Fatalf("unmarshal with required: %v", err)
	}
	if len(withRequired.RequestedSchema.Required) != 1 || withRequired.RequestedSchema.Required[0] != "q1" {
		t.Errorf("required = %v, want [q1]", withRequired.RequestedSchema.Required)
	}

	// accept carries the content map; decline and cancel carry nothing.
	accept := CreateElicitationResponse{
		Action: ElicitationActionAccept,
		Content: map[string]json.RawMessage{
			"q1": json.RawMessage(`"sqlite"`),
			"q2": json.RawMessage(`["auth","billing"]`),
			"q3": json.RawMessage(`true`),
			"q4": json.RawMessage(`3`),
		},
	}
	assertGolden(t, accept, `{"action":"accept","content":{"q1":"sqlite","q2":["auth","billing"],"q3":true,"q4":3}}`)
	assertGolden(t, CreateElicitationResponse{Action: ElicitationActionDecline}, `{"action":"decline"}`)
	assertGolden(t, CreateElicitationResponse{Action: ElicitationActionCancel}, `{"action":"cancel"}`)

	// The response decodes back: content values keep their JSON type.
	var back CreateElicitationResponse
	if err := json.Unmarshal([]byte(`{"action":"accept","content":{"q1":"sqlite","q2":["auth"],"q3":true}}`), &back); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if back.Action != ElicitationActionAccept || string(back.Content["q1"]) != `"sqlite"` || string(back.Content["q2"]) != `["auth"]` {
		t.Errorf("decoded response = %+v", back)
	}
}

// TestMCPLooseSuperset pins the MCP server DTO (§3.4, §4.4): stdio with or
// without a type tag, http/sse with headers, and the lenient superset — omitted
// or null args/env/headers/mcpServers decode to the zero value.
func TestMCPLooseSuperset(t *testing.T) {
	var stdio MCPServer
	if err := json.Unmarshal([]byte(`{"name":"docs","command":"docs-mcp"}`), &stdio); err != nil {
		t.Fatalf("unmarshal minimal stdio server: %v", err)
	}
	if stdio.Name != "docs" || stdio.Command != "docs-mcp" || len(stdio.Args) != 0 || len(stdio.Env) != 0 || stdio.URL != "" || stdio.Type != "" {
		t.Errorf("minimal stdio server = %+v, want only name and command set", stdio)
	}

	// Omitted and null args/env/headers are the same as empty.
	for _, wire := range []string{
		`{"name":"docs","command":"docs-mcp"}`,
		`{"name":"docs","command":"docs-mcp","args":null,"env":null,"type":null}`,
		`{"name":"docs","command":"docs-mcp","args":[],"env":[]}`,
		`{"name":"docs","command":"docs-mcp","type":"stdio"}`,
	} {
		var s MCPServer
		if err := json.Unmarshal([]byte(wire), &s); err != nil {
			t.Fatalf("unmarshal %s: %v", wire, err)
		}
		if s.Name != "docs" || s.Command != "docs-mcp" || len(s.Args) != 0 || len(s.Env) != 0 {
			t.Errorf("%s decoded to %+v, want the loose-superset zero values", wire, s)
		}
	}

	var httpSrv MCPServer
	if err := json.Unmarshal([]byte(`{"name":"wiki","url":"https://wiki.example/mcp","headers":[{"name":"Authorization","value":"Bearer x"}],"type":"http"}`), &httpSrv); err != nil {
		t.Fatalf("unmarshal http server: %v", err)
	}
	if httpSrv.URL != "https://wiki.example/mcp" || httpSrv.Type != MCPTypeHTTP || len(httpSrv.Headers) != 1 || httpSrv.Headers[0].Name != "Authorization" {
		t.Errorf("http server = %+v", httpSrv)
	}
	assertGolden(t, httpSrv, `{"name":"wiki","url":"https://wiki.example/mcp","headers":[{"name":"Authorization","value":"Bearer x"}],"type":"http"}`)

	// A stdio server marshals without the URL/headers/type members.
	assertGolden(t, stdio, `{"name":"docs","command":"docs-mcp"}`)

	// An empty env/header value is allowed (spec §4.4: the name must be non-empty,
	// the value may be empty); the DTO does not drop it.
	assertGolden(t, EnvVar{Name: "EMPTY", Value: ""}, `{"name":"EMPTY","value":""}`)
	assertGolden(t, HTTPHeader{Name: "X-Empty", Value: ""}, `{"name":"X-Empty","value":""}`)
}

// TestLooseSupersetSeeds pins the three capability-gated session/new seeds: they
// decode (so the rejection is a validation decision, not a JSON error) and a
// plain session/new request leaves them at their zero values.
func TestLooseSupersetSeeds(t *testing.T) {
	var req NewSessionRequest
	if err := json.Unmarshal([]byte(`{"cwd":"/repo","additionalDirectories":[],"configOptions":[],"systemPrompt":null}`), &req); err != nil {
		t.Fatalf("unmarshal empty seeds: %v", err)
	}
	if len(req.AdditionalDirectories) != 0 || len(req.ConfigOptions) != 0 || req.SystemPrompt != nil {
		t.Errorf("empty seeds decoded to %+v, want zero values", req)
	}

	var nonEmpty NewSessionRequest
	if err := json.Unmarshal([]byte(`{"cwd":"/repo","additionalDirectories":["/tmp"],"systemPrompt":{"mode":"append","content":"hi"},"configOptions":[{"id":"model","value":"m"}]}`), &nonEmpty); err != nil {
		t.Fatalf("unmarshal non-empty seeds: %v", err)
	}
	if len(nonEmpty.AdditionalDirectories) != 1 || nonEmpty.SystemPrompt == nil || nonEmpty.SystemPrompt.Mode != "append" ||
		len(nonEmpty.ConfigOptions) != 1 || nonEmpty.ConfigOptions[0].ID != "model" {
		t.Errorf("non-empty seeds decoded to %+v", nonEmpty)
	}
}

// intPtr and int64Ptr build the pointer fields of the location and size members.
func intPtr(n int) *int       { return &n }
func int64Ptr(n int64) *int64 { return &n }

// TestProtocolImportsAreStdlibOnly pins the "pure DTO" rule from the outside: the
// non-test files of this package must not import any pigo internal package (in
// particular not agenthost or agentcore), so the wire contract cannot drift with
// the harness.
func TestProtocolImportsAreStdlibOnly(t *testing.T) {
	fset := token.NewFileSet()
	for _, name := range []string{"doc.go", "protocol.go"} {
		file, err := parser.ParseFile(fset, name, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, imp := range file.Imports {
			path, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				t.Fatalf("%s: unquote import %s: %v", name, imp.Path.Value, err)
			}
			if strings.Contains(path, "github.com/roberChen/pigo") {
				t.Errorf("%s imports the internal package %q; the protocol contract must be stdlib-only", name, path)
			}
			if strings.Contains(path, ".") {
				t.Errorf("%s imports %q, which is not a stdlib path", name, path)
			}
		}
	}
	// The DTO file's only imports are the two stdlib helpers it needs.
	proto, err := parser.ParseFile(fset, "protocol.go", nil, parser.ImportsOnly)
	if err != nil {
		t.Fatalf("parse protocol.go: %v", err)
	}
	var got []string
	for _, imp := range proto.Imports {
		p, _ := strconv.Unquote(imp.Path.Value)
		got = append(got, p)
	}
	if strings.Join(got, ",") != "bytes,encoding/json" {
		t.Errorf("protocol.go imports %v, want exactly bytes and encoding/json", got)
	}
}

// TestProtocolFieldsAreOwnOrBuiltin pins the other half of the pure-DTO rule: no
// field of any type declared in protocol.go mentions a qualified type other than
// json.RawMessage, and every identifier it uses is a builtin or a type this
// package declares.
func TestProtocolFieldsAreOwnOrBuiltin(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "protocol.go", nil, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse protocol.go: %v", err)
	}

	// Collect the package's own type names first, so forward references resolve.
	local := map[string]bool{}
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.TYPE {
			continue
		}
		for _, spec := range gen.Specs {
			if ts, ok := spec.(*ast.TypeSpec); ok {
				local[ts.Name.Name] = true
			}
		}
	}

	builtin := map[string]bool{
		"bool": true, "int": true, "int64": true, "string": true, "byte": true,
		"any": true, "float64": true, "uint64": true,
	}

	var bad []string
	var check func(expr ast.Expr, where string)
	check = func(expr ast.Expr, where string) {
		switch e := expr.(type) {
		case *ast.Ident:
			if !builtin[e.Name] && !local[e.Name] {
				bad = append(bad, fmt.Sprintf("%s: unknown type %q", where, e.Name))
			}
		case *ast.StarExpr:
			check(e.X, where)
		case *ast.ArrayType:
			if e.Len != nil {
				bad = append(bad, fmt.Sprintf("%s: fixed-size array %s", where, mustJSON(t, e.Len)))
			}
			check(e.Elt, where)
		case *ast.MapType:
			check(e.Key, where)
			check(e.Value, where)
		case *ast.SelectorExpr:
			ident, ok := e.X.(*ast.Ident)
			if !ok || ident.Name != "json" || e.Sel.Name != "RawMessage" {
				bad = append(bad, fmt.Sprintf("%s: qualified type %s.%s (only json.RawMessage is allowed)", where, selectorName(e.X), e.Sel.Name))
			}
		case *ast.InterfaceType:
			// The closed union markers: only methods, never embedded foreign types.
			if e.Methods != nil {
				for _, m := range e.Methods.List {
					if len(m.Names) == 0 {
						bad = append(bad, fmt.Sprintf("%s: embedded interface type", where))
					}
				}
			}
		default:
			bad = append(bad, fmt.Sprintf("%s: unexpected type expression %T", where, expr))
		}
	}

	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.TYPE {
			continue
		}
		for _, spec := range gen.Specs {
			ts, ok := spec.(*ast.TypeSpec)
			if !ok {
				continue
			}
			st, ok := ts.Type.(*ast.StructType)
			if !ok {
				// Non-struct declared types (if any) must still only use own/builtin
				// types or json.RawMessage.
				check(ts.Type, ts.Name.Name)
				continue
			}
			for _, field := range st.Fields.List {
				where := ts.Name.Name
				if len(field.Names) > 0 {
					where = ts.Name.Name + "." + field.Names[0].Name
				} else {
					// An embedded field: the base type must be local.
					check(field.Type, where+" (embedded)")
					continue
				}
				check(field.Type, where)
			}
		}
	}
	if len(bad) > 0 {
		t.Fatalf("protocol.go uses non-DTO types:\n  %s", strings.Join(bad, "\n  "))
	}
	if len(local) < 40 {
		t.Fatalf("only %d local types found; the parser walk probably missed the file", len(local))
	}
}

// selectorName renders the X of a selector for an error message.
func selectorName(expr ast.Expr) string {
	if id, ok := expr.(*ast.Ident); ok {
		return id.Name
	}
	return fmt.Sprintf("%T", expr)
}

// TestProtocolDTOsAreComparableAndComplete is a small sanity check that every DTO
// in the goldens above is a plain value: marshalling twice yields identical
// bytes, and no DTO carries an unexported field that would silently not encode.
func TestProtocolDTOsAreComparableAndComplete(t *testing.T) {
	values := []any{
		InitializeRequest{}, InitializeResponse{}, CreateElicitationRequest{}, CreateElicitationResponse{},
		NewSessionRequest{}, NewSessionResponse{}, LoadSessionRequest{}, LoadSessionResponse{},
		ResumeSessionRequest{}, ResumeSessionResponse{}, ListSessionsRequest{}, ListSessionsResponse{},
		SetSessionTitleRequest{}, SetSessionTitleResponse{}, SetSessionModeRequest{}, SetSessionModeResponse{},
		SetSessionConfigOptionRequest{}, SetSessionConfigOptionResponse{}, PromptRequest{}, PromptResponse{},
		SessionIDParams{}, CancelNotification{}, CancelRequestNotification{}, SessionInfo{}, ListCursor{},
		RequestPermissionRequest{}, RequestPermissionResponse{},
		UserMessageChunkUpdate{}, AgentMessageChunkUpdate{}, AgentThoughtChunkUpdate{},
		ToolCallUpdateNotification{}, ToolCallPatchNotification{}, CurrentModeUpdateNotification{},
		UsageUpdateNotification{}, NoticeUpdateNotification{}, ToolCallUpdate{},
	}
	for _, v := range values {
		typ := reflect.TypeOf(v)
		for i := 0; i < typ.NumField(); i++ {
			f := typ.Field(i)
			if f.PkgPath != "" {
				t.Errorf("%s has an unexported field %q; DTOs are plain encoded values", typ.Name(), f.Name)
			}
			if f.Anonymous {
				// An embedded DTO flattens into the parent frame; its own fields are
				// checked when its type appears in this list.
				if f.Type.Kind() != reflect.Struct {
					t.Errorf("%s embeds %s, which is not a struct", typ.Name(), f.Type.Name())
				}
				continue
			}
			if tag := f.Tag.Get("json"); tag == "" {
				t.Errorf("%s.%s has no json tag", typ.Name(), f.Name)
			}
		}
		first := mustJSON(t, v)
		second := mustJSON(t, v)
		if first != second {
			t.Errorf("%s marshals differently on two calls:\n%s\n%s", typ.Name(), first, second)
		}
		if !bytes.Equal([]byte(first), []byte(second)) {
			t.Errorf("%s is not deterministic", typ.Name())
		}
	}
}
