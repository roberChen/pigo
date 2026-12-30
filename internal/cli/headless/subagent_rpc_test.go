package headless

// Tests for the sub-agent RPC subprocess mode (US-019, #135): the pure
// filterBuiltinTools helper and the RunSubAgentRPC validation branches
// (method-not-found, invalid params, parse error) that return RPC errors before
// any provider is resolved. The happy-path transport is covered in
// internal/runtime via a compiled helper binary; RunSubAgentOnce (the agent
// core) is covered there with a faux provider.

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/cli/run"
	"github.com/roberChen/pigo/internal/jsonrpc"
	"github.com/roberChen/pigo/internal/logging"
	"github.com/roberChen/pigo/internal/runtime"
	"github.com/roberChen/pigo/internal/sessionshell"
)

// TestFilterBuiltinTools verifies the subprocess tool filter: an empty name
// list keeps all builtins, a subset keeps only the named tools, and unknown
// names are silently ignored.
func TestFilterBuiltinTools(t *testing.T) {
	all := run.BuiltinTools(t.TempDir(), false)
	if len(all) == 0 {
		t.Fatal("BuiltinTools returned no tools")
	}
	namesOf := func(ts []agentcore.AgentTool) []string {
		out := make([]string, len(ts))
		for i, tl := range ts {
			out[i] = tl.Name()
		}
		return out
	}

	if got := filterBuiltinTools(all, nil); len(got) != len(all) {
		t.Errorf("nil names kept %d, want all %d", len(got), len(all))
	}
	if got := filterBuiltinTools(all, []string{}); len(got) != len(all) {
		t.Errorf("empty names kept %d, want all %d", len(got), len(all))
	}

	got := filterBuiltinTools(all, []string{"read", "grep"})
	if len(got) != 2 {
		t.Fatalf("subset kept %d, want 2: %v", len(got), namesOf(got))
	}
	gotNames := namesOf(got)
	if gotNames[0] != "read" || gotNames[1] != "grep" {
		t.Errorf("subset names = %v, want [read grep]", gotNames)
	}

	// Unknown names are ignored, known ones kept.
	got = filterBuiltinTools(all, []string{"read", "does-not-exist"})
	if len(got) != 1 || got[0].Name() != "read" {
		t.Errorf("unknown-name filter kept %v, want [read]", namesOf(got))
	}
}

