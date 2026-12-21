// This file implements the HTTP transport's construction input
// (spec-host-standard-interface §5.2, §5.4): Config, its defaults, the
// loopback/TLS policy, the token sources and the Origin allowlist.
package hosthttp

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/roberChen/pigo/internal/diag"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostmanager"
)

// Non-wire defaults of the HTTP transport. The protocol-visible durations come
// from hostapi so the transport and the hello.limits object cannot drift.
const (
	defaultAddr                = "127.0.0.1:0"
	defaultMaxSSEPerLease      = 4
	defaultMaxSSEPerPrincipal  = 16
	defaultMaxConcurrentRPC    = 64
	defaultRPCRatePerSecond    = 100
	defaultRPCRateBurst        = 200
	defaultShutdownGrace       = 5 * time.Second
	defaultReadHeaderTimeout   = 10 * time.Second
	defaultReadTimeout         = 60 * time.Second
	defaultIdleTimeout         = 120 * time.Second
	ownerTokenFileName         = "http.token"
	observerTokenFileName      = "http.observer.token"
	sseRetryFrame              = "retry: 2000\n\n"
	ssePingFrame               = ": ping\n\n"
	reverseRequestRefusedText  = "this client cannot answer reverse requests"
	rateLimitExceededText      = "rate limit exceeded"
	tooManyRequestsText        = "too many concurrent requests"
	tooManyEventStreamsText    = "too many event streams"
	nonLoopbackRefusalTemplate = "hosthttp: refusing to listen on non-loopback address %q without %s"
)

// Config is the HTTP transport's construction input. The zero value is usable
// once Manager is set: New fills every unset field from the defaults below and
// validates the rest before anything is bound.
type Config struct {
	// Manager is the host manager every request is dispatched to. Required:
	// the transport owns no business state of its own.
	Manager *hostmanager.Manager

	// Addr is the listen address (host:port). Empty binds 127.0.0.1:0; a port of
	// 0 lets the kernel pick a free port, which Start reports through Addr and
	// publishes to the manager with SetHTTP (§5.2). An empty host (":8080") is
	// read as 127.0.0.1:8080.
	//
	// A non-loopback address requires BOTH AllowRemote and TLS; New refuses it
	// otherwise (TC-HTTP-002, TC-HTTP-003, TC-SEC-014).
	Addr string

	// Dir is the state directory used to write a generated token file
	// (<Dir>/http.token and <Dir>/http.observer.token). It is only needed when a
	// token is neither injected nor read from an explicit file; New fails when
	// it must generate one and Dir is empty.
	Dir string

	// OwnerToken is the injected owner token. It has the highest precedence:
	// when non-empty no file is read or written and OwnerTokenPath reports "".
	OwnerToken string
	// TokenFile is an existing token file to read and permission-check when
	// OwnerToken is empty (§5.2 --http-token-file). The file must be a regular
	// file owned by the current user with no group or other access; New returns
	// an error naming only the path otherwise.
	TokenFile string
	// TokenRole is the role of the main token: hostapi.RoleOwner (default) or
	// hostapi.RoleObserver (--http-token-role, a single-token read-only
	// deployment). Any other value is refused by New.
	TokenRole string

	// ObserverToken is the injected observer token; ObserverTokenFile is an
	// existing observer token file to read and permission-check. When both are
	// empty New generates <Dir>/http.observer.token (§5.2: P6 always has an
	// owner and an observer source).
	ObserverToken     string
	ObserverTokenFile string
	// ObserverHistory grants the observer role the `history` capability
	// (--http-observer-history): only session.history becomes readable;
	// session.view stays owner-only (§4.2, §5.4).
	ObserverHistory bool

	// AllowRemote permits binding a non-loopback address. It is only part of the
	// rule: TLS is required as well, and the combination has to be configured
	// deliberately (TC-HTTP-003).
	AllowRemote bool
	// TLSCertFile / TLSKeyFile enable TLS from a certificate and key file. Both
	// must be set together; the pair is loaded by New so a bad certificate fails
	// the start. When files are configured they win over TLSConfig.
	TLSCertFile string
	TLSKeyFile  string
	// TLSConfig enables TLS from an existing tls.Config when no cert/key file is
	// configured. New clones it and raises MinVersion to TLS 1.2 when unset.
	TLSConfig *tls.Config

	// AllowedOrigins is the exact cross-origin allowlist (--http-cors-origins),
	// for example "https://app.example". Entries are compared after normalizing
	// scheme/host case and default ports. Empty (the default) means no
	// cross-origin request is accepted and no CORS header is ever emitted.
	AllowedOrigins []string

	// MaxSSEPerLease bounds the concurrent SSE streams one lease may hold
	// (§5.2). Zero uses 4.
	MaxSSEPerLease int
	// MaxSSEPerPrincipal bounds the concurrent SSE streams one principal (one
	// token identity across its leases) may hold. Zero uses 16.
	MaxSSEPerPrincipal int
	// MaxConcurrentRPC bounds the in-flight /v2/rpc requests of one principal.
	// Zero uses 64.
	MaxConcurrentRPC int
	// RPCRatePerSecond and RPCRateBurst configure the per-principal token bucket
	// of /v2/rpc (§5.4 item 5). Zero uses 100/s and a burst of 200.
	RPCRatePerSecond int
	RPCRateBurst     int

	// HeartbeatInterval is the SSE keep-alive interval (": ping"). Zero uses
	// hostapi.DefaultSSEHeartbeatMs (15s).
	HeartbeatInterval time.Duration
	// SSEWriteTimeout is the per-frame SSE write deadline. A write that blocks
	// longer is a broken stream: the frame stays uncommitted, the lease is not
	// renewed and the subscription enters its reconnect grace. Zero uses
	// hostapi.DefaultSSEWriteTimeoutMs (15s).
	SSEWriteTimeout time.Duration
	// ShutdownGrace bounds the final graceful HTTP shutdown. Zero uses 5s.
	ShutdownGrace time.Duration

	// Diagf receives diagnostics. Nil uses diag.Diagf, which is silent unless
	// PIGO_DEBUG is set (never write to stderr).
	Diagf func(format string, args ...any)
	// Now is the transport's own clock (the rate limiter). Nil uses time.Now.
	Now func() time.Time
}

