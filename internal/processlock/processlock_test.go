// This file implements the processlock test matrix: non-blocking contention,
// reacquisition after release, liveness probing, symlink refusal, owner-only
// permissions and the owner.meta round trip.
package processlock

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestTryLockContentionAndRelease(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, LockFileName)

	first, ok, err := TryLock(path)
	if err != nil {
		t.Fatalf("TryLock: %v", err)
	}
	if !ok || first == nil {
		t.Fatal("first TryLock did not acquire the lock")
	}
	if !first.Held() {
		t.Fatal("Held reported false right after acquisition")
	}
	if first.Path() != path {
		t.Fatalf("Path = %q, want %q", first.Path(), path)
	}

	// A second, independent probe of the same path must report contention and
	// must not block.
	start := time.Now()
	second, ok, err := TryLock(path)
	if err != nil {
		t.Fatalf("second TryLock: %v", err)
	}
	if ok || second != nil {
		_ = second.Release()
		t.Fatal("second TryLock acquired a held lock")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("contending TryLock blocked for %v", elapsed)
	}

	// Alive must see the live owner.
	alive, err := Alive(path)
	if err != nil {
		t.Fatalf("Alive: %v", err)
	}
	if !alive {
		t.Fatal("Alive reported false while the lock was held")
	}

	if err := first.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if first.Held() {
		t.Fatal("Held reported true after Release")
	}
	// Release is idempotent and nil-safe.
	if err := first.Release(); err != nil {
		t.Fatalf("second Release: %v", err)
	}
	var nilLock *Lock
	if err := nilLock.Release(); err != nil {
		t.Fatalf("nil Release: %v", err)
	}
	if nilLock.Held() {
		t.Fatal("nil Lock reported held")
	}

	alive, err = Alive(path)
	if err != nil {
		t.Fatalf("Alive after release: %v", err)
	}
	if alive {
		t.Fatal("Alive reported true after Release")
	}

	// The released path can be locked again; the leftover file carries no lock.
	third, ok, err := TryLock(path)
	if err != nil {
		t.Fatalf("third TryLock: %v", err)
	}
	if !ok {
		t.Fatal("lock was not reacquirable after Release")
	}
	if err := third.Release(); err != nil {
		t.Fatalf("third Release: %v", err)
	}
}

func TestAliveWithoutLockFile(t *testing.T) {
	dir := t.TempDir()
	alive, err := Alive(filepath.Join(dir, LockFileName))
	if err != nil {
		t.Fatalf("Alive: %v", err)
	}
	if alive {
		t.Fatal("Alive reported true for a missing lock file")
	}
	if _, err := os.Lstat(filepath.Join(dir, LockFileName)); !os.IsNotExist(err) {
		t.Fatalf("Alive created the lock file: %v", err)
	}
}

func TestTryLockErrors(t *testing.T) {
	if _, _, err := TryLock(""); err == nil {
		t.Fatal("TryLock accepted an empty path")
	}
	if _, err := Alive(""); err == nil {
		t.Fatal("Alive accepted an empty path")
	}
	dir := t.TempDir()
	if _, _, err := TryLock(filepath.Join(dir, "missing-subdir", LockFileName)); err == nil {
		t.Fatal("TryLock succeeded in a missing directory")
	}
}

func TestLockFilePermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits do not apply on Windows")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, LockFileName)
	lock, ok, err := TryLock(path)
	if err != nil || !ok {
		t.Fatalf("TryLock: ok=%v err=%v", ok, err)
	}
	defer lock.Release()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("lock file mode = %o, want 600", perm)
	}
}

func TestTryLockRefusesSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("x"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	link := filepath.Join(dir, LockFileName)
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, _, err := TryLock(link); !errors.Is(err, ErrSymlink) {
		t.Fatalf("TryLock on a symlink: err = %v, want ErrSymlink", err)
	}
	if _, err := Alive(link); !errors.Is(err, ErrSymlink) {
		t.Fatalf("Alive on a symlink: err = %v, want ErrSymlink", err)
	}
}

func TestTryLockRefusesDirectory(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, LockFileName)
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	// On Windows opening a directory for I/O fails before our mode check, so
	// accept either the platform error or ErrNotRegular.
	if _, _, err := TryLock(target); err == nil {
		t.Fatal("TryLock succeeded on a directory")
	}
}

func TestMetaRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, MetaFileName)
	start := time.Now().UTC().Truncate(time.Microsecond)
	want := OwnerMeta{
		Version:   MetaVersion,
		PID:       4242,
		Instance:  "inst-abc",
		Start:     start,
		Heartbeat: start.Add(time.Second),
	}
	if err := WriteMeta(path, want); err != nil {
		t.Fatalf("WriteMeta: %v", err)
	}
	got, err := ReadMeta(path)
	if err != nil {
		t.Fatalf("ReadMeta: %v", err)
	}
	if got.Version != want.Version || got.PID != want.PID || got.Instance != want.Instance ||
		!got.Start.Equal(want.Start) || !got.Heartbeat.Equal(want.Heartbeat) {
		t.Fatalf("meta mismatch:\n got: %+v\nwant: %+v", got, want)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("Stat: %v", err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("meta file mode = %o, want 600", perm)
		}
	}

	// Overwriting replaces the document atomically, leaving no temp files.
	want.Heartbeat = start.Add(2 * time.Second)
	if err := WriteMeta(path, want); err != nil {
		t.Fatalf("WriteMeta overwrite: %v", err)
	}
	got, err = ReadMeta(path)
	if err != nil {
		t.Fatalf("ReadMeta after overwrite: %v", err)
	}
	if !got.Heartbeat.Equal(want.Heartbeat) {
		t.Fatalf("heartbeat = %v, want %v", got.Heartbeat, want.Heartbeat)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != MetaFileName {
		t.Fatalf("leftover staging files: %v", entries)
	}
}

func TestMetaErrors(t *testing.T) {
	dir := t.TempDir()
	if _, err := ReadMeta(filepath.Join(dir, "absent")); !os.IsNotExist(err) {
		t.Fatalf("ReadMeta missing: err = %v, want ErrNotExist", err)
	}
	if err := WriteMeta(filepath.Join(dir, "absent", "x"), OwnerMeta{PID: 1}); err == nil {
		t.Fatal("WriteMeta succeeded in a missing directory")
	}
	corrupt := filepath.Join(dir, "corrupt")
	if err := os.WriteFile(corrupt, []byte("{not json"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if _, err := ReadMeta(corrupt); err == nil {
		t.Fatal("ReadMeta parsed a corrupt file")
	}

	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("{}"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, err := ReadMeta(link); !errors.Is(err, ErrSymlink) {
		t.Fatalf("ReadMeta on a symlink: err = %v, want ErrSymlink", err)
	}
	if err := WriteMeta(link, OwnerMeta{PID: 1}); !errors.Is(err, ErrSymlink) {
		t.Fatalf("WriteMeta on a symlink: err = %v, want ErrSymlink", err)
	}
}
