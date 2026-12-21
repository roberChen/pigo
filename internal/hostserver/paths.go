// This file keeps the transport's local names for the host's on-disk footprint
// and the protocol version it speaks. The path implementation lives in
// internal/hostpath so that a thin client can find a running host without
// importing the daemon; the aliases below keep the server's call sites reading
// naturally.
package hostserver

import (
	"errors"
	"net"
	"time"

	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostpath"
)

// Version is the protocol version this transport speaks (hostapi.Version, 2).
// It is re-exported so callers that only import hostserver (the CLI) need not
// also import hostapi for the number.
const Version = hostapi.Version

// DefaultDir is the host's state directory (see hostpath.DefaultDir).
func DefaultDir() string { return hostpath.DefaultDir() }

// SocketPath returns the transport endpoint for dir: a unix socket path on
// POSIX, a named-pipe name on Windows (see hostpath.SocketPath).
func SocketPath(dir string) string { return hostpath.SocketPath(dir) }

// TokenPath returns the bearer-token file path for dir.
func TokenPath(dir string) string { return hostpath.TokenPath(dir) }

// StatePath returns the state-file path for dir.
func StatePath(dir string) string { return hostpath.StatePath(dir) }

// HTTPTokenPath returns the HTTP owner token file path for dir.
func HTTPTokenPath(dir string) string { return hostpath.HTTPTokenPath(dir) }

// ObserverTokenPath returns the HTTP observer token file path for dir.
func ObserverTokenPath(dir string) string { return hostpath.ObserverTokenPath(dir) }

// State is the content of the state file.
type State = hostpath.State

// ReadState loads the state file.
func ReadState(dir string) (State, error) { return hostpath.ReadState(dir) }

// writeState publishes the state file atomically.
func writeState(dir string, st State) error { return hostpath.WriteState(dir, st) }

// NewToken returns a fresh random bearer token.
func NewToken() (string, error) { return hostpath.NewToken() }

// WriteToken writes token to dir with owner-only permissions.
func WriteToken(dir, token string) error { return hostpath.WriteToken(dir, token) }

// ReadToken reads the token written by a running host.
func ReadToken(dir string) (string, error) { return hostpath.ReadToken(dir) }

// tokenMatches compares a presented token with the host's in constant time.
func tokenMatches(want, got string) bool { return hostpath.TokenMatches(want, got) }

// helloTokenValid reports whether a hello carrying presented authenticates
// against the host's token. An unset host token fails closed: TokenMatches
// compares two empty strings as equal by construction, so a host that never
// wrote a token must refuse every hello rather than admit the empty one.
func helloTokenValid(hostToken, presented string) bool {
	return hostToken != "" && tokenMatches(hostToken, presented)
}

// LockPath returns the single-instance lock file path for dir.
func LockPath(dir string) string { return hostpath.LockPath(dir) }

// lockDir acquires the host's single-instance lock for dir without blocking.
func lockDir(dir string) (*hostpath.FileLock, error) { return hostpath.Lock(dir) }

// errLockHeld reports whether err is the "another host holds the lock" answer.
func errLockHeld(err error) bool { return errors.Is(err, hostpath.ErrLocked) }

// probeExisting reports whether a live host already listens on endpoint.
func probeExisting(endpoint string, timeout time.Duration) bool {
	return hostpath.Probe(endpoint, timeout)
}

// listen binds an endpoint with the platform's owner-only protection.
func listen(endpoint string) (net.Listener, error) { return hostpath.Listen(endpoint) }

// cleanEndpoint removes a crashed host's stale endpoint.
func cleanEndpoint(endpoint string) { hostpath.CleanEndpoint(endpoint) }

// canCleanEndpoint reports whether the platform can prove endpoint is stale.
func canCleanEndpoint(endpoint string) bool { return hostpath.CanCleanEndpoint(endpoint) }

// cleanup removes the host's endpoint, state and token files, leaving a token
// file the operator supplied through --http-token-file /
// --http-observer-token-file alone even when it sits at the default path.
func (s *Server) cleanupFiles() {
	hostpath.RemoveAllExcept(s.dir, s.cfg.HTTPTokenFile, s.cfg.HTTPObserverTokenFile)
}

// endpointInUse reports whether err is the platform's "someone else owns this
// endpoint" error.
func endpointInUse(err error) bool { return hostpath.IsEndpointInUse(err) }
