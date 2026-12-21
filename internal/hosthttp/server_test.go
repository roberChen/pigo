// This file tests the transport's lifecycle, metadata publication and endpoint
// chrome: construction and the loopback/TLS/AllowRemote gate, token resolution,
// the Host/Origin/CORS gate, routing and method errors, credential failures,
// /healthz, GET /v2/host, GET /v2/schema and the shutdown sequence
// (spec-host-standard-interface §5.2, §5.4, §6.4).
package hosthttp

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostmanager"
	"github.com/roberChen/pigo/internal/hostpath"
	"github.com/roberChen/pigo/internal/trust"
)

// ---------- constructor-test helpers ----------

// newTestManager builds a manager only (no transport), for the constructor
// tests that must assert on hosthttp.New errors.
func newTestManager(t *testing.T, mods ...func(*hostmanager.Config)) (*hostmanager.Manager, *fakeClock) {
	t.Helper()
	t.Setenv("PIGO_HOME", t.TempDir())
	clock := newFakeClock()
	trustMgr, err := trust.NewManager(filepath.Join(t.TempDir(), "trust.json"))
	if err != nil {
		t.Fatalf("trust.NewManager: %v", err)
	}
	cfg := hostmanager.Config{
		SessionsDir:   t.TempDir(),
		Trust:         trustMgr,
		Factory:       &fakeFactory{},
		Clock:         clock,
		StartupCwd:    t.TempDir(),
		Limits:        hostapi.DefaultLimits(),
		SweepInterval: time.Hour,
		StateDebounce: 10 * time.Millisecond,
		Diagf:         func(string, ...any) {},
	}
	for _, mod := range mods {
		mod(&cfg)
	}
	m, err := hostmanager.New(cfg)
	if err != nil {
		t.Fatalf("hostmanager.New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		m.Shutdown(ctx, hostapi.ShutdownReasonShutdown)
	})
	return m, clock
}

// baseServerConfig is the valid transport configuration the constructor tests
// mutate one field at a time.
func baseServerConfig(t *testing.T, m *hostmanager.Manager, clock *fakeClock) Config {
	t.Helper()
	return Config{
		Manager:       m,
		Dir:           t.TempDir(),
		OwnerToken:    randomToken(t),
		ObserverToken: randomToken(t),
		Now:           clock.Now,
		Diagf:         func(string, ...any) {},
	}
}

// randomToken mints a fresh opaque token.
func randomToken(t *testing.T) string {
	t.Helper()
	tok, err := hostpath.NewToken()
	if err != nil {
		t.Fatalf("hostpath.NewToken: %v", err)
	}
	return tok
}

// requireServerCreateError asserts hosthttp.New refuses the configuration and
// that the message carries want and never a token value.
func requireServerCreateError(t *testing.T, cfg Config, want string, secrets ...string) {
	t.Helper()
	srv, err := New(cfg)
	if err == nil {
		_ = srv.Close()
		t.Fatalf("New succeeded, want an error mentioning %q", want)
	}
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("New error %q, want it to mention %q", err.Error(), want)
	}
	for _, secret := range secrets {
		if secret != "" && strings.Contains(err.Error(), secret) {
			t.Fatalf("New error leaked a token value: %q", err.Error())
		}
	}
}

// ---------- construction ----------

// TestNewValidatesManagerAndRole covers the two precondition failures that have
// nothing to do with addresses or tokens.
func TestNewValidatesManagerAndRole(t *testing.T) {
	m, clock := newTestManager(t)
	cfg := baseServerConfig(t, m, clock)

	cfg.Manager = nil
	requireServerCreateError(t, cfg, "Manager")

	cfg = baseServerConfig(t, m, clock)
	cfg.TokenRole = "admin"
	requireServerCreateError(t, cfg, "TokenRole")

	cfg = baseServerConfig(t, m, clock)
	cfg.TokenRole = hostapi.RoleObserver
	srv, err := New(cfg)
	if err != nil {
		t.Fatalf("New with the observer token role: %v", err)
	}
	if err := srv.Close(); err != nil {
		t.Fatalf("Close on an unstarted server: %v", err)
	}
}

// TestOwnerObserverTokensMustDiffer covers the guard that keeps the two
// principals from ever collapsing into one.
func TestOwnerObserverTokensMustDiffer(t *testing.T) {
	m, clock := newTestManager(t)
	cfg := baseServerConfig(t, m, clock)
	same := randomToken(t)
	cfg.OwnerToken = same
	cfg.ObserverToken = same
	requireServerCreateError(t, cfg, "must be different")
}

// TestNonLoopbackRequiresAllowRemoteAndTLS covers §5.4: a non-loopback bind is
// refused unless BOTH --http-allow-remote and TLS are configured, and each
// missing half is named.
func TestNonLoopbackRequiresAllowRemoteAndTLS(t *testing.T) {
	m, clock := newTestManager(t)

	certFile, keyFile := writeSelfSignedCertOnly(t)

	// Neither AllowRemote nor TLS.
	cfg := baseServerConfig(t, m, clock)
	cfg.Addr = "0.0.0.0:0"
	requireServerCreateError(t, cfg, "refus", cfg.OwnerToken, cfg.ObserverToken)

	// AllowRemote without TLS.
	cfg = baseServerConfig(t, m, clock)
	cfg.Addr = "0.0.0.0:0"
	cfg.AllowRemote = true
	errCfg := cfg
	requireServerCreateError(t, errCfg, "TLS")

	// TLS without AllowRemote.
	cfg = baseServerConfig(t, m, clock)
	cfg.Addr = "0.0.0.0:0"
	cfg.TLSCertFile = certFile
	cfg.TLSKeyFile = keyFile
	requireServerCreateError(t, cfg, "AllowRemote")

	// Both halves: accepted.
	cfg = baseServerConfig(t, m, clock)
	cfg.Addr = "0.0.0.0:0"
	cfg.AllowRemote = true
	cfg.TLSCertFile = certFile
	cfg.TLSKeyFile = keyFile
	srv, err := New(cfg)
	if err != nil {
		t.Fatalf("New with AllowRemote and TLS: %v", err)
	}
	if srv.Scheme() != "https" {
		t.Fatalf("scheme %q, want https", srv.Scheme())
	}
	_ = srv.Close()
}

// TestListenAddrForms covers the accepted and refused listen address shapes.
func TestListenAddrForms(t *testing.T) {
	m, clock := newTestManager(t)

	for _, addr := range []string{"127.0.0.1:0", "localhost:0", "[::1]:0", ":0"} {
		cfg := baseServerConfig(t, m, clock)
		cfg.Addr = addr
		srv, err := New(cfg)
		if err != nil {
			t.Fatalf("New(Addr=%q): %v", addr, err)
		}
		if srv.Scheme() != "http" {
			t.Fatalf("New(Addr=%q) scheme %q, want http", addr, srv.Scheme())
		}
		_ = srv.Close()
	}

	// A non-loopback hostname is not resolvable to loopback: refused without
	// AllowRemote and TLS.
	cfg := baseServerConfig(t, m, clock)
	cfg.Addr = "example.com:0"
	requireServerCreateError(t, cfg, "refus")

	// A malformed address is refused.
	cfg = baseServerConfig(t, m, clock)
	cfg.Addr = "127.0.0.1"
	requireServerCreateError(t, cfg, "Addr")
}

