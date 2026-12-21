// This file defines the host's transport endpoint and the platform-neutral
// operations on it. The concrete transport is a unix domain socket on POSIX
// (endpoint_posix.go) and a named pipe on Windows (endpoint_windows.go), but
// everything else — server, client, CLI — deals in an opaque endpoint *string*
// and calls Listen/Dial here, so the two platforms cannot drift apart and a UI
// never has to know which one it is running on.
//
// The string stays human-readable on both: an absolute path ending in
// server.sock on POSIX, and \\.\pipe\pigo-<hash> on Windows. It is what the
// state file records and what `pigo serve status` prints.
package hostpath

import (
	"errors"
	"os"
	"path/filepath"
	"time"
)

// ErrEndpointOwner reports that the endpoint belongs to a different user. On
// Windows a named pipe lives in the global namespace, so another local user can
// create the name before the real host; a client must not send its token there.
var ErrEndpointOwner = errors.New("host: endpoint is owned by another user")

// Probe reports whether a live host is listening on endpoint. A failed dial
// means nobody is there: on POSIX a crashed host can leave the socket file
// behind, and on Windows the pipe simply does not exist once its listener closes.
func Probe(endpoint string, timeout time.Duration) bool {
	if endpoint == "" {
		return false
	}
	conn, err := Dial(endpoint, timeout)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// Footprint lists every artifact a host leaves behind in dir, sorted so callers
// that print or poll them get a stable order. On POSIX that includes the socket
// file; on Windows the pipe is not a file, so the endpoint does not appear. The
// single-instance lock file and the daemon readiness file are listed on both:
// the next start treats a leftover lock file as harmless, and a clean shutdown
// still removes either. The two HTTP token files are part of the footprint even
// when HTTP is disabled: an older host may have left one behind, and removing a
// file that does not exist is not an error (§5.2, §5.4).
func Footprint(dir string) []string {
	return append(socketArtifact(dir), StatePath(dir), TokenPath(dir),
		HTTPTokenPath(dir), ObserverTokenPath(dir), LockPath(dir), ReadyPath(dir))
}

// RemoveAll removes the host's endpoint, state and token files (the two HTTP
// token files included). Missing entries are
// not an error: shutdown after a crash still tidies what is left. An empty dir
// is ignored rather than resolved against the working directory, which would
// delete files the host never owned.
func RemoveAll(dir string) { RemoveAllExcept(dir) }

// RemoveAllExcept is RemoveAll while leaving the files named in keep
// untouched. The hostserver passes the configured --http-token-file and
// --http-observer-token-file paths: a token file supplied by the operator stays
// theirs even when it happens to live at the default <dir>/http.token path
// (§5.2, §5.4). Missing entries and an empty dir are ignored like RemoveAll.
func RemoveAllExcept(dir string, keep ...string) {
	if dir == "" {
		return
	}
	skip := make(map[string]bool, len(keep))
	for _, path := range keep {
		if path == "" {
			continue
		}
		skip[filepath.Clean(path)] = true
		if abs, err := filepath.Abs(path); err == nil {
			skip[abs] = true
		}
	}
	for _, path := range Footprint(dir) {
		if skip[filepath.Clean(path)] {
			continue
		}
		if abs, err := filepath.Abs(path); err == nil && skip[abs] {
			continue
		}
		if err := removeFile(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			// Best effort: a leftover file must not turn a clean shutdown into a
			// failure (the next start replaces it).
			continue
		}
	}
}
