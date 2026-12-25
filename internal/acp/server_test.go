package acp

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agenthost"
)

// This file tests the server surface (spec-acp-osc §3.1–§3.4, §3.11): the
// handshake and its initialization rules, the error-code table, session/new
// validation and configOptions, modes, session/close idempotence, and the
// $/cancel_request plumbing that does not need a running prompt.

func factoryReturning(host agenthost.Host) HostFactory {
	return func(ctx context.Context, req HostRequest) (agenthost.Host, error) {
		if host == nil {
			return nil, errors.New("test factory: no host")
		}
		return host, nil
	}
}

func factoryFunc(fn func(ctx context.Context, req HostRequest) (agenthost.Host, error)) HostFactory {
	return fn
}

// newTestSession runs session/new and returns its decoded response.
func newTestSession(t *testing.T, p *testPeer, cwd string) (string, NewSessionResponse) {
	t.Helper()
	resp := p.call(MethodSessionNew, map[string]any{"cwd": cwd, "mcpServers": []map[string]any{}})
	mustResult(t, resp)
	var out NewSessionResponse
	if err := json.Unmarshal(resp.Result, &out); err != nil {
		t.Fatalf("decode session/new response: %v (%s)", err, resp.Result)
	}
	if out.SessionID == "" {
		t.Fatalf("session/new returned an empty sessionId: %s", resp.Result)
	}
	return out.SessionID, out
}

func TestInitializeHandshake(t *testing.T) {
	host := newFakeHost()
	p := startPeer(t, factoryReturning(host), nil)

	// Requests before initialize are InvalidRequest; the notification is ignored.
	pre := p.call(MethodSessionNew, map[string]any{"cwd": t.TempDir()})
	mustErrorCode(t, pre, CodeInvalidRequest)

	resp := p.initialize(map[string]any{})
	mustResult(t, resp)
	var out InitializeResponse
	if err := json.Unmarshal(resp.Result, &out); err != nil {
		t.Fatalf("decode initialize response: %v", err)
	}
	if out.ProtocolVersion != 1 {
		t.Errorf("protocolVersion = %d, want 1", out.ProtocolVersion)
	}
	if out.AgentInfo.Name != "pigo" || out.AgentInfo.Version != "test-version" {
		t.Errorf("agentInfo = %+v", out.AgentInfo)
	}
	if out.AuthMethods == nil || len(out.AuthMethods) != 0 {
		t.Errorf("authMethods = %#v, want an empty array", out.AuthMethods)
	}
	caps := out.AgentCapabilities
	if !caps.LoadSession || caps.PromptCapabilities == nil || !caps.PromptCapabilities.Image ||
		caps.PromptCapabilities.Audio || !caps.PromptCapabilities.EmbeddedContext {
		t.Errorf("prompt capabilities = %+v", caps.PromptCapabilities)
	}
	if caps.MCPCapabilities == nil || !caps.MCPCapabilities.HTTP || !caps.MCPCapabilities.SSE {
		t.Errorf("mcp capabilities = %+v", caps.MCPCapabilities)
	}
	sc := caps.SessionCapabilities
	if sc == nil || sc.List == nil || sc.Resume == nil || sc.Close == nil || sc.Delete == nil || sc.Title == nil {
		t.Errorf("session capabilities = %+v", sc)
	}
	if strings.Contains(string(resp.Result), `"options"`) {
		t.Errorf("initialize response must not declare sessionCapabilities.options: %s", resp.Result)
	}

	// A repeated initialize is InvalidRequest.
	dup := p.call(MethodInitialize, map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}})
	mustErrorCode(t, dup, CodeInvalidRequest)

	// authenticate answers {} (the client may call it unconditionally).
	auth := p.call(MethodAuthenticate, map[string]any{})
	mustResult(t, auth)
	if strings.TrimSpace(string(auth.Result)) != "{}" {
		t.Errorf("authenticate result = %s, want {}", auth.Result)
	}

	// Unimplemented methods are MethodNotFound: session/options,
	// session/fork, session/set_model, fs/* and terminal/*. The stage-A2
	// lifecycle methods (session/load, session/resume, session/list,
	// session/delete, session/set_title) are served, so they must NOT be on
	// this list (their own tests cover them).
	for _, method := range []string{
		"session/options", "session/fork", "session/set_model",
		"fs/read_text_file", "terminal/create",
	} {
		resp := p.call(method, map[string]any{})
		mustErrorCode(t, resp, CodeMethodNotFound)
	}
	for _, method := range []string{
		MethodSessionList, MethodSessionLoad, MethodSessionResume,
		MethodSessionDelete, MethodSessionSetTitle,
	} {
		resp := p.call(method, map[string]any{})
		if len(resp.Error) > 0 && resp.errorCode(t) == CodeMethodNotFound {
			t.Errorf("%s is implemented but answered -32601", method)
		}
	}
}

