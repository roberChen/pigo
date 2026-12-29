// This file implements process-directory ownership for internal/logging: the
// fixed p-<pid>-<startUnixNano>-r<reqSeq> directory name, the owner.lock /
// owner.meta pair that proves this process is alive, the heartbeat goroutine
// that keeps the metadata fresh, and the non-blocking reclamation of
// directories whose owner is gone.
//
// Liveness is the lock, never the heartbeat (spec §3.8): an owner holds an
// exclusive non-blocking lock on owner.lock for its whole lifetime, and a
// reclaimer only ever probes it with a non-blocking TryLock. A failed probe
// means a live owner and the directory is skipped untouched; a successful probe
// proves the previous owner is dead, which is the only thing that authorizes
// deleting the directory. The heartbeat exists so a reclaimer can also honour a
// minimum age, and so an operator can see when the owner was last seen.
package logging

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/roberChen/pigo/internal/diag"
	"github.com/roberChen/pigo/internal/processlock"
)

// processDirName renders the fixed per-process directory name
// p-<pid>-<startUnixNano>-r<reqSeq>. reqSeq is 0 for an ordinary process and
// increments per request in --subagent-rpc, which serves several runs from one
// child process (spec §3.8).
func processDirName(pid int, start time.Time, reqSeq int) string {
	return fmt.Sprintf("p-%d-%d-r%d", pid, start.UnixNano(), reqSeq)
}

// owner holds one process directory's lock, metadata and heartbeat.
type owner struct {
	dir      string
	metaPath string
	lock     *processlock.Lock

	mu       sync.Mutex
	meta     processlock.OwnerMeta
	stopCh   chan struct{}
	doneCh   chan struct{}
	stopped  bool
	reported bool
}

// startOwner takes the exclusive lock on dir/owner.lock, writes owner.meta and
// starts the heartbeat goroutine. It fails rather than share a directory: a
// held lock means another live process already owns this directory.
func startOwner(dir string, start time.Time, heartbeat time.Duration) (*owner, error) {
	lockPath := filepath.Join(dir, processlock.LockFileName)
	lock, ok, err := processlock.TryLock(lockPath)
	if err != nil {
		return nil, fmt.Errorf("logging: lock %s: %w", lockPath, err)
	}
	if !ok {
		return nil, fmt.Errorf("logging: owner lock %s is held by a live process", lockPath)
	}

	metaPath := filepath.Join(dir, processlock.MetaFileName)
	meta := processlock.OwnerMeta{
		Version:   processlock.MetaVersion,
		PID:       os.Getpid(),
		Instance:  newInstanceID(),
		Start:     start.UTC(),
		Heartbeat: start.UTC(),
	}
	if err := processlock.WriteMeta(metaPath, meta); err != nil {
		_ = lock.Release()
		return nil, fmt.Errorf("logging: write %s: %w", metaPath, err)
	}

	o := &owner{dir: dir, metaPath: metaPath, lock: lock, meta: meta}
	if heartbeat > 0 {
		o.stopCh = make(chan struct{})
		o.doneCh = make(chan struct{})
		go o.heartbeatLoop(heartbeat)
	}
	return o, nil
}

// heartbeatLoop refreshes owner.meta until stop closes stopCh.
func (o *owner) heartbeatLoop(interval time.Duration) {
	defer close(o.doneCh)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-o.stopCh:
			return
		case <-ticker.C:
			o.touch()
		}
	}
}

// touch advances the heartbeat in owner.meta. The write happens under o.mu so
// stop cannot return while a refresh is in flight.
func (o *owner) touch() {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.stopped {
		return
	}
	o.meta.Heartbeat = time.Now().UTC()
	if err := processlock.WriteMeta(o.metaPath, o.meta); err != nil && !o.reported {
		o.reported = true
		diag.Diagf("logging: heartbeat %s: %v", o.metaPath, err)
	}
}

// stop ends the heartbeat and releases the owner lock. The directory and its
// logs stay in place: releasing the lock is what marks the owner dead for a
// later reclamation pass. stop is idempotent and safe on a nil receiver.
func (o *owner) stop() error {
	if o == nil {
		return nil
	}
	o.mu.Lock()
	if o.stopped {
		o.mu.Unlock()
		return nil
	}
	o.stopped = true
	stopCh, doneCh := o.stopCh, o.doneCh
	if stopCh != nil {
		close(stopCh)
	}
	o.mu.Unlock()
	if doneCh != nil {
		<-doneCh
	}
	return o.lock.Release()
}

