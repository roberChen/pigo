package acp

// Independent adversarial tests for the client MCP definitions and the
// canonical snapshot (spec-acp-osc §4.4, §3.4):
//
//   - the validation matrix of a session/new|load|resume mcpServers member (the
//     detailed §4.4 rules: stdio vs remote, unique names, an empty env/header
//     VALUE is legal, a missing env/header NAME is not);
//   - the canonical snapshot never turns a stdio server into http, keeps args
//     in order, sorts servers and env/header entries, and ignores non-ACP fields;
//   - an active load accepts a canonically equal list spelled differently and
//     refuses a changed transport or an extra server with -32602;
//   - env/header values never appear in an error message or a diagnostic;
//   - the client servers never reach the session file.

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/mcp"
	sessionstore "github.com/roberChen/pigo/internal/session"
)

// TestA2MCPServerValidationMatrix pins the §4.4 validation rules through
// session/new: each malformed definition is InvalidParams before any host is
// built, and each legal shape is accepted.
func TestA2MCPServerValidationMatrix(t *testing.T) {
	longName := strings.Repeat("n", 65)
	cases := []struct {
		name    string
		server  map[string]any
		wantErr bool
	}{
		{"stdio without type", map[string]any{"name": "a", "command": "/bin/echo"}, false},
		{"stdio with explicit type", map[string]any{"name": "a", "type": "stdio", "command": "/bin/echo"}, false},
		{"stdio with args and env", map[string]any{"name": "a", "command": "/bin/echo", "args": []string{"x", "y"}, "env": []map[string]any{{"name": "K", "value": "v"}}}, false},
		{"stdio with an empty env value", map[string]any{"name": "a", "command": "/bin/echo", "env": []map[string]any{{"name": "K", "value": ""}}}, false},
		{"stdio with null args and env", map[string]any{"name": "a", "command": "/bin/echo", "args": nil, "env": nil}, false},
		{"http server", map[string]any{"name": "h", "type": "http", "url": "https://example.test/mcp"}, false},
		{"http server with an empty header value", map[string]any{"name": "h", "type": "http", "url": "https://example.test/mcp", "headers": []map[string]any{{"name": "X-Api", "value": ""}}}, false},
		{"sse server", map[string]any{"name": "s", "type": "sse", "url": "http://127.0.0.1:9/sse"}, false},
		{"name with dot dash underscore", map[string]any{"name": "my.srv-1_x", "command": "/bin/echo"}, false},

		{"missing name", map[string]any{"command": "/bin/echo"}, true},
		{"blank name", map[string]any{"name": "   ", "command": "/bin/echo"}, true},
		{"name with a space", map[string]any{"name": "bad name", "command": "/bin/echo"}, true},
		{"name with a slash", map[string]any{"name": "bad/name", "command": "/bin/echo"}, true},
		{"name too long", map[string]any{"name": longName, "command": "/bin/echo"}, true},
		{"stdio without command", map[string]any{"name": "a", "type": "stdio"}, true},
		{"stdio with url instead of command", map[string]any{"name": "a", "url": "https://example.test/mcp"}, true},
		{"stdio with both command and url", map[string]any{"name": "a", "command": "/bin/echo", "url": "https://example.test/mcp"}, true},
		{"http without url", map[string]any{"name": "h", "type": "http"}, true},
		{"http with command", map[string]any{"name": "h", "type": "http", "url": "https://example.test/mcp", "command": "/bin/echo"}, true},
		{"http with a non-http url", map[string]any{"name": "h", "type": "http", "url": "ftp://example.test/mcp"}, true},
		{"sse without url", map[string]any{"name": "s", "type": "sse"}, true},
		{"unsupported type", map[string]any{"name": "w", "type": "websocket", "url": "https://example.test/ws"}, true},
		{"neither command nor url", map[string]any{"name": "empty"}, true},
		{"env entry without a name", map[string]any{"name": "a", "command": "/bin/echo", "env": []map[string]any{{"name": "", "value": "v"}}}, true},
		{"header entry without a name", map[string]any{"name": "h", "type": "http", "url": "https://example.test/mcp", "headers": []map[string]any{{"name": " ", "value": "v"}}}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := startPeer(t, factoryReturning(newFakeHost()), nil)
			p.initialize(nil)
			resp := p.call(MethodSessionNew, map[string]any{
				"cwd":        t.TempDir(),
				"mcpServers": []map[string]any{tc.server},
			})
			if tc.wantErr {
				mustErrorCode(t, resp, CodeInvalidParams)
				return
			}
			mustResult(t, resp)
		})
	}

	// Duplicate names are refused even when both definitions are valid.
	t.Run("duplicate names", func(t *testing.T) {
		p := startPeer(t, factoryReturning(newFakeHost()), nil)
		p.initialize(nil)
		mustErrorCode(t, p.call(MethodSessionNew, map[string]any{
			"cwd": t.TempDir(),
			"mcpServers": []map[string]any{
				{"name": "dup", "command": "/bin/echo"},
				{"name": "dup", "type": "http", "url": "https://example.test/mcp"},
			},
		}), CodeInvalidParams)
	})
}

