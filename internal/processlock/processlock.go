// Package processlock implements pigo's non-blocking advisory file locks and
// the owner metadata that sit next to them. They answer one question without
// ever blocking or trusting a TTL: is the process that owns this directory
// still alive?
//
// The protocol (tasks/spec-subagent-dispatch-reliability.md §3.8) is:
//
//   - An owner creates its directory, then takes an exclusive non-blocking lock
//     on owner.lock (Unix flock(LOCK_EX|LOCK_NB), Windows LockFileEx with
//     LOCKFILE_FAIL_IMMEDIATELY) and holds it for its whole lifetime.
//   - It writes owner.meta (pid, instance, start, heartbeat) beside the lock and
//     refreshes the heartbeat while it runs.
//   - Any other process probes the candidate with a single non-blocking
//     TryLock: success means the previous owner is gone (the kernel releases the
//     lock on process death, even a crash), failure means a live owner owns the
//     directory and it must be left alone. There is no waiting, no timeout and
//     no lease to steal.
//
// The lock file's existence means nothing; only the OS lock does. A leftover
// lock file never blocks a new owner, and a directory whose meta file has no
// lock is a dead owner waiting to be reclaimed.
//
// This package is shared by the runtime log directories (internal/logging) and
// the durable sub-agent outcome store's owner liveness (spec §3.4.1). It
// deliberately does not reuse internal/session's blocking private lock.
package processlock

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	// LockFileName is the conventional owner lock file name inside an owned
	// directory.
	LockFileName = "owner.lock"
	// MetaFileName is the conventional owner metadata file name.
	MetaFileName = "owner.meta"
	// MetaVersion is the schema version written into OwnerMeta.
	MetaVersion = 1
	// lockFilePerm is the owner-only permission of the lock and meta files.
	lockFilePerm = 0o600
)

// ErrSymlink reports that a lock or meta path resolved to a symbolic link or a
// reparse point. Owner files are never followed.
var ErrSymlink = errors.New("processlock: refusing to follow a symbolic link")

// ErrNotRegular reports that a lock or meta path is not a regular file.
var ErrNotRegular = errors.New("processlock: path is not a regular file")

// Lock is a held non-blocking lock. Release is idempotent and safe on a nil
// receiver.
type Lock struct {
	path string
	f    *os.File

	mu       sync.Mutex
	released bool
}

// TryLock attempts to take an exclusive, non-blocking advisory lock on path,
// creating the file with 0600 when it is missing. Symbolic links are refused.
//
// It returns (lock, true, nil) when the lock was acquired, (nil, false, nil)
// when another live owner currently holds it, and (nil, false, err) for a real
// failure (bad path, symlink, permissions, I/O). It never blocks and never
// waits.
//
// The lock belongs to the returned Lock's open file description and is released
// by Release or by the kernel when the process exits. Callers must keep the
// Lock alive for as long as they want to be considered a live owner.
func TryLock(path string) (*Lock, bool, error) {
	if path == "" {
		return nil, false, errors.New("processlock: empty lock path")
	}
	f, err := openLockFile(path)
	if err != nil {
		return nil, false, err
	}
	// Restrict a pre-existing file too: an older writer or a permissive umask
	// may have created it wider.
	_ = f.Chmod(lockFilePerm)
	locked, err := lockFile(f)
	if err != nil {
		_ = f.Close()
		return nil, false, err
	}
	if !locked {
		_ = f.Close()
		return nil, false, nil
	}
	return &Lock{path: path, f: f}, true, nil
}

// Path returns the locked file path.
func (l *Lock) Path() string {
	if l == nil {
		return ""
	}
	return l.path
}

// Held reports whether the lock is still held.
func (l *Lock) Held() bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return !l.released
}

// Release drops the lock and closes its file. The lock file itself is left in
// place: removing it races with a new owner, and a leftover lock file carries
// no lock. Release is idempotent and safe on a nil receiver.
func (l *Lock) Release() error {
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

// Alive reports whether some live process currently holds the lock at path.
//
// It never creates the file: a missing lock means no owner can be alive, so it
// returns (false, nil). The probe itself is a non-blocking TryLock, so it never
// waits for a busy owner. The answer is a snapshot: a live owner may exit right
// after the probe, and a dead one's directory may be reclaimed right after it.
func Alive(path string) (bool, error) {
	if path == "" {
		return false, errors.New("processlock: empty lock path")
	}
	if _, err := os.Lstat(path); err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	lock, ok, err := TryLock(path)
	if err != nil {
		return false, err
	}
	if !ok {
		return true, nil
	}
	// We got the lock, which proves nobody else held it: no live owner.
	if rerr := lock.Release(); rerr != nil {
		return false, rerr
	}
	return false, nil
}

// OwnerMeta is the JSON document written to owner.meta beside an owner's lock.
// It is informational: liveness is the lock, never the heartbeat. The heartbeat
// only lets a reclaimer distinguish a dead owner's fresh directory from one that
// has been dead long enough to delete, and tells an operator when the owner was
// last seen.
type OwnerMeta struct {
	Version   int       `json:"version"`
	PID       int       `json:"pid"`
	Instance  string    `json:"instance"`
	Start     time.Time `json:"start"`
	Heartbeat time.Time `json:"heartbeat"`
}

// WriteMeta atomically writes m to path with 0600, refusing symbolic links. The
// write goes through a temp file in the same directory, is fsynced, and is
// renamed over the destination so a reader never sees a half-written document.
func WriteMeta(path string, m OwnerMeta) error {
	if path == "" {
		return errors.New("processlock: empty meta path")
	}
	if m.Version == 0 {
		m.Version = MetaVersion
	}
	data, err := json.Marshal(m)
	if err != nil {
		return fmt.Errorf("processlock: encode meta: %w", err)
	}
	data = append(data, '\n')
	dir := filepath.Dir(path)
	// Refuse a symlinked destination outright: the rename below would replace
	// the link itself, but a pre-existing link means the directory is not the
	// one we think it is.
	if info, lerr := os.Lstat(path); lerr == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("processlock: %s: %w", path, ErrSymlink)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("processlock: %s: %w", path, ErrNotRegular)
		}
	} else if !os.IsNotExist(lerr) {
		return lerr
	}
	tmp, err := os.CreateTemp(dir, ".owner-meta-*.tmp")
	if err != nil {
		return fmt.Errorf("processlock: stage meta: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(lockFilePerm); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

// ReadMeta loads owner.meta from path. A missing file returns os.ErrNotExist so
// callers can treat "meta without lock" and "no meta" as a dead owner.
func ReadMeta(path string) (OwnerMeta, error) {
	if path == "" {
		return OwnerMeta{}, errors.New("processlock: empty meta path")
	}
	info, err := os.Lstat(path)
	if err != nil {
		return OwnerMeta{}, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return OwnerMeta{}, fmt.Errorf("processlock: %s: %w", path, ErrSymlink)
	}
	if !info.Mode().IsRegular() {
		return OwnerMeta{}, fmt.Errorf("processlock: %s: %w", path, ErrNotRegular)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return OwnerMeta{}, err
	}
	var m OwnerMeta
	if err := json.Unmarshal(data, &m); err != nil {
		return OwnerMeta{}, fmt.Errorf("processlock: parse %s: %w", path, err)
	}
	return m, nil
}

// openLockFile opens (or creates) a lock file without following symbolic links
// and verifies it is a regular file.
func openLockFile(path string) (*os.File, error) {
	f, err := openNoFollow(path, os.O_CREATE|os.O_RDWR)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, fmt.Errorf("processlock: %s: %w", path, ErrNotRegular)
	}
	return f, nil
}
