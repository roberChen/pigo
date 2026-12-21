// This file tests the CLI half of the HTTP + SSE transport
// (spec-host-standard-interface §5.2, §5.4, §7.3, §10.8 TC-HTTP-001..003,
// TC-SEC-001..020): `pigo serve --http` publishes its effective listener and
// token file paths, warns about the two risky combinations, refuses a
// non-loopback plaintext bind, and removes both HTTP token files on stop;
// `pigo attach --http` drives the same line client over POST /v2/rpc + SSE.
//
// Every fixture runs in this process against the scripted factory from
// harness_test.go, on temp directories with a private PIGO_HOME, bound to
// loopback only (AGENTS.md testing rule).
package hostcmd

import (
	"bytes"
	"context"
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

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostclient"
	"github.com/roberChen/pigo/internal/hostpath"
)

// ---------- helpers ----------

// httpTokenValue reads one token file. The value never appears in any output a
// test asserts on: the tests read it only to prove it does NOT.
func httpTokenValue(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	value := strings.TrimSpace(string(data))
	if value == "" {
		t.Fatalf("%s is empty", path)
	}
	return value
}

// httpGet performs one GET against the host's HTTP listener.
func httpGet(t *testing.T, client *http.Client, url string) (int, string) {
	t.Helper()
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	}
	resp, err := client.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, strings.TrimSpace(string(body))
}

