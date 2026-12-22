// This file tests the host's side of the HTTP transport wiring
// (spec-host-standard-interface §5.2, §5.4, §8 P6): --http is off by default,
// a bound listener is published in server.json and in host.status, a
// non-loopback address without TLS is refused, shutdown removes both HTTP token
// files and stops the listener, and the HTTP policy flags reach the manager.
package hostserver

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostmanager"
	"github.com/roberChen/pigo/internal/hostpath"
)

// ---------- helpers ----------

// httpBaseConfig is the hermetic starting point for a host that serves HTTP: a
// private PIGO_HOME, state directory, sessions directory and startup cwd.
func httpBaseConfig(t *testing.T) Config {
	t.Helper()
	t.Setenv("PIGO_HOME", t.TempDir())
	return Config{
		Dir:         t.TempDir(),
		SpecFactory: &testFactory{},
		SessionsDir: t.TempDir(),
		StartupCwd:  t.TempDir(),
		Build:       "test",
	}
}

// httpTokenFileOf reads one of the host's generated token files.
func httpTokenFileOf(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	tok := strings.TrimSpace(string(data))
	if tok == "" {
		t.Fatalf("%s is empty", path)
	}
	return tok
}

// httpDo performs one request against the host's HTTP listener and returns the
// status and the body. It never follows a redirect and never reuses a pooled
// connection, so "the listener is gone" really is a dial failure.
func httpDo(t *testing.T, client *http.Client, method, url, token, lease string, body []byte) (int, string) {
	t.Helper()
	if client == nil {
		client = &http.Client{
			Timeout:   10 * time.Second,
			Transport: &http.Transport{DisableKeepAlives: true},
		}
	}
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, url, rd)
	if err != nil {
		t.Fatalf("build %s %s: %v", method, url, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if lease != "" {
		req.Header.Set("X-Pigo-Lease", lease)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, strings.TrimSpace(string(data))
}

// httpRPC sends one JSON-RPC request over POST /v2/rpc and decodes the answer
// into its result and error halves.
func httpRPC(t *testing.T, client *http.Client, base, token, lease, method string, params any) (json.RawMessage, map[string]any) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"jsonrpc": hostapi.JSONRPCVersion,
		"id":      "1",
		"method":  method,
		"params":  params,
	})
	if err != nil {
		t.Fatalf("marshal %s: %v", method, err)
	}
	status, body := httpDo(t, client, http.MethodPost, base+"/v2/rpc", token, lease, raw)
	if status != http.StatusOK {
		t.Fatalf("POST %s: HTTP %d (%s)", method, status, body)
	}
	var resp struct {
		Result json.RawMessage `json:"result"`
		Error  map[string]any  `json:"error"`
	}
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		t.Fatalf("decode %s response %q: %v", method, body, err)
	}
	return resp.Result, resp.Error
}

// httpHello runs the hello handshake over HTTP and returns the result.
func httpHello(t *testing.T, base, token string) hostapi.WireHelloResult {
	t.Helper()
	res, werr := httpRPC(t, nil, base, token, "", hostapi.MethodHello, hostapi.WireHelloParams{
		Version: hostapi.Version,
		Client:  "pigo-test/1",
	})
	if werr != nil {
		t.Fatalf("hello over HTTP: %v", werr)
	}
	var out hostapi.WireHelloResult
	if err := json.Unmarshal(res, &out); err != nil {
		t.Fatalf("decode hello result: %v", err)
	}
	return out
}

// errCodeOf extracts the wire error code of a JSON-RPC error object.
func errCodeOf(t *testing.T, werr map[string]any) int {
	t.Helper()
	if werr == nil {
		t.Fatal("expected a JSON-RPC error, got a result")
	}
	f, ok := werr["code"].(float64)
	if !ok {
		t.Fatalf("error object has no numeric code: %v", werr)
	}
	return int(f)
}

// hasCap reports whether the capability list contains cap.
func hasCap(caps []string, capability string) bool { return hostapi.HasCapability(caps, capability) }

