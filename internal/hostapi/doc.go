// Package hostapi defines the v2 client ↔ host wire contract
// (spec-host-standard-interface §4): a controlled JSON-RPC 2.0 envelope shared
// by the local NDJSON socket transport and the HTTP transport, plus the frozen
// wire DTOs, error codes, capabilities, limits and schema tables.
//
// The package is stdlib-only on purpose: `go list -deps ./internal/hostapi`
// must never pull in agentcore, provider, runtime, trust or any CLI package.
// Conversions between agentcore values and these wire DTOs live in
// internal/hostwire; agenthost DTO conversions live in internal/hostconvert.
package hostapi
