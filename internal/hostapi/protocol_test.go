// This file tests the v2 JSON-RPC message layer, error mapping, version and
// capability negotiation (spec-host-standard-interface §4.1/§4.2/§4.5,
// TC-PROTO-002/003/004/013/014/017).
package hostapi

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestParseClientMessageSingleRequest(t *testing.T) {
	raw := []byte(`{"jsonrpc":"2.0","id":"req-1","method":"session.state","params":{"sessionId":"s1"}}`)
	msg, werr := ParseClientMessage(raw)
	if werr != nil {
		t.Fatalf("unexpected error: %v", werr)
	}
	if msg.Kind != KindRequest || msg.IsBatch() || msg.IsResponse() {
		t.Fatalf("kind = %v, want single request", msg.Kind)
	}
	if len(msg.Requests) != 1 {
		t.Fatalf("requests = %d, want 1", len(msg.Requests))
	}
	r := msg.Requests[0]
	if r.Method != MethodSessionState {
		t.Fatalf("method = %q, want %q", r.Method, MethodSessionState)
	}
	if string(r.ID) != `"req-1"` {
		t.Fatalf("id = %s, want \"req-1\"", r.ID)
	}
	if r.IsNotification() {
		t.Fatal("request with id misclassified as notification")
	}
	if string(r.Params) != `{"sessionId":"s1"}` {
		t.Fatalf("params = %s, want preserved verbatim", r.Params)
	}
}

func TestParseClientMessageNotification(t *testing.T) {
	msg, werr := ParseClientMessage([]byte(`{"jsonrpc":"2.0","method":"client.detach"}`))
	if werr != nil {
		t.Fatalf("unexpected error: %v", werr)
	}
	if len(msg.Requests) != 1 || !msg.Requests[0].IsNotification() {
		t.Fatalf("notification not recognized: %+v", msg.Requests)
	}
}

func TestParseClientMessageBatchRules(t *testing.T) {
	t.Run("two requests and one notification keep input order", func(t *testing.T) {
		raw := []byte(`[
			{"jsonrpc":"2.0","id":1,"method":"session.state","params":{"sessionId":"a"}},
			{"jsonrpc":"2.0","method":"client.detach"},
			{"jsonrpc":"2.0","id":"2","method":"session.list","params":{}}
		]`)
		msg, werr := ParseClientMessage(raw)
		if werr != nil {
			t.Fatalf("unexpected error: %v", werr)
		}
		if !msg.IsBatch() || len(msg.Requests) != 3 {
			t.Fatalf("batch %v with %d requests, want batch with 3", msg.Kind, len(msg.Requests))
		}
		if msg.Requests[0].Method != MethodSessionState || !msg.Requests[1].IsNotification() || msg.Requests[2].Method != MethodSessionList {
			t.Fatalf("order lost: %+v", msg.Requests)
		}
	})

	cases := []struct {
		name string
		raw  string
		code int
	}{
		{"empty array", `[]`, CodeInvalidRequest},
		{"sixty-five items", batchOf(65), CodeInvalidRequest},
		{"response mixed into batch", `[{"jsonrpc":"2.0","id":1,"method":"session.state"},{"jsonrpc":"2.0","id":"srv-1","result":{}}]`, CodeInvalidRequest},
		{"hello inside batch", `[{"jsonrpc":"2.0","id":1,"method":"hello","params":{"version":2}}]`, CodeInvalidRequest},
		{"response with result and error", `{"jsonrpc":"2.0","id":1,"result":{},"error":{"code":1003,"message":"busy"}}`, CodeInvalidRequest},
		{"response without id", `{"jsonrpc":"2.0","result":{}}`, CodeInvalidRequest},
		{"bad jsonrpc version", `{"jsonrpc":"1.0","id":1,"method":"hello"}`, CodeInvalidRequest},
		{"empty method", `{"jsonrpc":"2.0","id":1,"method":""}`, CodeInvalidRequest},
		{"non-string non-number id", `{"jsonrpc":"2.0","id":true,"method":"session.state"}`, CodeInvalidRequest},
		{"malformed json", `{"jsonrpc":`, CodeParse},
		{"bare number", `42`, CodeInvalidRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, werr := ParseClientMessage([]byte(tc.raw))
			if werr == nil {
				t.Fatalf("expected error %d, got success", tc.code)
			}
			if werr.Code != tc.code {
				t.Fatalf("code = %d (%s), want %d", werr.Code, werr.Message, tc.code)
			}
		})
	}
}

