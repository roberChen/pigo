package acp

// This file tests the canonical MCP client snapshot (spec-acp-osc §4.4): server
// order, env/header map order and transport spelling must not affect the
// consistency check of an active session/load|resume, Args order and values
// must, and the snapshot never reaches the session file.

import (
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/mcp"
	sessionstore "github.com/roberChen/pigo/internal/session"
)

func TestCanonicalMCPSnapshotNormalizes(t *testing.T) {
	servers := []mcp.ServerConfig{
		{
			Name:    " zeta ",
			URL:     " https://example.test/mcp ",
			Headers: map[string]string{"B": "2", "A": "1"},
			// Transport spelling is case-insensitive and trimmed.
			Transport: " SSE ",
			// Non-ACP fields are ignored by the snapshot.
			TimeoutSeconds: 30,
		},
		{
			Name:    "alpha",
			Command: "/bin/echo",
			Args:    []string{"z", "a", "m"},
			Env:     map[string]string{"ZED": "9", "ALPHA": "1"},
			// A command server is always stdio, whatever the transport says.
			Transport: MCPTypeHTTP,
		},
		{Name: "beta", URL: "https://example.test/beta"},
	}

	snap := canonicalMCPSnapshot(servers)
	if len(snap) != 3 {
		t.Fatalf("snapshot has %d servers, want 3", len(snap))
	}
	// Sorted by name.
	for i, want := range []string{"alpha", "beta", "zeta"} {
		if snap[i].Name != want {
			t.Fatalf("server %d = %q, want %q", i, snap[i].Name, want)
		}
	}

	alpha := snap[0]
	if alpha.Transport != MCPTypeStdio {
		t.Errorf("a command server transport = %q, want %q", alpha.Transport, MCPTypeStdio)
	}
	if alpha.Command != "/bin/echo" {
		t.Errorf("command = %q", alpha.Command)
	}
	if !reflect.DeepEqual(alpha.Args, []string{"z", "a", "m"}) {
		t.Errorf("args = %v, want the original order", alpha.Args)
	}
	wantEnv := []mcpKeyValue{{Name: "ALPHA", Value: "1"}, {Name: "ZED", Value: "9"}}
	if !reflect.DeepEqual(alpha.Env, wantEnv) {
		t.Errorf("env = %v, want %v", alpha.Env, wantEnv)
	}

	beta := snap[1]
	if beta.Transport != MCPTypeHTTP {
		t.Errorf("a url server with no transport = %q, want %q", beta.Transport, MCPTypeHTTP)
	}
	if beta.URL != "https://example.test/beta" {
		t.Errorf("url = %q", beta.URL)
	}

	zeta := snap[2]
	if zeta.Name != "zeta" || zeta.URL != "https://example.test/mcp" {
		t.Errorf("zeta = %+v, want the trimmed name and url", zeta)
	}
	if zeta.Transport != MCPTypeSSE {
		t.Errorf("an sse server transport = %q, want %q", zeta.Transport, MCPTypeSSE)
	}
	wantHeaders := []mcpKeyValue{{Name: "A", Value: "1"}, {Name: "B", Value: "2"}}
	if !reflect.DeepEqual(zeta.Headers, wantHeaders) {
		t.Errorf("headers = %v, want %v", zeta.Headers, wantHeaders)
	}
}

func TestCanonicalMCPSnapshotEmptyAndIsolation(t *testing.T) {
	if got := canonicalMCPSnapshot(nil); got != nil {
		t.Errorf("nil input = %v, want nil", got)
	}
	if got := canonicalMCPSnapshot([]mcp.ServerConfig{}); got != nil {
		t.Errorf("empty input = %v, want nil", got)
	}
	if !equalMCPSnapshots(nil, nil) || !equalMCPSnapshots(nil, []canonicalMCPServer{}) {
		t.Errorf("two empty snapshots must compare equal")
	}

	// The snapshot copies Args, so a later mutation of the caller's slice cannot
	// change what an active resume compares against.
	args := []string{"serve", "--stdio"}
	snap := canonicalMCPSnapshot([]mcp.ServerConfig{{Name: "s", Command: "mcp", Args: args}})
	args[0] = "mutated"
	if got := snap[0].Args[0]; got != "serve" {
		t.Errorf("snapshot args = %v, want an independent copy", snap[0].Args)
	}
}