// httpBearerGet performs one authenticated GET against the host's HTTP listener.
func httpBearerGet(t *testing.T, url, token string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatalf("build GET %s: %v", url, err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, strings.TrimSpace(string(body))
}

// hostHTTPAddr waits for the host's startup line and returns the address its
// http block published in server.json.
func hostHTTPAddr(t *testing.T, dir string) hostpath.HTTPInfo {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		st, err := hostpath.ReadState(dir)
		if err == nil && st.HTTP != nil && st.HTTP.Addr != "" {
			return *st.HTTP
		}
		if time.Now().After(deadline) {
			t.Fatalf("server.json never published an http block (last error: %v)", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// selfSignedTLSFiles writes a CA and a leaf certificate for 127.0.0.1/localhost
// and returns the cert/key paths plus a client that trusts the CA.
func selfSignedTLSFiles(t *testing.T) (certFile, keyFile string, client *http.Client) {
	t.Helper()
	dir := t.TempDir()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate CA key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "pigo hostcmd test CA"},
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
		Subject:      pkix.Name{CommonName: "pigo hostcmd test leaf"},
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
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}), 0o600); err != nil {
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
	if !pool.AppendCertsFromPEM(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})) {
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

// ---------- serve ----------

// TestServeHTTPRandomPortStateAndStatus pins §5.2 end to end for `pigo serve
// --http 127.0.0.1:0`: the startup output announces the effective listener and
// the token FILE paths (never the values), server.json carries the http block,
// host.status reports it, `serve status` prints it, both token files are 0600,
// /healthz answers and an HTTP client connects.
func TestServeHTTPRandomPortStateAndStatus(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	dir := t.TempDir()
	serve := serveInBackground(t, ServeOptions{
		Dir:      dir,
		Build:    "test",
		Factory:  &fakeFactory{reply: "ok"},
		HTTPAddr: "127.0.0.1:0",
	})
	awaitSocket(t, dir)
	waitForOutput(t, serve.out, "pigo host listening on")
	waitForOutput(t, serve.out, "pigo HTTP endpoint: http://")

	info := hostHTTPAddr(t, dir)
	if info.Scheme != "http" || info.TLS {
		t.Fatalf("state http = %+v, want scheme http and tls false", info)
	}
	host, port, err := net.SplitHostPort(info.Addr)
	if err != nil || host != "127.0.0.1" || port == "" || port == "0" {
		t.Fatalf("state http addr = %q, want 127.0.0.1:<bound port>", info.Addr)
	}

	ownerPath, observerPath := hostpath.HTTPTokenPath(dir), hostpath.ObserverTokenPath(dir)
	ownerToken, observerToken := httpTokenValue(t, ownerPath), httpTokenValue(t, observerPath)

	// The startup output names the files, never the values (§5.2, §5.4 item 6).
	out := serve.out.String()
	if !strings.Contains(out, "pigo HTTP endpoint: http://"+info.Addr) {
		t.Fatalf("startup output = %q, want the effective HTTP endpoint", out)
	}
	for _, path := range []string{ownerPath, observerPath} {
		if !strings.Contains(out, path) {
			t.Fatalf("startup output = %q, want it to name the token file %s", out, path)
		}
	}
	for _, secret := range []string{ownerToken, observerToken} {
		if strings.Contains(out, secret) || strings.Contains(serve.errOut.String(), secret) {
			t.Fatalf("startup output leaked a token value: %q", out)
		}
	}

	// Both token files are owner-only.
	if goruntime.GOOS != "windows" {
		for _, path := range []string{ownerPath, observerPath} {
			stat, err := os.Stat(path)
			if err != nil {
				t.Fatalf("stat %s: %v", path, err)
			}
			if perm := stat.Mode().Perm(); perm != 0o600 {
				t.Fatalf("%s mode = %o, want 600", path, perm)
			}
		}
	}

	// host.status over the socket reports the same listener.
	socket := connectFixture(t, dir, "serve-http-status")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	status, err := socket.ServerStatus(ctx)
	if err != nil {
		t.Fatalf("host.status over the socket: %v", err)
	}
	if status.HTTP == nil || status.HTTP.Addr != info.Addr || status.HTTP.Scheme != "http" || status.HTTP.TLS {
		t.Fatalf("host.status http = %+v, want {addr:%s scheme:http tls:false}", status.HTTP, info.Addr)
	}

	// `pigo serve status` names the HTTP endpoint (and no token or lease).
	var stOut, stErr bytes.Buffer
	if code := Run([]string{"status"}, ServeOptions{Dir: dir}, &stOut, &stErr); code != 0 {
		t.Fatalf("serve status exit = %d, stderr = %q", code, stErr.String())
	}
	if want := ", http http://" + info.Addr; !strings.Contains(stOut.String(), want) {
		t.Fatalf("serve status output = %q, want it to contain %q", stOut.String(), want)
	}
	for _, secret := range []string{ownerToken, observerToken} {
		if strings.Contains(stOut.String(), secret) {
			t.Fatalf("serve status leaked a token value: %q", stOut.String())
		}
	}

	// /healthz is the unauthenticated liveness probe.
	if code, body := httpGet(t, nil, "http://"+info.Addr+"/healthz"); code != http.StatusOK || body != "ok" {
		t.Fatalf("GET /healthz = %d %q, want 200 ok", code, body)
	}

	// The HTTP client connects from the state file alone and sees the same host.
	hc, err := hostclient.Connect(hostclient.Options{Dir: dir, Transport: hostclient.TransportHTTP, Client: "serve-http-test"})
	if err != nil {
		t.Fatalf("connect over HTTP: %v", err)
	}
	defer hc.Close()
	if hc.Transport() != hostclient.TransportHTTP {
		t.Fatalf("transport = %q, want http", hc.Transport())
	}
	hStatus, err := hc.ServerStatus(ctx)
	if err != nil {
		t.Fatalf("host.status over HTTP: %v", err)
	}
	if hStatus.PID != status.PID || hStatus.HTTP == nil || hStatus.HTTP.Addr != info.Addr {
		t.Fatalf("host.status over HTTP = %+v, want pid %d and http %s", hStatus, status.PID, info.Addr)
	}
}

// TestServeHTTPApproveWarningAndRemoteWarning pins §5.4 items 4 and 7: neither
// --approve with --http nor --http-allow-remote fails the start, but each prints
// a warning naming the consequence, and the remote listener reports https.
func TestServeHTTPApproveWarningAndRemoteWarning(t *testing.T) {
	t.Run("approve-with-http-warns", func(t *testing.T) {
		t.Setenv("PIGO_HOME", t.TempDir())
		dir := t.TempDir()
		serve := serveInBackground(t, ServeOptions{
			Dir:      dir,
			Build:    "test",
			Factory:  &fakeFactory{reply: "ok"},
			Approve:  true,
			HTTPAddr: "127.0.0.1:0",
		})
		awaitSocket(t, dir)
		waitForOutput(t, serve.out, "--approve")
		out := serve.out.String()
		if !strings.Contains(out, "HTTP sessions never pre-approve") {
			t.Fatalf("startup output = %q, want the --approve scope warning", out)
		}
		// The host is up despite the warning: a warning is not a refusal.
		info := hostHTTPAddr(t, dir)
		if code, body := httpGet(t, nil, "http://"+info.Addr+"/healthz"); code != http.StatusOK || body != "ok" {
			t.Fatalf("GET /healthz = %d %q, want 200 ok", code, body)
		}
	})

	t.Run("remote-with-tls-warns-and-prints-https", func(t *testing.T) {
		t.Setenv("PIGO_HOME", t.TempDir())
		certFile, keyFile, tlsClient := selfSignedTLSFiles(t)
		dir := t.TempDir()
		serve := serveInBackground(t, ServeOptions{
			Dir:             dir,
			Build:           "test",
			Factory:         &fakeFactory{reply: "ok"},
			HTTPAddr:        "127.0.0.1:0",
			HTTPAllowRemote: true,
			HTTPTLSCertFile: certFile,
			HTTPTLSKeyFile:  keyFile,
		})
		awaitSocket(t, dir)
		waitForOutput(t, serve.out, "--http-allow-remote")
		out := serve.out.String()
		if !strings.Contains(out, "exposes the HTTP endpoint to other hosts") {
			t.Fatalf("startup output = %q, want the remote-exposure warning", out)
		}
		info := hostHTTPAddr(t, dir)
		if info.Scheme != "https" || !info.TLS {
			t.Fatalf("state http = %+v, want scheme https and tls true", info)
		}
		if want := "pigo HTTP endpoint: https://" + info.Addr; !strings.Contains(out, want) {
			t.Fatalf("startup output = %q, want it to contain %q", out, want)
		}
		if code, body := httpGet(t, tlsClient, "https://"+info.Addr+"/healthz"); code != http.StatusOK || body != "ok" {
			t.Fatalf("GET https://%s/healthz = %d %q, want 200 ok", info.Addr, code, body)
		}
	})
}

// TestServeHTTPRemotePlaintextFailsStartup pins §5.4 item 1 and
// TC-HTTP-002/003 at the CLI: a non-loopback --http address without
// --http-allow-remote and TLS must fail the start with an explanation and leave
// no state behind. --http-allow-remote alone is still not enough.
func TestServeHTTPRemotePlaintextFailsStartup(t *testing.T) {
	cases := []struct {
		name string
		opts ServeOptions
		want []string
	}{
		{
			name: "loopback-policy-only",
			opts: ServeOptions{HTTPAddr: "0.0.0.0:0"},
			want: []string{"AllowRemote", "TLS"},
		},
		{
			name: "allow-remote-without-tls",
			opts: ServeOptions{HTTPAddr: "0.0.0.0:0", HTTPAllowRemote: true},
			want: []string{"TLS"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PIGO_HOME", t.TempDir())
			dir := t.TempDir()
			opts := tc.opts
			opts.Dir = dir
			opts.Build = "test"
			opts.Factory = &fakeFactory{reply: "ok"}
			var out, errOut bytes.Buffer
			if code := Run(nil, opts, &out, &errOut); code == 0 {
				t.Fatalf("serve exit = 0, want a non-zero refusal (stdout %q)", out.String())
			}
			for _, want := range tc.want {
				if !strings.Contains(errOut.String(), want) {
					t.Fatalf("stderr = %q, want it to name %s", errOut.String(), want)
				}
			}
			// Nothing was published: no state file, no socket, no token file.
			for _, path := range []string{
				hostpath.StatePath(dir), hostpath.HTTPTokenPath(dir),
				hostpath.ObserverTokenPath(dir), hostpath.TokenPath(dir),
			} {
				if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("%s exists after a refused start (stat err = %v)", path, err)
				}
			}
		})
	}
}

