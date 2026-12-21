// This file implements the host's single-instance lock (spec-host-standard-
// interface §5.1, TC-SOCK-010): an OS advisory lock on a file inside the state
// directory that a host holds for its whole lifetime.
//
// The liveness probe alone cannot serialize two starts: two processes can both
// dial, both see nobody listening and both unlink/bind the endpoint, and a dying
// host's cleanup can remove the files of the host that just took over. An OS
// advisory lock is released by the kernel when the holder exits (even on a
// crash) and is tied to the open file description, so it is the one primitive
// that makes "only one host per state directory" true without a race.
//
// A leftover lock file is harmless: the lock is the OS lock, not the file's
// existence, so a crashed host never blocks the next start.
package hostpath

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// ErrLocked reports that another live host already holds the state directory's
// single-instance lock.
var ErrLocked = errors.New("host: another pigo host owns the state directory")

// LockPath returns the single-instance lock file path for dir.
func LockPath(dir string) string { return filepath.Join(dir, "server.lock") }

// FileLock is a held single-instance lock. Release is idempotent and safe on a
// nil receiver.
type FileLock struct {
	mu       sync.Mutex
	f        *os.File
	released bool
}

// Lock acquires dir's single-instance lock without blocking. If another process
// holds it the call fails with ErrLocked and the caller must not touch the
// endpoint: the live host owns it.
//
// The lock file is created when missing (0600). A leftover file is not a lock:
// the OS lock lives on the open file description and disappears with the
// process, so a crashed host's lock file never blocks a new start.
func Lock(dir string) (*FileLock, error) {
	if dir == "" {
		return nil, errors.New("host: cannot lock an empty state directory")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("host: create state dir: %w", err)
	}
	path := LockPath(dir)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("host: open lock %s: %w", path, err)
	}
	// Restrict a pre-existing file too: an older pigo or a permissive umask may
	// have created it wider. The lock file carries no secrets, but keeping the
	// state directory owner-only is the transport's baseline (§5.1).
	_ = f.Chmod(0o600)
	if err := lockFile(f); err != nil {
		f.Close()
		return nil, err
	}
	return &FileLock{f: f}, nil
}

// Release drops the lock and closes the file. The lock file itself is left in
// place: removing it is cleanup's job (RemoveAll lists it in Footprint), and a
// leftover lock file never blocks the next start.
func (l *FileLock) Release() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.released {
		return nil
	}
	l.released = true
	err := unlockFile(l.f)
	if cerr := l.f.Close(); err == nil {
		err = cerr
	}
	return err
}

// Held reports whether the lock is still held.
func (l *FileLock) Held() bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return !l.released
}