func TestInitializeOtherVersionStillAnswersOne(t *testing.T) {
	p := startPeer(t, factoryReturning(newFakeHost()), nil)
	resp := p.call(MethodInitialize, map[string]any{"protocolVersion": 9, "clientCapabilities": map[string]any{}})
	mustResult(t, resp)
	var out InitializeResponse
	if err := json.Unmarshal(resp.Result, &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out.ProtocolVersion != 1 {
		t.Errorf("protocolVersion = %d, want 1 even when the client asks for 9", out.ProtocolVersion)
	}
}

func TestSessionNewValidation(t *testing.T) {
	host := newFakeHost()
	p := startPeer(t, factoryReturning(host), nil)
	p.initialize(nil)
	dir := t.TempDir()

	cases := []struct {
		name   string
		params map[string]any
		code   int
	}{
		{"missing cwd", map[string]any{}, CodeInvalidParams},
		{"relative cwd", map[string]any{"cwd": "relative/path"}, CodeInvalidParams},
		{"missing cwd dir", map[string]any{"cwd": dir + "/does-not-exist"}, CodeInvalidParams},
		{"cwd is a file", map[string]any{"cwd": dir + "/file"}, CodeInvalidParams},
		{"initial configOptions", map[string]any{"cwd": dir, "configOptions": []map[string]any{{"id": "mode", "value": "plan"}}}, CodeInvalidParams},
		{"systemPrompt", map[string]any{"cwd": dir, "systemPrompt": map[string]any{"mode": "replace", "content": "x"}}, CodeInvalidParams},
		{"additionalDirectories", map[string]any{"cwd": dir, "additionalDirectories": []string{"/tmp"}}, CodeInvalidParams},
		{"mcp missing name", map[string]any{"cwd": dir, "mcpServers": []map[string]any{{"command": "srv"}}}, CodeInvalidParams},
		{"mcp bad name", map[string]any{"cwd": dir, "mcpServers": []map[string]any{{"name": "bad name", "command": "srv"}}}, CodeInvalidParams},
		{"mcp duplicate name", map[string]any{"cwd": dir, "mcpServers": []map[string]any{
			{"name": "a", "command": "srv"}, {"name": "a", "command": "srv2"}}}, CodeInvalidParams},
		{"mcp stdio without command", map[string]any{"cwd": dir, "mcpServers": []map[string]any{{"name": "a"}}}, CodeInvalidParams},
		{"mcp stdio with url", map[string]any{"cwd": dir, "mcpServers": []map[string]any{{"name": "a", "command": "srv", "url": "http://x"}}}, CodeInvalidParams},
		{"mcp http without url", map[string]any{"cwd": dir, "mcpServers": []map[string]any{{"name": "a", "type": "http"}}}, CodeInvalidParams},
		{"mcp http with command", map[string]any{"cwd": dir, "mcpServers": []map[string]any{{"name": "a", "type": "http", "command": "srv", "url": "http://x"}}}, CodeInvalidParams},
		{"mcp unknown type", map[string]any{"cwd": dir, "mcpServers": []map[string]any{{"name": "a", "type": "ws", "url": "http://x"}}}, CodeInvalidParams},
		{"mcp non-http url", map[string]any{"cwd": dir, "mcpServers": []map[string]any{{"name": "a", "type": "sse", "url": "ws://x"}}}, CodeInvalidParams},
		{"mcp empty env name", map[string]any{"cwd": dir, "mcpServers": []map[string]any{{"name": "a", "command": "srv", "env": []map[string]any{{"name": "", "value": "v"}}}}}, CodeInvalidParams},
		{"mcp empty header name", map[string]any{"cwd": dir, "mcpServers": []map[string]any{{"name": "a", "type": "http", "url": "http://127.0.0.1:1/mcp", "headers": []map[string]any{{"name": "", "value": "v"}}}}}, CodeInvalidParams},
		// Only the name is required: an empty env/header value is legal (spec
		// §4.4 — "name 非空（value 允许空串）"). §3.4's overview sentence says
		// both members are non-empty, but it defers to §4.4 for validation, and
		// the frozen protocol contract test pins the empty-value golden.
	}
	// The "cwd is a file" case needs an actual file.
	if err := writeTempFile(dir, "file"); err != nil {
		t.Fatalf("create file: %v", err)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := p.call(MethodSessionNew, tc.params)
			mustErrorCode(t, resp, tc.code)
		})
	}

	// The valid shapes are accepted: untyped stdio, typed stdio, http and sse.
	ok := map[string]any{
		"cwd": dir,
		"mcpServers": []map[string]any{
			{"name": "a", "command": "srv", "args": []string{"-x"}},
			{"name": "b", "type": "stdio", "command": "srv", "env": []map[string]any{{"name": "K", "value": "V"}}},
			{"name": "c", "type": "http", "url": "http://127.0.0.1:1/mcp", "headers": []map[string]any{{"name": "X", "value": "Y"}}},
			{"name": "d", "type": "sse", "url": "http://127.0.0.1:1/sse"},
		},
	}
	resp := p.call(MethodSessionNew, ok)
	mustResult(t, resp)

	// An empty env/header value is accepted, not an InvalidParams (spec §4.4):
	// a client sending an unset variable or a blank header value is legal, and
	// the entry is kept rather than dropped.
	emptyValues := map[string]any{
		"cwd": dir,
		"mcpServers": []map[string]any{
			{"name": "e1", "command": "srv", "env": []map[string]any{{"name": "EMPTY", "value": ""}}},
			{"name": "e2", "type": "sse", "url": "http://127.0.0.1:1/sse", "headers": []map[string]any{{"name": "X-Empty", "value": ""}}},
		},
	}
	resp = p.call(MethodSessionNew, emptyValues)
	mustResult(t, resp)
}