// TestA2MCPServerConfigConversion pins the ACP → mcp.ServerConfig mapping of
// §4.4: a stdio server keeps an empty Transport (so the mcp package picks
// stdio), an http server keeps an empty Transport, an sse server keeps "sse",
// and env/header arrays become maps.
func TestA2MCPServerConfigConversion(t *testing.T) {
	out, err := convertMCPServers([]MCPServer{
		{Name: "local", Command: "/bin/echo", Args: []string{"a", "b"}, Env: []EnvVar{{Name: "K", Value: "v"}, {Name: "EMPTY", Value: ""}}},
		{Name: "remote-http", Type: "http", URL: "https://example.test/mcp", Headers: []HTTPHeader{{Name: "X", Value: "1"}}},
		{Name: "remote-sse", Type: "sse", URL: "http://127.0.0.1:9/sse"},
	})
	if err != nil {
		t.Fatalf("convertMCPServers: %v", err)
	}
	if len(out) != 3 {
		t.Fatalf("servers = %d, want 3", len(out))
	}
	if out[0].Name != "local" || out[0].Command != "/bin/echo" || out[0].Transport != "" {
		t.Errorf("stdio config = %+v, want an empty Transport (auto stdio)", out[0])
	}
	if len(out[0].Args) != 2 || out[0].Args[0] != "a" || out[0].Args[1] != "b" {
		t.Errorf("stdio args = %v, want [a b] in order", out[0].Args)
	}
	if out[0].Env["K"] != "v" {
		t.Errorf("stdio env = %v, want K=v", out[0].Env)
	}
	if v, ok := out[0].Env["EMPTY"]; !ok || v != "" {
		t.Errorf("empty env value was dropped: %v", out[0].Env)
	}
	if out[1].Transport != "" || out[1].URL != "https://example.test/mcp" || out[1].Headers["X"] != "1" {
		t.Errorf("http config = %+v", out[1])
	}
	if out[2].Transport != MCPTypeSSE || out[2].URL != "http://127.0.0.1:9/sse" {
		t.Errorf("sse config = %+v", out[2])
	}
}

// TestA2CanonicalMCPSnapshotNormalization pins the canonical form of §4.4 that
// the active-session consistency check compares.
func TestA2CanonicalMCPSnapshotNormalization(t *testing.T) {
	got := canonicalMCPSnapshot([]mcp.ServerConfig{
		{Name: "z-remote", URL: "https://example.test/z", Headers: map[string]string{"B": "2", "A": "1"}},
		{Name: "m-sse", URL: "http://127.0.0.1:9/sse", Transport: "sse"},
		{Name: "a-stdio", Command: "/bin/echo", Args: []string{"second", "first"}, Env: map[string]string{"Z": "z", "A": "a"}},
	})
	if len(got) != 3 {
		t.Fatalf("snapshot = %+v", got)
	}
	if got[0].Name != "a-stdio" || got[1].Name != "m-sse" || got[2].Name != "z-remote" {
		t.Fatalf("servers are not ordered by name: %+v", got)
	}
	if got[0].Transport != MCPTypeStdio {
		t.Errorf("a command server normalized to %q, want stdio (a stdio server must never be normalized to http)", got[0].Transport)
	}
	if len(got[0].Args) != 2 || got[0].Args[0] != "second" {
		t.Errorf("args were reordered: %v", got[0].Args)
	}
	if len(got[0].Env) != 2 || got[0].Env[0].Name != "A" || got[0].Env[1].Name != "Z" {
		t.Errorf("env entries are not sorted by name: %+v", got[0].Env)
	}
	if got[1].Transport != MCPTypeSSE {
		t.Errorf("an sse server normalized to %q, want sse", got[1].Transport)
	}
	if got[2].Transport != MCPTypeHTTP {
		t.Errorf("a url server with an empty transport normalized to %q, want http", got[2].Transport)
	}
	if len(got[2].Headers) != 2 || got[2].Headers[0].Name != "A" || got[2].Headers[1].Name != "B" {
		t.Errorf("headers are not sorted by name: %+v", got[2].Headers)
	}

	// Non-ACP fields are ignored, and a stdio server never compares equal to a
	// url server of the same name.
	a := canonicalMCPSnapshot([]mcp.ServerConfig{{Name: "x", Command: "/bin/echo", TimeoutSeconds: 5, OAuth: true, Disabled: true}})
	b := canonicalMCPSnapshot([]mcp.ServerConfig{{Name: "x", Command: "/bin/echo"}})
	if !equalMCPSnapshots(a, b) {
		t.Errorf("non-ACP fields changed the snapshot: %+v vs %+v", a, b)
	}
	stdio := canonicalMCPSnapshot([]mcp.ServerConfig{{Name: "x", Command: "/bin/echo"}})
	http := canonicalMCPSnapshot([]mcp.ServerConfig{{Name: "x", URL: "https://example.test/mcp"}})
	if equalMCPSnapshots(stdio, http) {
		t.Errorf("a stdio server compared equal to an http server")
	}
	sse := canonicalMCPSnapshot([]mcp.ServerConfig{{Name: "x", URL: "https://example.test/mcp", Transport: "sse"}})
	plain := canonicalMCPSnapshot([]mcp.ServerConfig{{Name: "x", URL: "https://example.test/mcp"}})
	if equalMCPSnapshots(sse, plain) {
		t.Errorf("an sse server compared equal to an http server")
	}
	// An empty list and an omitted one are the same snapshot.
	if !equalMCPSnapshots(canonicalMCPSnapshot(nil), canonicalMCPSnapshot([]mcp.ServerConfig{})) {
		t.Errorf("nil and empty server lists compare unequal")
	}
}

