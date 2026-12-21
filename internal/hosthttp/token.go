// This file implements the HTTP transport's credential handling
// (spec-host-standard-interface §4.2, §5.2, §5.4): token resolution and
// generation, the file permission checks, the constant-time Bearer comparison
// and the principal a token derives.
//
// A token value is never logged, never put into an error message and never
// stored on the Server: only its SHA-256 digest is kept, and every comparison
// hashes both sides so a length difference cannot leak through timing.
package hosthttp

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostmanager"
	"github.com/roberChen/pigo/internal/hostpath"
)

// hashToken returns the digest a Server keeps of a configured token.
func hashToken(token string) [sha256.Size]byte {
	return sha256.Sum256([]byte(token))
}

// tokenHashEqual compares two token values in constant time via their digests.
// Hashing first removes both the length and the prefix timing signal.
func tokenHashEqual(a, b string) bool {
	ha := sha256.Sum256([]byte(a))
	hb := sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(ha[:], hb[:]) == 1
}

// matchToken resolves a presented Bearer token to its role and stable identity.
// Both configured hashes are compared unconditionally so the response time does
// not reveal which token matched (or that only one did). The identity is derived
// from the token digest, so it is stable across leases and connections but
// carries no token material a log could leak.
func (s *Server) matchToken(token string) (role, identity string, ok bool) {
	h := hashToken(token)
	ownerMatch := subtle.ConstantTimeCompare(h[:], s.ownerHash[:]) == 1
	observerMatch := subtle.ConstantTimeCompare(h[:], s.observerHash[:]) == 1
	if !ownerMatch && !observerMatch {
		return "", "", false
	}
	identity = "http-token:" + hex.EncodeToString(h[:16])
	if ownerMatch {
		return s.tokenRole, identity, true
	}
	return hostapi.RoleObserver, identity, true
}

// bearerToken extracts the credential of an "Authorization: Bearer <token>"
// header. Any other scheme, a missing credential or extra fields are rejected.
func bearerToken(header string) (string, bool) {
	fields := strings.Fields(header)
	if len(fields) != 2 || !strings.EqualFold(fields[0], "bearer") || fields[1] == "" {
		return "", false
	}
	return fields[1], true
}

// authenticate resolves the request's Bearer token into its principal. A
// configured static token is matched first (both digests compared in constant
// time, exactly as before), so the static path — the one every deployment
// starts with — is unchanged in behavior and timing. A token that is not one of
// the configured ones is then offered to the manager's dynamic registry
// (host.issueToken, §4.3, §5.4 item 9) and, when it resolves, becomes the
// principal the issuing caller minted: its own role, its own granted
// capabilities and its own session scope. Client input never influences the role
// or the capability set of either path.
func (s *Server) authenticate(r *http.Request) (*hostmanager.Principal, string, bool) {
	token, ok := bearerToken(r.Header.Get("Authorization"))
	if !ok {
		return nil, "", false
	}
	if role, identity, ok := s.matchToken(token); ok {
		return s.newPrincipal(role, identity), token, true
	}
	if p, ok := s.mgr.ResolveIssuedToken(token); ok {
		return p, token, true
	}
	return nil, "", false
}

// newPrincipal builds the HTTP principal of one token-derived role/identity.
//
// Owner capabilities (§4.2, §5.4): invoke when a non-empty command allowlist is
// configured, shell when the shell switch is on AND /sh is on the allowlist (the
// AND rule), models.fetch when the host advertises it. History is never needed
// for an owner: an owner always reads history. Observer capabilities: only the
// optional history grant of --http-observer-history; no invoke/shell/models.fetch
// is ever granted to an observer. NewHTTPPrincipal adds the baseline grants
// (observer, queue, permission, ask, client.detach) and applies the cwd and
// invoke allowlists from the manager configuration.
func (s *Server) newPrincipal(role, identity string) *hostmanager.Principal {
	cfg := s.mgr.Config()
	caps := make([]string, 0, 3)
	if role == hostapi.RoleOwner {
		if len(cfg.InvokeAllow) > 0 {
			caps = append(caps, hostapi.CapInvoke)
		}
		if cfg.AllowShell && invokeAllowHasSh(cfg.InvokeAllow) {
			caps = append(caps, hostapi.CapShell)
		}
		if cfg.ModelFetch {
			caps = append(caps, hostapi.CapModelsFetch)
		}
	} else if s.cfg.ObserverHistory {
		caps = append(caps, hostapi.CapHistory)
	}
	return s.mgr.NewHTTPPrincipal(identity, role, caps...)
}

// invokeAllowHasSh reports whether the invoke allowlist names /sh. The command
// allowlist compares the leading token without its leading slash
// (hostmanager.invokeAllowed), so both "/sh" and "sh" count.
func invokeAllowHasSh(allow []string) bool {
	for _, entry := range allow {
		if strings.TrimPrefix(strings.TrimSpace(entry), "/") == "sh" {
			return true
		}
	}
	return false
}

// resolveToken applies the token source precedence of §5.2: an injected value
// wins, then an existing file, then a freshly generated high-entropy token
// written 0600 into dir. It returns the token plus the path it lives at ("" for
// an injected token: nothing is read or written).
func resolveToken(injected, file, dir, name string) (token, path string, err error) {
	if injected != "" {
		return injected, "", nil
	}
	if file != "" {
		value, readErr := readTokenFile(file)
		if readErr != nil {
			return "", "", readErr
		}
		return value, file, nil
	}
	if dir == "" {
		return "", "", fmt.Errorf("hosthttp: no state directory to generate %s (set Config.Dir or inject a token)", name)
	}
	value, genErr := hostpath.NewToken()
	if genErr != nil {
		return "", "", fmt.Errorf("hosthttp: generate %s: %w", name, genErr)
	}
	path = filepath.Join(dir, name)
	if writeErr := hostpath.WriteFileAtomic(path, []byte(value+"\n"), 0o600); writeErr != nil {
		return "", "", fmt.Errorf("hosthttp: write token file %s: %w", path, writeErr)
	}
	return value, path, nil
}

// readTokenFile permission-checks and reads one token file. Every error names
// only the path: the file content never appears in a message.
func readTokenFile(path string) (string, error) {
	if err := validateTokenFile(path); err != nil {
		return "", err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("hosthttp: read token file %s: %w", path, err)
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		return "", fmt.Errorf("hosthttp: token file %s is empty", path)
	}
	return token, nil
}