// TestServeStopRemovesHTTPFiles pins §5.4 item 2 at the CLI: `pigo serve stop`
// returns 0 and only once both HTTP token files, the state file, the socket
// token and the endpoint are gone.
func TestServeStopRemovesHTTPFiles(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	dir := t.TempDir()
	serve := serveInBackground(t, ServeOptions{
		Dir:      dir,
		Build:    "test",
		Factory:  &fakeFactory{reply: "ok"},
		HTTPAddr: "127.0.0.1:0",
	})
	awaitSocket(t, dir)
	info := hostHTTPAddr(t, dir)
	for _, path := range []string{hostpath.HTTPTokenPath(dir), hostpath.ObserverTokenPath(dir)} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("%s missing while the host runs: %v", path, err)
		}
	}

	var out, errOut bytes.Buffer
	if code := Run([]string{"stop"}, ServeOptions{Dir: dir}, &out, &errOut); code != 0 {
		t.Fatalf("serve stop exit = %d, stderr = %q", code, errOut.String())
	}
	if code := serve.wait(t); code != 0 {
		t.Fatalf("serve exited %d after stop, want 0 (stderr %q)", code, serve.errOut.String())
	}
	for _, path := range []string{
		hostpath.HTTPTokenPath(dir), hostpath.ObserverTokenPath(dir),
		hostpath.StatePath(dir), hostpath.TokenPath(dir), hostpath.SocketPath(dir),
	} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s survived a clean stop (stat err = %v)", path, err)
		}
	}
	// The HTTP listener stopped answering too.
	probe := &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	if resp, err := probe.Get("http://" + info.Addr + "/healthz"); err == nil {
		resp.Body.Close()
		t.Fatalf("GET /healthz answered %d after stop, want the listener to be gone", resp.StatusCode)
	}
}