// TestRunSubAgentRPCValidation verifies the subprocess returns JSON-RPC errors
// for malformed requests without reaching provider resolution: a parse error,
// an unknown method, and missing prompt/model params. These branches are the
// server's contract for bad input and need not involve a provider.
func TestRunSubAgentRPCValidation(t *testing.T) {
	cases := []struct {
		name     string
		line     string
		wantCode int
		wantMsg  string
	}{
		{"parse error", "not-json", -32700, "parse error"},
		{"method not found", `{"jsonrpc":"2.0","id":1,"method":"other","params":{}}`, -32601, "method not found"},
		{"missing prompt", `{"jsonrpc":"2.0","id":2,"method":"` + runtime.SubAgentRPCMethod + `","params":{"model":"x"}}`, -32602, "prompt and model are required"},
		{"missing model", `{"jsonrpc":"2.0","id":3,"method":"` + runtime.SubAgentRPCMethod + `","params":{"prompt":"x"}}`, -32602, "prompt and model are required"},
		{"unsupported rpc version", `{"jsonrpc":"2.0","id":4,"method":"` + runtime.SubAgentRPCMethod + `","params":{"prompt":"x","model":"m","rpcVersion":99}}`, -32602, "unsupported rpcVersion"},
		{"negative timeout", `{"jsonrpc":"2.0","id":5,"method":"` + runtime.SubAgentRPCMethod + `","params":{"prompt":"x","model":"m","rpcVersion":2,"timeoutMs":-1}}`, -32602, "negative timeoutMs"},
		{"unknown explicit provider", `{"jsonrpc":"2.0","id":8,"method":"` + runtime.SubAgentRPCMethod + `","params":{"prompt":"x","model":"m","provider":"no-such-provider","rpcVersion":2}}`, -32603, "unknown --provider"},
		{"logDir outside trusted roots", `{"jsonrpc":"2.0","id":6,"method":"` + runtime.SubAgentRPCMethod + `","params":{"prompt":"x","model":"m","rpcVersion":2,"logDir":"/tmp/pigo-outside-root","allowedRoots":["` + strings.ReplaceAll(t.TempDir(), `\`, `\\`) + `"]}}`, -32602, "without trusted allowed roots"},
		{"path without trusted roots", `{"jsonrpc":"2.0","id":7,"method":"` + runtime.SubAgentRPCMethod + `","params":{"prompt":"x","model":"m","rpcVersion":2,"tentativeDir":"/tmp/tent"}}`, -32602, "without trusted allowed roots"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var out, errOut bytes.Buffer
			code := RunSubAgentRPC(context.Background(), strings.NewReader(c.line+"\n"), &out, &errOut)
			if code != 0 {
				t.Errorf("exit code = %d, want 0 (validation errors are RPC responses, not non-zero exits)", code)
			}
			line, _ := out.ReadString('\n')
			if line == "" {
				t.Fatal("no response written")
			}
			var resp jsonrpc.Response
			if err := json.Unmarshal([]byte(line), &resp); err != nil {
				t.Fatalf("unmarshal response %q: %v", line, err)
			}
			if resp.Error == nil {
				t.Fatalf("response has no error: %s", line)
			}
			if resp.Error.Code != c.wantCode {
				t.Errorf("error code = %d, want %d (msg=%q)", resp.Error.Code, c.wantCode, resp.Error.Message)
			}
			if !strings.Contains(resp.Error.Message, c.wantMsg) {
				t.Errorf("error msg = %q, want it to contain %q", resp.Error.Message, c.wantMsg)
			}
		})
	}
}

// TestRunSubAgentRPCScannerError verifies a stdin read error (a line exceeding
// the scanner cap) is surfaced on stderr and yields a non-zero exit, rather
// than a silent clean exit.
func TestRunSubAgentRPCScannerError(t *testing.T) {
	// A line longer than the 16 MiB scanner cap triggers a scanner error.
	huge := strings.Repeat("a", 17*1024*1024)
	var out, errOut bytes.Buffer
	code := RunSubAgentRPC(context.Background(), strings.NewReader(huge), &out, &errOut)
	if code == 0 {
		t.Error("exit code = 0 on scanner error, want non-zero")
	}
	if !strings.Contains(errOut.String(), "subagent-rpc stdin") {
		t.Errorf("stderr = %q, want it to mention 'subagent-rpc stdin'", errOut.String())
	}
}

// TestSubAgentChildConfigFailClosed verifies the process-isolated child installs
// the fail-closed permission gate (spec-host-standard-interface §3.3 item 3,
// TC-PERM-017/026): only read_only built-in tools run; session and side_effect
// tools are denied with an explanatory result, and an external tool that merely
// reports a read-only name is not exempt.
func TestSubAgentChildConfigFailClosed(t *testing.T) {
	cwd := t.TempDir()
	sh, err := sessionshell.New(sessionshell.Options{Dir: cwd})
	if err != nil {
		t.Fatalf("sessionshell.New: %v", err)
	}
	defer sh.Close()
	tools, runCfg := subAgentChildConfig(cwd, sh, "test-model", "test-provider", nil, nil)
	if runCfg.Batch.ToolExecutorConfig.AuthorizeToolCall == nil {
		t.Fatal("process child config has no AuthorizeToolCall gate")
	}
	byName := make(map[string]agentcore.AgentTool, len(tools))
	for _, tl := range tools {
		byName[tl.Name()] = tl
	}
	gate := runCfg.Batch.ToolExecutorConfig.AuthorizeToolCall

	read := byName["read"]
	if read == nil {
		t.Fatal("child tool set has no read tool")
	}
	if dec := gate(context.Background(), agentcore.AgentToolCall{ID: "1", Name: "read"}, read); dec != nil && dec.Block {
		t.Errorf("read_only tool 'read' blocked by fail-closed gate: %+v", dec)
	}

	for _, name := range []string{"bash", "write", "edit", "todo"} {
		tl := byName[name]
		if tl == nil {
			t.Fatalf("child tool set has no %q tool", name)
		}
		dec := gate(context.Background(), agentcore.AgentToolCall{ID: "2", Name: name}, tl)
		if dec == nil || !dec.Block {
			t.Errorf("%q was not blocked by the fail-closed gate", name)
			continue
		}
		if dec.Content == nil || !strings.Contains(agentcore.ContentToText(*dec.Content), "denied") {
			t.Errorf("%q denial has no explanatory message: %+v", name, dec)
		}
	}

	// A same-named external stub must not be exempt: classification is by concrete
	// built-in type identity, never by name.
	stub := stubTool{name: "read"}
	if dec := gate(context.Background(), agentcore.AgentToolCall{ID: "3", Name: "read"}, stub); dec == nil || !dec.Block {
		t.Error("external tool named 'read' was not blocked (name-based exemption leaked in)")
	}
}

// stubTool is an external AgentTool that reports a built-in name but declares no
// Safety method; the gate must classify it as side_effect.
type stubTool struct{ name string }

func (s stubTool) Name() string        { return s.name }
func (s stubTool) Description() string { return "stub" }
func (s stubTool) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{}}`)
}
func (s stubTool) ExecutionMode() agentcore.ToolExecutionMode {
	return agentcore.ToolExecutionParallel
}
func (s stubTool) Execute(context.Context, string, json.RawMessage, agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	return agentcore.AgentToolResult{}, nil
}

func TestValidateSubAgentRPCPathsTrustedRoots(t *testing.T) {
	root := t.TempDir()
	t.Setenv(runtime.SubAgentAllowedRootsEnv, root)
	if err := validateSubAgentRPCPaths(runtime.SubAgentRunParams{
		LogDir: root, RPCVersion: 2, AllowedRoots: []string{"/"},
	}); err != nil {
		t.Fatalf("trusted env root rejected: %v", err)
	}
	outside := t.TempDir()
	if err := validateSubAgentRPCPaths(runtime.SubAgentRunParams{
		LogDir: outside, RPCVersion: 2, AllowedRoots: []string{"/"},
	}); err == nil || !strings.Contains(err.Error(), "outside") && !strings.Contains(err.Error(), "trusted") {
		t.Fatalf("request-supplied AllowedRoots self-authorized outside path: %v", err)
	}
	t.Setenv(runtime.SubAgentAllowedRootsEnv, "/")
	if err := validateSubAgentRPCPaths(runtime.SubAgentRunParams{LogDir: root, RPCVersion: 2}); err == nil || !strings.Contains(err.Error(), "too broad") {
		t.Fatalf("filesystem root allowed root = %v, want too broad", err)
	}
}

func TestSubAgentChildConfigWiresLogAndSessionPaths(t *testing.T) {
	cwd := t.TempDir()
	sh, err := sessionshell.New(sessionshell.Options{Dir: cwd})
	if err != nil {
		t.Fatal(err)
	}
	defer sh.Close()
	logRoot := t.TempDir()
	h, _, err := logging.Open(logging.Options{Dir: logRoot})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if got := logging.RootDir(); got != "" {
		t.Fatalf("independent Open changed global root to %q", got)
	}
	tools, _ := subAgentChildConfig(cwd, sh, "test-model", "test-provider", nil, nil)
	var logTool *runtime.LogReadTool
	for _, tl := range tools {
		if v, ok := tl.(*runtime.LogReadTool); ok {
			logTool = v
		}
	}
	if logTool == nil || logTool.LogDir != logRoot {
		t.Fatalf("RPC child log_read root = %+v, want %q", logTool, logRoot)
	}

	custom := t.TempDir()
	tools2, _ := subAgentChildConfig(cwd, sh, "test-model", "test-provider", nil, nil, subAgentChildPaths{LogDir: logRoot, SessionDir: custom})
	for _, tl := range tools2 {
		switch v := tl.(type) {
		case *runtime.LogReadTool:
			if v.LogDir != logRoot || v.SessionDir != custom {
				t.Fatalf("log_read paths = (%q,%q), want (%q,%q)", v.LogDir, v.SessionDir, logRoot, custom)
			}
		case *runtime.SessionLogTool:
			if v.SessionDir != custom {
				t.Fatalf("session_log SessionDir = %q, want %q", v.SessionDir, custom)
			}
		}
	}
}
