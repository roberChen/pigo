// This file implements the stable session/ephemeral scope identity carried by
// sub-agent runs, outcomes and tool calls, plus small logging path helpers.
package runtime

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"sync/atomic"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/logging"
	"github.com/roberChen/pigo/internal/session"
)

// SubAgentScope is the ownership identity for sub-agent jobs and outcomes.
// Session scopes share a stable token across runs/resumes of one session;
// ephemeral scopes (/btw, sessionless SDK) are private to one run.
type SubAgentScope struct {
	Kind            string
	SessionID       string
	OriginSessionID string
	Token           string
}

type subAgentScopeKey struct{}

var ephemeralScopeSeq atomic.Uint64

// WithSubAgentScope installs an explicit sub-agent scope on ctx. A session
// scope is normally derived from agentcore.WithSessionID; explicit ephemeral
// scopes isolate /btw and sessionless runs from the main session.
func WithSubAgentScope(ctx context.Context, scope SubAgentScope) context.Context {
	if scope.Kind == "" {
		if scope.OriginSessionID != "" {
			scope.Kind = SubAgentScopeSession
			scope.SessionID = scope.OriginSessionID
		} else {
			scope.Kind = SubAgentScopeEphemeral
		}
	}
	if scope.Kind == SubAgentScopeEphemeral && scope.Token == "" {
		scope.Token = newEphemeralScopeToken()
	}
	if scope.Token == "" && scope.SessionID != "" {
		scope.Token = stableSessionScopeToken(scope.SessionID)
	}
	return context.WithValue(ctx, subAgentScopeKey{}, scope)
}

// SubAgentScopeFromContext returns the explicit scope or derives the stable
// session scope from the context session id. The second result is false when
// neither exists (a sessionless run uses a fresh ephemeral token).
func SubAgentScopeFromContext(ctx context.Context) (SubAgentScope, bool) {
	if ctx != nil {
		if s, ok := ctx.Value(subAgentScopeKey{}).(SubAgentScope); ok && s.Kind != "" {
			return s, true
		}
	}
	if sid := agentcore.SessionIDFromContext(ctx); sid != "" {
		return SubAgentScope{
			Kind: SubAgentScopeSession, SessionID: sid, OriginSessionID: sid,
			Token: stableSessionScopeToken(sid),
		}, true
	}
	return SubAgentScope{Kind: SubAgentScopeEphemeral, Token: newEphemeralScopeToken()}, false
}

func subAgentScopeFromContext(ctx context.Context) (kind, token string) {
	s, _ := SubAgentScopeFromContext(ctx)
	kind = s.Kind
	token = s.Token
	if kind == "" {
		kind = SubAgentScopeEphemeral
	}
	if token == "" {
		token = newEphemeralScopeToken()
	}
	return kind, token
}

// stableSessionScopeToken derives the stable per-session scope token. It is a
// deterministic identifier (not a credential), shared by every run/resume of
// the session.
func stableSessionScopeToken(sessionID string) string {
	sum := sha256.Sum256([]byte("pigo:subagent-scope:v1:" + sessionID))
	return hex.EncodeToString(sum[:16])
}

func newEphemeralScopeToken() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err == nil {
		return "eph-" + hex.EncodeToString(b[:])
	}
	return fmt.Sprintf("eph-%016x-%08x", ephemeralScopeSeq.Add(1), sessionIDHash(""))
}

func sessionIDHash(s string) uint32 {
	var h uint32 = 2166136261
	for i := 0; i < len(s); i++ {
		h ^= uint32(s[i])
		h *= 16777619
	}
	return h
}

// loggingDir returns the current process log directory, or "" when logging is
// not configured.
func loggingDir() string {
	if d := logging.ProcessDir(); d != "" {
		return d
	}
	if d := logging.RootDir(); d != "" {
		return d
	}
	return ""
}

// loggingPath returns the current (first) log part path when configured.
func loggingPath() string {
	if d := logging.ProcessDir(); d != "" {
		return filepath.Join(d, logging.PartFileName(1))
	}
	return ""
}

// subAgentSessionPath returns the JSONL path for a child session id when the
// default session store is resolvable.
func subAgentSessionPath(id string) string {
	if id == "" {
		return ""
	}
	dir := subAgentSessionDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, session.FileName(id))
}
