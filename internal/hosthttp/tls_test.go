// This file holds the TLS fixture: a self-signed certificate for the loopback
// listener and the tests of the TLS start path (§5.2, §5.4).
package hosthttp

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// writeSelfSignedCertOnly writes a self-signed loopback certificate pair into a
// temp dir and returns the two file paths.
func writeSelfSignedCertOnly(t *testing.T) (certFile, keyFile string) {
	t.Helper()
	certFile, keyFile, _ = writeSelfSignedTLS(t)
	return certFile, keyFile
}

// writeSelfSignedTLS writes a self-signed loopback certificate pair into a temp
// dir and returns the paths plus the pool that trusts it.
func writeSelfSignedTLS(t *testing.T) (certFile, keyFile string, pool *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate the key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "pigo-hosthttp-test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		DNSNames:              []string{"localhost"},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create the certificate: %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("marshal the key: %v", err)
	}
	dir := t.TempDir()
	certFile = filepath.Join(dir, "cert.pem")
	keyFile = filepath.Join(dir, "key.pem")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	if err := os.WriteFile(certFile, certPEM, 0o600); err != nil {
		t.Fatalf("write the certificate: %v", err)
	}
	if err := os.WriteFile(keyFile, keyPEM, 0o600); err != nil {
		t.Fatalf("write the key: %v", err)
	}
	pool = x509.NewCertPool()
	if !pool.AppendCertsFromPEM(certPEM) {
		t.Fatal("the generated certificate does not load into a pool")
	}
	return certFile, keyFile, pool
}

// TestTLSStartServesHTTPS covers the TLS listener: the scheme is https, the
// manager metadata says TLS, and a client that trusts the certificate completes
// a hello over HTTPS.
func TestTLSStartServesHTTPS(t *testing.T) {
	certFile, keyFile, pool := writeSelfSignedTLS(t)
	env := newTestEnv(t, func(ec *envConfig) {
		ec.server = func(c *Config) {
			c.Addr = "127.0.0.1:0"
			c.TLSCertFile = certFile
			c.TLSKeyFile = keyFile
		}
	})
	if env.srv.Scheme() != "https" {
		t.Fatalf("scheme %q, want https", env.srv.Scheme())
	}
	st := env.m.HostStatus()
	if st.HTTP == nil || !st.HTTP.TLS || st.HTTP.Scheme != "https" {
		t.Fatalf("manager HTTP metadata %+v, want TLS https", st.HTTP)
	}
	env.client = &http.Client{Transport: &http.Transport{
		TLSClientConfig:   &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
		DisableKeepAlives: true,
	}}
	resp, body := env.do(t, http.MethodGet, "/healthz", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /healthz over TLS: HTTP %d (%s)", resp.StatusCode, body)
	}
	// The Host check uses the listener's own address: 127.0.0.1:<port> passes.
	if lease := env.ownerLease(t); lease == "" {
		t.Fatal("hello over TLS returned no lease")
	}
	// A client that does not trust the certificate fails the handshake.
	plain := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 2 * time.Second}
	if _, err := plain.Get(env.baseURL() + "/healthz"); err == nil {
		t.Fatal("the TLS listener accepted a client that does not trust the certificate")
	}
	_ = pool
}