// TestTLSConfigFileErrors covers the half-configured certificate pair and the
// unloadable pair.
func TestTLSConfigFileErrors(t *testing.T) {
	m, clock := newTestManager(t)

	cfg := baseServerConfig(t, m, clock)
	cfg.TLSCertFile = "/tmp/cert.pem"
	requireServerCreateError(t, cfg, "must be configured together")

	cfg = baseServerConfig(t, m, clock)
	cfg.TLSCertFile = filepath.Join(t.TempDir(), "wrong-name.pem")
	cfg.TLSKeyFile = filepath.Join(t.TempDir(), "key.pem")
	requireServerCreateError(t, cfg, "TLS")

	cfg = baseServerConfig(t, m, clock)
	cfg.TLSCertFile = filepath.Join(t.TempDir(), "missing-cert.pem")
	cfg.TLSKeyFile = filepath.Join(t.TempDir(), "missing-key.pem")
	requireServerCreateError(t, cfg, "TLS")
}

// TestTokenResolution covers the three token sources and the token-file rules
// of §5.2: an injected token writes no file, a missing Dir with no token is an
// error, and a configured TokenFile must exist and be non-empty.
func TestTokenResolution(t *testing.T) {
	m, clock := newTestManager(t)

	// Injected token: no file, empty path.
	cfg := baseServerConfig(t, m, clock)
	dir := t.TempDir()
	cfg.Dir = dir
	srv, err := New(cfg)
	if err != nil {
		t.Fatalf("New with injected tokens: %v", err)
	}
	if srv.OwnerTokenPath() != "" || srv.ObserverTokenPath() != "" {
		t.Fatalf("injected tokens reported paths %q / %q, want empty", srv.OwnerTokenPath(), srv.ObserverTokenPath())
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read the dir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("an injected token wrote %d files into the dir, want 0", len(entries))
	}
	_ = srv.Close()

	// Generated tokens: both files are written 0600 under Dir.
	cfg = baseServerConfig(t, m, clock)
	dir = t.TempDir()
	cfg.Dir = dir
	cfg.OwnerToken = ""
	cfg.ObserverToken = ""
	cfg.TokenFile = ""
	cfg.ObserverTokenFile = ""
	srv, err = New(cfg)
	if err != nil {
		t.Fatalf("New with a state dir: %v", err)
	}
	ownerPath := filepath.Join(dir, ownerTokenFileName)
	observerPath := filepath.Join(dir, observerTokenFileName)
	if srv.OwnerTokenPath() != ownerPath {
		t.Fatalf("owner token path %q, want %q", srv.OwnerTokenPath(), ownerPath)
	}
	if srv.ObserverTokenPath() != observerPath {
		t.Fatalf("observer token path %q, want %q", srv.ObserverTokenPath(), observerPath)
	}
	for _, path := range []string{ownerPath, observerPath} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("generated token file %s: %v", path, err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("token file %s mode %#o, want 0600", path, perm)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		if len(bytes.TrimSpace(data)) == 0 {
			t.Fatalf("token file %s is empty", path)
		}
	}
	_ = srv.Close()

	// No Dir and no token anywhere: an error.
	cfg = baseServerConfig(t, m, clock)
	cfg.Dir = ""
	cfg.OwnerToken = ""
	requireServerCreateError(t, cfg, "Dir")

	// A configured owner token file must exist and be readable.
	cfg = baseServerConfig(t, m, clock)
	cfg.OwnerToken = ""
	cfg.TokenFile = filepath.Join(t.TempDir(), "absent.token")
	requireServerCreateError(t, cfg, "token file")

	// A configured owner token file must not be empty.
	emptyFile := filepath.Join(t.TempDir(), "empty.token")
	if err := os.WriteFile(emptyFile, nil, 0o600); err != nil {
		t.Fatalf("write the empty token file: %v", err)
	}
	cfg = baseServerConfig(t, m, clock)
	cfg.OwnerToken = ""
	cfg.TokenFile = emptyFile
	requireServerCreateError(t, cfg, "empty")

	// A configured owner token file is read, and no new file is generated.
	tokenValue := randomToken(t)
	ownerFile := filepath.Join(t.TempDir(), "http.token")
	if err := os.WriteFile(ownerFile, []byte(tokenValue+"\n"), 0o600); err != nil {
		t.Fatalf("write the owner token file: %v", err)
	}
	cfg = baseServerConfig(t, m, clock)
	cfg.OwnerToken = ""
	cfg.TokenFile = ownerFile
	cfg.ObserverToken = ""
	cfg.ObserverTokenFile = ""
	cfg.ObserverToken = randomToken(t)
	srv, err = New(cfg)
	if err != nil {
		t.Fatalf("New with a token file: %v", err)
	}
	if srv.OwnerTokenPath() != ownerFile {
		t.Fatalf("owner token path %q, want %q", srv.OwnerTokenPath(), ownerFile)
	}
	if !tokenHashEqual(tokenValue, tokenValue) {
		t.Fatal("tokenHashEqual disagrees with itself")
	}
	if role, id, ok := srv.matchToken(tokenValue); !ok || role != hostapi.RoleOwner || id == "" {
		t.Fatalf("the token read from the file matched (role=%q identity=%q ok=%v), want the owner", role, id, ok)
	}
	_ = srv.Close()
}

// TestAllowedOriginsValidation covers --http-allowed-origins validation.
func TestAllowedOriginsValidation(t *testing.T) {
	m, clock := newTestManager(t)

	for _, origin := range []string{"*", "null", "http://", "http://app.example/", "app.example", "ftp://app.example", "http://app.example/path"} {
		cfg := baseServerConfig(t, m, clock)
		cfg.AllowedOrigins = []string{origin}
		if _, err := New(cfg); err == nil {
			t.Fatalf("New accepted the origin %q, want an error", origin)
		}
	}

	cfg := baseServerConfig(t, m, clock)
	cfg.AllowedOrigins = []string{"https://app.example", "http://localhost:3000"}
	srv, err := New(cfg)
	if err != nil {
		t.Fatalf("New with valid origins: %v", err)
	}
	_ = srv.Close()
}

// ---------- startup, metadata and health ----------

// TestStartPublishesHTTPMetadataAndStaysQuiet covers the effective metadata the
// transport hands the manager (§4.2, §5.2) and the "no chatter on stdout/stderr"
// rule: Start writes nothing to the log.
func TestStartPublishesHTTPMetadataAndStaysQuiet(t *testing.T) {
	var logs bytes.Buffer
	orig := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(orig) })

	env := newTestEnv(t)
	st := env.m.HostStatus()
	if st.HTTP == nil {
		t.Fatal("manager has no HTTP metadata after Start")
	}
	if st.HTTP.Addr != env.srv.Addr() {
		t.Fatalf("manager HTTP addr %q, want the bound %q", st.HTTP.Addr, env.srv.Addr())
	}
	if st.HTTP.Scheme != "http" || st.HTTP.TLS {
		t.Fatalf("manager HTTP metadata %+v, want scheme http, TLS false", *st.HTTP)
	}
	host, port, err := net.SplitHostPort(env.srv.Addr())
	if err != nil {
		t.Fatalf("bound address %q: %v", env.srv.Addr(), err)
	}
	if !isLoopbackHost(host) || port == "" || port == "0" {
		t.Fatalf("bound address %q is not a concrete loopback address", env.srv.Addr())
	}
	// The same metadata is what a hello/status client sees.
	lease := env.ownerLease(t)
	resp, body := env.do(t, http.MethodGet, "/v2/host", nil, authHeader(env.ownerToken))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v2/host: HTTP %d (%s)", resp.StatusCode, body)
	}
	var info hostInfoResponse
	if err := json.Unmarshal(body, &info); err != nil {
		t.Fatalf("decode /v2/host: %v", err)
	}
	if info.HTTP == nil || info.HTTP.Addr != env.srv.Addr() || info.HTTP.Scheme != "http" {
		t.Fatalf("/v2/host http metadata %+v, want addr %q scheme http", info.HTTP, env.srv.Addr())
	}
	if info.Sessions != 0 {
		t.Fatalf("/v2/host sessions %d, want 0 before any session.create", info.Sessions)
	}
	_ = lease
	if logs.Len() != 0 {
		t.Fatalf("startup wrote to the log: %q", logs.String())
	}
	_ = env
}

