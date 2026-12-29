// This file implements the owner-liveness test matrix: the owner.lock /
// owner.meta files, heartbeat refresh and disable, refusal to share a live
// owner's directory, and non-blocking reclamation of dead owners' directories.
package logging

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/processlock"
)

func TestOwnerFilesAndLiveness(t *testing.T) {
	dir := t.TempDir()
	if err := ConfigureForTest(t, Options{Dir: dir, ReqSeq: 3}); err != nil {
		t.Fatalf("ConfigureForTest: %v", err)
	}
	pdir := ProcessDir()
	if base := filepath.Base(pdir); !strings.HasSuffix(base, "-r3") {
		t.Fatalf("process dir name %q does not carry r3", base)
	}
	lockPath := filepath.Join(pdir, processlock.LockFileName)
	metaPath := filepath.Join(pdir, processlock.MetaFileName)

	alive, err := processlock.Alive(lockPath)
	if err != nil {
		t.Fatalf("Alive: %v", err)
	}
	if !alive {
		t.Fatal("owner lock is not held while configured")
	}

	meta, err := processlock.ReadMeta(metaPath)
	if err != nil {
		t.Fatalf("ReadMeta: %v", err)
	}
	if meta.Version != processlock.MetaVersion {
		t.Fatalf("meta version = %d, want %d", meta.Version, processlock.MetaVersion)
	}
	if meta.PID != os.Getpid() {
		t.Fatalf("meta pid = %d, want %d", meta.PID, os.Getpid())
	}
	if len(meta.Instance) != 32 {
		t.Fatalf("meta instance = %q, want 32 hex chars", meta.Instance)
	}
	if meta.Start.IsZero() || meta.Heartbeat.IsZero() {
		t.Fatalf("meta timestamps not set: %+v", meta)
	}
	if meta.Heartbeat.Before(meta.Start) {
		t.Fatalf("heartbeat %v precedes start %v", meta.Heartbeat, meta.Start)
	}

	if err := Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	alive, err = processlock.Alive(lockPath)
	if err != nil {
		t.Fatalf("Alive after Close: %v", err)
	}
	if alive {
		t.Fatal("owner lock still held after Close")
	}
	// The directory and its files survive Close; only the lock is released.
	for _, name := range []string{processlock.LockFileName, processlock.MetaFileName} {
		if _, err := os.Stat(filepath.Join(pdir, name)); err != nil {
			t.Fatalf("%s removed by Close: %v", name, err)
		}
	}
}

func TestOwnerRefusesLiveDirectory(t *testing.T) {
	dir := t.TempDir()
	lock, ok, err := processlock.TryLock(filepath.Join(dir, processlock.LockFileName))
	if err != nil || !ok {
		t.Fatalf("TryLock: ok=%v err=%v", ok, err)
	}
	if _, err := startOwner(dir, time.Now(), 0); err == nil {
		t.Fatal("startOwner shared a directory whose owner is live")
	}
	if err := lock.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	// Once the previous owner is gone the directory can be adopted.
	o, err := startOwner(dir, time.Now(), 0)
	if err != nil {
		t.Fatalf("startOwner after release: %v", err)
	}
	if err := o.stop(); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if err := o.stop(); err != nil {
		t.Fatalf("second stop: %v", err)
	}
	var nilOwner *owner
	if err := nilOwner.stop(); err != nil {
		t.Fatalf("nil stop: %v", err)
	}
}