// withDefaults fills every unset field from the documented default.
func (c Config) withDefaults() Config {
	if c.Addr == "" {
		c.Addr = defaultAddr
	}
	if c.TokenRole == "" {
		c.TokenRole = hostapi.RoleOwner
	}
	if c.MaxSSEPerLease <= 0 {
		c.MaxSSEPerLease = defaultMaxSSEPerLease
	}
	if c.MaxSSEPerPrincipal <= 0 {
		c.MaxSSEPerPrincipal = defaultMaxSSEPerPrincipal
	}
	if c.MaxConcurrentRPC <= 0 {
		c.MaxConcurrentRPC = defaultMaxConcurrentRPC
	}
	if c.RPCRatePerSecond <= 0 {
		c.RPCRatePerSecond = defaultRPCRatePerSecond
	}
	if c.RPCRateBurst <= 0 {
		c.RPCRateBurst = defaultRPCRateBurst
	}
	if c.HeartbeatInterval <= 0 {
		c.HeartbeatInterval = time.Duration(hostapi.DefaultSSEHeartbeatMs) * time.Millisecond
	}
	if c.SSEWriteTimeout <= 0 {
		c.SSEWriteTimeout = time.Duration(hostapi.DefaultSSEWriteTimeoutMs) * time.Millisecond
	}
	if c.ShutdownGrace <= 0 {
		c.ShutdownGrace = defaultShutdownGrace
	}
	if c.Diagf == nil {
		c.Diagf = diag.Diagf
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	return c
}

// resolveListenAddr validates Addr and reports the normalized listen address
// plus whether it is loopback-only. An empty host is rewritten to 127.0.0.1 so
// a ":8080" can never accidentally bind every interface (the default binding is
// loopback, TC-HTTP-001).
func resolveListenAddr(addr string) (listenAddr string, loopback bool, err error) {
	host, port, splitErr := net.SplitHostPort(addr)
	if splitErr != nil {
		return "", false, fmt.Errorf("hosthttp: invalid Addr %q: %v", addr, splitErr)
	}
	if port == "" {
		return "", false, fmt.Errorf("hosthttp: invalid Addr %q: missing port", addr)
	}
	if host == "" {
		host = "127.0.0.1"
	}
	loopback = isLoopbackHost(host)
	return net.JoinHostPort(host, port), loopback, nil
}

// resolveTLS builds the effective TLS configuration: certificate and key files
// win over a supplied TLSConfig; either one enables TLS. A half-configured file
// pair is refused.
func resolveTLS(cfg Config) (tlsConfig *tls.Config, on bool, err error) {
	if (cfg.TLSCertFile == "") != (cfg.TLSKeyFile == "") {
		return nil, false, errors.New("hosthttp: TLSCertFile and TLSKeyFile must be configured together")
	}
	if cfg.TLSCertFile != "" {
		cert, loadErr := tls.LoadX509KeyPair(cfg.TLSCertFile, cfg.TLSKeyFile)
		if loadErr != nil {
			return nil, false, fmt.Errorf("hosthttp: load TLS certificate (%s, %s): %w", cfg.TLSCertFile, cfg.TLSKeyFile, loadErr)
		}
		return &tls.Config{
			Certificates: []tls.Certificate{cert},
			MinVersion:   tls.VersionTLS12,
		}, true, nil
	}
	if cfg.TLSConfig != nil {
		tc := cfg.TLSConfig.Clone()
		if tc.MinVersion < tls.VersionTLS12 {
			tc.MinVersion = tls.VersionTLS12
		}
		return tc, true, nil
	}
	return nil, false, nil
}

// normalizeAllowedOrigins validates the CORS allowlist and returns the set of
// normalized origins. An entry that is not an http/https origin is an error, so
// a typo cannot silently widen (or narrow) the policy.
func normalizeAllowedOrigins(list []string) (map[string]bool, error) {
	if len(list) == 0 {
		return nil, nil
	}
	out := make(map[string]bool, len(list))
	for _, entry := range list {
		norm, ok := normalizeOrigin(entry)
		if !ok {
			return nil, fmt.Errorf("hosthttp: invalid AllowedOrigins entry %q (want an http or https origin)", entry)
		}
		out[norm] = true
	}
	return out, nil
}

// normalizeOrigin canonicalizes one origin to scheme://host:port: scheme and
// host lower-cased, the scheme's default port made explicit, and no path,
// query, fragment or userinfo allowed.
func normalizeOrigin(raw string) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", false
	}
	if u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", false
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return "", false
	}
	port := u.Port()
	if port == "" {
		port = defaultPortFor(scheme)
	}
	return scheme + "://" + net.JoinHostPort(host, port), true
}