// TestSessionNewMCPEmptyValuesArePreserved pins the §4.4 rule where it actually
// matters: an env/header entry with an empty value is not rejected and is not
// dropped — the host factory receives the entry verbatim (an unset variable the
// server process should see as blank).
func TestSessionNewMCPEmptyValuesArePreserved(t *testing.T) {
	host := newFakeHost()
	factory, reqs := captureHostRequest(t, host)
	p := startPeer(t, factory, nil)
	p.initialize(nil)
	dir := t.TempDir()

	resp := p.call(MethodSessionNew, map[string]any{
		"cwd": dir,
		"mcpServers": []map[string]any{
			{"name": "e1", "command": "srv", "env": []map[string]any{{"name": "EMPTY", "value": ""}, {"name": "SET", "value": "v"}}},
			{"name": "e2", "type": "http", "url": "http://127.0.0.1:1/mcp", "headers": []map[string]any{{"name": "X-Empty", "value": ""}}},
		},
	})
	mustResult(t, resp)
	req := <-reqs
	if len(req.MCPServers) != 2 {
		t.Fatalf("host request MCP servers = %+v, want 2", req.MCPServers)
	}
	stdio := req.MCPServers[0]
	got, ok := stdio.Env["EMPTY"]
	if !ok || got != "" {
		t.Errorf("stdio env = %v, want the EMPTY entry kept with an empty value", stdio.Env)
	}
	if stdio.Env["SET"] != "v" {
		t.Errorf("stdio env = %v, want SET=v alongside it", stdio.Env)
	}
	hdr := req.MCPServers[1]
	if got, ok := hdr.Headers["X-Empty"]; !ok || got != "" {
		t.Errorf("http headers = %v, want the X-Empty entry kept with an empty value", hdr.Headers)
	}
}