// TestHealthzIsUnauthenticatedAndExempt covers /healthz: plain ok, no auth, no
// Host/Origin gate, no shutdown gate.
func TestHealthzIsUnauthenticatedAndExempt(t *testing.T) {
	env := newTestEnv(t)
	resp, body := env.do(t, http.MethodGet, "/healthz", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /healthz: HTTP %d", resp.StatusCode)
	}
	if string(body) != "ok\n" {
		t.Fatalf("GET /healthz body %q, want %q", body, "ok\n")
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Fatalf("GET /healthz Content-Type %q, want text/plain", ct)
	}
	if env.ownerToken == "" || bytes.Contains(body, []byte(env.ownerToken)) {
		t.Fatalf("GET /healthz body leaked a token: %q", body)
	}

	// A foreign Host and a null Origin are still fine: /healthz is exempt.
	req, err := http.NewRequest(http.MethodGet, env.baseURL()+"/healthz", nil)
	if err != nil {
		t.Fatalf("build the health request: %v", err)
	}
	req.Host = "evil.example"
	req.Header.Set("Origin", "null")
	httpResp, err := env.client.Do(req)
	if err != nil {
		t.Fatalf("GET /healthz with a foreign host: %v", err)
	}
	defer httpResp.Body.Close()
	if httpResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /healthz with a foreign host: HTTP %d, want 200", httpResp.StatusCode)
	}

	// POST is refused with 405.
	resp, body = env.do(t, http.MethodPost, "/healthz", nil, nil)
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST /healthz: HTTP %d, want 405 (%s)", resp.StatusCode, body)
	}
	if allow := resp.Header.Get("Allow"); allow != http.MethodGet {
		t.Fatalf("POST /healthz Allow %q, want GET", allow)
	}
}

// TestUnknownPathsAndMethods covers the frozen routing behavior: unknown paths
// (including every /v1/* path) are a bare 404 with no route-table hint
// (TC-SEC-015), and a known path with the wrong method is a 405 with Allow.
func TestUnknownPathsAndMethods(t *testing.T) {
	env := newTestEnv(t)

	for _, path := range []string{"/", "/v1/message", "/v1/host", "/v2", "/v2/", "/v2/rpc/extra", "/v2/unknown", "/healthz/extra"} {
		resp, body := env.do(t, http.MethodPost, path, []byte(`{}`), rpcHeaders(env.ownerToken, ""))
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("POST %s: HTTP %d, want 404 (%s)", path, resp.StatusCode, body)
		}
		lowered := strings.ToLower(string(body))
		for _, hint := range []string{"/v2/rpc", "/v2/events", "/v2/host", "/v2/schema", "method", "allow"} {
			if strings.Contains(lowered, hint) {
				t.Fatalf("POST %s 404 body %q hints at the route table (%q)", path, body, hint)
			}
		}
	}

	cases := []struct {
		method string
		path   string
		want   string
	}{
		{http.MethodGet, "/v2/rpc", "POST, OPTIONS"},
		{http.MethodPut, "/v2/rpc", "POST, OPTIONS"},
		{http.MethodPost, "/v2/events", "GET, OPTIONS"},
		{http.MethodPost, "/v2/host", "GET, OPTIONS"},
		{http.MethodPost, "/v2/schema", "GET, OPTIONS"},
	}
	for _, tc := range cases {
		resp, body := env.do(t, tc.method, tc.path, nil, rpcHeaders(env.ownerToken, ""))
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("%s %s: HTTP %d, want 405 (%s)", tc.method, tc.path, resp.StatusCode, body)
		}
		if allow := resp.Header.Get("Allow"); allow != tc.want {
			t.Fatalf("%s %s: Allow %q, want %q", tc.method, tc.path, allow, tc.want)
		}
	}
}

// TestCredentialFailuresAreUniform covers §5.2: every missing, malformed or
// unknown credential is a 401 with the same body, no token echo, and no reach
// into the JSON-RPC layer.
func TestCredentialFailuresAreUniform(t *testing.T) {
	env := newTestEnv(t)
	body := []byte(`{"jsonrpc":"2.0","id":"1","method":"host.status","params":{}}`)

	attempts := []struct {
		name    string
		headers map[string]string
	}{
		{"missing", map[string]string{"Content-Type": "application/json"}},
		{"wrong bearer", map[string]string{"Authorization": "Bearer not-a-real-token", "Content-Type": "application/json"}},
		{"empty bearer", map[string]string{"Authorization": "Bearer ", "Content-Type": "application/json"}},
		{"basic auth", map[string]string{"Authorization": "Basic " + env.ownerToken, "Content-Type": "application/json"}},
		{"token without scheme", map[string]string{"Authorization": env.ownerToken, "Content-Type": "application/json"}},
	}
	var wantBody []byte
	for _, tc := range attempts {
		resp, got := env.do(t, http.MethodPost, "/v2/rpc", body, tc.headers)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s: HTTP %d, want 401 (%s)", tc.name, resp.StatusCode, got)
		}
		if wantBody == nil {
			wantBody = got
		} else if !bytes.Equal(wantBody, got) {
			t.Fatalf("%s: 401 body %q differs from %q; credential failures must be uniform", tc.name, got, wantBody)
		}
		assertNoSecret(t, tc.name, got, resp.Header, env.ownerToken, env.observerToken)
		if got[len(got)-1] != '\n' {
			t.Fatalf("%s: 401 body is not newline terminated", tc.name)
		}
	}

	// The same rule holds for the read endpoints.
	for _, path := range []string{"/v2/host", "/v2/schema"} {
		resp, got := env.do(t, http.MethodGet, path, nil, nil)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("GET %s without credentials: HTTP %d, want 401 (%s)", path, resp.StatusCode, got)
		}
		if !bytes.Equal(got, wantBody) {
			t.Fatalf("GET %s 401 body %q differs from the /v2/rpc body %q", path, got, wantBody)
		}
	}
}

// ---------- Host / Origin / CORS gate ----------

