package run

// Tests for the cancellable assembly and the two-layer resource ownership of
// spec-acp-osc §4.1:
//
//   - SetupEnvInContext aborts on a cancelled context instead of returning a
//     half-built Env, and threads the context into the shell, plugin discovery
//     and MCP dialing;
//   - every error path rolls back exactly the resources this call created (the
//     session shell, the memory store, the plugin manager, the MCP manager), in
//     reverse creation order, and leaves resources handed in by the caller alone;
//   - CloseEnv is the caller's half: it releases the four owned fields in reverse
//     creation order and is idempotent;
//   - WithMCPServers layers session-scoped server definitions over the global
//     configuration without modifying the global table, and an empty list keeps
//     the global configuration; --no-tools dials nothing.
//
// Everything is hermetic: PIGO_HOME points at a temp dir, the MCP server is a
// loopback httptest endpoint, and the plugin is a shell script that speaks the
// handshake — no network, no real user state.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/cli/config"
	"github.com/roberChen/pigo/internal/mcp"
	"github.com/roberChen/pigo/internal/memory"
	"github.com/roberChen/pigo/internal/sessionshell"
)

// setupCtxHome isolates the global config layers and returns the temp home.
func setupCtxHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("PIGO_HOME", home)
	t.Setenv("OPENROUTER_API_KEY", "test-key")
	t.Setenv("PIGO_SKILLS_DIR", t.TempDir())
	return home
}

// loopbackMCP starts an httptest MCP server that answers initialize and
// tools/list, and counts every request it receives. It is the same loopback
// mirror the agenthost matrix tests use (spec §8.1: "本地 loopback MCP").
func loopbackMCP(t *testing.T) (url string, hits *int32) {
	t.Helper()
	var n int32
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			ID     int64  `json:"id"`
			Method string `json:"method"`
		}
		_ = json.Unmarshal(body, &req)
		mu.Lock()
		n++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":{"protocolVersion":%q,"serverInfo":{"name":"ctx-demo"},"capabilities":{"tools":{}}}}`, req.ID, mcp.ProtocolVersion)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":{"tools":[{"name":"echo","description":"echo back","inputSchema":{"type":"object"}}]}}`, req.ID)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL, &n
}

// shellClosed reports whether sh has been closed. A closed shell refuses to
// start anything (a fork of it starts closed and reports 130), while a live one
// runs "true" and reports 0 — an observation that needs no test-only accessor on
// sessionshell.Shell.
func shellClosed(t *testing.T, sh *sessionshell.Shell) bool {
	t.Helper()
	if sh == nil {
		t.Fatal("shellClosed: nil shell")
	}
	child := sh.Fork()
	defer child.Close()
	return child.Run(context.Background(), "true", sessionshell.RunOptions{}) == 130
}

// fakePluginScript returns the source of a plugin that answers the initialize
// handshake with an empty manifest and drops a marker file when it receives the
// shutdown notification plugin.Close sends — the observable proof that the
// manager holding it was closed.
func fakePluginScript(marker string) string {
	return `#!/bin/sh
while IFS= read -r line; do
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":1,"result":{"name":"ctx-plugin","version":"1","tools":[]}}\n' ;;
    *'"method":"shutdown"'*)
      : > "` + marker + `" ;;
  esac