// batchOf builds a JSON batch with n minimal requests.
func batchOf(n int) string {
	var b strings.Builder
	b.WriteByte('[')
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`{"jsonrpc":"2.0","id":`)
		b.WriteString(json.Number(itoa(i + 1)).String())
		b.WriteString(`,"method":"session.state"}`)
	}
	b.WriteByte(']')
	return b.String()
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

func TestParseClientMessageReverseResponse(t *testing.T) {
	raw := []byte(`{"jsonrpc":"2.0","id":"srv-1","result":{"allow":true,"always":false}}`)
	msg, werr := ParseClientMessage(raw)
	if werr != nil {
		t.Fatalf("unexpected error: %v", werr)
	}
	if !msg.IsResponse() || msg.Response == nil {
		t.Fatalf("kind = %v, want reverse response", msg.Kind)
	}
	if string(msg.Response.ID) != `"srv-1"` {
		t.Fatalf("id = %s", msg.Response.ID)
	}
	var pr WirePermissionResponse
	if err := json.Unmarshal(msg.Response.Result, &pr); err != nil {
		t.Fatalf("decode result: %v", err)
	}
	if !pr.Allow || pr.Always {
		t.Fatalf("permission response = %+v, want allow only", pr)
	}
}

func TestParseClientMessageErrorResponse(t *testing.T) {
	raw := []byte(`{"jsonrpc":"2.0","id":"srv-9","error":{"code":1015,"message":"cancelled"}}`)
	msg, werr := ParseClientMessage(raw)
	if werr != nil {
		t.Fatalf("unexpected error: %v", werr)
	}
	if msg.Response == nil || !msg.Response.IsError() || msg.Response.Error.Code != ErrCodeCancelled {
		t.Fatalf("response = %+v, want cancelled error", msg.Response)
	}
}

func TestBatchMaxBoundary(t *testing.T) {
	if _, werr := ParseClientMessage([]byte(batchOf(MaxBatch))); werr != nil {
		t.Fatalf("batch of exactly %d rejected: %v", MaxBatch, werr)
	}
}

func TestRequestAndResponseSerialization(t *testing.T) {
	req := NewRequest("r1", MethodSessionHistory, json.RawMessage(`{"sessionId":"s1"}`))
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	if !strings.Contains(string(raw), `"jsonrpc":"2.0"`) {
		t.Fatalf("request missing jsonrpc 2.0: %s", raw)
	}
	// A hand-built Request with empty JSONRPC still serializes with "2.0".
	hand := Request{ID: json.RawMessage(`1`), Method: MethodHello}
	raw, _ = json.Marshal(hand)
	if !strings.Contains(string(raw), `"jsonrpc":"2.0"`) {
		t.Fatalf("hand-built request lost jsonrpc 2.0: %s", raw)
	}

	notif := NewNotification(MethodEvent, json.RawMessage(`{"type":"text.delta"}`))
	raw, _ = json.Marshal(notif)
	if strings.Contains(string(raw), `"id"`) {
		t.Fatalf("notification carries id: %s", raw)
	}

	resp := SuccessResponse(json.RawMessage(`"r1"`), json.RawMessage(`{"ok":true}`))
	raw, _ = json.Marshal(resp)
	if !strings.Contains(string(raw), `"result":{"ok":true}`) {
		t.Fatalf("success response lost result: %s", raw)
	}
	errRaw, _ := json.Marshal(ErrorResponse(json.RawMessage(`"r1"`), NewError(ErrCodeBusy, "busy")))
	if !strings.Contains(string(errRaw), `"code":1003`) {
		t.Fatalf("error response lost code: %s", errRaw)
	}
}