// selfSignedTLS writes a CA plus a server certificate for 127.0.0.1/localhost
// into a temp directory and returns the cert/key paths and a client that trusts
// the CA.
func selfSignedTLS(t *testing.T) (certFile, keyFile string, client *http.Client) {
	t.Helper()
	dir := t.TempDir()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate CA key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "pigo hostserver test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create CA certificate: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse CA certificate: %v", err)
	}

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate leaf key: %v", err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "pigo hostserver test leaf"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create leaf certificate: %v", err)
	}

	certFile = filepath.Join(dir, "server.crt")
	keyFile = filepath.Join(dir, "server.key")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER})
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	if err := os.WriteFile(certFile, certPEM, 0o600); err != nil {
		t.Fatalf("write cert: %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(leafKey)
	if err != nil {
		t.Fatalf("marshal leaf key: %v", err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatalf("write key: %v", err)
	}

	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		t.Fatal("could not seed the trust store with the test CA")
	}
	client = &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			DisableKeepAlives: true,
			TLSClientConfig:   &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
		},
	}
	return certFile, keyFile, client
}

// ---------- tests ----------

// TestHTTPDisabledByDefault pins §5.2: HTTP is off unless --http is given. No
// http block is published, no address is reported and no HTTP token file is
// written — a host that was never configured for HTTP must not leave a bearer
// token for one on disk.
func TestHTTPDisabledByDefault(t *testing.T) {
	cfg := httpBaseConfig(t)
	srv := serveHost(t, cfg)

	if got := srv.HTTPAddr(); got != "" {
		t.Fatalf("HTTPAddr() = %q, want empty when HTTP is disabled", got)
	}
	if got := srv.OwnerTokenPath(); got != "" {
		t.Fatalf("OwnerTokenPath() = %q, want empty when HTTP is disabled", got)
	}
	if got := srv.ObserverTokenPath(); got != "" {
		t.Fatalf("ObserverTokenPath() = %q, want empty when HTTP is disabled", got)
	}
	st, err := ReadState(cfg.Dir)
	if err != nil {
		t.Fatalf("ReadState: %v", err)
	}
	if st.HTTP != nil {
		t.Fatalf("state file has http = %+v, want none", st.HTTP)
	}
	data, err := os.ReadFile(StatePath(cfg.Dir))
	if err != nil {
		t.Fatalf("read state file: %v", err)
	}
	if strings.Contains(string(data), `"http"`) {
		t.Fatalf("server.json carries an http block although HTTP is disabled: %s", data)
	}
	for _, path := range []string{HTTPTokenPath(cfg.Dir), ObserverTokenPath(cfg.Dir)} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s exists although HTTP is disabled (stat err = %v)", path, err)
		}
	}

	// host.status over the socket reports no http block either.
	c := dialHost(t, srv.Socket())
	c.hello(tokenOf(t, cfg.Dir))
	res := resultOf(t, c.call("s-1", hostapi.MethodHostStatus, map[string]any{}))
	if httpBlock, ok := res["http"]; ok && httpBlock != nil {
		t.Fatalf("host.status http = %v, want none", httpBlock)
	}
}

// TestHTTPStartsWithRandomPortAndPublishesState pins §5.2: --http 127.0.0.1:0
// binds an ephemeral port, publishes the effective listener in server.json and
// in host.status, writes both token files 0600 and answers /healthz.
func TestHTTPStartsWithRandomPortAndPublishesState(t *testing.T) {
	cfg := httpBaseConfig(t)
	cfg.HTTPAddr = "127.0.0.1:0"
	srv := serveHost(t, cfg)

	addr := srv.HTTPAddr()
	if addr == "" {
		t.Fatal("HTTPAddr() is empty although HTTPAddr was configured")
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatalf("HTTPAddr() = %q, not host:port: %v", addr, err)
	}
	if host != "127.0.0.1" || port == "" || port == "0" {
		t.Fatalf("HTTPAddr() = %q, want 127.0.0.1:<a bound port>", addr)
	}

	// server.json carries the effective listener.
	st, err := ReadState(cfg.Dir)
	if err != nil {
		t.Fatalf("ReadState: %v", err)
	}
	if st.HTTP == nil {
		t.Fatal("state file has no http block")
	}
	want := hostpath.HTTPInfo{Addr: addr, Scheme: "http", TLS: false}
	if *st.HTTP != want {
		t.Fatalf("state http = %+v, want %+v", *st.HTTP, want)
	}

	// host.status over the socket reports the same block.
	c := dialHost(t, srv.Socket())
	c.hello(tokenOf(t, cfg.Dir))
	res := resultOf(t, c.call("s-1", hostapi.MethodHostStatus, map[string]any{}))
	block, ok := res["http"].(map[string]any)
	if !ok {
		t.Fatalf("host.status has no http block: %v", res)
	}
	if block["addr"] != addr || block["scheme"] != "http" || block["tls"] != false {
		t.Fatalf("host.status http = %v, want {addr:%s scheme:http tls:false}", block, addr)
	}

	// Both token files exist, owner-only.
	if wantPath := filepath.Join(cfg.Dir, "http.token"); srv.OwnerTokenPath() != wantPath {
		t.Fatalf("OwnerTokenPath() = %q, want %q", srv.OwnerTokenPath(), wantPath)
	}
	if wantPath := filepath.Join(cfg.Dir, "http.observer.token"); srv.ObserverTokenPath() != wantPath {
		t.Fatalf("ObserverTokenPath() = %q, want %q", srv.ObserverTokenPath(), wantPath)
	}
	if goruntime.GOOS != "windows" {
		for _, path := range []string{srv.OwnerTokenPath(), srv.ObserverTokenPath()} {
			info, err := os.Stat(path)
			if err != nil {
				t.Fatalf("stat %s: %v", path, err)
			}
			if perm := info.Mode().Perm(); perm != 0o600 {
				t.Fatalf("%s mode = %o, want 600", path, perm)
			}
		}
	}
	if a, b := httpTokenFileOf(t, srv.OwnerTokenPath()), httpTokenFileOf(t, srv.ObserverTokenPath()); a == b {
		t.Fatal("owner and observer tokens are identical")
	}

	// /healthz is the unauthenticated liveness probe.
	status, body := httpDo(t, nil, http.MethodGet, "http://"+addr+"/healthz", "", "", nil)
	if status != http.StatusOK || body != "ok" {
		t.Fatalf("GET /healthz = %d %q, want 200 ok", status, body)
	}
}

