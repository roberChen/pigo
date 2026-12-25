// This file implements the canonical MCP client-server snapshot
// (spec-acp-osc §4.4): the normalized copy of a session's client-supplied
// mcp.ServerConfig list that makes a later active session/load|resume
// consistency check independent of server order, env/header map iteration
// order and transport spelling.
//
// The snapshot is what an active session remembers about the servers it was
// started with. It is not a connection recipe — the mcp package still decides
// how to dial from mcp.ServerConfig — and it is never written to the session
// JSONL: client MCP servers are a property of the live ACP session, so a
// session resumed in a new process starts from the servers that request names
// (and only the global config.toml/pigorc servers otherwise).
package acp

import (
	"reflect"
	"sort"
	"strings"

	"github.com/roberChen/pigo/internal/mcp"
)

// mcpKeyValue is one env or header entry of a canonical snapshot, kept as an
// ordered pair so comparison never depends on Go map iteration order.
type mcpKeyValue struct {
	Name  string
	Value string
}

// canonicalMCPServer is one normalized MCP server definition (spec §4.4):
// sorted by Name across the list, Transport normalized to "stdio" (a command
// server), "http" or "sse" (a url server, empty meaning http), Env/Headers as
// sorted (name, value) pairs, Args in their original order. Non-ACP fields of
// mcp.ServerConfig (TimeoutSeconds, OAuth, Disabled, ...) are ignored.
//
// The values of Env/Headers live only in this in-memory copy: they are never
// logged, never echoed in an error message and never written to disk.
type canonicalMCPServer struct {
	Name      string
	Transport string
	Command   string
	URL       string
	Args      []string
	Env       []mcpKeyValue
	Headers   []mcpKeyValue
}

// canonicalMCPSnapshot normalizes a client MCP server list for the active
// session consistency check. An empty input gives a nil snapshot, so "no client
// servers" and the zero value compare equal.
func canonicalMCPSnapshot(servers []mcp.ServerConfig) []canonicalMCPServer {
	if len(servers) == 0 {
		return nil
	}
	out := make([]canonicalMCPServer, 0, len(servers))
	for _, srv := range servers {
		c := canonicalMCPServer{
			Name:    strings.TrimSpace(srv.Name),
			Command: strings.TrimSpace(srv.Command),
			URL:     strings.TrimSpace(srv.URL),
		}
		// Transport is normalized, never inferred from the wrong family: a
		// command server is always "stdio" (convertMCPServers leaves Transport
		// empty so the mcp package picks stdio itself — the snapshot still says
		// "stdio"), and a url server is "sse" only when sse was asked for,
		// otherwise "http".
		if c.Command != "" || c.URL == "" {
			c.Transport = MCPTypeStdio
		} else if strings.EqualFold(strings.TrimSpace(srv.Transport), MCPTypeSSE) {
			c.Transport = MCPTypeSSE
		} else {
			c.Transport = MCPTypeHTTP
		}
		if len(srv.Args) > 0 {
			c.Args = append([]string(nil), srv.Args...)
		}
		c.Env = canonicalMCPPairs(srv.Env)
		c.Headers = canonicalMCPPairs(srv.Headers)
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// canonicalMCPPairs turns one env/header map into a name-sorted pair list.
func canonicalMCPPairs(m map[string]string) []mcpKeyValue {
	if len(m) == 0 {
		return nil
	}
	out := make([]mcpKeyValue, 0, len(m))
	for k, v := range m {
		out = append(out, mcpKeyValue{Name: k, Value: v})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// equalMCPSnapshots compares two canonical snapshots. The comparison is
// order-insensitive across servers (they are sorted by name) and across
// env/headers entries (sorted by name), order-sensitive for Args, and exact
// for values.
func equalMCPSnapshots(a, b []canonicalMCPServer) bool {
	if len(a) == 0 && len(b) == 0 {
		return true
	}
	return reflect.DeepEqual(a, b)
}