func TestCanonicalMCPSnapshotIgnoresMapIterationOrder(t *testing.T) {
	env := map[string]string{}
	headers := map[string]string{}
	for _, k := range []string{"A", "B", "C", "D", "E", "F", "G", "H"} {
		env[k] = "v-" + k
		headers[k] = "h-" + k
	}
	in := []mcp.ServerConfig{
		{Name: "one", Command: "c1", Env: env},
		{Name: "two", URL: "https://e.test", Headers: headers, Transport: "sse"},
	}
	first := canonicalMCPSnapshot(in)
	for i := 0; i < 100; i++ {
		if got := canonicalMCPSnapshot(in); !reflect.DeepEqual(got, first) {
			t.Fatalf("iteration %d produced a different snapshot:\n%+v\nvs\n%+v", i, got, first)
		}
	}
}

func TestEqualMCPSnapshots(t *testing.T) {
	base := []mcp.ServerConfig{
		{Name: "a", Command: "c", Args: []string{"1", "2"}, Env: map[string]string{"K": "v"}},
		{Name: "b", URL: "https://e.test/b"},
	}
	snap := canonicalMCPSnapshot(base)
	same := canonicalMCPSnapshot([]mcp.ServerConfig{
		{Name: "b", URL: "https://e.test/b", Transport: "HTTP"},
		{Name: "a", Command: "c", Args: []string{"1", "2"}, Env: map[string]string{"K": "v"}},
	})
	if !equalMCPSnapshots(snap, same) {
		t.Errorf("reordered and respelled server list should compare equal")
	}

	differs := []struct {
		name string
		in   []mcp.ServerConfig
	}{
		{"args order", []mcp.ServerConfig{
			{Name: "a", Command: "c", Args: []string{"2", "1"}, Env: map[string]string{"K": "v"}},
			{Name: "b", URL: "https://e.test/b"},
		}},
		{"env value", []mcp.ServerConfig{
			{Name: "a", Command: "c", Args: []string{"1", "2"}, Env: map[string]string{"K": "other"}},
			{Name: "b", URL: "https://e.test/b"},
		}},
		{"env name", []mcp.ServerConfig{
			{Name: "a", Command: "c", Args: []string{"1", "2"}, Env: map[string]string{"J": "v"}},
			{Name: "b", URL: "https://e.test/b"},
		}},
		{"transport", []mcp.ServerConfig{
			{Name: "a", Command: "c", Args: []string{"1", "2"}, Env: map[string]string{"K": "v"}},
			{Name: "b", URL: "https://e.test/b", Transport: "sse"},
		}},
		{"url", []mcp.ServerConfig{
			{Name: "a", Command: "c", Args: []string{"1", "2"}, Env: map[string]string{"K": "v"}},
			{Name: "b", URL: "https://e.test/other"},
		}},
		{"extra server", append(append([]mcp.ServerConfig{}, base...), mcp.ServerConfig{Name: "c", Command: "d"})},
		{"missing server", base[:1]},
	}
	for _, tc := range differs {
		t.Run(tc.name, func(t *testing.T) {
			if equalMCPSnapshots(snap, canonicalMCPSnapshot(tc.in)) {
				t.Errorf("%s: snapshots compared equal, want different", tc.name)
			}
		})
	}
}

// TestMCPSnapshotNeverReachesTheSessionFile pins spec §4.4: the snapshot lives
// in memory only. A header-only seed written by session/set_title must not
// carry a server name, an env or a header value.
func TestMCPSnapshotNeverReachesTheSessionFile(t *testing.T) {
	const secret = "s3cr3t-env-value"
	store := newTestStore(t)
	srv := newListServer(store)
	cwd := t.TempDir()
	sess := addLiveSession(srv, "with-mcp", cwd, stateIdle, time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), "", "")
	sess.setMCPSnapshot([]mcp.ServerConfig{{
		Name:    "private-server",
		Command: "/bin/true",
		Env:     map[string]string{"TOKEN": secret},
		Headers: map[string]string{"Authorization": "Bearer " + secret},
	}})
	if _, err := titleCall(t, srv, map[string]any{"sessionId": "with-mcp", "title": "seeded"}); err != nil {
		t.Fatalf("set_title: %v", err)
	}

	raw, err := os.ReadFile(store.Dir() + "/" + sessionstore.FileName("with-mcp"))
	if err != nil {
		t.Fatalf("read seed file: %v", err)
	}
	text := string(raw)
	if strings.Contains(text, secret) || strings.Contains(text, "TOKEN") || strings.Contains(text, "private-server") {
		t.Errorf("the MCP snapshot leaked into the session file: %s", text)
	}
}