func TestSessionNewResponseShape(t *testing.T) {
	host := newFakeHost()
	host.models = []agenthost.ModelChoice{
		{Provider: "provider", ID: "provider/model-a", Label: "Model A"},
		{Provider: "provider", ID: "other/model-b", Label: "Model B"},
	}
	p := startPeer(t, factoryReturning(host), nil)
	p.initialize(nil)
	dir := t.TempDir()

	id, out := newTestSession(t, p, dir)
	if id != out.SessionID {
		t.Fatalf("session id mismatch")
	}
	if out.Modes == nil || out.Modes.CurrentModeID != ModeDefault || len(out.Modes.AvailableModes) != 2 {
		t.Fatalf("modes = %+v", out.Modes)
	}
	if out.Modes.AvailableModes[0].ID != ModeDefault || out.Modes.AvailableModes[1].ID != ModePlan {
		t.Errorf("availableModes = %+v", out.Modes.AvailableModes)
	}

	byID := map[string]SessionConfigOption{}
	for _, opt := range out.ConfigOptions {
		byID[opt.ID] = opt
	}
	mode, ok := byID[ConfigIDMode]
	if !ok || mode.Category != ConfigCategoryMode || mode.Type != ConfigTypeSelect || mode.CurrentValue != ModeDefault {
		t.Errorf("mode option = %+v", mode)
	}
	if len(mode.Options) != 2 || mode.Options[0].Value != ModeDefault || mode.Options[1].Value != ModePlan {
		t.Errorf("mode choices = %+v", mode.Options)
	}

	model, ok := byID[ConfigIDModel]
	if !ok {
		t.Fatalf("configOptions has no model entry: %+v", out.ConfigOptions)
	}
	if model.CurrentValue != "provider/model-a" {
		t.Errorf("model currentValue = %q", model.CurrentValue)
	}
	gotModels := map[string]string{}
	for _, v := range model.Options {
		gotModels[v.Value] = v.Name
	}
	if gotModels["provider/model-a"] != "Model A" || gotModels["other/model-b"] != "Model B" {
		t.Errorf("model options = %+v", model.Options)
	}
	if len(model.Options) != 2 {
		t.Errorf("model options = %+v, want no duplicates", model.Options)
	}

	thinking, ok := byID[ConfigIDThinking]
	if !ok {
		t.Fatalf("configOptions has no thinking entry")
	}
	if thinking.CurrentValue != ThinkingMedium || thinking.Category != ConfigCategoryThoughtLevel {
		t.Errorf("thinking option = %+v", thinking)
	}
	if len(thinking.Options) != 7 || thinking.Options[0].Value != ThinkingOff || thinking.Options[6].Value != ThinkingMax {
		t.Errorf("thinking choices = %+v", thinking.Options)
	}
}