// TestServeHTTPTokenRoleObserverAndHistory pins the two single-role HTTP token
// deployments of §5.2: --http-token-role observer makes the MAIN token
// read-only (no invoke/shell, session.create refused), and
// --http-observer-history grants the observer token session.history and nothing
// else.
func TestServeHTTPTokenRoleObserverAndHistory(t *testing.T) {
	t.Run("main-token-role-observer", func(t *testing.T) {
		t.Setenv("PIGO_HOME", t.TempDir())
		dir := t.TempDir()
		serveInBackground(t, ServeOptions{
			Dir:           dir,
			Build:         "test",
			Factory:       &fakeFactory{reply: "ok"},
			HTTPAddr:      "127.0.0.1:0",
			HTTPTokenRole: hostapi.RoleObserver,
		})
		awaitSocket(t, dir)
		hostHTTPAddr(t, dir)

		// The main token is the observer one: an HTTP client using it gets the
		// observer capability set.
		c, err := hostclient.Connect(hostclient.Options{Dir: dir, Transport: hostclient.TransportHTTP, Client: "observer-main"})
		if err != nil {
			t.Fatalf("connect over HTTP: %v", err)
		}
		defer c.Close()
		for _, forbidden := range []string{hostapi.CapInvoke, hostapi.CapShell} {
			if c.HasCapability(forbidden) {
				t.Fatalf("observer main token capabilities = %v, want no %s", c.Capabilities(), forbidden)
			}
		}
		// GET /v2/host reports the same principal-level view: no write caps.
		info := hostHTTPAddr(t, dir)
		status, body := httpBearerGet(t, "http://"+info.Addr+"/v2/host", httpTokenValue(t, hostpath.HTTPTokenPath(dir)))
		if status != http.StatusOK {
			t.Fatalf("GET /v2/host = %d %q, want 200", status, body)
		}
		var hostInfo struct {
			Capabilities []string `json:"capabilities"`
		}
		if err := json.Unmarshal([]byte(body), &hostInfo); err != nil {
			t.Fatalf("decode /v2/host: %v", err)
		}
		for _, forbidden := range []string{hostapi.CapInvoke, hostapi.CapShell} {
			if hostapi.HasCapability(hostInfo.Capabilities, forbidden) {
				t.Fatalf("/v2/host capabilities = %v, want no %s for an observer main token", hostInfo.Capabilities, forbidden)
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := c.CreateSession(ctx, hostclient.CreateOptions{}); !isCode(err, hostapi.ErrCodeForbidden) {
			t.Fatalf("session.create with an observer main token: %v, want ERR_FORBIDDEN", err)
		}
	})

	t.Run("observer-history-grant", func(t *testing.T) {
		t.Setenv("PIGO_HOME", t.TempDir())
		dir := t.TempDir()
		serveInBackground(t, ServeOptions{
			Dir:                 dir,
			Build:               "test",
			Factory:             &fakeFactory{reply: "ok"},
			HTTPAddr:            "127.0.0.1:0",
			HTTPObserverHistory: true,
		})
		awaitSocket(t, dir)
		hostHTTPAddr(t, dir)

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		owner, err := hostclient.Connect(hostclient.Options{Dir: dir, Transport: hostclient.TransportHTTP, Client: "owner"})
		if err != nil {
			t.Fatalf("connect as owner over HTTP: %v", err)
		}
		defer owner.Close()
		created, err := owner.CreateSession(ctx, hostclient.CreateOptions{})
		if err != nil {
			t.Fatalf("create session as owner: %v", err)
		}
		if created.Session.ID == "" {
			t.Fatal("session.create returned no session id")
		}

		// The observer token is a different principal: it may read the history
		// only because --http-observer-history is on, and it may not control.
		observer, err := hostclient.Connect(hostclient.Options{
			Dir:       dir,
			Transport: hostclient.TransportHTTP,
			TokenFile: hostpath.ObserverTokenPath(dir),
			Client:    "observer",
		})
		if err != nil {
			t.Fatalf("connect as observer over HTTP: %v", err)
		}
		defer observer.Close()
		if !observer.HasCapability(hostapi.CapHistory) {
			t.Fatalf("observer capabilities = %v, want history", observer.Capabilities())
		}
		// An observer token may only observe: the resume has to ask for
		// mode=observer explicitly (§6.1), and it is granted the role.
		subscribe := true
		rr, err := observer.Resume(ctx, created.Session.ID, hostapi.WireSessionResumeParams{
			Mode:      hostapi.ResumeModeObserver,
			Subscribe: &subscribe,
		})
		if err != nil {
			t.Fatalf("observer resume: %v", err)
		}
		if rr.Role != hostapi.RoleObserver {
			t.Fatalf("observer resume role = %q, want observer", rr.Role)
		}
		if _, err := observer.HistoryPage(ctx, hostapi.WireSessionHistoryParams{SessionID: created.Session.ID}); err != nil {
			t.Fatalf("observer session.history with --http-observer-history: %v", err)
		}
		if _, err := observer.SubmitPrompt(ctx, created.Session.ID, "hello"); !isCode(err, hostapi.ErrCodeForbidden) {
			t.Fatalf("observer prompt: %v, want ERR_FORBIDDEN", err)
		}
	})
}

// TestAttachOverHTTP pins §7.3 end to end: `pigo attach --http` drives the same
// line client over POST /v2/rpc + GET /v2/events. A created session renders its
// reply exactly once over the SSE stream, /exit detaches with 0, a resume gets a
// fresh subscription and its prompt's reply, --list works over HTTP, and an
// explicit URL behaves like "auto".
func TestAttachOverHTTP(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	dir := t.TempDir()
	serveInBackground(t, ServeOptions{
		Dir:      dir,
		Build:    "test",
		Factory:  &fakeFactory{reply: "hello over http"},
		HTTPAddr: "127.0.0.1:0",
	})
	awaitSocket(t, dir)
	info := hostHTTPAddr(t, dir)

	// create + prompt + /exit, reading the address from server.json ("auto").
	out, errOut, code := attachAndRead(t, dir, "hello\n/exit\n", func(o *AttachOptions) {
		o.HTTPURL = "auto"
	})
	if code != 0 {
		t.Fatalf("attach exit = %d, stderr = %q", code, errOut)
	}
	for _, want := range []string{
		"attached to pigo host",
		"hello over http",
		"detached from ",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("attach output = %q, want it to contain %q", out, want)
		}
	}
	if got := strings.Count(out, "hello over http"); got != 1 {
		t.Fatalf("the reply appears %d time(s), want exactly 1 (duplicate SSE delivery?): %q", got, out)
	}
	if errOut != "" {
		t.Fatalf("attach wrote to stderr: %q", errOut)
	}
	sessionID := sessionIDFrom(t, out)

	// resume + prompt over a fresh subscription.
	resumed, resumeErr, resumeCode := attachAndRead(t, dir, "again\n/exit\n", func(o *AttachOptions) {
		o.SessionID = sessionID
		o.HTTPURL = "auto"
	})
	if resumeCode != 0 {
		t.Fatalf("resume attach exit = %d, stderr = %q", resumeCode, resumeErr)
	}
	if !strings.Contains(resumed, "resumed "+sessionID) {
		t.Fatalf("resume output = %q, want the resumed banner", resumed)
	}
	if got := strings.Count(resumed, "hello over http"); got != 1 {
		t.Fatalf("resumed reply appears %d time(s), want exactly 1: %q", got, resumed)
	}

	// --list over HTTP sees the session.
	var listOut, listErr bytes.Buffer
	if listCode := Attach(AttachOptions{Dir: dir, HTTPURL: "auto", List: true}, strings.NewReader(""), &listOut, &listErr); listCode != 0 {
		t.Fatalf("attach --list over HTTP exit = %d, stderr = %q", listCode, listErr.String())
	}
	if !strings.Contains(listOut.String(), sessionID) {
		t.Fatalf("--list output = %q, want the session %s", listOut.String(), sessionID)
	}

	// An explicit URL behaves exactly like "auto".
	explicit, explicitErr, explicitCode := attachAndRead(t, dir, "third\n/exit\n", func(o *AttachOptions) {
		o.SessionID = sessionID
		o.HTTPURL = "http://" + info.Addr
	})
	if explicitCode != 0 {
		t.Fatalf("explicit-URL attach exit = %d, stderr = %q", explicitCode, explicitErr)
	}
	if !strings.Contains(explicit, "hello over http") {
		t.Fatalf("explicit-URL attach output = %q, want the reply", explicit)
	}
}

// TestAttachOverHTTPRecoversFromLeaseExpiry pins the lease contract of §5.2 on
// the CLI: an HTTP lease is TTL-bound, so an idle attach must keep it alive
// (the client renews it in place, and the SSE stream renews it too) instead of
// losing ownership of its session. The host is configured with a TTL far below
// the idle window, so if the renewal — or attach's 1018 recovery with
// rehello + session.resume + a new subscription — were missing, the prompt after
// the idle period would be refused instead of answered.
func TestAttachOverHTTPRecoversFromLeaseExpiry(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	dir := t.TempDir()
	serveInBackground(t, ServeOptions{
		Dir:      dir,
		Build:    "test",
		Factory:  &fakeFactory{reply: "still mine"},
		HTTPAddr: "127.0.0.1:0",
		LeaseTTL: 500 * time.Millisecond,
	})
	awaitSocket(t, dir)
	hostHTTPAddr(t, dir)

	// The configured --lease-ttl really is what the host advertises: without this
	// the idle window below would prove nothing.
	probe, err := hostclient.Connect(hostclient.Options{Dir: dir, Transport: hostclient.TransportHTTP, Client: "lease-probe"})
	if err != nil {
		t.Fatalf("connect over HTTP: %v", err)
	}
	if got := probe.Limits().LeaseTTLMs; got != int((500*time.Millisecond)/time.Millisecond) {
		probe.Close()
		t.Fatalf("hello leaseTtlMs = %d, want 500 (ServeOptions.LeaseTTL)", got)
	}
	_ = probe.Close()

	p := startPipeAttach(t, dir, func(o *AttachOptions) { o.HTTPURL = "auto" })
	waitForOutput(t, p.out, "\n> ")

	// Idle for several lease TTLs: nothing but the client's own renewals and the
	// open SSE stream touch this lease.
	time.Sleep(1500 * time.Millisecond)

	p.send(t, "hello")
	waitForOutput(t, p.out, "still mine")
	p.send(t, "/exit")
	if code := p.wait(t); code != 0 {
		t.Fatalf("attach exit = %d, stderr = %q", code, p.errOut.String())
	}
	if got := strings.Count(p.out.String(), "still mine"); got != 1 {
		t.Fatalf("reply appears %d time(s), want 1: %q", got, p.out.String())
	}
}

// TestAttachOverHTTPAdoptsObservedTurnWithoutResyncLoop pins the HTTP
// subscription lifecycle across a resume that this client itself caused: attach
// observes a session whose turn is still running (its owner detached), the turn
// finishes, attach adopts it with a session.resume — which replaces the lease's
// subscription and tells the old SSE stream it was "replaced" — and the next
// prompt's reply arrives on the new stream. A client that resynced on that
// self-caused notice would replace the subscription again and loop forever
// (§4.4, §5.2).
func TestAttachOverHTTPAdoptsObservedTurnWithoutResyncLoop(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	dir := t.TempDir()
	gate := make(chan struct{})
	factory := &fakeFactory{script: func(h *fakeHost, ctx context.Context, req agenthost.SubmitRequest) {
		h.emit(agenthost.RunStarted{RunID: "run-1", Prompt: promptText(req)})
		if promptText(req) != "go" {
			// The prompt after adoption: a distinct reply, so a duplicated render
			// of the observed turn cannot hide behind this one.
			h.emit(agenthost.TextDelta{RunID: "run-1", Delta: "adopted reply"})
			h.emit(agenthost.TurnEnd{RunID: "run-1", Message: assistantMessage("adopted reply", agentcore.StopReasonEndTurn, "")})
			h.setRunning(false)
			h.emit(agenthost.Done{RunID: "run-1"})
			return
		}
		h.emit(agenthost.TextDelta{RunID: "run-1", Delta: "working"})
		select {
		case <-gate:
		case <-ctx.Done():
			return
		}
		h.emit(agenthost.TextDelta{RunID: "run-1", Delta: " first turn done"})
		h.emit(agenthost.TurnEnd{RunID: "run-1", Message: assistantMessage("first turn done", agentcore.StopReasonEndTurn, "")})
		h.setRunning(false)
		h.emit(agenthost.Done{RunID: "run-1"})
	}}
	serveInBackground(t, ServeOptions{
		Dir:      dir,
		Build:    "test",
		Factory:  factory,
		HTTPAddr: "127.0.0.1:0",
	})
	awaitSocket(t, dir)
	hostHTTPAddr(t, dir)

	// An owner starts a turn over HTTP and then goes away: the session keeps
	// running with no owner, which is exactly what attach can only observe.
	owner, err := hostclient.Connect(hostclient.Options{Dir: dir, Transport: hostclient.TransportHTTP, Client: "owner"})
	if err != nil {
		t.Fatalf("connect as owner over HTTP: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	created, err := owner.CreateSession(ctx, hostclient.CreateOptions{})
	if err != nil {
		owner.Close()
		t.Fatalf("create session: %v", err)
	}
	sessionID := created.Session.ID
	if _, err := owner.SubmitPrompt(ctx, sessionID, "go"); err != nil {
		owner.Close()
		t.Fatalf("submit prompt: %v", err)
	}
	if err := owner.Close(); err != nil {
		t.Fatalf("close owner: %v", err)
	}

	p := startPipeAttach(t, dir, func(o *AttachOptions) {
		o.SessionID = sessionID
		o.HTTPURL = "auto"
	})
	waitForOutput(t, p.out, "resumed "+sessionID)

	// The observed turn settles; attach adopts the session (one resume, one new
	// subscription) and can then drive it.
	close(gate)
	waitForOutput(t, p.out, "first turn done")
	waitForOutput(t, p.out, "\n> ")

	p.send(t, "again")
	waitForOutput(t, p.out, "adopted reply")
	p.send(t, "/exit")
	if code := p.wait(t); code != 0 {
		t.Fatalf("attach exit = %d, stderr = %q", code, p.errOut.String())
	}
	if got := strings.Count(p.out.String(), "first turn done"); got != 1 {
		t.Fatalf("the observed reply appears %d time(s), want 1: %q", got, p.out.String())
	}
	if strings.Contains(p.errOut.String(), "resync") {
		t.Fatalf("attach resynced on its own subscription replacement: %q", p.errOut.String())
	}
}

// ---------- TC-SEC-018: observer token source, permissions and path-only output ----------

// writeTokenFileAt writes an operator-supplied token file with an exact mode.
// os.Chmod follows the write because the umask would otherwise file 0600 or
// 0644 differently per machine, and this test is about the mode.
func writeTokenFileAt(t *testing.T, dir, name, value string, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(value+"\n"), mode); err != nil {
		t.Fatalf("write token file %s: %v", path, err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatalf("chmod token file %s: %v", path, err)
	}
	return path
}

// TestServeHTTPObserverTokenFilePermissionsAndPathOnly is TC-SEC-018 items 2
// and 4 at the CLI level (§5.4 item 2, §7.3): a token file that is not 0600
// refuses the start naming the path (never the content) and leaves no token
// files behind; a valid 0600 observer file is announced by path only, and
// `pigo serve status` prints the HTTP endpoint without any token value.
func TestServeHTTPObserverTokenFilePermissionsAndPathOnly(t *testing.T) {
	// The 0644 refusal is the POSIX mode-bit check; Windows validates the DACL
	// instead (hosthttp/token_windows.go), which os.Chmod cannot widen.
	if goruntime.GOOS == "windows" {
		t.Skip("POSIX mode-bit check: Windows validates the token file's DACL instead")
	}

	const secret = "observer-token-content-must-never-be-printed-0123456789"

	refused := []struct {
		name string
		// set fills the ServeOptions field under test with the file's path.
		set func(*ServeOptions, string)
	}{
		{
			name: "observer-token-file-0644",
			set:  func(o *ServeOptions, path string) { o.HTTPObserverTokenFile = path },
		},
		{
			name: "owner-token-file-0644",
			set:  func(o *ServeOptions, path string) { o.HTTPTokenFile = path },
		},
	}
	for _, tc := range refused {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PIGO_HOME", t.TempDir())
			dir := t.TempDir()
			path := writeTokenFileAt(t, t.TempDir(), "supplied.token", secret, 0o644)

			opts := ServeOptions{
				Dir:      dir,
				Build:    "test",
				Factory:  &fakeFactory{reply: "ok"},
				HTTPAddr: "127.0.0.1:0",
			}
			tc.set(&opts, path)

			var out, errOut bytes.Buffer
			if code := Run(nil, opts, &out, &errOut); code == 0 {
				t.Fatalf("serve with a 0644 token file exited 0, want a non-zero refusal (stdout %q)", out.String())
			}
			// The refusal names the file it refused and never its content.
			if !strings.Contains(errOut.String(), path) {
				t.Fatalf("stderr = %q, want it to name the refused token file %s", errOut.String(), path)
			}
			if strings.Contains(out.String(), secret) || strings.Contains(errOut.String(), secret) {
				t.Fatalf("the refusal leaked the token content: stdout %q stderr %q", out.String(), errOut.String())
			}
			// Nothing was left behind: no state, socket, token or HTTP token file.
			for _, leftover := range []string{
				hostpath.StatePath(dir), hostpath.TokenPath(dir), hostpath.SocketPath(dir),
				hostpath.HTTPTokenPath(dir), hostpath.ObserverTokenPath(dir),
			} {
				if _, err := os.Stat(leftover); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("%s exists after a refused start (stat err = %v)", leftover, err)
				}
			}
			// The operator's own file is neither removed nor rewritten.
			data, err := os.ReadFile(path)
			if err != nil || strings.TrimSpace(string(data)) != secret {
				t.Fatalf("the supplied token file was modified: content %q err %v", string(data), err)
			}
		})
	}

	t.Run("valid-observer-file-is-printed-by-path-only", func(t *testing.T) {
		t.Setenv("PIGO_HOME", t.TempDir())
		dir := t.TempDir()
		observerPath := writeTokenFileAt(t, t.TempDir(), "observer.token", secret, 0o600)

		serve := serveInBackground(t, ServeOptions{
			Dir:                   dir,
			Build:                 "test",
			Factory:               &fakeFactory{reply: "ok"},
			HTTPAddr:              "127.0.0.1:0",
			HTTPObserverTokenFile: observerPath,
		})
		awaitSocket(t, dir)
		waitForOutput(t, serve.out, "pigo HTTP endpoint: ")
		info := hostHTTPAddr(t, dir)

		// The startup line names the supplied observer file by path.
		waitForOutput(t, serve.out, "observer token file: "+observerPath)
		// The supplied file replaces the generated one.
		if _, err := os.Stat(hostpath.ObserverTokenPath(dir)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s was generated although --http-observer-token-file supplied one (stat err = %v)",
				hostpath.ObserverTokenPath(dir), err)
		}

		ownerToken := httpTokenValue(t, hostpath.HTTPTokenPath(dir))
		out := serve.out.String()
		if !strings.Contains(out, "pigo HTTP endpoint: http://"+info.Addr) {
			t.Fatalf("startup output = %q, want the effective HTTP endpoint", out)
		}
		for _, leaked := range []string{secret, ownerToken} {
			if strings.Contains(out, leaked) || strings.Contains(serve.errOut.String(), leaked) {
				t.Fatalf("startup output leaked a token value: stdout %q stderr %q", out, serve.errOut.String())
			}
		}

		// `pigo serve status` names the endpoint and no token, path or value.
		var stOut, stErr bytes.Buffer
		if code := Run([]string{"status"}, ServeOptions{Dir: dir}, &stOut, &stErr); code != 0 {
			t.Fatalf("serve status exit = %d, stderr = %q", code, stErr.String())
		}
		if want := ", http http://" + info.Addr; !strings.Contains(stOut.String(), want) {
			t.Fatalf("serve status output = %q, want it to contain %q", stOut.String(), want)
		}
		for _, leaked := range []string{secret, ownerToken} {
			if strings.Contains(stOut.String(), leaked) {
				t.Fatalf("serve status leaked a token value: %q", stOut.String())
			}
		}
		if strings.Contains(stOut.String(), observerPath) {
			t.Fatalf("serve status printed the observer token file path %s: %q (status prints the endpoint, not token files)",
				observerPath, stOut.String())
		}
	})
}