// TestHTTPRemotePlaintextRefused pins §5.4 item 1 and TC-HTTP-002/003: a
// non-loopback address needs BOTH --http-allow-remote and TLS. Anything less
// fails the start, names what is missing and leaves no listener or state file
// behind.
func TestHTTPRemotePlaintextRefused(t *testing.T) {
	t.Run("no-allow-remote-no-tls", func(t *testing.T) {
		cfg := httpBaseConfig(t)
		cfg.HTTPAddr = "0.0.0.0:0"
		srv, err := NewServer(cfg)
		if err != nil {
			t.Fatalf("NewServer: %v", err)
		}
		err = srv.Listen()
		if err == nil {
			t.Fatal("Listen succeeded for a non-loopback plaintext listener")
		}
		wantRefusal(t, err, "AllowRemote", "TLS")
		assertNoFootprint(t, cfg.Dir)
		// The lock was released and the directory was cleaned, so a second host
		// can claim the same state directory right away.
		cfg.HTTPAddr = "127.0.0.1:0"
		srv2, err := NewServer(cfg)
		if err != nil {
			t.Fatalf("NewServer after refusal: %v", err)
		}
		if err := srv2.Listen(); err != nil {
			t.Fatalf("Listen after refusal: %v", err)
		}
		stopHost(t, srv2)
	})

	t.Run("allow-remote-without-tls", func(t *testing.T) {
		cfg := httpBaseConfig(t)
		cfg.HTTPAddr = "0.0.0.0:0"
		cfg.HTTPAllowRemote = true
		srv, err := NewServer(cfg)
		if err != nil {
			t.Fatalf("NewServer: %v", err)
		}
		err = srv.Listen()
		if err == nil {
			t.Fatal("Listen succeeded for a non-loopback listener without TLS")
		}
		wantRefusal(t, err, "TLS")
		assertNoFootprint(t, cfg.Dir)
	})

	t.Run("allow-remote-with-tls", func(t *testing.T) {
		certFile, keyFile, tlsClient := selfSignedTLS(t)
		cfg := httpBaseConfig(t)
		cfg.HTTPAddr = "127.0.0.1:0"
		cfg.HTTPAllowRemote = true
		cfg.HTTPTLSCertFile = certFile
		cfg.HTTPTLSKeyFile = keyFile
		srv := serveHost(t, cfg)

		addr := srv.HTTPAddr()
		st, err := ReadState(cfg.Dir)
		if err != nil {
			t.Fatalf("ReadState: %v", err)
		}
		if st.HTTP == nil || st.HTTP.Scheme != "https" || !st.HTTP.TLS || st.HTTP.Addr != addr {
			t.Fatalf("state http = %+v, want {addr:%s scheme:https tls:true}", st.HTTP, addr)
		}

		status, body := httpDo(t, tlsClient, http.MethodGet, "https://"+addr+"/healthz", "", "", nil)
		if status != http.StatusOK || body != "ok" {
			t.Fatalf("GET https://%s/healthz = %d %q, want 200 ok", addr, status, body)
		}
		// The plaintext endpoint must never answer 200: TLS is the only way in.
		// Go's TLS listener rejects the handshake, so a plain client either sees
		// a transport error or a 400 from the TLS handshake failure — never a
		// served /healthz.
		plain := &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
		req, err := http.NewRequest(http.MethodGet, "http://"+addr+"/healthz", nil)
		if err != nil {
			t.Fatalf("build plaintext request: %v", err)
		}
		if resp, derr := plain.Do(req); derr == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				t.Fatalf("plaintext http://%s/healthz answered 200, want TLS to be the only way in", addr)
			}
		}
	})
}