func TestModelOptionsIncludeCurrentAndPendingAndCap(t *testing.T) {
	host := newFakeHost()
	// The catalog does not list the current model at all (a custom --model id).
	for i := 0; i < 150; i++ {
		host.models = append(host.models, agenthost.ModelChoice{ID: "cat/model-" + itoa(i), Label: "Cat " + itoa(i)})
	}
	host.snap.Model.ID = "custom/current"
	host.snap.Pending = &agenthost.ModelInfo{ID: "custom/pending"}

	p := startPeer(t, factoryReturning(host), nil)
	p.initialize(nil)
	_, out := newTestSession(t, p, t.TempDir())

	var model SessionConfigOption
	for _, opt := range out.ConfigOptions {
		if opt.ID == ConfigIDModel {
			model = opt
		}
	}
	if model.CurrentValue != "custom/pending" {
		t.Errorf("currentValue = %q, want the pending id", model.CurrentValue)
	}
	// Past the catalog budget the option list keeps the first 99 entries plus
	// whatever current/pending ids are not among them (spec §3.11: at most 101).
	if len(model.Options) > maxModelOptions+1 {
		t.Fatalf("model options = %d, want at most %d", len(model.Options), maxModelOptions+1)
	}
	have := map[string]bool{}
	for _, v := range model.Options {
		have[v.Value] = true
	}
	if !have["custom/current"] || !have["custom/pending"] {
		t.Errorf("current/pending ids missing from %d options", len(model.Options))
	}
	if have["cat/model-0"] == false {
		t.Errorf("catalog entries missing from options")
	}
	if have["cat/model-149"] {
		t.Errorf("cap did not trim the tail of the catalog")
	}
}

func TestSessionNewReadOnlyOffersPlanOnly(t *testing.T) {
	host := newFakeHost()
	p := startPeer(t, factoryReturning(host), func(o *Options) { o.ReadOnly = true })
	p.initialize(nil)
	dir := t.TempDir()

	_, out := newTestSession(t, p, dir)
	if out.Modes.CurrentModeID != ModePlan || len(out.Modes.AvailableModes) != 1 || out.Modes.AvailableModes[0].ID != ModePlan {
		t.Fatalf("read-only modes = %+v", out.Modes)
	}
	for _, opt := range out.ConfigOptions {
		if opt.ID == ConfigIDMode && len(opt.Options) != 1 {
			t.Errorf("read-only mode option offers %+v", opt.Options)
		}
	}
	// Switching to default is InvalidParams under --read-only.
	resp := p.call(MethodSessionSetMode, map[string]any{"sessionId": out.SessionID, "modeId": ModeDefault})
	mustErrorCode(t, resp, CodeInvalidParams)
	// plan is already current and stays accepted.
	resp = p.call(MethodSessionSetMode, map[string]any{"sessionId": out.SessionID, "modeId": ModePlan})
	mustResult(t, resp)
}

func TestSessionNewFactoryError(t *testing.T) {
	cases := []struct {
		name string
		err  error
		code int
	}{
		{"assembly failure", errors.New("boom"), CodeInternalError},
		{"context cancelled", context.Canceled, CodeRequestCancelled},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := startPeer(t, factoryFunc(func(ctx context.Context, req HostRequest) (agenthost.Host, error) {
				return nil, tc.err
			}), nil)
			p.initialize(nil)
			resp := p.call(MethodSessionNew, map[string]any{"cwd": t.TempDir()})
			mustErrorCode(t, resp, tc.code)
		})
	}
}

func TestSessionNewLoadingCloseCancelsBuild(t *testing.T) {
	started := make(chan struct{})
	released := make(chan struct{})
	var gotCtxErr error
	p := startPeer(t, factoryFunc(func(ctx context.Context, req HostRequest) (agenthost.Host, error) {
		close(started)
		<-ctx.Done()
		gotCtxErr = ctx.Err()
		close(released)
		return nil, ctx.Err()
	}), nil)
	p.initialize(nil)

	reqID, newResp := p.callAsync(MethodSessionNew, map[string]any{"cwd": t.TempDir()})
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatalf("factory never started")
	}
	select {
	case <-released:
		t.Fatalf("factory was released before anything cancelled it")
	default:
	}
	// Cancel the build with $/cancel_request naming the session/new request id.
	p.notify(MethodCancelRequest, map[string]any{"requestId": json.RawMessage(reqID)})
	select {
	case resp := <-newResp:
		mustErrorCode(t, resp, CodeRequestCancelled)
	case <-time.After(5 * time.Second):
		t.Fatalf("session/new did not return after $/cancel_request")
	}
	if gotCtxErr == nil {
		t.Errorf("factory ctx was not cancelled")
	}
}