func TestServerRequestIDRoundTrip(t *testing.T) {
	id := ServerRequestID("abc")
	if id != "srv-abc" {
		t.Fatalf("id = %q", id)
	}
	got, ok := ParseServerRequestID(id)
	if !ok || got != "abc" {
		t.Fatalf("ParseServerRequestID(%q) = %q, %v", id, got, ok)
	}
	for _, bad := range []string{"srv-", "req-1", "srv", "", "abc"} {
		if _, ok := ParseServerRequestID(bad); ok {
			t.Errorf("ParseServerRequestID(%q) accepted a non-server id", bad)
		}
	}
}

func TestErrorCodeShapeAndRoundTrip(t *testing.T) {
	we := NewErrorData(CodeInvalidParams, "bad limit", map[string]string{"field": "limitMessages"})
	raw, err := json.Marshal(we)
	if err != nil {
		t.Fatalf("marshal error: %v", err)
	}
	var back WireError
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatalf("unmarshal error: %v", err)
	}
	if back.Code != CodeInvalidParams || back.Message != "bad limit" {
		t.Fatalf("round-trip mismatch: %+v", back)
	}
	var data map[string]string
	if err := json.Unmarshal(back.Data, &data); err != nil || data["field"] != "limitMessages" {
		t.Fatalf("data not decodable: %s (%v)", back.Data, err)
	}
	// Unmarshalable data must not panic or lose the error.
	we2 := NewErrorData(ErrCodeBusy, "busy", make(chan int))
	if we2.Code != ErrCodeBusy || we2.Message != "busy" || we2.Data != nil {
		t.Fatalf("unmarshalable data handling = %+v", we2)
	}
}

func TestErrorMappingTable(t *testing.T) {
	sentinels := Sentinels()
	if len(sentinels) != 20 {
		t.Fatalf("sentinel table has %d rows, want 20", len(sentinels))
	}
	wantCodes := map[error]int{
		ErrUnauthorized:       ErrCodeUnauthorized,
		ErrNotFound:           ErrCodeNotFound,
		ErrBusy:               ErrCodeBusy,
		ErrForbidden:          ErrCodeForbidden,
		ErrUnavailable:        ErrCodeUnavailable,
		ErrConflict:           ErrCodeConflict,
		ErrClosed:             ErrCodeClosed,
		ErrCloseTimeout:       ErrCodeDeadline,
		ErrNotACommand:        ErrCodeNotACommand,
		ErrUnsupported:        ErrCodeUnsupported,
		ErrDetached:           ErrCodeDetached,
		ErrVersionUnsupported: ErrCodeVersionUnsupported,
		ErrAttached:           ErrCodeAttached,
		ErrNoSuchCall:         ErrCodeNoSuchCall,
		ErrCancelled:          ErrCodeCancelled,
		ErrPayloadTooLarge:    ErrCodePayloadTooLarge,
		ErrInternalTimeout:    ErrCodeInternalTimeout,
		ErrLeaseExpired:       ErrCodeLeaseExpired,
		ErrRunFailed:          ErrCodeRunFailed,
		ErrPersistFailed:      ErrCodePersistFailed,
	}
	for _, row := range sentinels {
		want, ok := wantCodes[row.Err]
		if !ok {
			t.Errorf("sentinel %v is not in the expected §4.5 table", row.Err)
			continue
		}
		if row.Code != want {
			t.Errorf("sentinel %v mapped to %d, want %d", row.Err, row.Code, want)
		}
		if got := ErrorCode(row.Err); got != want {
			t.Errorf("ErrorCode(%v) = %d, want %d", row.Err, got, want)
		}
		wrapped := errors.Join(errors.New("ctx"), row.Err)
		if got := ErrorCode(wrapped); got != want {
			t.Errorf("ErrorCode(wrapped %v) = %d, want %d", row.Err, got, want)
		}
		we := ToWireError(row.Err)
		if we == nil || we.Code != want {
			t.Errorf("ToWireError(%v) = %+v, want code %d", row.Err, we, want)
		}
		if !errors.Is(we, row.Err) {
			t.Errorf("errors.Is(wire error for %v, sentinel) = false", row.Err)
		}
	}
	// Unknown errors map to -32603 with the generic message (no detail leak).
	unknown := errors.New("secret token sk-123 in provider body")
	we := ToWireError(unknown)
	if we.Code != CodeInternal || we.Message != GenericInternalMessage {
		t.Fatalf("unknown error -> %+v, want generic internal", we)
	}
	if strings.Contains(we.Message, "sk-123") {
		t.Fatal("unknown error detail leaked onto the wire")
	}
	if ToWireError(nil) != nil {
		t.Fatal("ToWireError(nil) must be nil")
	}
	// A *WireError keeps its own message and code.
	custom := NewError(ErrCodeNotFound, "snapshot expired")
	got := ToWireError(custom)
	if got.Code != ErrCodeNotFound || got.Message != "snapshot expired" {
		t.Fatalf("custom wire error lost: %+v", got)
	}
}