// newInstanceID returns a random 128-bit owner instance identifier.
func newInstanceID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// A weak instance id only affects diagnostics, never liveness (the lock
		// decides that), so fall back to the clock rather than failing to log.
		return fmt.Sprintf("clock-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

// CleanupDead reclaims process log directories under rootDir whose owner is
// gone. It is safe to call from any process at any time and never blocks:
//
//   - Only directories named p-* are considered, and symlinks are ignored.
//   - Each candidate's owner.lock is probed with a non-blocking TryLock. A held
//     lock means a live owner: the directory is skipped untouched, however old
//     its metadata is. A candidate whose owner.lock is missing has no owner.
//   - A provably dead directory is removed only when its metadata heartbeat is
//     at least minAge old. When the metadata is missing or unreadable there is
//     no heartbeat to age, so the dead owner's directory is removed regardless.
//     minAge <= 0 removes dead directories regardless of age.
//
// The returned count is the number of directories removed. The error joins any
// directory that could not be removed; skipped directories are not errors. The
// calling process's own directory is protected by its own lock.
func CleanupDead(rootDir string, minAge time.Duration) (int, error) {
	return cleanupDead(rootDir, minAge, false)
}

// cleanupDead is CleanupDead with an optional startup grace. When startup is
// true, directories freshly created by another starting process are left alone
// until their owner lock/meta can be observed, closing the mkdir→lock race.
func cleanupDead(rootDir string, minAge time.Duration, startup bool) (int, error) {
	if rootDir == "" {
		return 0, errors.New("logging: empty log root")
	}
	if info, lerr := os.Lstat(rootDir); lerr == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return 0, errors.New("logging: log root is not a real directory")
		}
	} else if !os.IsNotExist(lerr) {
		return 0, lerr
	}
	entries, err := os.ReadDir(rootDir)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	removed := 0
	var errs []error
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), "p-") {
			continue
		}
		ok, rerr := reclaimProcessDir(filepath.Join(rootDir, e.Name()), minAge, startup)
		if rerr != nil {
			errs = append(errs, rerr)
			continue
		}
		if ok {
			removed++
		}
	}
	return removed, errors.Join(errs...)
}

// reclaimProcessDir removes one candidate process directory when its owner is
// provably dead and old enough. It reports whether the directory was removed.
func reclaimProcessDir(dir string, minAge time.Duration, startup bool) (bool, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return false, nil
	}
	if startup && time.Since(info.ModTime()) < time.Minute {
		// A peer process may have just mkdir'd this directory and not yet taken
		// its owner lock; never sweep it during the startup pass.
		return false, nil
	}

	lockPath := filepath.Join(dir, processlock.LockFileName)
	var lock *processlock.Lock
	if _, lerr := os.Lstat(lockPath); lerr != nil {
		if !os.IsNotExist(lerr) {
			return false, lerr
		}
		// No lock file means no live owner can exist; the directory is a dead
		// candidate (a crash between mkdir and lock creation looks like this).
	} else {
		l, ok, terr := processlock.TryLock(lockPath)
		if terr != nil {
			return false, terr
		}
		if !ok {
			return false, nil // a live owner: never touch it
		}
		lock = l
	}
	release := func() {
		if lock != nil {
			_ = lock.Release()
			lock = nil
		}
	}

	if minAge > 0 {
		if meta, merr := processlock.ReadMeta(filepath.Join(dir, processlock.MetaFileName)); merr == nil {
			last := meta.Heartbeat
			if last.IsZero() {
				last = meta.Start
			}
			if !last.IsZero() && time.Since(last) < minAge {
				release()
				return false, nil
			}
		}
	}

	// Remove while holding the lock so a concurrent reclaimer sees contention
	// and skips. Windows cannot delete a directory whose lock file is open, so
	// a failed first pass is retried after releasing.
	err = os.RemoveAll(dir)
	release()
	if err != nil {
		err = os.RemoveAll(dir)
	}
	if err != nil {
		return false, fmt.Errorf("logging: reclaim %s: %w", dir, err)
	}
	return true, nil
}