func TestHeartbeatRefreshesMeta(t *testing.T) {
	dir := t.TempDir()
	if err := ConfigureForTest(t, Options{Dir: dir, HeartbeatInterval: 5 * time.Millisecond}); err != nil {
		t.Fatalf("ConfigureForTest: %v", err)
	}
	metaPath := filepath.Join(ProcessDir(), processlock.MetaFileName)
	first, err := processlock.ReadMeta(metaPath)
	if err != nil {
		t.Fatalf("ReadMeta: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	var last processlock.OwnerMeta
	for {
		last, err = processlock.ReadMeta(metaPath)
		if err == nil && last.Heartbeat.After(first.Heartbeat) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("heartbeat never advanced: first=%v last=%v err=%v", first.Heartbeat, last.Heartbeat, err)
		}
		time.Sleep(2 * time.Millisecond)
	}
	if last.PID != first.PID || last.Instance != first.Instance || !last.Start.Equal(first.Start) {
		t.Fatalf("heartbeat rewrote identity: first=%+v last=%+v", first, last)
	}
	if err := Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestHeartbeatDisabled(t *testing.T) {
	dir := t.TempDir()
	if err := ConfigureForTest(t, Options{Dir: dir, HeartbeatInterval: -1}); err != nil {
		t.Fatalf("ConfigureForTest: %v", err)
	}
	pdir := ProcessDir()
	metaPath := filepath.Join(pdir, processlock.MetaFileName)
	first, err := processlock.ReadMeta(metaPath)
	if err != nil {
		t.Fatalf("ReadMeta: %v", err)
	}
	time.Sleep(40 * time.Millisecond)
	second, err := processlock.ReadMeta(metaPath)
	if err != nil {
		t.Fatalf("ReadMeta: %v", err)
	}
	if !first.Heartbeat.Equal(second.Heartbeat) {
		t.Fatalf("heartbeat advanced while disabled: %v -> %v", first.Heartbeat, second.Heartbeat)
	}
	// The lock still proves liveness without a heartbeat.
	alive, err := processlock.Alive(filepath.Join(pdir, processlock.LockFileName))
	if err != nil || !alive {
		t.Fatalf("owner not alive with heartbeat disabled: alive=%v err=%v", alive, err)
	}
}

// seedProcessDir creates one candidate p-* directory. When lockHeld is false the
// lock file exists but nobody holds it; when withLock is false there is no lock
// file at all (a crash between mkdir and lock creation).
func seedProcessDir(t *testing.T, root, name string, withLock, lockHeld bool, heartbeat time.Time) string {
	t.Helper()
	dir := filepath.Join(root, name)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatalf("Mkdir %s: %v", dir, err)
	}
	if withLock {
		path := filepath.Join(dir, processlock.LockFileName)
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatalf("seed lock: %v", err)
		}
		if lockHeld {
			lock, ok, err := processlock.TryLock(path)
			if err != nil || !ok {
				t.Fatalf("hold seeded lock: ok=%v err=%v", ok, err)
			}
			t.Cleanup(func() { _ = lock.Release() })
		}
	}
	if !heartbeat.IsZero() {
		meta := processlock.OwnerMeta{
			Version:   processlock.MetaVersion,
			PID:       999999,
			Instance:  "seeded",
			Start:     heartbeat,
			Heartbeat: heartbeat,
		}
		if err := processlock.WriteMeta(filepath.Join(dir, processlock.MetaFileName), meta); err != nil {
			t.Fatalf("seed meta: %v", err)
		}
	}
	return dir
}