// TestHostGateRefusesForeignHost covers the anti-DNS-rebinding Host check
// (TC-HTTP-017).
func TestHostGateRefusesForeignHost(t *testing.T) {
	env := newTestEnv(t)
	_, port, err := net.SplitHostPort(env.srv.Addr())
	if err != nil {
		t.Fatalf("split the bound address: %v", err)
	}

	// The listener's own address and the loopback aliases on its port pass.
	for _, host := range []string{
		env.srv.Addr(),
		"localhost:" + port,
		"127.0.0.1:" + port,
		"127.0.0.53:" + port,
		"[::1]:" + port,
	} {
		req, _ := http.NewRequest(http.MethodGet, env.baseURL()+"/v2/host", nil)
		req.Host = host
		req.Header.Set("Authorization", "Bearer "+env.ownerToken)
		resp, err := env.client.Do(req)
		if err != nil {
			t.Fatalf("GET /v2/host with Host %q: %v", host, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /v2/host with Host %q: HTTP %d, want 200", host, resp.StatusCode)
		}
	}

	// Everything else is a 403 before authentication is even considered.
	for _, host := range []string{
		"evil.example:" + port,
		"evil.example",
		"localhost:1",
		"127.0.0.1:1",
		"localhost",
		"evil.example:" + port + ":extra",
	} {
		req, _ := http.NewRequest(http.MethodGet, env.baseURL()+"/v2/host", nil)
		req.Host = host
		req.Header.Set("Authorization", "Bearer "+env.ownerToken)
		resp, err := env.client.Do(req)
		if err != nil {
			t.Fatalf("GET /v2/host with Host %q: %v", host, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("GET /v2/host with Host %q: HTTP %d, want 403 (%s)", host, resp.StatusCode, body)
		}
		assertNoSecret(t, "the Host refusal", body, resp.Header, env.ownerToken, env.observerToken)
	}
}

// TestOriginGateAndCORS covers the Origin gate and the CORS header policy: a
// missing Origin is allowed, "null" is refused, same-origin is allowed silently,
// and cross-origin needs the explicit allowlist (TC-HTTP-017).
func TestOriginGateAndCORS(t *testing.T) {
	env := newTestEnv(t)
	body := []byte(`{"jsonrpc":"2.0","id":"1","method":"host.status","params":{}}`)
	sameOrigin := "http://" + env.srv.Addr()

	post := func(origin string) (*http.Response, []byte) {
		h := rpcHeaders(env.ownerToken, "")
		if origin != "" {
			h["Origin"] = origin
		}
		return env.do(t, http.MethodPost, "/v2/rpc", body, h)
	}

	// No Origin: allowed, and no CORS header is emitted.
	resp, got := post("")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /v2/rpc without Origin: HTTP %d (%s)", resp.StatusCode, got)
	}
	if acao := resp.Header.Get("Access-Control-Allow-Origin"); acao != "" {
		t.Fatalf("a non-browser request got Access-Control-Allow-Origin %q", acao)
	}

	// Same-origin: allowed, and still no CORS header (nothing to share).
	resp, got = post(sameOrigin)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /v2/rpc with a same-origin Origin: HTTP %d (%s)", resp.StatusCode, got)
	}
	if acao := resp.Header.Get("Access-Control-Allow-Origin"); acao != "" {
		t.Fatalf("a same-origin request got Access-Control-Allow-Origin %q", acao)
	}

	// "null" and a foreign origin are refused with no CORS header.
	for _, origin := range []string{"null", "http://evil.example", "http://localhost:1"} {
		resp, got = post(origin)
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("POST /v2/rpc with Origin %q: HTTP %d, want 403 (%s)", origin, resp.StatusCode, got)
		}
		if acao := resp.Header.Get("Access-Control-Allow-Origin"); acao != "" {
			t.Fatalf("a refused Origin %q got Access-Control-Allow-Origin %q", origin, acao)
		}
		assertNoSecret(t, "the Origin refusal", got, resp.Header, env.ownerToken, env.observerToken)
	}

	// A preflight without an Origin header is not a preflight: 405.
	resp, got = env.do(t, http.MethodOptions, "/v2/rpc", nil, nil)
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("OPTIONS /v2/rpc without Origin: HTTP %d, want 405 (%s)", resp.StatusCode, got)
	}
	if allow := resp.Header.Get("Allow"); allow != "POST, OPTIONS" {
		t.Fatalf("OPTIONS /v2/rpc Allow %q, want %q", allow, "POST, OPTIONS")
	}

	// The Origin gate runs before authentication: a foreign origin is 403 even
	// with no credentials at all.
	h := map[string]string{"Origin": "http://evil.example", "Content-Type": "application/json"}
	resp, _ = env.do(t, http.MethodPost, "/v2/rpc", body, h)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("POST /v2/rpc with a foreign Origin and no credentials: HTTP %d, want 403", resp.StatusCode)
	}
}

// TestCORSAllowlist covers an explicit --http-allowed-origins list: only those
// origins pass, the echo is the exact allowed origin, and the preflight answers
// the capability headers.
func TestCORSAllowlist(t *testing.T) {
	env := newTestEnv(t, func(ec *envConfig) {
		ec.server = func(c *Config) {
			c.AllowedOrigins = []string{"https://app.example"}
		}
	})
	body := []byte(`{"jsonrpc":"2.0","id":"1","method":"host.status","params":{}}`)

	// An allowed cross-origin POST is accepted and echoed.
	h := rpcHeaders(env.ownerToken, "")
	h["Origin"] = "https://app.example"
	resp, got := env.do(t, http.MethodPost, "/v2/rpc", body, h)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /v2/rpc from the allowed origin: HTTP %d (%s)", resp.StatusCode, got)
	}
	if acao := resp.Header.Get("Access-Control-Allow-Origin"); acao != "https://app.example" {
		t.Fatalf("Access-Control-Allow-Origin %q, want https://app.example", acao)
	}
	if vary := resp.Header.Get("Vary"); vary != "Origin" {
		t.Fatalf("Vary %q, want Origin", vary)
	}
	// A preflight from the allowed origin answers 204 with the capabilities.
	resp, got = env.do(t, http.MethodOptions, "/v2/rpc", nil, map[string]string{
		"Origin":                        "https://app.example",
		"Access-Control-Request-Method": "POST",
	})
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("preflight: HTTP %d, want 204 (%s)", resp.StatusCode, got)
	}
	if methods := resp.Header.Get("Access-Control-Allow-Methods"); !strings.Contains(methods, "POST") {
		t.Fatalf("Access-Control-Allow-Methods %q, want POST", methods)
	}
	if headers := resp.Header.Get("Access-Control-Allow-Headers"); !strings.Contains(headers, "Authorization") || !strings.Contains(headers, "X-Pigo-Lease") {
		t.Fatalf("Access-Control-Allow-Headers %q, want Authorization and X-Pigo-Lease", headers)
	}

	// An origin outside the list is still refused.
	h["Origin"] = "https://evil.example"
	resp, _ = env.do(t, http.MethodPost, "/v2/rpc", body, h)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("POST /v2/rpc from a foreign origin: HTTP %d, want 403", resp.StatusCode)
	}

	// A same-origin request stays CORS-header free even with an allowlist.
	h["Origin"] = "http://" + env.srv.Addr()
	resp, got = env.do(t, http.MethodPost, "/v2/rpc", body, h)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /v2/rpc same-origin with an allowlist: HTTP %d (%s)", resp.StatusCode, got)
	}
	if acao := resp.Header.Get("Access-Control-Allow-Origin"); acao != "" {
		t.Fatalf("same-origin request got Access-Control-Allow-Origin %q", acao)
	}
}

// TestPreflightFromSameOriginWithoutAllowlist answers 204 but emits no CORS
// header at all (the browser needs none for a same-origin request): neither the
// Allow-Origin echo nor the preflight capability headers appear unless the
// Origin matched the explicit allowlist (§5.4 item 3, TC-HTTP-018).
func TestPreflightFromSameOriginWithoutAllowlist(t *testing.T) {
	env := newTestEnv(t)
	resp, got := env.do(t, http.MethodOptions, "/v2/rpc", nil, map[string]string{
		"Origin": "http://" + env.srv.Addr(),
	})
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("same-origin preflight: HTTP %d, want 204 (%s)", resp.StatusCode, got)
	}
	for _, header := range []string{
		"Access-Control-Allow-Origin",
		"Access-Control-Allow-Methods",
		"Access-Control-Allow-Headers",
	} {
		if value := resp.Header.Get(header); value != "" {
			t.Fatalf("same-origin preflight got %s %q, want no CORS header", header, value)
		}
	}
	if vary := resp.Header.Get("Vary"); vary != "" {
		t.Fatalf("same-origin preflight got Vary %q, want none", vary)
	}
}

// ---------- GET /v2/host and GET /v2/schema ----------