// wantRefusal asserts an HTTP refusal error names the given reasons.
func wantRefusal(t *testing.T, err error, reasons ...string) {
	t.Helper()
	msg := err.Error()
	if !strings.Contains(msg, "host: http:") {
		t.Fatalf("error = %q, want it to name the http transport", msg)
	}
	for _, want := range reasons {
		if !strings.Contains(msg, want) {
			t.Fatalf("error = %q, want it to name %s", msg, want)
		}
	}
}

// assertNoFootprint asserts the host left nothing behind: no socket, state,
// token or HTTP token file.
func assertNoFootprint(t *testing.T, dir string) {
	t.Helper()
	for _, path := range []string{
		StatePath(dir), TokenPath(dir), HTTPTokenPath(dir), ObserverTokenPath(dir),
	} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s survived a refused start (stat err = %v)", path, err)
		}
	}
}

// stopHost starts and stops a server that was only bound (Listen, no Serve).
func stopHost(t *testing.T, srv *Server) {
	t.Helper()
	srv.Shutdown(hostapi.ShutdownReasonShutdown)
	// Serve was never called, so the accept loop that normally runs cleanup
	// does not exist: clean up through the same path Serve would take.
	srv.cleanup()
}

// TestHTTPShutdownRemovesTokenFilesAndStopsServer pins §5.4 item 2: a clean
// shutdown stops the HTTP listener and removes both HTTP token files together
// with the socket, state and socket token.
func TestHTTPShutdownRemovesTokenFilesAndStopsServer(t *testing.T) {
	cfg := httpBaseConfig(t)
	cfg.HTTPAddr = "127.0.0.1:0"
	srv := serveHost(t, cfg)
	addr := srv.HTTPAddr()
	ownerPath, observerPath := srv.OwnerTokenPath(), srv.ObserverTokenPath()
	if _, err := os.Stat(ownerPath); err != nil {
		t.Fatalf("http.token missing before shutdown: %v", err)
	}
	if status, body := httpDo(t, nil, http.MethodGet, "http://"+addr+"/healthz", "", "", nil); status != http.StatusOK || body != "ok" {
		t.Fatalf("GET /healthz before shutdown = %d %q, want 200 ok", status, body)
	}

	srv.Shutdown(hostapi.ShutdownReasonShutdown)
	srv.Wait()

	// The listener is gone: a fresh connection must be refused.
	probe := &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	req, err := http.NewRequest(http.MethodGet, "http://"+addr+"/healthz", nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	if resp, derr := probe.Do(req); derr == nil {
		resp.Body.Close()
		t.Fatalf("GET /healthz answered %d after shutdown, want the listener to be gone", resp.StatusCode)
	}
	for _, path := range []string{
		ownerPath, observerPath, StatePath(cfg.Dir), TokenPath(cfg.Dir), srv.Socket(),
	} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s survived a clean shutdown (stat err = %v)", path, err)
		}
	}
}