func TestCleanupDeadReclaimsOnlyDeadOwners(t *testing.T) {
	root := t.TempDir()
	now := time.Now().UTC()

	live := seedProcessDir(t, root, "p-1-100-r0", true, true, now)
	deadOld := seedProcessDir(t, root, "p-2-200-r0", true, false, now.Add(-2*time.Hour))
	lockless := seedProcessDir(t, root, "p-3-300-r0", false, false, time.Time{})
	deadFresh := seedProcessDir(t, root, "p-4-400-r0", true, false, now)
	noMeta := seedProcessDir(t, root, "p-5-500-r0", true, false, time.Time{})
	// Things that must never be touched.
	other := filepath.Join(root, "notes")
	if err := os.Mkdir(other, 0o700); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	strayFile := filepath.Join(root, "p-stray")
	if err := os.WriteFile(strayFile, []byte("x"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	link := filepath.Join(root, "p-link")
	if err := os.Symlink(live, link); err != nil {
		t.Logf("symlink unavailable, skipping link case: %v", err)
		link = ""
	}

	// minAge one hour: the old dead owner, the lockless directory and the
	// meta-less directory go; the live owner and the fresh dead one stay.
	removed, err := CleanupDead(root, time.Hour)
	if err != nil {
		t.Fatalf("CleanupDead: %v", err)
	}
	if removed != 3 {
		t.Fatalf("removed %d directories, want 3", removed)
	}
	for _, kept := range []string{live, deadFresh} {
		if _, err := os.Stat(kept); err != nil {
			t.Fatalf("%s was removed: %v", kept, err)
		}
	}
	for _, gone := range []string{deadOld, lockless, noMeta} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Fatalf("%s survived reclamation: %v", gone, err)
		}
	}
	for _, untouched := range []string{other, strayFile} {
		if _, err := os.Stat(untouched); err != nil {
			t.Fatalf("%s was removed: %v", untouched, err)
		}
	}
	if link != "" {
		if _, err := os.Lstat(link); err != nil {
			t.Fatalf("symlink candidate was removed: %v", err)
		}
	}

	// minAge 0 reclaims the fresh dead owner but still leaves the live one.
	removed, err = CleanupDead(root, 0)
	if err != nil {
		t.Fatalf("CleanupDead(minAge=0): %v", err)
	}
	if removed != 1 {
		t.Fatalf("removed %d directories, want 1 (the fresh dead owner)", removed)
	}
	if _, err := os.Stat(deadFresh); !os.IsNotExist(err) {
		t.Fatalf("fresh dead directory survived: %v", err)
	}
	if _, err := os.Stat(live); err != nil {
		t.Fatalf("live owner directory was removed: %v", err)
	}
}

func TestCleanupDeadSparesOwnProcessDir(t *testing.T) {
	root := t.TempDir()
	if err := ConfigureForTest(t, Options{Dir: root}); err != nil {
		t.Fatalf("ConfigureForTest: %v", err)
	}
	pdir := ProcessDir()
	Logger("cleanup").Info("own record")

	removed, err := CleanupDead(root, 0)
	if err != nil {
		t.Fatalf("CleanupDead: %v", err)
	}
	if removed != 0 {
		t.Fatalf("removed %d directories, want 0", removed)
	}
	if _, err := os.Stat(pdir); err != nil {
		t.Fatalf("own process dir was removed: %v", err)
	}

	// After Close the lock is released, so a later pass may reclaim it.
	if err := Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	removed, err = CleanupDead(root, 0)
	if err != nil {
		t.Fatalf("CleanupDead after Close: %v", err)
	}
	if removed != 1 {
		t.Fatalf("removed %d directories after Close, want 1", removed)
	}
	if _, err := os.Stat(pdir); !os.IsNotExist(err) {
		t.Fatalf("closed process dir survived reclamation: %v", err)
	}
}

func TestCleanupDeadEdgeCases(t *testing.T) {
	if _, err := CleanupDead("", 0); err == nil {
		t.Fatal("CleanupDead accepted an empty root")
	}
	removed, err := CleanupDead(filepath.Join(t.TempDir(), "absent"), 0)
	if err != nil || removed != 0 {
		t.Fatalf("CleanupDead on a missing root = (%d, %v), want (0, nil)", removed, err)
	}
	empty := t.TempDir()
	removed, err = CleanupDead(empty, 0)
	if err != nil || removed != 0 {
		t.Fatalf("CleanupDead on an empty root = (%d, %v), want (0, nil)", removed, err)
	}
}

func TestProcessDirPermissionsAfterOwnerSetup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits do not apply on Windows")
	}
	dir := t.TempDir()
	if err := ConfigureForTest(t, Options{Dir: dir, HeartbeatInterval: -1}); err != nil {
		t.Fatalf("ConfigureForTest: %v", err)
	}
	pdir := ProcessDir()
	info, err := os.Stat(pdir)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o700 {
		t.Fatalf("process dir mode = %o, want 700", perm)
	}
}
