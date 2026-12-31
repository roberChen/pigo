// This file implements the OpenCode Zen / OpenCode Go gateway specifics shared
// by their registry entries: the session-affinity header both gateways require
// on every inference request, and the User-Agent their policy asks clients to
// identify themselves with.
//
// Background: an OpenCode gateway answers a chat-completions POST that carries
// no x-opencode-session header with 400 MissingSessionID ("Request is missing
// x-opencode-session and cannot be routed efficiently"), and the chat route
// lives under /v1 — without the version segment the endpoint answers 405. Both
// facts are wire-level requirements of the gateway, so they belong to the
// registry entry instead of the user's config: a key alone must be enough.
package provider

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"time"
)

// openCodeSessionHeader is the routing-affinity header the OpenCode Zen and
// OpenCode Go gateways require on every inference request.
const openCodeSessionHeader = "x-opencode-session"

// openCodeSessionID is one identifier per pigo process. The gateways use the
// header for routing affinity and prompt-cache reuse, so a value stable for the
// life of the process — across turns and compactions — keeps a conversation
// pinned to the same upstream. It carries no user or machine information.
//
// The gateway asks for a stable id "for each conversation"; pigo has one per
// process instead, because provider construction (ResolveNamedProvider) never
// sees a session id — plumbing one through would touch the runtime and both
// hosts. The difference only costs cache affinity: two conversations running
// concurrently in one process (`pigo serve` with several clients) share an id
// and a cache lineage, and a process-isolated sub-agent starts a fresh one.
// Nothing about correctness depends on it.
var openCodeSessionID = newOpenCodeSessionID()

// newOpenCodeSessionID mints the per-process session identifier: 128 random bits
// in hex, prefixed so the value is recognizable in gateway logs. A random source
// failure falls back to the clock, which still yields a distinct id per process.
func newOpenCodeSessionID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("pigo-%d", time.Now().UnixNano())
	}
	return "pigo-" + hex.EncodeToString(b[:])
}

// openCodeExtraHeaders returns a fresh headers map for an OpenCode gateway spec,
// so the two specs never share (and can never mutate) one map. The User-Agent
// names pigo instead of Go's default, which the gateway's own documentation asks
// clients for.
func openCodeExtraHeaders() map[string]string {
	return map[string]string{
		openCodeSessionHeader: openCodeSessionID,
		"User-Agent":          "pigo",
	}
}