// TestA2ActiveLoadAcceptsCanonicallyEqualMCPServers pins spec §4.4 on the load
// path: reordered servers, a reversed env list, an explicit "stdio" type and an
// explicit "http" type all name the same servers, so the active load replays;
// a different transport or an extra server is -32602.
func TestA2ActiveLoadAcceptsCanonicallyEqualMCPServers(t *testing.T) {
	host := newFakeHost()
	p := startPeer(t, factoryReturning(host), nil)
	p.initialize(nil)
	cwd := t.TempDir()
	resp := p.call(MethodSessionNew, map[string]any{
		"cwd": cwd,
		"mcpServers": []map[string]any{
			{"name": "alpha", "command": "/bin/echo", "args": []string{"1", "2"}, "env": []map[string]any{{"name": "B", "value": "2"}, {"name": "A", "value": "1"}}},
			{"name": "beta", "type": "sse", "url": "https://example.test/sse"},
		},
	})
	mustResult(t, resp)
	var out NewSessionResponse
	if err := json.Unmarshal(resp.Result, &out); err != nil {
		t.Fatalf("decode session/new: %v", err)
	}
	id := out.SessionID
	host.setHistory(activeLoadHistory())

	same := []map[string]any{
		{"name": "beta", "type": "sse", "url": "https://example.test/sse"},
		{"name": "alpha", "type": "stdio", "command": "/bin/echo", "args": []string{"1", "2"}, "env": []map[string]any{{"name": "A", "value": "1"}, {"name": "B", "value": "2"}}},
	}
	mustResult(t, p.call(MethodSessionLoad, map[string]any{"sessionId": id, "cwd": cwd, "mcpServers": same}))
	if got := updateKinds(drainUpdates(t, p, 60*time.Millisecond)); len(got) != 2 {
		t.Fatalf("replayed updates = %v, want the two history messages", got)
	}

	// An extra server is a different list.
	mustErrorCode(t, p.call(MethodSessionLoad, map[string]any{"sessionId": id, "cwd": cwd, "mcpServers": append(append([]map[string]any{}, same...),
		map[string]any{"name": "gamma", "command": "/bin/echo"})}), CodeInvalidParams)

	// The same remote server over sse vs http is a different list.
	mustErrorCode(t, p.call(MethodSessionLoad, map[string]any{
		"sessionId": id, "cwd": cwd,
		"mcpServers": []map[string]any{
			{"name": "alpha", "command": "/bin/echo", "args": []string{"1", "2"}, "env": []map[string]any{{"name": "A", "value": "1"}, {"name": "B", "value": "2"}}},
			{"name": "beta", "type": "http", "url": "https://example.test/sse"},
		},
	}), CodeInvalidParams)

	// Args order matters.
	mustErrorCode(t, p.call(MethodSessionLoad, map[string]any{
		"sessionId": id, "cwd": cwd,
		"mcpServers": []map[string]any{
			{"name": "alpha", "command": "/bin/echo", "args": []string{"2", "1"}, "env": []map[string]any{{"name": "A", "value": "1"}, {"name": "B", "value": "2"}}},
			{"name": "beta", "type": "sse", "url": "https://example.test/sse"},
		},
	}), CodeInvalidParams)

	// An omitted list keeps the snapshot and still replays.
	mustResult(t, p.call(MethodSessionLoad, map[string]any{"sessionId": id, "cwd": cwd}))
	if got := updateKinds(drainUpdates(t, p, 60*time.Millisecond)); len(got) != 2 {
		t.Fatalf("replayed updates = %v, want the two history messages", got)
	}
}