// defaultPortFor returns the default port of scheme.
func defaultPortFor(scheme string) string {
	if scheme == "https" {
		return "443"
	}
	return "80"
}

// isLoopbackHost reports whether host names the local machine: "localhost" or a
// loopback IP literal (127.0.0.0/8, ::1).
func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	return isLoopbackIP(host)
}

// isLoopbackIP reports whether host parses as a loopback IP address.
func isLoopbackIP(host string) bool {
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// isUnspecifiedHost reports whether host is the all-interfaces wildcard
// ("0.0.0.0" or "::"): a listener bound there has no single address to pin a
// Host header to.
func isUnspecifiedHost(host string) bool {
	ip := net.ParseIP(host)
	return ip != nil && ip.IsUnspecified()
}

// diagWriter adapts a Diagf function to the io.Writer net/http's ErrorLog wants,
// so the HTTP server's own diagnostics (for example a TLS handshake error) go to
// the host's diagnostic sink instead of stderr.
type diagWriter struct {
	diagf func(format string, args ...any)
}

// Write logs one line through the diagnostic sink.
func (w diagWriter) Write(p []byte) (int, error) {
	msg := strings.TrimSpace(string(p))
	if msg != "" {
		w.diagf("hosthttp: %s", msg)
	}
	return len(p), nil
}