func TestVersionNegotiation(t *testing.T) {
	if werr := CheckProtocolVersion(Version); werr != nil {
		t.Fatalf("version %d rejected: %v", Version, werr)
	}
	for _, v := range []int{0, 1, 3, 99} {
		werr := CheckProtocolVersion(v)
		if werr == nil {
			t.Fatalf("version %d accepted", v)
		}
		if werr.Code != ErrCodeVersionUnsupported {
			t.Fatalf("version %d code = %d, want %d", v, werr.Code, ErrCodeVersionUnsupported)
		}
		if !strings.Contains(werr.Message, "supported versions") {
			t.Fatalf("version %d message %q lacks supported range", v, werr.Message)
		}
	}
}

func TestCapabilityGate(t *testing.T) {
	granted := []string{CapEventsSeq, CapLease, CapInvoke}
	if werr := CheckCapability(granted, CapInvoke); werr != nil {
		t.Fatalf("granted capability rejected: %v", werr)
	}
	for _, want := range []string{CapShell, CapToolsAttach, CapHTTP} {
		werr := CheckCapability(granted, want)
		if werr == nil {
			t.Fatalf("missing capability %q accepted", want)
		}
		if werr.Code != ErrCodeUnavailable {
			t.Fatalf("missing capability %q code = %d, want %d", want, werr.Code, ErrCodeUnavailable)
		}
		if !strings.Contains(werr.Message, want) {
			t.Fatalf("message %q does not name %q", werr.Message, want)
		}
	}
	if !HasCapability(granted, CapLease) || HasCapability(nil, CapLease) {
		t.Fatal("HasCapability mismatch")
	}
}

func TestValidateHelloResultLegacy(t *testing.T) {
	good := WireHelloResult{Version: Version, LeaseID: "lease-1", Capabilities: FixedCapabilities}
	if !ValidateHelloResult(good) {
		t.Fatal("valid v2 hello result rejected")
	}
	for _, bad := range []WireHelloResult{
		{Version: 1, LeaseID: "lease-1", Capabilities: FixedCapabilities},
		{Version: Version, LeaseID: "", Capabilities: FixedCapabilities},
		{Version: Version, LeaseID: "lease-1", Capabilities: nil},
	} {
		if ValidateHelloResult(bad) {
			t.Fatalf("legacy/incomplete hello result accepted: %+v", bad)
		}
	}
	if !strings.Contains(LegacyHostHint, "v1") || !strings.Contains(LegacyHostHint, "upgrade") {
		t.Fatalf("LegacyHostHint = %q, want actionable v1 upgrade hint", LegacyHostHint)
	}
}

func TestWireTrustDecisionNormalize(t *testing.T) {
	for in, want := range map[WireTrustDecision]WireTrustDecision{
		TrustDecisionUndecided:        TrustDecisionUndecided,
		TrustDecisionTrusted:          TrustDecisionTrusted,
		TrustDecisionUntrusted:        TrustDecisionUntrusted,
		WireTrustDecision(""):         TrustDecisionUndecided,
		WireTrustDecision("disabled"): TrustDecisionUndecided,
		WireTrustDecision("TRUSTED"):  TrustDecisionUndecided,
	} {
		if got := NormalizeTrustDecision(in); got != want {
			t.Errorf("NormalizeTrustDecision(%q) = %q, want %q", in, got, want)
		}
	}
	// enabled=false never carries a "disabled" decision value.
	info := WireTrustInfo{Enabled: false, Found: false, Decision: NormalizeTrustDecision(WireTrustDecision("disabled"))}
	if info.Decision != TrustDecisionUndecided {
		t.Fatalf("disabled trust decision = %q, want undecided", info.Decision)
	}
}