func TestUnknownSessionAndInvalidID(t *testing.T) {
	p := startPeer(t, factoryReturning(newFakeHost()), nil)
	p.initialize(nil)

	unknown := "20260101-000000-000000-deadbeef"
	for _, tc := range []struct {
		method string
		params map[string]any
	}{
		{MethodSessionPrompt, map[string]any{"sessionId": unknown, "prompt": []map[string]any{{"type": "text", "text": "hi"}}}},
		{MethodSessionSetMode, map[string]any{"sessionId": unknown, "modeId": ModePlan}},
		{MethodSessionSetConfigOption, map[string]any{"sessionId": unknown, "configId": ConfigIDThinking, "value": ThinkingLow}},
	} {
		resp := p.call(tc.method, tc.params)
		mustErrorCode(t, resp, CodeResourceNotFound)
		var data struct {
			SessionID string `json:"sessionId"`
		}
		if err := json.Unmarshal(resp.errorData(t), &data); err != nil || data.SessionID != unknown {
			t.Errorf("%s -32002 data = %s, want {\"sessionId\": %q}", tc.method, resp.errorData(t), unknown)
		}
	}

	// A malformed id is InvalidParams, not ResourceNotFound.
	bad := "../escape"
	for _, tc := range []struct {
		method string
		params map[string]any
	}{
		{MethodSessionPrompt, map[string]any{"sessionId": bad, "prompt": []map[string]any{{"type": "text", "text": "hi"}}}},
		{MethodSessionSetMode, map[string]any{"sessionId": bad, "modeId": ModePlan}},
		{MethodSessionSetConfigOption, map[string]any{"sessionId": bad, "configId": ConfigIDThinking, "value": ThinkingLow}},
		{MethodSessionClose, map[string]any{"sessionId": bad}},
	} {
		resp := p.call(tc.method, tc.params)
		mustErrorCode(t, resp, CodeInvalidParams)
	}
}

func TestSessionCloseIdempotent(t *testing.T) {
	host := newFakeHost()
	p := startPeer(t, factoryReturning(host), nil)
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())

	// A valid id that never existed is an idempotent success.
	resp := p.call(MethodSessionClose, map[string]any{"sessionId": "20260101-000000-000000-aaaaaaaa"})
	mustResult(t, resp)
	if strings.TrimSpace(string(resp.Result)) != "{}" {
		t.Errorf("close result = %s, want {}", resp.Result)
	}

	// The first close runs the finalizer and removes the session.
	resp = p.call(MethodSessionClose, map[string]any{"sessionId": id})
	mustResult(t, resp)
	if got := host.closeCount; got != 1 {
		t.Errorf("host.Close calls = %d, want 1", got)
	}
	// A repeated close succeeds without closing the host again.
	resp = p.call(MethodSessionClose, map[string]any{"sessionId": id})
	mustResult(t, resp)
	if got := host.closeCount; got != 1 {
		t.Errorf("host.Close calls after a repeated close = %d, want 1", got)
	}
	// The closed session is gone: a prompt is ResourceNotFound.
	resp = p.call(MethodSessionPrompt, map[string]any{"sessionId": id, "prompt": []map[string]any{{"type": "text", "text": "hi"}}})
	mustErrorCode(t, resp, CodeResourceNotFound)
}

func TestSessionCloseErrorIsInternal(t *testing.T) {
	host := newFakeHost()
	host.closeErr = agenthost.ErrCloseTimeout
	p := startPeer(t, factoryReturning(host), nil)
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())

	resp := p.call(MethodSessionClose, map[string]any{"sessionId": id})
	mustErrorCode(t, resp, CodeInternalError)

	// The session stays closing: new requests are busy, not not-found.
	host.closeErr = nil
	resp = p.call(MethodSessionSetMode, map[string]any{"sessionId": id, "modeId": ModePlan})
	mustErrorCode(t, resp, CodeSessionBusy)
	// A retry waits for the same finalizer and succeeds.
	resp = p.call(MethodSessionClose, map[string]any{"sessionId": id})
	mustResult(t, resp)
	if got := host.closeCount; got != 2 {
		t.Errorf("host.Close calls = %d, want 2", got)
	}
}