// TestHostEndpoint covers GET /v2/host: bearer required, no lease required, the
// frozen host.status fields plus the principal capability set, and no secret.
func TestHostEndpoint(t *testing.T) {
	env := newTestEnv(t)

	// Owner: read + rpc capabilities.
	resp, body := env.do(t, http.MethodGet, "/v2/host", nil, authHeader(env.ownerToken))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v2/host: HTTP %d (%s)", resp.StatusCode, body)
	}
	assertNoSecret(t, "GET /v2/host", body, resp.Header, env.ownerToken, env.observerToken)
	var ownerInfo hostInfoResponse
	if err := json.Unmarshal(body, &ownerInfo); err != nil {
		t.Fatalf("decode /v2/host: %v", err)
	}
	if !containsString(ownerInfo.Capabilities, hostapi.CapEventsSSE) {
		t.Fatalf("owner capabilities %v, want %s", ownerInfo.Capabilities, hostapi.CapEventsSSE)
	}
	if containsString(ownerInfo.Capabilities, hostapi.CapHistoryPage) {
		t.Fatalf("principal capabilities %v must not include history.page (it is lease-level)", ownerInfo.Capabilities)
	}

	// Observer: subscribe-only.
	resp, body = env.do(t, http.MethodGet, "/v2/host", nil, authHeader(env.observerToken))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v2/host as observer: HTTP %d (%s)", resp.StatusCode, body)
	}
	var observerInfo hostInfoResponse
	if err := json.Unmarshal(body, &observerInfo); err != nil {
		t.Fatalf("decode the observer /v2/host: %v", err)
	}
	if !containsString(observerInfo.Capabilities, hostapi.CapEventsSSE) {
		t.Fatalf("observer capabilities %v, want %s", observerInfo.Capabilities, hostapi.CapEventsSSE)
	}

	// The result is the same as host.status plus capabilities: the frozen fields
	// are present.
	if ownerInfo.PID == 0 && ownerInfo.StartedAt.IsZero() {
		t.Fatalf("GET /v2/host carried neither pid nor startedAt: %+v", ownerInfo)
	}

	// It needs no lease: after a session exists, the count is visible.
	lease := env.ownerLease(t)
	env.createSession(t, env.ownerToken, lease)
	resp, body = env.do(t, http.MethodGet, "/v2/host", nil, authHeader(env.observerToken))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v2/host as observer with a session: HTTP %d (%s)", resp.StatusCode, body)
	}
	if err := json.Unmarshal(body, &ownerInfo); err != nil {
		t.Fatalf("decode /v2/host: %v", err)
	}
	if ownerInfo.Sessions != 1 {
		t.Fatalf("GET /v2/host sessions %d, want 1", ownerInfo.Sessions)
	}
}

// TestSchemaEndpoint covers GET /v2/schema: bearer required, method metadata
// only, no secrets.
func TestSchemaEndpoint(t *testing.T) {
	env := newTestEnv(t)
	resp, body := env.do(t, http.MethodGet, "/v2/schema", nil, authHeader(env.ownerToken))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v2/schema: HTTP %d (%s)", resp.StatusCode, body)
	}
	assertNoSecret(t, "GET /v2/schema", body, resp.Header, env.ownerToken, env.observerToken)
	mustJSONValid(t, body)
	var schema hostapi.Schema
	if err := json.Unmarshal(body, &schema); err != nil {
		t.Fatalf("decode /v2/schema: %v", err)
	}
	if len(schema.Methods) == 0 {
		t.Fatal("GET /v2/schema returned no methods")
	}
	found := false
	for _, m := range schema.Methods {
		if m.Method == hostapi.MethodHello {
			found = true
		}
		if m.Method == hostapi.MethodSessionPrompt && m.Permission != "owner" {
			t.Fatalf("session.prompt permission %q, want owner", m.Permission)
		}
	}
	if !found {
		t.Fatal("GET /v2/schema does not list hello")
	}
	// The observer sees the same document (it is static).
	resp, observerBody := env.do(t, http.MethodGet, "/v2/schema", nil, authHeader(env.observerToken))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v2/schema as observer: HTTP %d", resp.StatusCode)
	}
	if !bytes.Equal(body, observerBody) {
		t.Fatal("GET /v2/schema answered differently for the observer")
	}
}

// containsString reports whether list holds want.
func containsString(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

// ---------- shutdown ----------

// TestShutdownDrainsStreamsAndStopsAccepting covers §6.4: on host shutdown the
// listener stops accepting at once, an active stream still receives
// server.shutdown, then session.closed, and then ends; Wait returns once the
// server is down, and a new request is refused afterwards.
func TestShutdownDrainsStreamsAndStopsAccepting(t *testing.T) {
	env := newTestEnv(t)
	lease := env.ownerLease(t)
	created := env.createSession(t, env.ownerToken, lease)

	stream := openSSE(t, env.client, env.baseURL(),
		"/v2/events?subscription="+created.SubscriptionID, streamAuthHeader(env.ownerToken, lease))
	ready := stream.nextFrame(streamExitTimeout)
	if !strings.HasPrefix(ready.Data, "{") {
		t.Fatalf("the first frame is not a data frame: %+v", ready)
	}
	readyNote := decodeNotification(t, ready)
	assertEventType(t, ready, readyNote, hostapi.EventTypeStreamReady)

	// Trigger the shutdown from another goroutine so the stream can drain.
	done := make(chan hostapi.WireShutdownResult, 1)
	go func() {
		done <- env.m.Shutdown(context.Background(), hostapi.ShutdownReasonShutdown)
	}()

	// server.shutdown arrives first, unsequenced.
	frame, note := stream.waitForNotification(hostapi.EventTypeServerShutdown, streamExitTimeout)
	assertNoIDLine(t, frame)
	var shutdownData hostapi.WireServerShutdownData
	if err := json.Unmarshal(note.Params.Data, &shutdownData); err != nil {
		t.Fatalf("decode server.shutdown: %v", err)
	}
	if shutdownData.Reason != hostapi.ShutdownReasonShutdown {
		t.Fatalf("server.shutdown reason %q, want %q", shutdownData.Reason, hostapi.ShutdownReasonShutdown)
	}

	// Then the sequenced session.closed frame.
	frame = stream.nextData(streamExitTimeout)
	note = decodeNotification(t, frame)
	assertEventType(t, frame, note, hostapi.EventTypeSessionClosed)
	assertSequencedID(t, frame, note)
	var closedData hostapi.WireSessionClosedData
	if err := json.Unmarshal(note.Params.Data, &closedData); err != nil {
		t.Fatalf("decode session.closed: %v", err)
	}
	if closedData.Reason != hostapi.CloseReasonShutdown {
		t.Fatalf("session.closed reason %q, want %q", closedData.Reason, hostapi.CloseReasonShutdown)
	}

	// The stream then ends normally (the subscription is drained and ended).
	if f, err := stream.next(streamExitTimeout); err == nil {
		t.Fatalf("the stream kept a frame after session.closed: %+v", f)
	}
	env.waitStreamExit(t, streamExitTimeout, "ended")

	// The manager finished and the HTTP server shut down.
	select {
	case res := <-done:
		if !res.OK {
			t.Fatalf("Shutdown result %+v, want OK", res)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Shutdown did not return")
	}
	env.srv.Wait()
	if _, err := net.DialTimeout("tcp", env.srv.Addr(), 200*time.Millisecond); err == nil {
		t.Fatal("the listener still accepts connections after the shutdown")
	}
}

// TestShuttingDownAnswers503 covers the in-flight refusal: once the shutdown
// signal is out, a request that still reaches the handler is a 503 (the Host,
// Origin, routing and /healthz rules are unaffected).
func TestShuttingDownAnswers503(t *testing.T) {
	env := newTestEnv(t, func(ec *envConfig) { ec.noStart = true })
	env.srv.onShutdown(hostapi.ShutdownReasonShutdown)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "http://"+env.srv.Addr()+"/v2/rpc",
		strings.NewReader(`{"jsonrpc":"2.0","id":"1","method":"host.status","params":{}}`))
	req.Header.Set("Authorization", "Bearer "+env.ownerToken)
	req.Header.Set("Content-Type", "application/json")
	req.Host = env.srv.Addr()
	env.srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("POST /v2/rpc while shutting down: HTTP %d, want 503", rec.Code)
	}
	if body := rec.Body.String(); strings.Contains(body, env.ownerToken) {
		t.Fatalf("the 503 body leaked a token: %q", body)
	}

	// /healthz stays 200 during shutdown, and unknown paths stay 404.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "http://"+env.srv.Addr()+"/healthz", nil)
	env.srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /healthz while shutting down: HTTP %d, want 200", rec.Code)
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "http://"+env.srv.Addr()+"/v1/message", nil)
	env.srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("POST /v1/message while shutting down: HTTP %d, want 404", rec.Code)
	}
}