// TestHTTPOperatorTokenFilesSurviveShutdown pins that a token file supplied by
// the operator (--http-token-file / --http-observer-token-file) is never deleted
// by host cleanup, even when it lives inside the host's state directory: cleanup
// removes only the files the host itself generated. Generated files in the same
// directory are still removed.
func TestHTTPOperatorTokenFilesSurviveShutdown(t *testing.T) {
	cfg := httpBaseConfig(t)
	cfg.HTTPAddr = "127.0.0.1:0"
	ownerPath := filepath.Join(cfg.Dir, "custom-owner.token")
	observerPath := filepath.Join(cfg.Dir, "custom-observer.token")
	if err := hostpath.WriteFileAtomic(ownerPath, []byte(randomTokenString()+"\n"), 0o600); err != nil {
		t.Fatalf("write the owner token file: %v", err)
	}
	if err := hostpath.WriteFileAtomic(observerPath, []byte(randomTokenString()+"\n"), 0o600); err != nil {
		t.Fatalf("write the observer token file: %v", err)
	}
	cfg.HTTPTokenFile = ownerPath
	cfg.HTTPObserverTokenFile = observerPath
	srv := serveHost(t, cfg)
	if got := srv.OwnerTokenPath(); got != ownerPath {
		t.Fatalf("OwnerTokenPath() = %q, want the configured %q", got, ownerPath)
	}
	if got := srv.ObserverTokenPath(); got != observerPath {
		t.Fatalf("ObserverTokenPath() = %q, want the configured %q", got, observerPath)
	}

	// The configured token works over HTTP.
	base := "http://" + srv.HTTPAddr()
	ownerToken := httpTokenFileOf(t, ownerPath)
	if lease := httpHello(t, base, ownerToken).LeaseID; lease == "" {
		t.Fatal("hello with the configured owner token returned no lease")
	}

	srv.Shutdown(hostapi.ShutdownReasonShutdown)
	srv.Wait()

	// The host's own files are gone, but the operator's token files remain.
	for _, path := range []string{StatePath(cfg.Dir), TokenPath(cfg.Dir), srv.Socket()} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s survived a clean shutdown (stat err = %v)", path, err)
		}
	}
	for _, path := range []string{ownerPath, observerPath} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("operator-supplied %s was deleted by shutdown: %v", path, err)
		}
	}
}

// randomTokenString returns a fresh high-entropy token for a test token file.
func randomTokenString() string {
	tok, err := hostpath.NewToken()
	if err != nil {
		panic(err)
	}
	return tok
}

