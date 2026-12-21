// This file tests the HTTP flag surface of the `pigo serve` / `pigo attach`
// subcommands (cmd/pigo/hostcmd.go, spec-host-standard-interface §7.3): the
// flags exist, are documented in --help, and `--http` really selects the HTTP
// transport. Nothing here starts a host.
package main

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

// TestRunServeHelpListsHTTPFlags pins that `pigo serve --help` exits 0 and
// documents the HTTP transport flags, so an operator can discover the listener,
// the policy switches and the lease knobs without reading the source.
func TestRunServeHelpListsHTTPFlags(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	var out, errOut bytes.Buffer
	if code := runServe([]string{"--help"}, "test", &out, &errOut); code != 0 {
		t.Fatalf("exit = %d, want 0", code)
	}
	help := errOut.String()
	for _, want := range []string{
		"--http ",
		"--http-allow-remote",
		"--http-tls-cert",
		"--http-tls-key",
		"--http-invoke-allow",
		"--http-allow-shell",
		"--http-allowed-cwds",
		"--http-deny-side-effects",
		"--http-cors-origins",
		"--http-token-file",
		"--http-token-role",
		"--http-observer-token-file",
		"--http-observer-history",
		"--lease-ttl",
		"--reconnect-grace",
		"--session-idle-ttl",
		"--session-close-grace",
		"--sub-ttl",
		"--event-ticket-ttl",
	} {
		if !strings.Contains(help, want) {
			t.Fatalf("serve help does not document %s:\n%s", want, help)
		}
	}
}

// TestRunAttachHelpListsHTTPFlags pins the client side: `pigo attach --help`
// exits 0 and documents --http and --token-file.
func TestRunAttachHelpListsHTTPFlags(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	var out, errOut bytes.Buffer
	if code := runAttach([]string{"--help"}, &out, &errOut); code != 0 {
		t.Fatalf("exit = %d, want 0", code)
	}
	help := errOut.String()
	for _, want := range []string{"--http", "--token-file"} {
		if !strings.Contains(help, want) {
			t.Fatalf("attach help does not document %s:\n%s", want, help)
		}
	}
}

// TestRunAttachHTTPFlagSelectsHTTPTransport pins that `--http` actually switches
// the transport: against an empty state directory the client reports the HTTP
// diagnosis ("no pigo HTTP endpoint in <dir>"), not the socket one ("no pigo
// host is running"). It fails fast without starting anything.
func TestRunAttachHTTPFlagSelectsHTTPTransport(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	dir := t.TempDir()
	var out, errOut bytes.Buffer
	// --http without a value means "read server.json"; --list keeps the run to
	// one control-plane call, which cannot even be attempted here.
	code := runAttach([]string{"--http", "--list", "--dir", dir}, &out, &errOut)
	if code != 1 {
		t.Fatalf("exit = %d, want 1 (no host to attach to, stderr %q)", code, errOut.String())
	}
	errText := errOut.String()
	if !strings.Contains(errText, "HTTP endpoint") {
		t.Fatalf("stderr = %q, want the HTTP diagnosis (the flag must select the HTTP transport)", errText)
	}
	if !strings.Contains(errText, dir) {
		t.Fatalf("stderr = %q, want it to name the state directory %q", errText, dir)
	}
	for _, secret := range []string{"admin", "bearer"} {
		if strings.Contains(strings.ToLower(errText), secret) {
			t.Fatalf("stderr = %q, want no credential detail", errText)
		}
	}
}

// TestRunAttachHTTPFlagTakesExplicitURL pins the other spelling: `--http
// http://host:port` uses that endpoint instead of the state file. A token file
// is supplied so the run reaches the dial, and the failure names the endpoint
// the flag selected.
func TestRunAttachHTTPFlagTakesExplicitURL(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	dir := t.TempDir()
	tokenFile := dir + "/token"
	if err := os.WriteFile(tokenFile, []byte("not-a-real-token\n"), 0o600); err != nil {
		t.Fatalf("write token file: %v", err)
	}
	var out, errOut bytes.Buffer
	// A port nobody listens on: the dial fails fast and locally.
	code := runAttach([]string{"--http", "http://127.0.0.1:1", "--token-file", tokenFile, "--list", "--dir", dir}, &out, &errOut)
	if code != 1 {
		t.Fatalf("exit = %d, want 1 (stderr %q)", code, errOut.String())
	}
	errText := errOut.String()
	if !strings.Contains(errText, "127.0.0.1:1") {
		t.Fatalf("stderr = %q, want it to name the endpoint the flag selected", errText)
	}
	if strings.Contains(errText, "not-a-real-token") {
		t.Fatalf("stderr = %q, want no token value in an error", errText)
	}
}