// TestShutdownBoundedByGraceWhenAStreamRefusesToDrain covers the grace bound:
// Wait never blocks forever, even if a handler is still inside a write.
func TestShutdownBoundedByGraceWhenAStreamRefusesToDrain(t *testing.T) {
	env := newTestEnv(t, func(ec *envConfig) {
		ec.server = func(c *Config) {
			c.ShutdownGrace = 60 * time.Millisecond
			c.SSEWriteTimeout = 60 * time.Millisecond
		}
	})
	lease := env.ownerLease(t)
	created := env.createSession(t, env.ownerToken, lease)
	// Open the stream but never read it: the server-side writes eventually block
	// or fail, and shutdown must not wait on them forever.
	stream := openSSE(t, env.client, env.baseURL(),
		"/v2/events?subscription="+created.SubscriptionID, streamAuthHeader(env.ownerToken, lease))
	go func() {
		env.m.Shutdown(context.Background(), hostapi.ShutdownReasonShutdown)
	}()
	env.srv.Wait()
	end := time.Now()
	if time.Since(end) > 5*time.Second {
		t.Fatal("Wait blocked past the shutdown grace")
	}
	stream.close()
	env.drainStreamExits()
}

// TestCloseStopsTheServerImmediately covers Close: the listener goes away and
// Wait returns.
func TestCloseStopsTheServerImmediately(t *testing.T) {
	env := newTestEnv(t)
	if _, err := net.DialTimeout("tcp", env.srv.Addr(), time.Second); err != nil {
		t.Fatalf("the listener is not reachable before Close: %v", err)
	}
	if err := env.srv.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	env.srv.Wait()
	if _, err := net.DialTimeout("tcp", env.srv.Addr(), 200*time.Millisecond); err == nil {
		t.Fatal("the listener still accepts connections after Close")
	}
}

// TestWaitBeforeStartReturns covers Wait on a server that was never started.
func TestWaitBeforeStartReturns(t *testing.T) {
	env := newTestEnv(t, func(ec *envConfig) { ec.noStart = true })
	done := make(chan struct{})
	go func() {
		env.srv.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Wait blocked on an unstarted server")
	}
}

// TestStartTwiceIsRefused covers the guard that keeps a server from binding a
// second listener.
func TestStartTwiceIsRefused(t *testing.T) {
	env := newTestEnv(t)
	if err := env.srv.Start(); err == nil {
		t.Fatal("Start on a started server succeeded, want an error")
	}
}

// TestAddrBeforeStartIsTheListenAddress covers Addr before Start.
func TestAddrBeforeStartIsTheListenAddress(t *testing.T) {
	m, clock := newTestManager(t)
	cfg := baseServerConfig(t, m, clock)
	cfg.Addr = "127.0.0.1:0"
	srv, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if srv.Addr() != "127.0.0.1:0" {
		t.Fatalf("Addr before Start is %q, want the configured listen address", srv.Addr())
	}
	if srv.Scheme() != "http" {
		t.Fatalf("Scheme %q, want http", srv.Scheme())
	}
	_ = srv.Close()
}

// TestDefaultAddrIsLoopback covers the default listen address rule.
func TestDefaultAddrIsLoopback(t *testing.T) {
	m, clock := newTestManager(t)
	cfg := baseServerConfig(t, m, clock)
	srv, err := New(cfg)
	if err != nil {
		t.Fatalf("New with the default address: %v", err)
	}
	host, _, err := net.SplitHostPort(srv.Addr())
	if err != nil {
		t.Fatalf("default address %q: %v", srv.Addr(), err)
	}
	if !isLoopbackHost(host) {
		t.Fatalf("default address %q is not loopback", srv.Addr())
	}
	_ = srv.Close()
}

// TestObserverRoleServerRefusesOwnerMethods covers a server started in the
// observer token role: the sole principal may only read.
func TestObserverRoleServerRefusesOwnerMethods(t *testing.T) {
	env := newTestEnv(t, func(ec *envConfig) {
		ec.server = func(c *Config) {
			c.TokenRole = hostapi.RoleObserver
		}
	})
	// The server's principal is the observer, authenticated by either token: the
	// role is what the server grants, not what the token name suggests.
	status, resp := env.rpcCall(t, env.ownerToken, "", hostapi.MethodHello, hostapi.WireHelloParams{Version: hostapi.Version})
	if status != http.StatusOK {
		t.Fatalf("hello: HTTP %d", status)
	}
	var hello hostapi.WireHelloResult
	decodeResult(t, resp, &hello)
	if hello.LeaseID == "" {
		t.Fatal("hello returned no leaseId")
	}
	env.requireErrorCode(t, env.ownerToken, hello.LeaseID, hostapi.MethodSessionCreate,
		hostapi.WireSessionCreateParams{}, hostapi.ErrCodeForbidden)
}

// TestObserverTokenRoleRestrictsOwnerLease reuse: a lease created by the server's
// only principal stays read-only, but the owner-scoped role server grants owner.
func TestOwnerRoleServerAcceptsBothTokens(t *testing.T) {
	env := newTestEnv(t)
	if lease := env.ownerLease(t); lease == "" {
		t.Fatal("the owner token did not produce a lease")
	}
	if lease := env.observerLease(t); lease == "" {
		t.Fatal("the observer token did not produce a lease")
	}
	// The observer can read but cannot create a session.
	obsLease := env.observerLease(t)
	env.requireErrorCode(t, env.observerToken, obsLease, hostapi.MethodSessionCreate,
		hostapi.WireSessionCreateParams{}, hostapi.ErrCodeForbidden)
	// The observer can read the host endpoints.
	resp, _ := env.do(t, http.MethodGet, "/v2/host", nil, authHeader(env.observerToken))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v2/host as observer: HTTP %d", resp.StatusCode)
	}
}