func TestEmptyCollectionsSerializeAsArrays(t *testing.T) {
	cases := []struct {
		name string
		val  any
		key  string
	}{
		{"list sessions", WireListSessionsResult{Sessions: []WireSessionSummary{}}, `"sessions":[]`},
		{"list models", WireListModelsResult{Models: []WireModelChoice{}}, `"models":[]`},
		{"list skills", WireListSkillsResult{Skills: []WireSkillRef{}}, `"skills":[]`},
		{"commands", WireCommandsResult{Commands: []WireCommandInfo{}}, `"commands":[]`},
		{"create replay", WireCreateResult{Session: WireSessionInfo{}, State: emptyState(), Epoch: "e1", Replay: []WireEvent{}}, `"replay":[]`},
		{"history page", WireHistoryPage{Messages: []WireMessage{}, SnapshotID: "snap-1"}, `"messages":[]`},
		{"state subagents", emptyState(), `"subAgents":[]`},
		{"hello capabilities", WireHelloResult{Version: Version, LeaseID: "l1", Capabilities: []string{}}, `"capabilities":[]`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(tc.val)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			if !strings.Contains(string(raw), tc.key) {
				t.Fatalf("empty collection not serialized as []: %s", raw)
			}
			if strings.Contains(string(raw), "null") {
				t.Fatalf("unexpected null in empty DTO: %s", raw)
			}
		})
	}
}

// emptyState builds a WireState with every required list/map initialized so
// marshaling never emits null for a collection.
func emptyState() WireState {
	return WireState{
		Snapshot: WireSnapshot{
			Session: WireSessionInfo{},
			Model:   WireModelInfo{Thinking: ThinkingOff},
			Usage:   WireUsageInfo{},
			Tools:   []WireToolInfo{},
			Skills:  []WireSkillRef{},
			MCP:     []WireServerStatus{},
			Trust:   WireTrustInfo{Decision: TrustDecisionUndecided},
			Gate:    WireGateSnapshot{},
			Reload:  WireReloadState{Summary: []string{}},
		},
		SubAgents: []WireSubAgentSnapshot{},
	}
}

func TestWireEventSequencedAndControl(t *testing.T) {
	if !(WireEvent{Seq: 1}).IsSequenced() || !(WireEvent{}).IsControl() {
		t.Fatal("sequenced/control classification wrong")
	}
	for typ := range SequencedEventTypes {
		if ControlEventTypes[typ] {
			t.Errorf("event type %q is both sequenced and control", typ)
		}
		if _, ok := EventDataTypes[typ]; !ok {
			t.Errorf("sequenced event %q has no data DTO", typ)
		}
	}
	for typ := range ControlEventTypes {
		if _, ok := ControlDataTypes[typ]; !ok {
			t.Errorf("control event %q has no data DTO", typ)
		}
	}
	// tool.view/tool.closed are explicitly unsequenced control types.
	for _, typ := range []string{EventTypeToolView, EventTypeToolClosed} {
		if !ControlEventTypes[typ] {
			t.Errorf("%q must be a control event", typ)
		}
		if ControlDataTypes[typ] == "" {
			t.Errorf("%q must have a data DTO", typ)
		}
	}
}

func TestIn(t *testing.T) {
	// Guard against accidental index bugs in other tests.
	if indexOf(FixedCapabilities, CapEventsSeq) == -1 {
		t.Fatal("CapEventsSeq missing from FixedCapabilities")
	}
	if indexOf(FixedPrincipalCapabilities, CapHistoryPage) != -1 {
		t.Fatal("history.page must not be a principal-level capability")
	}
}

func indexOf(list []string, want string) int {
	for i, s := range list {
		if s == want {
			return i
		}
	}
	return -1
}
