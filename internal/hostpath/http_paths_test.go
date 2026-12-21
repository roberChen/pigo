// This file pins the HTTP half of the host's on-disk footprint
// (spec-host-standard-interface §5.2, §5.4, §5.5): the two token file names, the
// `http` block of the state file and its backward compatibility.
package hostpath

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestHTTPTokenPaths pins the two HTTP token file names. They are a public
// contract: `pigo serve --http` writes them and `pigo attach --http` reads them,
// and scripts read the token straight out of the 0600 file (§5.2).
func TestHTTPTokenPaths(t *testing.T) {
	dir := t.TempDir()
	if got, want := HTTPTokenPath(dir), filepath.Join(dir, "http.token"); got != want {
		t.Fatalf("HTTPTokenPath(%q) = %q, want %q", dir, got, want)
	}
	if got, want := ObserverTokenPath(dir), filepath.Join(dir, "http.observer.token"); got != want {
		t.Fatalf("ObserverTokenPath(%q) = %q, want %q", dir, got, want)
	}
}

// TestRemoveAllRemovesHTTPTokenFiles pins that cleanup owns both HTTP token
// files: a host that stops must not leave a usable bearer token on disk, and an
// unrelated file in the state directory must survive (§5.4).
func TestRemoveAllRemovesHTTPTokenFiles(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PIGO_HOME", dir)
	for _, path := range []string{HTTPTokenPath(dir), ObserverTokenPath(dir)} {
		if err := WriteFileAtomic(path, []byte("secret\n"), 0o600); err != nil {
			t.Fatalf("seed %s: %v", path, err)
		}
	}
	keep := filepath.Join(dir, "config.json")
	if err := os.WriteFile(keep, []byte("{}"), 0o600); err != nil {
		t.Fatalf("seed unrelated file: %v", err)
	}

	RemoveAll(dir)

	for _, path := range []string{HTTPTokenPath(dir), ObserverTokenPath(dir)} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s still exists after RemoveAll (stat err = %v)", path, err)
		}
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("RemoveAll removed an unrelated file: %v", err)
	}
}

// TestStateHTTPBlockRoundTrip pins the http block of server.json (§5.2): the
// effective listener is published as {addr, scheme, tls}.
func TestStateHTTPBlockRoundTrip(t *testing.T) {
	dir := t.TempDir()
	started := time.Unix(1700000000, 0).UTC()
	want := State{
		PID:       123,
		Version:   3,
		StartedAt: started,
		Socket:    "/tmp/server.sock",
		HTTP:      &HTTPInfo{Addr: "127.0.0.1:54321", Scheme: "http", TLS: false},
	}
	if err := WriteState(dir, want); err != nil {
		t.Fatalf("WriteState: %v", err)
	}
	data, err := os.ReadFile(StatePath(dir))
	if err != nil {
		t.Fatalf("read state: %v", err)
	}
	for _, want := range []string{`"http"`, `"addr": "127.0.0.1:54321"`, `"scheme": "http"`, `"tls": false`} {
		if !strings.Contains(string(data), want) {
			t.Fatalf("state file %s does not contain %s", data, want)
		}
	}
	got, err := ReadState(dir)
	if err != nil {
		t.Fatalf("ReadState: %v", err)
	}
	if got.HTTP == nil || *got.HTTP != *want.HTTP {
		t.Fatalf("HTTP = %+v, want %+v", got.HTTP, want.HTTP)
	}
}

// TestStateWithoutHTTPBlockStillParses pins §5.5: a server.json written by a
// host without HTTP (or by an older pigo) has no http field and must keep
// parsing, with no listener reported.
func TestStateWithoutHTTPBlockStillParses(t *testing.T) {
	dir := t.TempDir()
	legacy := `{"pid":7,"version":1,"startedAt":"2024-01-02T03:04:05Z","socket":"/tmp/server.sock"}`
	if err := os.WriteFile(StatePath(dir), []byte(legacy), 0o600); err != nil {
		t.Fatalf("seed state: %v", err)
	}
	st, err := ReadState(dir)
	if err != nil {
		t.Fatalf("ReadState: %v", err)
	}
	if st.PID != 7 || st.Socket != "/tmp/server.sock" {
		t.Fatalf("state = %+v, want pid 7 and the socket path", st)
	}
	if st.HTTP != nil {
		t.Fatalf("HTTP = %+v, want nil for a state file without an http block", st.HTTP)
	}

	// A host without HTTP writes no http block at all.
	dir2 := t.TempDir()
	if err := WriteState(dir2, State{PID: 1, Version: 3, Socket: "/s"}); err != nil {
		t.Fatalf("WriteState: %v", err)
	}
	data, err := os.ReadFile(StatePath(dir2))
	if err != nil {
		t.Fatalf("read state: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("decode state: %v", err)
	}
	if _, ok := decoded["http"]; ok {
		t.Fatalf("state file %s carries an http block, want it omitted", data)
	}
}