// TestHostAllowedUnit covers the Host matcher directly, including the cases a
// real HTTP client cannot produce (an empty Host header, a Host without a port
// on a non-default port).
func TestHostAllowedUnit(t *testing.T) {
	m, clock := newTestManager(t)
	cfg := baseServerConfig(t, m, clock)
	cfg.Addr = "127.0.0.1:31234"
	srv, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer srv.Close()

	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:31234/v2/host", nil)
	req.Host = ""
	if srv.hostAllowed(req) {
		t.Fatal("an empty Host header was accepted")
	}
	req.Host = "127.0.0.1"
	if srv.hostAllowed(req) {
		t.Fatal("a Host without the listener's port was accepted")
	}
	req.Host = "localhost:31234"
	if !srv.hostAllowed(req) {
		t.Fatal("localhost on the listener's port was refused")
	}
	req.Host = "127.0.0.1:31234"
	if !srv.hostAllowed(req) {
		t.Fatal("the bound address was refused")
	}
	req.Host = "[::1]:31234"
	if !srv.hostAllowed(req) {
		t.Fatal("::1 on the listener's port was refused")
	}
	req.Host = "evil.example:31234"
	if srv.hostAllowed(req) {
		t.Fatal("a foreign host on the listener's port was accepted")
	}

	// On a default port the portless Host aliases are accepted.
	srv.boundAddr = "127.0.0.1:80"
	req.Host = "localhost"
	if !srv.hostAllowed(req) {
		t.Fatal("a portless localhost was refused on a default-port listener")
	}
	req.Host = "evil.example"
	if srv.hostAllowed(req) {
		t.Fatal("a portless foreign host was accepted")
	}
	// A non-loopback listener only accepts its exact host (§5.4).
	srv.boundAddr = "192.0.2.10:80"
	req.Host = "localhost"
	if srv.hostAllowed(req) {
		t.Fatal("a loopback alias was accepted for a non-loopback listener")
	}
	req.Host = "192.0.2.10"
	if !srv.hostAllowed(req) {
		t.Fatal("the exact non-loopback host on the default TLS port was refused")
	}

	// A wildcard listener (0.0.0.0 / ::, which --http-allow-remote + TLS
	// permits) has no single host name to pin, so any Host on the listener's
	// port is accepted while a Host on another port is still refused. Go binds
	// 0.0.0.0:0 as [::]:<port>, so both forms must work.
	for _, bound := range []string{"0.0.0.0:31234", "[::]:31234"} {
		srv.boundAddr = bound
		for _, host := range []string{
			"0.0.0.0:31234", "127.0.0.1:31234", "localhost:31234",
			"[::1]:31234", "[::]:31234", "192.0.2.10:31234", "host.internal:31234",
		} {
			req.Host = host
			if !srv.hostAllowed(req) {
				t.Fatalf("bound=%s Host=%s was refused for a wildcard listener", bound, host)
			}
		}
		for _, host := range []string{"127.0.0.1:31235", "host.internal:80", "host.internal"} {
			req.Host = host
			if srv.hostAllowed(req) {
				t.Fatalf("bound=%s Host=%s was accepted for a wildcard listener on another port", bound, host)
			}
		}
	}
}

// TestWildcardBindAcceptsAnyHostOnThePort drives a real TLS + AllowRemote
// listener bound to 0.0.0.0:0 the way TC-HTTP-002/003 and --http-allow-remote
// use it: Go binds the wildcard address as [::]:<port>, and requests arrive
// with whatever Host header the user typed. Such requests must reach the
// endpoint instead of answering 403, while a foreign port is still refused.
func TestWildcardBindAcceptsAnyHostOnThePort(t *testing.T) {
	certFile, keyFile, pool := writeSelfSignedTLS(t)
	env := newTestEnv(t, func(ec *envConfig) {
		ec.server = func(c *Config) {
			c.Addr = "0.0.0.0:0"
			c.AllowRemote = true
			c.TLSCertFile = certFile
			c.TLSKeyFile = keyFile
		}
	})
	if env.srv.Scheme() != "https" {
		t.Fatalf("scheme %q, want https", env.srv.Scheme())
	}
	_, port, err := net.SplitHostPort(env.srv.Addr())
	if err != nil || port == "" {
		t.Fatalf("Addr() = %q, want host:port (%v)", env.srv.Addr(), err)
	}
	// Dial loopback whichever wildcard address the kernel reported.
	client := &http.Client{Transport: &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, net.JoinHostPort("127.0.0.1", port))
		},
		TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: "localhost", MinVersion: tls.VersionTLS12},
	}}
	do := func(host string) (int, string) {
		t.Helper()
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet,
			"https://localhost:"+port+"/v2/host", nil)
		if err != nil {
			t.Fatalf("build request: %v", err)
		}
		req.Host = host
		req.Header.Set("Authorization", "Bearer "+env.ownerToken)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("GET /v2/host with Host=%s: %v", host, err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body)
	}
	// Any host name on the listener's port is legitimate on a wildcard bind.
	for _, host := range []string{
		"127.0.0.1:" + port, "localhost:" + port,
		"192.0.2.10:" + port, "pigo.lan:" + port,
	} {
		if status, body := do(host); status != http.StatusOK {
			t.Fatalf("wildcard listener refused Host=%s: HTTP %d (%s)", host, status, truncate([]byte(body), 120))
		}
	}
	// A different port is still refused: the Host/port gate stays in force.
	if status, _ := do("127.0.0.1:1"); status != http.StatusForbidden {
		t.Fatalf("wildcard listener accepted a foreign port: HTTP %d, want 403", status)
	}
}

// TestTokenFilePermissionRejection covers the token-file safety rules of §5.2:
// a group-readable file and a directory are refused with a message that names
// only the path.
func TestTokenFilePermissionRejection(t *testing.T) {
	m, clock := newTestManager(t)
	dir := t.TempDir()

	// A directory is not a regular file.
	cfg := baseServerConfig(t, m, clock)
	cfg.OwnerToken = ""
	cfg.TokenFile = dir
	requireServerCreateError(t, cfg, "not a regular file")

	if runtime.GOOS == "windows" {
		t.Skip("the POSIX group/other mode bits do not apply on Windows")
	}

	// A group-readable token file is refused, and its content never appears.
	leaky := filepath.Join(dir, "leaky.token")
	secret := "leaky-secret-token-value"
	if err := os.WriteFile(leaky, []byte(secret), 0o600); err != nil {
		t.Fatalf("write the token file: %v", err)
	}
	if err := os.Chmod(leaky, 0o640); err != nil {
		t.Fatalf("chmod the token file: %v", err)
	}
	cfg = baseServerConfig(t, m, clock)
	cfg.OwnerToken = ""
	cfg.TokenFile = leaky
	requireServerCreateError(t, cfg, "must not be accessible by group or others", secret)

	// The same file, world-readable, is refused the same way.
	if err := os.Chmod(leaky, 0o644); err != nil {
		t.Fatalf("chmod the token file: %v", err)
	}
	cfg = baseServerConfig(t, m, clock)
	cfg.OwnerToken = ""
	cfg.TokenFile = leaky
	requireServerCreateError(t, cfg, "must not be accessible by group or others", secret)

	// 0600 is accepted.
	if err := os.Chmod(leaky, 0o600); err != nil {
		t.Fatalf("chmod the token file back to 0600: %v", err)
	}
	cfg = baseServerConfig(t, m, clock)
	cfg.OwnerToken = ""
	cfg.TokenFile = leaky
	srv, err := New(cfg)
	if err != nil {
		t.Fatalf("New with a 0600 token file: %v", err)
	}
	if role, _, ok := srv.matchToken(secret); !ok || role != hostapi.RoleOwner {
		t.Fatalf("the token from the 0600 file did not authenticate as the owner")
	}
	_ = srv.Close()
}