// TestA2MCPSnapshotSecretsNeverReachErrorsOrDiag pins spec §4.4/§9: env and
// header values are never echoed in an error message or a diagnostic. A
// mismatched active resume names the servers, never their secrets.
func TestA2MCPSnapshotSecretsNeverReachErrorsOrDiag(t *testing.T) {
	diagBuf := captureDiag(t)
	const envSecret = "s3cr3t-env-value-1"
	const headerSecret = "s3cr3t-header-value-2"
	const newSecret = "s3cr3t-new-value-3"

	host := newFakeHost()
	p := startPeer(t, factoryReturning(host), nil)
	p.initialize(nil)
	cwd := t.TempDir()
	resp := p.call(MethodSessionNew, map[string]any{
		"cwd": cwd,
		"mcpServers": []map[string]any{
			{"name": "alpha", "command": "/bin/echo", "env": []map[string]any{{"name": "API_TOKEN", "value": envSecret}}},
			{"name": "beta", "type": "http", "url": "https://example.test/mcp", "headers": []map[string]any{{"name": "Authorization", "value": headerSecret}}},
		},
	})
	mustResult(t, resp)
	var out NewSessionResponse
	if err := json.Unmarshal(resp.Result, &out); err != nil {
		t.Fatalf("decode session/new: %v", err)
	}
	id := out.SessionID

	mismatch := p.call(MethodSessionResume, map[string]any{
		"sessionId": id, "cwd": cwd,
		"mcpServers": []map[string]any{
			{"name": "alpha", "command": "/bin/echo", "args": []string{"different"}, "env": []map[string]any{{"name": "API_TOKEN", "value": newSecret}}},
			{"name": "beta", "type": "http", "url": "https://example.test/mcp", "headers": []map[string]any{{"name": "Authorization", "value": headerSecret}}},
		},
	})
	mustErrorCode(t, mismatch, CodeInvalidParams)
	msg := mismatch.errorMessage(t)
	for _, secret := range []string{envSecret, headerSecret, newSecret} {
		if strings.Contains(msg, secret) {
			t.Errorf("the resume mismatch error echoes a secret: %q", msg)
		}
	}
	// Any diagnostic emitted must be secret-free too.
	if d := diagBuf.String(); d != "" {
		for _, secret := range []string{envSecret, headerSecret, newSecret} {
			if strings.Contains(d, secret) {
				t.Errorf("a diagnostic echoes an MCP secret: %q", d)
			}
		}
	}
}

// TestA2MCPServersAreNeverPersisted pins spec §4.4: client MCP servers are a
// property of the live session, not of the session file. Even after the session
// has a file of its own (a set_title seed), no server name, command, url or
// secret appears in it.
func TestA2MCPServersAreNeverPersisted(t *testing.T) {
	store := newTestStore(t)
	host := newFakeHost()
	p := startPeer(t, factoryReturning(host), withStore(store))
	p.initialize(nil)
	cwd := t.TempDir()
	const secret = "s3cr3t-in-file-check"
	const serverName = "ephemeral-server"
	resp := p.call(MethodSessionNew, map[string]any{
		"cwd": cwd,
		"mcpServers": []map[string]any{
			{"name": serverName, "command": "/bin/echo", "args": []string{"--token", secret}},
			{"name": "remote", "type": "http", "url": "https://example.test/mcp", "headers": []map[string]any{{"name": "X", "value": secret}}},
		},
	})
	mustResult(t, resp)
	var out NewSessionResponse
	if err := json.Unmarshal(resp.Result, &out); err != nil {
		t.Fatalf("decode session/new: %v", err)
	}
	id := out.SessionID

	// Force a session file into existence (a header-only seed write).
	mustResult(t, p.call(MethodSessionSetTitle, map[string]any{"sessionId": id, "title": "kept"}))

	raw, err := os.ReadFile(store.Dir() + "/" + sessionstore.FileName(id))
	if err != nil {
		t.Fatalf("read session file: %v", err)
	}
	body := string(raw)
	for _, needle := range []string{serverName, secret, "example.test/mcp", "mcpServers"} {
		if strings.Contains(body, needle) {
			t.Errorf("the session file contains %q: %s", needle, body)
		}
	}
}