// TestServeHTTPTokenRoleObserverCannotResumeAsOwner is TC-SEC-018 item 3 and
// TC-SEC-001's resume half (§5.4 item 4): with --http-token-role observer the
// main token is an observer principal. GET /v2/host advertises no owner write
// capability, and the observer can never upgrade itself by resuming an
// ownerless idle session as owner (or auto): JSON-RPC 200 with ERR_FORBIDDEN
// (1004), never an HTTP-level 403.
//
// The create/invoke half with the same deployment is
// TestServeHTTPTokenRoleObserverAndHistory (main-token-role-observer).
func TestServeHTTPTokenRoleObserverCannotResumeAsOwner(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	dir := t.TempDir()
	serveInBackground(t, ServeOptions{
		Dir:           dir,
		Build:         "test",
		Factory:       &fakeFactory{reply: "ok"},
		HTTPAddr:      "127.0.0.1:0",
		HTTPTokenRole: hostapi.RoleObserver,
	})
	awaitSocket(t, dir)
	info := hostHTTPAddr(t, dir)
	mainToken := httpTokenValue(t, hostpath.HTTPTokenPath(dir))

	// GET /v2/host is the principal-level view: an observer main token carries
	// no owner write capability.
	status, body := httpBearerGet(t, "http://"+info.Addr+"/v2/host", mainToken)
	if status != http.StatusOK {
		t.Fatalf("GET /v2/host = %d %q, want 200", status, body)
	}
	var hostInfo struct {
		Capabilities []string `json:"capabilities"`
	}
	if err := json.Unmarshal([]byte(body), &hostInfo); err != nil {
		t.Fatalf("decode /v2/host: %v", err)
	}
	for _, forbidden := range []string{hostapi.CapInvoke, hostapi.CapShell, hostapi.CapModelsFetch, hostapi.CapHistory} {
		if hostapi.HasCapability(hostInfo.Capabilities, forbidden) {
			t.Fatalf("/v2/host capabilities = %v, want no %s for an observer main token", hostInfo.Capabilities, forbidden)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// An ownerless idle session: the local socket connection (a trusted local
	// client) creates one in the host's startup directory and releases it.
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	local := connectFixture(t, dir, "local-creator")
	created, err := local.CreateSession(ctx, hostclient.CreateOptions{Cwd: cwd})
	if err != nil {
		t.Fatalf("local session.create: %v", err)
	}
	if _, err := local.Detach(ctx); err != nil {
		t.Fatalf("local client.detach: %v", err)
	}

	observer, err := hostclient.Connect(hostclient.Options{
		Dir:       dir,
		Transport: hostclient.TransportHTTP,
		Client:    "observer-main",
	})
	if err != nil {
		t.Fatalf("connect over HTTP with the observer main token: %v", err)
	}
	defer observer.Close()

	subscribe := false
	for _, mode := range []string{hostapi.ResumeModeOwner, hostapi.ResumeModeAuto} {
		_, rerr := observer.Resume(ctx, created.Session.ID, hostapi.WireSessionResumeParams{
			Mode:      mode,
			Subscribe: &subscribe,
		})
		if rerr == nil {
			t.Fatalf("observer session.resume {mode:%q} succeeded; an observer token must never become the owner", mode)
		}
		// A *hostapi.WireError comes from a JSON-RPC 200 + error object; an
		// HTTP-level refusal would be a *hostclient.ErrHTTPStatus instead.
		if !isCode(rerr, hostapi.ErrCodeForbidden) {
			t.Fatalf("observer session.resume {mode:%q}: %v, want ERR_FORBIDDEN (%d) over JSON-RPC", mode, rerr, hostapi.ErrCodeForbidden)
		}
	}

	// On the wire the refusal is a JSON-RPC 200 carrying error code 1004 — the
	// same shape a socket client sees, never an HTTP-level 403 (§5.4 item 4,
	// TC-SEC-001). The hostclient above only surfaces a *WireError when the
	// status was 2xx; this POST pins the status and the code directly.
	raw, err := json.Marshal(map[string]any{
		"jsonrpc": hostapi.JSONRPCVersion,
		"id":      "observe-resume-1",
		"method":  hostapi.MethodSessionResume,
		"params": map[string]any{
			"sessionId": created.Session.ID,
			"mode":      hostapi.ResumeModeOwner,
			"subscribe": false,
		},
	})
	if err != nil {
		t.Fatalf("marshal session.resume: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, "http://"+info.Addr+"/v2/rpc", bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("build session.resume request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+mainToken)
	req.Header.Set("X-Pigo-Lease", observer.LeaseID())
	resp, err := (&http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}).Do(req)
	if err != nil {
		t.Fatalf("POST /v2/rpc session.resume: %v", err)
	}
	respBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("observer session.resume {mode:owner} HTTP status = %d (%s), want 200 with a JSON-RPC error object",
			resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	var rpcResp struct {
		Result json.RawMessage `json:"result"`
		Error  map[string]any  `json:"error"`
	}
	if err := json.Unmarshal(respBody, &rpcResp); err != nil {
		t.Fatalf("decode session.resume response %q: %v", respBody, err)
	}
	if rpcResp.Result != nil {
		t.Fatalf("observer session.resume {mode:owner} answered a result %s, want an error", rpcResp.Result)
	}
	code, ok := rpcResp.Error["code"].(float64)
	if !ok {
		t.Fatalf("observer session.resume {mode:owner} response carries no numeric error code: %q", respBody)
	}
	if int(code) != hostapi.ErrCodeForbidden {
		t.Fatalf("observer session.resume {mode:owner} error code = %d, want %d", int(code), hostapi.ErrCodeForbidden)
	}

	// The refused takeovers left no trace: the session is still ownerless and
	// idle, so the observer can read its state and the local client can claim it
	// back as the owner.
	if _, err := observer.SessionState(ctx, created.Session.ID); err != nil {
		t.Fatalf("observer session.state after the refused takeovers: %v", err)
	}
	takeover, err := local.Resume(ctx, created.Session.ID, hostapi.WireSessionResumeParams{
		Mode:      hostapi.ResumeModeOwner,
		Subscribe: &subscribe,
	})
	if err != nil {
		t.Fatalf("local session.resume {mode:owner} after the refused observer takeovers: %v", err)
	}
	if takeover.Role != hostapi.RoleOwner {
		t.Fatalf("local takeover role = %q, want owner (the session must still be ownerless)", takeover.Role)
	}
}