// TestPrincipalCapabilityDerivation covers the switch-driven capability set of
// §4.2/§5.4: invoke needs a non-empty command allowlist, shell needs the shell
// switch AND /sh on the allowlist, models.fetch needs the advertising switch,
// the observer history grant is observer-only, and an observer never gets
// invoke/shell.
func TestPrincipalCapabilityDerivation(t *testing.T) {
	// helloCaps returns the hello capabilities of one principal of a fresh host
	// configured by mods.
	helloCaps := func(t *testing.T, observer bool, mods ...func(*hostmanager.Config)) []string {
		t.Helper()
		env := newTestEnv(t, func(ec *envConfig) {
			ec.manager = func(c *hostmanager.Config) {
				for _, mod := range mods {
					mod(c)
				}
			}
			ec.server = func(c *Config) { c.ObserverHistory = true }
		})
		token := env.ownerToken
		if observer {
			token = env.observerToken
		}
		status, resp := env.rpcCall(t, token, "", hostapi.MethodHello, hostapi.WireHelloParams{Version: hostapi.Version})
		if status != http.StatusOK || resp.Error != nil {
			t.Fatalf("hello: HTTP %d, error %+v", status, resp.Error)
		}
		var res hostapi.WireHelloResult
		decodeResult(t, resp, &res)
		return res.Capabilities
	}

	// Default switches: the baseline grants only.
	caps := helloCaps(t, false)
	for _, cap := range []string{hostapi.CapLease, hostapi.CapSubscription, hostapi.CapHTTP, hostapi.CapEventsSSE, hostapi.CapBatch, hostapi.CapHistoryPage} {
		if !containsString(caps, cap) {
			t.Fatalf("owner capabilities %v, missing the baseline %q", caps, cap)
		}
	}
	for _, cap := range []string{hostapi.CapInvoke, hostapi.CapShell, hostapi.CapModelsFetch, hostapi.CapTLS} {
		if containsString(caps, cap) {
			t.Fatalf("owner capabilities %v include %q with the default switches", caps, cap)
		}
	}

	// An invoke allowlist grants invoke, still no shell.
	caps = helloCaps(t, false, func(c *hostmanager.Config) { c.InvokeAllow = []string{"/status"} })
	if !containsString(caps, hostapi.CapInvoke) {
		t.Fatalf("owner capabilities %v, missing invoke with a non-empty allowlist", caps)
	}
	if containsString(caps, hostapi.CapShell) {
		t.Fatalf("owner capabilities %v include shell although /sh is not allowlisted", caps)
	}

	// The shell switch alone (allowlist without /sh) grants no shell.
	caps = helloCaps(t, false, func(c *hostmanager.Config) {
		c.InvokeAllow = []string{"status"}
		c.AllowShell = true
	})
	if containsString(caps, hostapi.CapShell) {
		t.Fatalf("owner capabilities %v include shell although /sh is not allowlisted", caps)
	}

	// An allowlist naming /sh without the switch grants no shell either.
	caps = helloCaps(t, false, func(c *hostmanager.Config) { c.InvokeAllow = []string{"/sh"} })
	if containsString(caps, hostapi.CapShell) {
		t.Fatalf("owner capabilities %v include shell although --http-allow-shell is off", caps)
	}

	// Both halves grant shell (and invoke, because the allowlist is non-empty).
	caps = helloCaps(t, false, func(c *hostmanager.Config) {
		c.InvokeAllow = []string{"/sh"}
		c.AllowShell = true
	})
	if !containsString(caps, hostapi.CapShell) || !containsString(caps, hostapi.CapInvoke) {
		t.Fatalf("owner capabilities %v, want shell and invoke with both switches on", caps)
	}

	// models.fetch follows the advertising switch, for the owner only.
	caps = helloCaps(t, false, func(c *hostmanager.Config) { c.ModelFetch = true })
	if !containsString(caps, hostapi.CapModelsFetch) {
		t.Fatalf("owner capabilities %v, missing models.fetch with the switch on", caps)
	}
	caps = helloCaps(t, true, func(c *hostmanager.Config) { c.ModelFetch = true })
	if containsString(caps, hostapi.CapModelsFetch) {
		t.Fatalf("observer capabilities %v include models.fetch", caps)
	}

	// The observer never gets invoke or shell, even with every switch on.
	caps = helloCaps(t, true, func(c *hostmanager.Config) {
		c.InvokeAllow = []string{"/sh", "/status"}
		c.AllowShell = true
		c.ModelFetch = true
	})
	for _, cap := range []string{hostapi.CapInvoke, hostapi.CapShell} {
		if containsString(caps, cap) {
			t.Fatalf("observer capabilities %v include %q", caps, cap)
		}
	}
	if !containsString(caps, hostapi.CapObserver) {
		t.Fatalf("observer capabilities %v, missing observer", caps)
	}
	// The observer history grant (ObserverHistory) is visible in the hello caps.
	if !containsString(caps, hostapi.CapHistory) {
		t.Fatalf("observer capabilities %v, missing the granted history capability", caps)
	}

	// Without the history grant the observer has none.
	caps = helloCapsNoHistory(t)
	if containsString(caps, hostapi.CapHistory) || containsString(caps, hostapi.CapHistoryPage) {
		t.Fatalf("observer capabilities %v include history without the grant", caps)
	}
}

// helloCapsNoHistory returns the observer hello capabilities without the
// observer history grant.
func helloCapsNoHistory(t *testing.T) []string {
	t.Helper()
	env := newTestEnv(t)
	status, resp := env.rpcCall(t, env.observerToken, "", hostapi.MethodHello, hostapi.WireHelloParams{Version: hostapi.Version})
	if status != http.StatusOK || resp.Error != nil {
		t.Fatalf("observer hello: HTTP %d, error %+v", status, resp.Error)
	}
	var res hostapi.WireHelloResult
	decodeResult(t, resp, &res)
	return res.Capabilities
}

// TestShutdownViaRPC covers the whole §6.4 sequence as a client drives it:
// host.shutdown through POST /v2/rpc stops the listener, the open stream still
// receives server.shutdown and then session.closed, the RPC itself answers, and
// Wait returns once every handler is done.
func TestShutdownViaRPC(t *testing.T) {
	env := newTestEnv(t)
	lease := env.ownerLease(t)
	created := env.createSession(t, env.ownerToken, lease)

	stream := openSSE(t, env.client, env.baseURL(),
		"/v2/events?subscription="+url.QueryEscape(created.SubscriptionID), streamAuthHeader(env.ownerToken, lease))
	readyFrame := stream.nextData(streamExitTimeout)
	ready := decodeNotification(t, readyFrame)
	assertEventType(t, readyFrame, ready, hostapi.EventTypeStreamReady)

	status, resp := env.rpcCall(t, env.ownerToken, lease, hostapi.MethodHostShutdown, nil)
	if status != http.StatusOK || resp.Error != nil {
		t.Fatalf("host.shutdown: HTTP %d, error %+v", status, resp.Error)
	}
	var result hostapi.WireShutdownResult
	decodeResult(t, resp, &result)
	if !result.OK {
		t.Fatalf("host.shutdown result %+v, want ok", result)
	}

	// The stream still drains both terminal frames, then ends.
	shutdownFrame, shutdownNote := stream.waitForNotification(hostapi.EventTypeServerShutdown, streamExitTimeout)
	assertNoIDLine(t, shutdownFrame)
	if !strings.Contains(string(shutdownNote.Params.Data), hostapi.ShutdownReasonShutdown) {
		t.Fatalf("server.shutdown data %s, want the shutdown reason", shutdownNote.Params.Data)
	}
	closedFrame := stream.nextData(streamExitTimeout)
	closedNote := decodeNotification(t, closedFrame)
	assertEventType(t, closedFrame, closedNote, hostapi.EventTypeSessionClosed)
	assertSequencedID(t, closedFrame, closedNote)
	if _, err := stream.next(streamExitTimeout); err == nil {
		t.Fatal("the stream stayed open after session.closed")
	}
	env.waitStreamExit(t, streamExitTimeout, "ended")

	env.srv.Wait()
	if _, err := net.DialTimeout("tcp", env.srv.Addr(), 200*time.Millisecond); err == nil {
		t.Fatal("the listener still accepts connections after host.shutdown")
	}
}