func TestSetModeSwitchesDenyPolicy(t *testing.T) {
	host := newFakeHost()
	p := startPeer(t, factoryReturning(host), nil)
	p.initialize(map[string]any{})
	id, _ := newTestSession(t, p, t.TempDir())

	resp := p.call(MethodSessionSetMode, map[string]any{"sessionId": id, "modeId": ModePlan})
	mustResult(t, resp)
	if strings.TrimSpace(string(resp.Result)) != "{}" {
		t.Errorf("set_mode result = %s, want {}", resp.Result)
	}
	upd := p.nextMatchingUpdate(UpdateCurrentMode)
	if upd["currentModeId"] != ModePlan {
		t.Errorf("current_mode_update = %+v", upd)
	}
	// An unknown mode is InvalidParams.
	resp = p.call(MethodSessionSetMode, map[string]any{"sessionId": id, "modeId": "turbo"})
	mustErrorCode(t, resp, CodeInvalidParams)

	resp = p.call(MethodSessionSetMode, map[string]any{"sessionId": id, "modeId": ModeDefault})
	mustResult(t, resp)
	upd = p.nextMatchingUpdate(UpdateCurrentMode)
	if upd["currentModeId"] != ModeDefault {
		t.Errorf("current_mode_update = %+v", upd)
	}
	deny := host.denyHistory()
	if len(deny) != 2 || deny[0] != true || deny[1] != false {
		t.Errorf("SetDenySideEffects calls = %v, want [true false]", deny)
	}
}

func TestSetConfigOption(t *testing.T) {
	host := newFakeHost()
	host.models = []agenthost.ModelChoice{{ID: "provider/model-a", Label: "A"}, {ID: "other/model-b", Label: "B"}}
	p := startPeer(t, factoryReturning(host), nil)
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())

	// mode through set_config_option also emits current_mode_update.
	resp := p.call(MethodSessionSetConfigOption, map[string]any{"sessionId": id, "configId": ConfigIDMode, "value": ModePlan})
	mustResult(t, resp)
	upd := p.nextMatchingUpdate(UpdateCurrentMode)
	if upd["currentModeId"] != ModePlan {
		t.Errorf("current_mode_update = %+v", upd)
	}

	// thinking: valid value succeeds and the response carries the new current.
	resp = p.call(MethodSessionSetConfigOption, map[string]any{"sessionId": id, "configId": ConfigIDThinking, "value": ThinkingHigh})
	mustResult(t, resp)
	var out SetSessionConfigOptionResponse
	if err := json.Unmarshal(resp.Result, &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(out.ConfigOptions) != 3 {
		t.Fatalf("configOptions = %+v", out.ConfigOptions)
	}
	for _, opt := range out.ConfigOptions {
		if opt.ID == ConfigIDThinking && opt.CurrentValue != ThinkingHigh {
			t.Errorf("thinking currentValue = %q, want high", opt.CurrentValue)
		}
	}
	// An invalid thinking value is InvalidParams.
	resp = p.call(MethodSessionSetConfigOption, map[string]any{"sessionId": id, "configId": ConfigIDThinking, "value": "ultra"})
	mustErrorCode(t, resp, CodeInvalidParams)

	// model: an advertised value switches; an unadvertised one is InvalidParams.
	resp = p.call(MethodSessionSetConfigOption, map[string]any{"sessionId": id, "configId": ConfigIDModel, "value": "other/model-b"})
	mustResult(t, resp)
	resp = p.call(MethodSessionSetConfigOption, map[string]any{"sessionId": id, "configId": ConfigIDModel, "value": "evil/model"})
	mustErrorCode(t, resp, CodeInvalidParams)

	// Unknown configId is InvalidParams.
	resp = p.call(MethodSessionSetConfigOption, map[string]any{"sessionId": id, "configId": "temperature", "value": "1"})
	mustErrorCode(t, resp, CodeInvalidParams)
}