// TestHTTPInvokeShellAndDenyFlagsReachManager pins that the HTTP policy flags
// reach the manager and are what the wire answers with (§5.4 item 4):
// --http-invoke-allow grants the invoke capability, /sh needs the allowlist AND
// --http-allow-shell AND not --http-deny-side-effects, /trust is never
// reachable, and the deny flag is what HTTP sessions are constructed with.
// --approve stays local-only: an HTTP session's Spec.Approve is false.
func TestHTTPInvokeShellAndDenyFlagsReachManager(t *testing.T) {
	t.Run("invoke-and-shell-granted", func(t *testing.T) {
		factory := &testFactory{}
		cfg := httpBaseConfig(t)
		cfg.SpecFactory = factory
		cfg.Approve = true
		cfg.HTTPAddr = "127.0.0.1:0"
		cfg.HTTPInvokeAllow = []string{"/status", "/sh"}
		cfg.HTTPAllowShell = true
		srv := serveHost(t, cfg)

		base := "http://" + srv.HTTPAddr()
		owner := httpTokenFileOf(t, srv.OwnerTokenPath())
		hello := httpHello(t, base, owner)
		if !hasCap(hello.Capabilities, hostapi.CapInvoke) {
			t.Fatalf("capabilities = %v, want invoke", hello.Capabilities)
		}
		if !hasCap(hello.Capabilities, hostapi.CapShell) {
			t.Fatalf("capabilities = %v, want shell", hello.Capabilities)
		}

		// An HTTP session is constructed with Approve=false and the configured
		// deny flag (false here): --approve is local-only policy.
		res, werr := httpRPC(t, nil, base, owner, hello.LeaseID, hostapi.MethodSessionCreate, hostapi.WireSessionCreateParams{
			Cwd: cfg.StartupCwd,
		})
		if werr != nil {
			t.Fatalf("session.create: %v", werr)
		}
		var created hostapi.WireCreateResult
		if err := json.Unmarshal(res, &created); err != nil {
			t.Fatalf("decode create result: %v", err)
		}
		cfgs := factory.configs()
		if len(cfgs) == 0 {
			t.Fatal("the factory was never asked for a session")
		}
		if cfgs[0].Approve {
			t.Fatal("an HTTP session was constructed with Approve=true; --approve is local-only")
		}
		if cfgs[0].DenySideEffects {
			t.Fatal("an HTTP session was constructed with DenySideEffects=true although the flag is off")
		}
		_ = created
	})

	t.Run("shell-without-allow-shell", func(t *testing.T) {
		cfg := httpBaseConfig(t)
		cfg.HTTPAddr = "127.0.0.1:0"
		cfg.HTTPInvokeAllow = []string{"/sh"}
		cfg.HTTPAllowShell = false
		srv := serveHost(t, cfg)

		base := "http://" + srv.HTTPAddr()
		owner := httpTokenFileOf(t, srv.OwnerTokenPath())
		hello := httpHello(t, base, owner)
		if hasCap(hello.Capabilities, hostapi.CapShell) {
			t.Fatalf("capabilities = %v, want no shell without --http-allow-shell", hello.Capabilities)
		}
		id := createHTTPSession(t, base, owner, hello.LeaseID, cfg.StartupCwd)
		_, werr := httpRPC(t, nil, base, owner, hello.LeaseID, hostapi.MethodSessionInvoke, hostapi.WireSessionInvokeParams{
			SessionID: id, Line: "/sh echo hi",
		})
		if code := errCodeOf(t, werr); code != hostapi.ErrCodeForbidden {
			t.Fatalf("session.invoke /sh without --http-allow-shell: code %d, want %d", code, hostapi.ErrCodeForbidden)
		}
	})

	t.Run("deny-side-effects-reaches-session-and-sh", func(t *testing.T) {
		factory := &testFactory{}
		cfg := httpBaseConfig(t)
		cfg.SpecFactory = factory
		cfg.HTTPAddr = "127.0.0.1:0"
		cfg.HTTPInvokeAllow = []string{"/status", "/sh"}
		cfg.HTTPAllowShell = true
		cfg.HTTPDenySideEffects = true
		srv := serveHost(t, cfg)

		base := "http://" + srv.HTTPAddr()
		owner := httpTokenFileOf(t, srv.OwnerTokenPath())
		hello := httpHello(t, base, owner)
		id := createHTTPSession(t, base, owner, hello.LeaseID, cfg.StartupCwd)
		cfgs := factory.configs()
		if len(cfgs) == 0 || !cfgs[0].DenySideEffects {
			t.Fatalf("HTTP session configs = %+v, want DenySideEffects=true", cfgs)
		}
		// /sh is refused even though the allowlist and the shell switch both
		// allow it: --http-deny-side-effects wins.
		_, werr := httpRPC(t, nil, base, owner, hello.LeaseID, hostapi.MethodSessionInvoke, hostapi.WireSessionInvokeParams{
			SessionID: id, Line: "/sh echo hi",
		})
		if code := errCodeOf(t, werr); code != hostapi.ErrCodeForbidden {
			t.Fatalf("session.invoke /sh with --http-deny-side-effects: code %d, want %d", code, hostapi.ErrCodeForbidden)
		}
		// /trust is never reachable over HTTP, allowlisted or not.
		_, werr = httpRPC(t, nil, base, owner, hello.LeaseID, hostapi.MethodSessionInvoke, hostapi.WireSessionInvokeParams{
			SessionID: id, Line: "/trust",
		})
		if code := errCodeOf(t, werr); code != hostapi.ErrCodeForbidden {
			t.Fatalf("session.invoke /trust: code %d, want %d", code, hostapi.ErrCodeForbidden)
		}
	})
}

// createHTTPSession creates one session over HTTP and returns its id.
func createHTTPSession(t *testing.T, base, token, lease, cwd string) string {
	t.Helper()
	res, werr := httpRPC(t, nil, base, token, lease, hostapi.MethodSessionCreate, hostapi.WireSessionCreateParams{Cwd: cwd})
	if werr != nil {
		t.Fatalf("session.create: %v", werr)
	}
	var created hostapi.WireCreateResult
	if err := json.Unmarshal(res, &created); err != nil {
		t.Fatalf("decode create result: %v", err)
	}
	if created.Session.ID == "" {
		t.Fatalf("session.create returned no session id: %s", res)
	}
	return created.Session.ID
}

// TestHTTPEventTicketTTLReachesManager pins that Config.EventTicketTTL is
// forwarded to the manager: an issued ticket's lifetime is capped by it.
func TestHTTPEventTicketTTLReachesManager(t *testing.T) {
	cfg := httpBaseConfig(t)
	cfg.HTTPAddr = "127.0.0.1:0"
	cfg.EventTicketTTL = 2 * time.Minute
	srv := serveHost(t, cfg)
	if got := srv.mgr.Config().EventTicketTTL; got != 2*time.Minute {
		t.Fatalf("manager EventTicketTTL = %s, want 2m", got)
	}
}

// Compile-time guard: the manager config the transport builds must keep the
// HTTP policy fields, so a refactor that drops one fails here rather than at
// runtime.
var _ = hostmanager.Config{
	InvokeAllow:     nil,
	AllowShell:      false,
	DenySideEffects: false,
	EventTicketTTL:  0,
}