done
`
}

// installFakePlugin writes the fake plugin into <home>/plugins and returns the
// marker path plugin.Close writes.
func installFakePlugin(t *testing.T, home string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake plugin is a shell script (unix-only)")
	}
	dir := filepath.Join(home, "plugins")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir plugins: %v", err)
	}
	marker := filepath.Join(home, "plugin-closed.marker")
	if err := os.WriteFile(filepath.Join(dir, "ctx-plugin"), []byte(fakePluginScript(marker)), 0o755); err != nil {
		t.Fatalf("write fake plugin: %v", err)
	}
	return marker
}

// baseSpec is the assembly input every test shares: a resolvable provider, no
// skills, and the standard builtin tool set.
func baseSpec() (model, baseURL, protocol, providerName, apiKey string, noTools, noSkills bool, systemPrompt string, appendPrompt []string) {
	return "openrouter/free", "", "", "", "", false, true, "", nil
}

// TestSetupEnvInContextCancelledBeforeAssembly pins the cheapest cancellation:
// a context already cancelled yields its error and builds nothing, so no shell,
// plugin or MCP connection is created at all.
func TestSetupEnvInContextCancelledBeforeAssembly(t *testing.T) {
	setupCtxHome(t)

	shells := 0
	origShell := newSessionShell
	newSessionShell = func(ctx context.Context, dir string, env []string) (*config.Session, error) {
		shells++
		return origShell(ctx, dir, env)
	}
	t.Cleanup(func() { newSessionShell = origShell })

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	model, baseURL, protocol, providerName, apiKey, noTools, noSkills, sysPrompt, appendPrompt := baseSpec()
	_, err := SetupEnvInContext(ctx, t.TempDir(), model, baseURL, protocol, providerName, apiKey, noTools, noSkills, sysPrompt, appendPrompt, false, ToolPolicy{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("SetupEnvInContext(cancelled) = %v, want context.Canceled", err)
	}
	if shells != 0 {
		t.Fatalf("the shell seam was called %d times for a cancelled context, want 0", shells)
	}
}

// TestSetupEnvInContextRollsBackTheShellOnProviderError pins the shell half of
// the rollback on the earliest error path: the shell is created before the
// provider is resolved, so a provider that cannot be resolved must close it.
func TestSetupEnvInContextRollsBackTheShellOnProviderError(t *testing.T) {
	setupCtxHome(t)

	var shells []*sessionshell.Shell
	origShell := newSessionShell
	newSessionShell = func(ctx context.Context, dir string, env []string) (*config.Session, error) {
		s, err := origShell(ctx, dir, env)
		if s != nil {
			shells = append(shells, s.Shell)
		}
		return s, err
	}
	t.Cleanup(func() { newSessionShell = origShell })

	mcpDialed := false
	origMCP := connectMCP
	connectMCP = func(ctx context.Context, cfgs []mcp.ServerConfig, w io.Writer) *mcp.Manager {
		mcpDialed = true
		return origMCP(ctx, cfgs, w)
	}
	t.Cleanup(func() { connectMCP = origMCP })

	model, baseURL, protocol, _, apiKey, noTools, noSkills, sysPrompt, appendPrompt := baseSpec()
	// An unknown provider name is refused by ResolveNamedProvider, which is the
	// "provider resolution failure" the rollback exists for.
	_, err := SetupEnvInContext(context.Background(), t.TempDir(), model, baseURL, protocol, "definitely-not-a-provider", apiKey, noTools, noSkills, sysPrompt, appendPrompt, false, ToolPolicy{})
	if err == nil {
		t.Fatal("SetupEnvInContext with an unknown provider name succeeded, want an error")
	}
	if len(shells) != 1 {
		t.Fatalf("shells created = %d, want 1", len(shells))
	}
	if !shellClosed(t, shells[0]) {
		t.Fatal("the shell created before the provider failure was not closed: the error path leaks a shell")
	}
	if mcpDialed {
		t.Fatal("MCP was dialed after the provider failed to resolve")
	}
}

// TestSetupEnvInContextRollsBackEveryCreatedResource is the full rollback: the
// tool policy is validated only after the shell, the memory store, the plugin
// manager and the MCP manager exist, so a policy naming a nonexistent tool makes
// setupEnv fail with all four created — and all four must be closed.
func TestSetupEnvInContextRollsBackEveryCreatedResource(t *testing.T) {
	home := setupCtxHome(t)
	marker := installFakePlugin(t, home)
	url, _ := loopbackMCP(t)

	var shells []*sessionshell.Shell
	origShell := newSessionShell
	newSessionShell = func(ctx context.Context, dir string, env []string) (*config.Session, error) {
		s, err := origShell(ctx, dir, env)
		if s != nil {
			shells = append(shells, s.Shell)
		}
		return s, err
	}
	t.Cleanup(func() { newSessionShell = origShell })

	var stores []*memory.Store
	origMem := openMemoryStore
	openMemoryStore = func(enabled bool) (*memory.Store, error) {
		st, err := origMem(enabled)
		if st != nil {
			stores = append(stores, st)
		}
		return st, err
	}
	t.Cleanup(func() { openMemoryStore = origMem })

	var mcpMgr *mcp.Manager
	origMCP := connectMCP
	connectMCP = func(ctx context.Context, cfgs []mcp.ServerConfig, w io.Writer) *mcp.Manager {
		mcpMgr = origMCP(ctx, cfgs, w)
		return mcpMgr
	}
	t.Cleanup(func() { connectMCP = origMCP })

	model, baseURL, protocol, providerName, apiKey, noTools, noSkills, sysPrompt, appendPrompt := baseSpec()
	bad := NewToolPolicy([]string{"no-such-tool"}, nil)
	_, err := SetupEnvInContext(context.Background(), t.TempDir(), model, baseURL, protocol, providerName, apiKey, noTools, noSkills, sysPrompt, appendPrompt, true /*memEnabled*/, bad, WithMCPServers([]mcp.ServerConfig{{Name: "ctx-demo", URL: url}}))
	if err == nil {
		t.Fatal("SetupEnvInContext with an unknown allowed tool succeeded, want a validation error")
	}

	// The MCP manager: the server really connected (so Close has something to
	// release), and after the rollback it has no clients left.
	if mcpMgr == nil {
		t.Fatal("the MCP seam was not called")
	}
	if got := mcpMgr.Servers(); len(got) != 0 {
		t.Fatalf("MCP servers after the failed assembly = %v, want none (the manager was not closed)", got)
	}
	// The memory store: its database is closed.
	if len(stores) != 1 {
		t.Fatalf("memory stores opened = %d, want 1", len(stores))
	}
	if stores[0].DB().Ping() == nil {
		t.Fatal("the memory database is still open after the failed assembly")
	}
	// The plugin manager: the plugin's shutdown notification was delivered.
	waitForFile(t, marker, "the plugin to be shut down by the rollback")
	// The shell: closed, so it refuses to run.
	if len(shells) != 1 {
		t.Fatalf("shells created = %d, want 1", len(shells))
	}
	if !shellClosed(t, shells[0]) {
		t.Fatal("the shell is still live after the failed assembly")
	}
}

// TestSetupEnvInContextRollsBackOnCancelledMCPDial pins the MCP-cancellation
// rule from §4.1: Connect stops on a cancelled context, and setupEnv then closes
// the manager (whatever connected before the cancellation) and returns ctx.Err()
// instead of a half-built Env.
func TestSetupEnvInContextRollsBackOnCancelledMCPDial(t *testing.T) {
	setupCtxHome(t)
	url, _ := loopbackMCP(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var mcpMgr *mcp.Manager
	origMCP := connectMCP
	connectMCP = func(inner context.Context, cfgs []mcp.ServerConfig, w io.Writer) *mcp.Manager {
		mcpMgr = origMCP(inner, cfgs, w)
		// The request is cancelled right after the dial finished: exactly the
		// window where a real server already connected.
		cancel()
		return mcpMgr
	}
	t.Cleanup(func() { connectMCP = origMCP })

	model, baseURL, protocol, providerName, apiKey, noTools, noSkills, sysPrompt, appendPrompt := baseSpec()
	_, err := SetupEnvInContext(ctx, t.TempDir(), model, baseURL, protocol, providerName, apiKey, noTools, noSkills, sysPrompt, appendPrompt, false, ToolPolicy{}, WithMCPServers([]mcp.ServerConfig{{Name: "ctx-demo", URL: url}}))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("SetupEnvInContext with a cancelled dial = %v, want context.Canceled", err)
	}
	if mcpMgr == nil {
		t.Fatal("the MCP seam was not called")
	}
	if got := mcpMgr.Servers(); len(got) != 0 {
		t.Fatalf("MCP servers after the cancelled assembly = %v, want none (the manager was not closed)", got)
	}
}

// TestWithMCPServersMergesOverGlobalConfig pins §4.4 at the assembly level: a
// session definition whose name matches a global one replaces it (the client's
// server is the one that dials), a new name is appended, the global table itself
// is untouched, and an empty list keeps the global configuration.
func TestWithMCPServersMergesOverGlobalConfig(t *testing.T) {
	setupCtxHome(t)
	url, hits := loopbackMCP(t)
	deadURL, deadHits := loopbackMCP(t)

	global := []mcp.ServerConfig{
		{Name: "global-only", Command: "unused", Disabled: true},
		// The global definition of "shared" points at a server that must NOT be the
		// one dialed: the session definition replaces it.
		{Name: "shared", URL: deadURL},
	}
	config.SetCurrentMCP(global)
	t.Cleanup(func() { config.SetCurrentMCP(nil) })

	model, baseURL, protocol, providerName, apiKey, noTools, noSkills, sysPrompt, appendPrompt := baseSpec()
	env, err := SetupEnvInContext(context.Background(), t.TempDir(), model, baseURL, protocol, providerName, apiKey, noTools, noSkills, sysPrompt, appendPrompt, false, ToolPolicy{},
		WithMCPServers([]mcp.ServerConfig{
			{Name: "shared", URL: url},
			{Name: "client-only", Command: "unused", Disabled: true},
		}))
	if err != nil {
		t.Fatalf("SetupEnvInContext: %v", err)
	}
	defer func() { _ = CloseEnv(env) }()

	// The session's definition of "shared" won: the live endpoint is the one that
	// received the handshake, the global one was never contacted.
	if got := *hits; got == 0 {
		t.Fatal("the session's definition of \"shared\" was not dialed (the global one won)")
	}
	if got := *deadHits; got != 0 {
		t.Fatalf("the global definition of \"shared\" was dialed (%d requests), want 0: the session's definition must override it", got)
	}
	if !env.MCP.Active("shared") {
		t.Fatal("\"shared\" is not active after the assembly")
	}
	// The appended server keeps its definition (so /mcp can list it) and is off
	// because it was disabled.
	var names []string
	for _, st := range env.MCP.Statuses() {
		names = append(names, st.Name)
	}
	if strings.Join(names, ",") != "global-only,shared,client-only" {
		t.Fatalf("MCP statuses = %v, want [global-only shared client-only] (global order, then appended)", names)
	}
	// The MCP tool of the overriding server is advertised.
	found := false
	for _, tool := range env.Tools {
		if tool.Name() == "mcp__shared__echo" {
			found = true
		}
	}
	if !found {
		t.Fatal("the overriding server's tool was not advertised")
	}

	// The global configuration table was not modified.
	after := config.CurrentMCP()
	if len(after) != 2 {
		t.Fatalf("config.CurrentMCP() after the assembly has %d entries, want the original 2", len(after))
	}
	if after[0].Name != "global-only" || after[1].Name != "shared" || after[1].URL != deadURL {
		t.Fatalf("config.CurrentMCP() = %+v, want the original table untouched", after)
	}
}

// TestWithMCPServersEmptyKeepsGlobalConfig pins the empty-list rule: no client
// servers means "the global configuration applies", not "no servers".
func TestWithMCPServersEmptyKeepsGlobalConfig(t *testing.T) {
	setupCtxHome(t)
	url, hits := loopbackMCP(t)
	config.SetCurrentMCP([]mcp.ServerConfig{{Name: "global-demo", URL: url}})
	t.Cleanup(func() { config.SetCurrentMCP(nil) })

	model, baseURL, protocol, providerName, apiKey, noTools, noSkills, sysPrompt, appendPrompt := baseSpec()
	for _, tc := range []struct {
		name string
		opts []Option
	}{
		{"no option", nil},
		{"nil list", []Option{WithMCPServers(nil)}},
		{"empty list", []Option{WithMCPServers([]mcp.ServerConfig{})}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := *hits
			env, err := SetupEnvInContext(context.Background(), t.TempDir(), model, baseURL, protocol, providerName, apiKey, noTools, noSkills, sysPrompt, appendPrompt, false, ToolPolicy{}, tc.opts...)
			if err != nil {
				t.Fatalf("SetupEnvInContext: %v", err)
			}
			defer func() { _ = CloseEnv(env) }()
			if !env.MCP.Active("global-demo") {
				t.Fatal("the globally configured server was not dialed")
			}
			if *hits <= before {
				t.Fatal("the loopback server received no request")
			}
		})
	}
}

// TestSetupEnvInContextNoToolsSkipsMCP pins the hard --no-tools boundary: with
// tools disabled no MCP manager exists and nothing is dialed — neither the
// client's servers nor the globally configured ones. The client servers are
// reported by a diagnostic instead.
func TestSetupEnvInContextNoToolsSkipsMCP(t *testing.T) {
	setupCtxHome(t)
	url, hits := loopbackMCP(t)
	config.SetCurrentMCP([]mcp.ServerConfig{{Name: "global-demo", URL: url}})
	t.Cleanup(func() { config.SetCurrentMCP(nil) })

	mcpDialed := false
	origMCP := connectMCP
	connectMCP = func(ctx context.Context, cfgs []mcp.ServerConfig, w io.Writer) *mcp.Manager {
		mcpDialed = true
		return origMCP(ctx, cfgs, w)
	}
	t.Cleanup(func() { connectMCP = origMCP })

	model, baseURL, protocol, providerName, apiKey, _, noSkills, sysPrompt, appendPrompt := baseSpec()
	env, err := SetupEnvInContext(context.Background(), t.TempDir(), model, baseURL, protocol, providerName, apiKey, true /*noTools*/, noSkills, sysPrompt, appendPrompt, false, ToolPolicy{},
		WithMCPServers([]mcp.ServerConfig{{Name: "client-demo", URL: url}}))
	if err != nil {
		t.Fatalf("SetupEnvInContext(noTools): %v", err)
	}
	defer func() { _ = CloseEnv(env) }()
	if env.MCP != nil {
		t.Fatal("--no-tools built an MCP manager")
	}
	if mcpDialed {
		t.Fatal("--no-tools dialed MCP")
	}
	if got := *hits; got != 0 {
		t.Fatalf("the loopback server received %d requests under --no-tools, want 0", got)
	}
	if len(env.Tools) != 0 {
		t.Fatalf("--no-tools advertised %d tools, want 0", len(env.Tools))
	}
	// The shell is still assembled: --no-tools removes tools, not the shell.
	if env.Shell == nil {
		t.Fatal("--no-tools left the session shell nil")
	}
}

// TestSetupEnvInContextToolPolicyStillFilters pins that the policy boundary
// still applies after the MCP merge: a server's tools are subject to
// --allowed-tools exactly like the builtins, so the session-scoped definition
// cannot widen the boundary.
func TestSetupEnvInContextToolPolicyStillFilters(t *testing.T) {
	setupCtxHome(t)
	url, _ := loopbackMCP(t)

	model, baseURL, protocol, providerName, apiKey, noTools, noSkills, sysPrompt, appendPrompt := baseSpec()
	env, err := SetupEnvInContext(context.Background(), t.TempDir(), model, baseURL, protocol, providerName, apiKey, noTools, noSkills, sysPrompt, appendPrompt, false,
		NewToolPolicy([]string{"read,mcp__ctx_demo__echo"}, nil),
		WithMCPServers([]mcp.ServerConfig{{Name: "ctx-demo", URL: url}}))
	if err != nil {
		t.Fatalf("SetupEnvInContext: %v", err)
	}
	defer func() { _ = CloseEnv(env) }()

	var got []string
	for _, tool := range env.Tools {
		got = append(got, tool.Name())
	}
	if strings.Join(got, ",") != "read,mcp__ctx_demo__echo" {
		t.Fatalf("tool set = %v, want exactly the allow-listed builtin and MCP tool", got)
	}
}

// TestCloseEnvClosesEveryFieldAndIsIdempotent pins the caller's half of the
// ownership story: CloseEnv releases the MCP manager, the plugin manager, the
// memory store and the shell, in reverse creation order, and calling it twice is
// safe (each underlying Close is idempotent).
func TestCloseEnvClosesEveryFieldAndIsIdempotent(t *testing.T) {
	home := setupCtxHome(t)
	marker := installFakePlugin(t, home)
	url, _ := loopbackMCP(t)
	config.SetCurrentMCP([]mcp.ServerConfig{{Name: "global-demo", URL: url}})
	t.Cleanup(func() { config.SetCurrentMCP(nil) })

	model, baseURL, protocol, providerName, apiKey, noTools, noSkills, sysPrompt, appendPrompt := baseSpec()
	env, err := SetupEnvInContext(context.Background(), t.TempDir(), model, baseURL, protocol, providerName, apiKey, noTools, noSkills, sysPrompt, appendPrompt, true /*memEnabled*/, ToolPolicy{})
	if err != nil {
		t.Fatalf("SetupEnvInContext: %v", err)
	}
	if env.MCP == nil || env.Plugins == nil || env.Memory == nil || env.Shell == nil {
		t.Fatalf("the assembly did not create all four resources: MCP=%v Plugins=%v Memory=%v Shell=%v",
			env.MCP != nil, env.Plugins != nil, env.Memory != nil, env.Shell != nil)
	}

	// The close order is the reverse of the creation order.
	var steps []string
	for _, s := range envCloseSteps(env) {
		steps = append(steps, s.what)
	}
	if strings.Join(steps, ">") != "mcp>plugins>memory>shell" {
		t.Fatalf("CloseEnv order = %s, want mcp>plugins>memory>shell", strings.Join(steps, ">"))
	}
	if got := envCloseSteps(Env{}); len(got) != 0 {
		t.Fatalf("envCloseSteps(Env{}) = %d steps, want 0 (nil fields are skipped)", len(got))
	}

	if err := CloseEnv(env); err != nil {
		t.Fatalf("CloseEnv: %v", err)
	}
	if len(env.MCP.Servers()) != 0 {
		t.Fatal("CloseEnv left MCP clients connected")
	}
	if env.Memory.DB().Ping() == nil {
		t.Fatal("CloseEnv left the memory database open")
	}
	if !shellClosed(t, env.Shell) {
		t.Fatal("CloseEnv left the shell live")
	}
	waitForFile(t, marker, "the plugin to be shut down by CloseEnv")

	// A second call is a no-op: every underlying Close is idempotent.
	if err := CloseEnv(env); err != nil {
		t.Fatalf("CloseEnv second call = %v, want nil (idempotent)", err)
	}
}

// TestCloseEnvZeroValue pins the empty case: an Env with no owned resources has
// nothing to close and reports no error (a caller may CloseEnv unconditionally).
func TestCloseEnvZeroValue(t *testing.T) {
	if err := CloseEnv(Env{}); err != nil {
		t.Fatalf("CloseEnv(zero) = %v, want nil", err)
	}
	if err := CloseEnv(Env{}); err != nil {
		t.Fatalf("CloseEnv(zero) second call = %v, want nil", err)
	}
}

// waitForFile waits briefly for a marker file the fake plugin writes when it is
// shut down. It is a liveness wait: the marker is written by a child process, so
// a passing test may need a few iterations.
func waitForFile(t *testing.T, path, what string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s (%s)", what, path)
		}
		time.Sleep(2 * time.Millisecond)
	}
}