func TestSetConfigOptionErrorMapping(t *testing.T) {
	cases := []struct {
		name    string
		setErr  error
		wantSet int
	}{
		{"busy", agenthost.ErrBusy, CodeSessionBusy},
		{"unresolvable model", agenthost.ErrModelUnresolvable, CodeInvalidParams},
		{"other", errors.New("kaboom"), CodeInternalError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			host := newFakeHost()
			host.models = []agenthost.ModelChoice{{ID: "provider/model-a", Label: "A"}}
			host.setModelErr = tc.setErr
			p := startPeer(t, factoryReturning(host), nil)
			p.initialize(nil)
			id, _ := newTestSession(t, p, t.TempDir())
			resp := p.call(MethodSessionSetConfigOption, map[string]any{"sessionId": id, "configId": ConfigIDModel, "value": "provider/model-a"})
			mustErrorCode(t, resp, tc.wantSet)
		})
	}

	t.Run("thinking errors", func(t *testing.T) {
		host := newFakeHost()
		host.setThinkingErr = agenthost.ErrBusy
		p := startPeer(t, factoryReturning(host), nil)
		p.initialize(nil)
		id, _ := newTestSession(t, p, t.TempDir())
		resp := p.call(MethodSessionSetConfigOption, map[string]any{"sessionId": id, "configId": ConfigIDThinking, "value": ThinkingLow})
		mustErrorCode(t, resp, CodeSessionBusy)
		host.setThinkingErr = agenthost.ErrClosed
		resp = p.call(MethodSessionSetConfigOption, map[string]any{"sessionId": id, "configId": ConfigIDThinking, "value": ThinkingLow})
		mustErrorCode(t, resp, CodeResourceNotFound)
	})
}

func TestSetModelVerifiesEffectiveValue(t *testing.T) {
	// A host that accepts SetModel but silently keeps the old model must be
	// reported as InvalidParams, not success.
	host := &stickyModelHost{fakeHost: newFakeHost()}
	host.models = []agenthost.ModelChoice{{ID: "provider/model-a", Label: "A"}, {ID: "other/model-b", Label: "B"}}
	p := startPeer(t, factoryFunc(func(ctx context.Context, req HostRequest) (agenthost.Host, error) {
		return host, nil
	}), nil)
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())
	resp := p.call(MethodSessionSetConfigOption, map[string]any{"sessionId": id, "configId": ConfigIDModel, "value": "other/model-b"})
	mustErrorCode(t, resp, CodeInvalidParams)
}

// stickyModelHost is a fakeHost whose SetModel reports success without changing
// the snapshot (a host-side silent failure the adapter must catch).
type stickyModelHost struct {
	*fakeHost
}

func (h *stickyModelHost) SetModel(ctx context.Context, id string) (agenthost.SetResult, error) {
	return agenthost.SetResult{Snapshot: h.Snapshot()}, nil
}

func TestMalformedParamsAreInvalidParams(t *testing.T) {
	p := startPeer(t, factoryReturning(newFakeHost()), nil)
	p.initialize(nil)

	// Unparseable params are InvalidParams, not a panic or an internal error.
	resp := p.callRawParams(MethodSessionNew, json.RawMessage(`"oops"`))
	mustErrorCode(t, resp, CodeInvalidParams)
	resp = p.callRawParams(MethodSessionPrompt, json.RawMessage(`{"sessionId": 7}`))
	mustErrorCode(t, resp, CodeInvalidParams)

	// A line that is not JSON is -32700 and does not kill the connection.
	p.writeRaw(`not json at all`)
	resp = p.call(MethodAuthenticate, map[string]any{})
	mustResult(t, resp)
}

// writeTempFile creates a regular file named name inside dir.
func writeTempFile(dir, name string) error {
	return writeFile(dir+"/"+name, "x")
}
