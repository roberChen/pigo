package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/diag"
	"github.com/roberChen/pigo/internal/hostpath"
)

var (
	errSpoolLocked = errors.New("runtime: transcript spool is locked")
	errSpoolQuota  = errors.New("runtime: transcript spool quota exceeded")
)

// spoolKey identifies immutable content, not merely a block. Rev is block-local.
type spoolKey struct {
	instance uint64
	seq      int
	rev      uint64
}

// spoolRef is shared by the instance and every snapshot referencing a record.
// Mutable fields are accessed only under SubAgentJobs.mu.
type spoolRef struct {
	off  int64
	size int
	key  spoolKey

	textLen, argsLen, resultLen, diffLen             int // JSON-escaped lengths
	rawTextLen, rawArgsLen, rawResultLen, rawDiffLen int
	refs                                             int
	instanceOwned                                    bool
	dead                                             bool
}

type escSpan struct {
	at    int
	extra int
}

type spoolRecord struct {
	Seq    int    `json:"seq"`
	Rev    uint64 `json:"rev"`
	Text   string `json:"text"`
	Args   string `json:"args"`
	Result string `json:"result"`
	Diff   string `json:"diff"`
}

// transcriptSpool is one instance file. Its accounting is protected by r.mu;
// compacting serializes rename/append without a lock held over filesystem I/O.
type transcriptSpool struct {
	instance uint64
	path     string
	writeMu  sync.Mutex // reserves offsets in the same order as O_APPEND writes

	gen         uint64
	compacting  bool
	compactDone chan struct{}
	liveBytes   int64
	deadBytes   int64
	fileSize    int64
	closed      bool
}

// spoolFileLock owns a sibling lock file, never a handle inside the spool dir.
type spoolFileLock struct {
	mu       sync.Mutex
	file     *os.File
	path     string
	released bool
}

func openSpoolLock(path string, create bool) (*spoolFileLock, os.FileInfo, error) {
	flags := os.O_RDWR
	if create {
		flags |= os.O_CREATE
	}
	f, err := os.OpenFile(path, flags, 0o600)
	if err != nil {
		return nil, nil, err
	}
	_ = f.Chmod(0o600)
	if err := lockSpoolFile(f); err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = unlockSpoolFile(f)
		_ = f.Close()
		return nil, nil, err
	}
	return &spoolFileLock{file: f, path: path}, info, nil
}

func (l *spoolFileLock) release() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.released {
		return nil
	}
	l.released = true
	err := unlockSpoolFile(l.file)
	if closeErr := l.file.Close(); err == nil {
		err = closeErr
	}
	return err
}

func (r *SubAgentJobs) nowLocked() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

func (r *SubAgentJobs) ensureTranscriptMapsLocked() {
	if r.pins == nil {
		r.pins = make(map[string]pinRecord)
	}
	if r.pinSeqSeen == nil {
		r.pinSeqSeen = make(map[string]pinSeen)
	}
	if r.releasedAt == nil {
		r.releasedAt = make(map[string]releasedMark)
	}
	if r.retired == nil {
		r.retired = make(map[string]*retiredChild)
	}
	if r.snapshots == nil {
		r.snapshots = make(map[string]*pinnedSnapshot)
	}
	if r.spools == nil {
		r.spools = make(map[uint64]*transcriptSpool)
	}
	if r.spoolIndex == nil {
		r.spoolIndex = make(map[spoolKey]*spoolRef)
	}
	if r.transcriptSlots == nil {
		r.transcriptSlots = make(chan struct{}, agentcore.SubAgentTranscriptSlots)
	}
}

func (r *SubAgentJobs) spoolLimitsLocked() (quota, reserve int64) {
	quota = r.spoolQuota
	if quota <= 0 {
		quota = agentcore.SubAgentTranscriptSpoolQuota
	}
	reserve = r.spoolReserve
	if reserve == 0 {
		reserve = agentcore.SubAgentTranscriptSpoolReserve
	}
	if reserve > quota {
		reserve = quota
	}
	return quota, reserve
}

func (r *SubAgentJobs) childCapLocked(n int) int {
	child := r.childBudget
	if child <= 0 {
		child = agentcore.SubAgentTranscriptChildBudget
	}
	aggregate := r.aggregateBudget
	if aggregate <= 0 {
		aggregate = agentcore.SubAgentTranscriptAggregateBudget
	}
	if n < 1 {
		n = 1
	}
	if cap := aggregate / n; cap < child {
		child = cap
	}
	return child
}

// ensureSpoolLocked creates and locks the sibling file before creating the
// directory. It is called without r.mu held despite the historical name.
func (r *SubAgentJobs) ensureSpoolLocked() error {
	r.mu.Lock()
	if r.spoolClosed {
		r.mu.Unlock()
		return errors.New("transcript spool closed")
	}
	if r.spoolDirLock != nil && r.spoolDir != "" {
		r.mu.Unlock()
		return nil
	}
	root := r.spoolRoot
	r.mu.Unlock()
	if root == "" {
		home := hostpath.DefaultDir()
		if home == "" {
			return errors.New("PIGO_HOME unavailable")
		}
		root = filepath.Join(home, "subagent-spool")
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return err
	}
	reapOrphanSpoolDirs(root, time.Now())

	// MkdirTemp picks the unique base. Remove that provisional directory before
	// taking the sibling lock, then recreate it only after lock acquisition.
	dir, err := os.MkdirTemp(root, "jobs-")
	if err != nil {
		return err
	}
	base := filepath.Base(dir)
	if err := os.Remove(dir); err != nil {
		return err
	}
	lockPath := filepath.Join(root, base+".lock")
	lock, _, err := openSpoolLock(lockPath, true)
	if err != nil {
		return err
	}
	owner := struct {
		PID       int       `json:"pid"`
		StartedAt time.Time `json:"startedAt"`
	}{os.Getpid(), time.Now()}
	if raw, err := json.Marshal(owner); err == nil {
		if _, err = lock.file.WriteAt(raw, 0); err != nil {
			_ = lock.release()
			_ = os.Remove(lockPath)
			return err
		}
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		_ = lock.release()
		_ = os.Remove(lockPath)
		return err
	}
	r.mu.Lock()
	if r.spoolClosed {
		r.mu.Unlock()
		_ = os.RemoveAll(dir)
		_ = lock.release()
		_ = os.Remove(lockPath)
		return errors.New("transcript spool closed")
	}
	if r.spoolDirLock != nil {
		r.mu.Unlock()
		_ = os.RemoveAll(dir)
		_ = lock.release()
		_ = os.Remove(lockPath)
		return nil
	}
	r.spoolRoot, r.spoolDir, r.spoolDirLock = root, dir, lock
	r.mu.Unlock()
	return nil
}

func (r *SubAgentJobs) getSpool(instance uint64) (*transcriptSpool, error) {
	if err := r.ensureSpoolLocked(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if spool := r.spools[instance]; spool != nil && !spool.closed {
		return spool, nil
	}
	if r.spoolDir == "" {
		return nil, errors.New("transcript spool unavailable")
	}
	spool := &transcriptSpool{instance: instance, path: filepath.Join(r.spoolDir, strconv.FormatUint(instance, 10)+".jsonl")}
	r.spools[instance] = spool
	return spool, nil
}

// appendBody performs quota accounting under r.mu and file I/O outside it.
// priority=false is ordinary live overflow and cannot consume the reserve.
func (r *SubAgentJobs) appendBody(instance uint64, full agentcore.SubAgentTranscriptBlock, priority bool) (*spoolRef, error) {
	return r.appendBodyContext(context.Background(), instance, full, priority, false)
}

func (r *SubAgentJobs) appendBodyContext(ctx context.Context, instance uint64, full agentcore.SubAgentTranscriptBlock, priority, snapshotFreeze bool) (*spoolRef, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	spool, err := r.getSpool(instance)
	if err != nil {
		return nil, err
	}
	key := spoolKey{instance: instance, seq: full.Seq, rev: full.Rev}
	record := spoolRecord{Seq: full.Seq, Rev: full.Rev, Text: full.Text, Args: full.Args, Result: full.Result, Diff: full.Diff}
	raw, err := json.Marshal(record)
	if err != nil {
		return nil, err
	}
	raw = append(raw, '\n')

	spool.writeMu.Lock()
	defer spool.writeMu.Unlock()
	retried := false
	for {
		r.mu.Lock()
		if old := r.spoolIndex[key]; old != nil {
			if snapshotFreeze {
				old.refs++
				old.dead = false
			}
			r.mu.Unlock()
			return old, nil
		}
		quota, reserve := r.spoolLimitsLocked()
		available := quota - r.spoolBytes
		if !priority {
			available -= reserve
		}
		if available >= int64(len(raw)) {
			break
		}
		r.mu.Unlock()
		if retried {
			return nil, errSpoolQuota
		}
		retried = true
		spool.writeMu.Unlock()
		// Reclaim current dead occupancy without this instance's write mutex;
		// compaction takes it around rename and publication of new offsets.
		r.compactAllDead()
		spool.writeMu.Lock()
	}
	// One writer owns reservation through O_APPEND and commit/rollback. This
	// keeps offsets identical to physical order even when a write fails.
	for spool.compacting {
		done := spool.compactDone
		r.mu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		r.mu.Lock()
	}
	off := spool.fileSize
	ref := &spoolRef{off: off, size: len(raw), key: key,
		textLen: jsonStringLen(full.Text), argsLen: jsonStringLen(full.Args),
		resultLen: jsonStringLen(full.Result), diffLen: jsonStringLen(full.Diff),
		rawTextLen: len(full.Text), rawArgsLen: len(full.Args), rawResultLen: len(full.Result), rawDiffLen: len(full.Diff)}
	if snapshotFreeze {
		ref.refs = 1
	} else {
		ref.instanceOwned = true
	}
	// Reserve occupancy before unlocking so concurrent writers cannot oversubscribe.
	spool.fileSize += int64(len(raw))
	spool.liveBytes += int64(len(raw))
	r.spoolBytes += int64(len(raw))
	r.spoolIndex[key] = ref
	r.mu.Unlock()

	f, err := os.OpenFile(spool.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err == nil {
		_, err = f.Write(raw)
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
	}
	r.spoolWrites.Add(1)
	if err != nil {
		r.mu.Lock()
		delete(r.spoolIndex, key)
		spool.fileSize -= int64(len(raw))
		spool.liveBytes -= int64(len(raw))
		r.spoolBytes -= int64(len(raw))
		r.mu.Unlock()
		return nil, err
	}
	return ref, nil
}

type spoolReadSnapshot struct {
	off  int64
	size int
	key  spoolKey
	gen  uint64
	path string
}

func (r *SubAgentJobs) readSnapshot(ref *spoolRef) (spoolReadSnapshot, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if ref == nil || ref.dead {
		return spoolReadSnapshot{}, false
	}
	spool := r.spools[ref.key.instance]
	if spool == nil || spool.closed {
		return spoolReadSnapshot{}, false
	}
	return spoolReadSnapshot{off: ref.off, size: ref.size, key: ref.key, gen: spool.gen, path: spool.path}, true
}

func readSpoolRecord(snap spoolReadSnapshot) (spoolRecord, error) {
	f, err := os.Open(snap.path)
	if err != nil {
		return spoolRecord{}, err
	}
	defer f.Close()
	buf := make([]byte, snap.size)
	if _, err := f.ReadAt(buf, snap.off); err != nil && !errors.Is(err, io.EOF) {
		return spoolRecord{}, err
	}
	var record spoolRecord
	if err := json.Unmarshal(buf, &record); err != nil {
		return spoolRecord{}, err
	}
	if record.Seq != snap.key.seq || record.Rev != snap.key.rev {
		return spoolRecord{}, errors.New("transcript spool record key mismatch")
	}
	return record, nil
}

func (r *SubAgentJobs) readBody(ctx context.Context, ref *spoolRef) (agentcore.SubAgentTranscriptBlock, error) {
	for attempt := 0; attempt < 2; attempt++ {
		if err := ctx.Err(); err != nil {
			return agentcore.SubAgentTranscriptBlock{}, err
		}
		snap, ok := r.readSnapshot(ref)
		if !ok {
			return agentcore.SubAgentTranscriptBlock{}, errors.New("transcript spool record retired")
		}
		r.spoolReads.Add(1)
		record, err := readSpoolRecord(snap)
		if err == nil {
			r.mu.Lock()
			currentGen := uint64(0)
			if spool := r.spools[snap.key.instance]; spool != nil {
				currentGen = spool.gen
			}
			valid := currentGen == snap.gen && !ref.dead && ref.off == snap.off && ref.size == snap.size
			r.mu.Unlock()
			if valid {
				return agentcore.SubAgentTranscriptBlock{Seq: record.Seq, Rev: record.Rev, Text: record.Text, Args: record.Args, Result: record.Result, Diff: record.Diff}, nil
			}
		}
	}
	return agentcore.SubAgentTranscriptBlock{}, errors.New("transcript spool read failed")
}

func (r *SubAgentJobs) releaseInstanceRef(ref *spoolRef) {
	if ref == nil {
		return
	}
	r.mu.Lock()
	ref.instanceOwned = false
	r.markDeadLocked(ref)
	r.mu.Unlock()
}

// releaseSnapshotRef drops a paging/freeze reference. Instance ownership is
// independent and keeps live/retired content alive across snapshot churn.
func (r *SubAgentJobs) releaseSnapshotRef(ref *spoolRef) {
	if ref == nil {
		return
	}
	if ref.refs > 0 {
		ref.refs--
	}
	r.markDeadLocked(ref)
}

func (r *SubAgentJobs) markDeadLocked(ref *spoolRef) {
	if ref == nil || ref.dead || ref.refs > 0 || ref.instanceOwned {
		return
	}
	spool := r.spools[ref.key.instance]
	if spool == nil {
		return
	}
	ref.dead = true
	spool.deadBytes += int64(ref.size)
	spool.liveBytes -= int64(ref.size)
	if r.shouldCompactLocked(spool) && r.pendingCompactions == nil {
		r.pendingCompactions = make(map[uint64]struct{})
	}
	if r.shouldCompactLocked(spool) {
		r.pendingCompactions[spool.instance] = struct{}{}
	}
}

func (r *SubAgentJobs) shouldCompactLocked(spool *transcriptSpool) bool {
	if spool == nil || spool.compacting || spool.deadBytes <= 0 {
		return false
	}
	quota, _ := r.spoolLimitsLocked()
	return spool.deadBytes > spool.liveBytes || spool.deadBytes > quota/8
}

// compactSpool rewrites live records outside r.mu. Appenders wait on compactDone;
// readers use independent fds and validate key+generation after reading.
func (r *SubAgentJobs) compactSpool(instance uint64) error {
	r.mu.Lock()
	spool := r.spools[instance]
	if spool == nil || spool.compacting || spool.deadBytes == 0 || spool.closed {
		r.mu.Unlock()
		return nil
	}
	spool.compacting = true
	spool.compactDone = make(chan struct{})
	snapshots := make([]spoolReadSnapshot, 0)
	for _, ref := range r.spoolIndex {
		if ref.key.instance != instance || ref.dead {
			continue
		}
		snapshots = append(snapshots, spoolReadSnapshot{off: ref.off, size: ref.size, key: ref.key, gen: spool.gen, path: spool.path})
	}
	path := spool.path
	spool.writeMu.Lock()
	r.mu.Unlock()
	defer spool.writeMu.Unlock()
	records := make([]spoolRecord, 0, len(snapshots))
	for _, snap := range snapshots {
		record, err := readSpoolRecord(snap)
		if err != nil {
			r.mu.Lock()
			close(spool.compactDone)
			spool.compacting = false
			r.mu.Unlock()
			return err
		}
		records = append(records, record)
	}
	sort.Slice(records, func(i, j int) bool {
		if records[i].Seq == records[j].Seq {
			return records[i].Rev < records[j].Rev
		}
		return records[i].Seq < records[j].Seq
	})

	var raw []byte
	offsets := make(map[spoolKey]int64, len(records))
	for _, record := range records {
		encoded, err := json.Marshal(record)
		if err != nil {
			r.finishCompact(spool, false, nil, 0)
			return err
		}
		encoded = append(encoded, '\n')
		offsets[spoolKey{instance: instance, seq: record.Seq, rev: record.Rev}] = int64(len(raw))
		raw = append(raw, encoded...)
	}
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err == nil {
		_, err = f.Write(raw)
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	r.finishCompact(spool, err == nil, offsets, int64(len(raw)))
	return err
}

func (r *SubAgentJobs) finishCompact(spool *transcriptSpool, success bool, offsets map[spoolKey]int64, newSize int64) {
	r.mu.Lock()
	if success && (spool.closed || r.spools[spool.instance] != spool) {
		success = false
	}
	if success {
		oldSize := spool.fileSize
		for key, ref := range r.spoolIndex {
			if key.instance != spool.instance {
				continue
			}
			if ref.dead {
				delete(r.spoolIndex, key)
				continue
			}
			if off, ok := offsets[key]; ok {
				ref.off = off
			}
		}
		r.spoolBytes += newSize - oldSize
		spool.fileSize = newSize
		spool.liveBytes = newSize
		spool.deadBytes = 0
		spool.gen++
	}
	spool.compacting = false
	done := spool.compactDone
	r.mu.Unlock()
	if !success {
		_ = os.Remove(spool.path + ".tmp")
	}
	if done != nil {
		close(done)
	}
}

func (r *SubAgentJobs) compactAllDead() {
	r.mu.Lock()
	var instances []uint64
	for instance, spool := range r.spools {
		if spool.deadBytes > 0 {
			instances = append(instances, instance)
		}
	}
	r.mu.Unlock()
	for _, instance := range instances {
		_ = r.compactSpool(instance)
	}
}

func (r *SubAgentJobs) removeSpoolLocked(instance uint64) {
	spool := r.spools[instance]
	if spool == nil {
		return
	}
	spool.closed = true
	r.spoolBytes -= spool.fileSize
	if r.spoolBytes < 0 {
		r.spoolBytes = 0
	}
	for key, ref := range r.spoolIndex {
		if key.instance == instance {
			ref.dead = true
			delete(r.spoolIndex, key)
		}
	}
	delete(r.spools, instance)
	r.deferSpoolRemoveLocked(spool.path)
}

func (r *SubAgentJobs) releaseInstanceSpoolLocked(instance uint64) {
	spool := r.spools[instance]
	if spool == nil {
		return
	}
	for _, ref := range r.spoolIndex {
		if ref.key.instance == instance {
			ref.instanceOwned = false
			r.markDeadLocked(ref)
		}
	}
	// No external refs means no file needs to survive. Otherwise compact to the
	// snapshot-owned records when the dead share justifies it.
	if spool.liveBytes == 0 {
		r.removeSpoolLocked(instance)
	}
}

func (r *SubAgentJobs) deferSpoolRemoveLocked(path string) {
	if path == "" {
		return
	}
	if r.pendingSpoolRemoves == nil {
		r.pendingSpoolRemoves = make(map[string]struct{})
	}
	r.pendingSpoolRemoves[path] = struct{}{}
}

func (r *SubAgentJobs) removeSpoolPaths() {
	r.mu.Lock()
	instances := make([]uint64, 0, len(r.pendingCompactions))
	for instance := range r.pendingCompactions {
		instances = append(instances, instance)
	}
	r.pendingCompactions = nil
	r.mu.Unlock()
	for _, instance := range instances {
		_ = r.compactSpool(instance)
	}
	r.mu.Lock()
	paths := make([]string, 0, len(r.pendingSpoolRemoves))
	for path := range r.pendingSpoolRemoves {
		paths = append(paths, path)
	}
	r.pendingSpoolRemoves = nil
	r.mu.Unlock()
	for _, path := range paths {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			diag.Diagf("sub-agent transcript: remove spool %s: %v", path, err)
		}
	}
}

// reapOrphanSpoolDirs removes only directories whose sibling OS lock can be
// acquired and whose lock is older than the grace period. The lock remains held
// across rename and RemoveAll; the lock path itself is never renamed while open.
func reapOrphanSpoolDirs(root string, now time.Time) {
	entries, err := os.ReadDir(root)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			diag.Diagf("sub-agent transcript: scan spool root: %v", err)
		}
		return
	}
	bases := make(map[string]string)
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() && strings.HasPrefix(name, "jobs-") {
			base := name
			if i := strings.Index(base, ".reap-"); i >= 0 {
				base = base[:i]
			}
			// Prefer the original directory when both exist; otherwise retain the
			// actual .reap-* path left by a failed prior attempt.
			if old, ok := bases[base]; !ok || strings.Contains(old, ".reap-") && !strings.Contains(name, ".reap-") {
				bases[base] = name
			}
		}
	}
	for base, name := range bases {
		reapSpoolBase(root, base, name, now)
	}
	// A second scan handles orphan locks after their directories disappeared.
	entries, err = os.ReadDir(root)
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasPrefix(name, "jobs-") || !strings.HasSuffix(name, ".lock") {
			continue
		}
		base := strings.TrimSuffix(name, ".lock")
		if _, err := os.Stat(filepath.Join(root, base)); err == nil {
			continue
		}
		matches, _ := filepath.Glob(filepath.Join(root, base+".reap-*"))
		if len(matches) != 0 {
			continue
		}
		reapOrphanLock(root, base, now)
	}
}

func reapSpoolBase(root, base, name string, now time.Time) {
	lockPath := filepath.Join(root, base+".lock")
	lock, info, err := openSpoolLock(lockPath, false)
	if errors.Is(err, errSpoolLocked) || errors.Is(err, os.ErrNotExist) {
		if errors.Is(err, os.ErrNotExist) {
			diag.Diagf("sub-agent transcript: spool %s has no sibling lock", base)
		}
		return
	}
	if err != nil {
		diag.Diagf("sub-agent transcript: cannot prove spool %s dead: %v", base, err)
		return
	}
	if now.Sub(info.ModTime()) <= agentcore.SubAgentSpoolReapGrace {
		_ = lock.release()
		return
	}
	dir := filepath.Join(root, name)
	reapDir := dir
	if info, err := os.Stat(dir); err == nil && info.IsDir() && !strings.Contains(name, ".reap-") {
		reapDir = filepath.Join(root, fmt.Sprintf("%s.reap-%d", base, rand.Uint64()))
		if err := os.Rename(dir, reapDir); err != nil {
			diag.Diagf("sub-agent transcript: rename orphan %s: %v", dir, err)
			_ = lock.release()
			return
		}
	}
	if spoolReapTestGate != nil {
		spoolReapTestGate(reapDir)
	}
	if err := os.RemoveAll(reapDir); err != nil {
		diag.Diagf("sub-agent transcript: remove orphan %s: %v", reapDir, err)
		_ = lock.release()
		return
	}
	_ = lock.release()
	if err := os.Remove(lockPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		diag.Diagf("sub-agent transcript: remove orphan lock %s: %v", lockPath, err)
	}
}

func reapOrphanLock(root, base string, now time.Time) {
	path := filepath.Join(root, base+".lock")
	lock, info, err := openSpoolLock(path, false)
	if err != nil {
		if !errors.Is(err, errSpoolLocked) && !errors.Is(err, os.ErrNotExist) {
			diag.Diagf("sub-agent transcript: inspect orphan lock %s: %v", path, err)
		}
		return
	}
	old := now.Sub(info.ModTime()) > agentcore.SubAgentSpoolReapGrace
	_ = lock.release()
	if old {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			diag.Diagf("sub-agent transcript: remove orphan lock %s: %v", path, err)
		}
	}
}

// Set only by same-package adversarial tests; production is nil.
var spoolReapTestGate func(string)

func (r *SubAgentJobs) releaseSpoolLockForTest() {
	r.mu.Lock()
	lock := r.spoolDirLock
	r.spoolDirLock = nil
	r.mu.Unlock()
	_ = lock.release()
}

// ShutdownTranscript releases full-transcript state independently of job cancel.
// It is idempotent and follows close files -> RemoveAll -> unlock -> remove lock.
func (r *SubAgentJobs) ShutdownTranscript() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.ensureTranscriptMapsLocked()
	for instance := range r.spools {
		spool := r.spools[instance]
		spool.closed = true
	}
	for key, snap := range r.snapshots {
		for _, block := range snap.blocks {
			r.releaseSnapshotRef(block.ref)
		}
		delete(r.snapshots, key)
	}
	r.retired = make(map[string]*retiredChild)
	r.retiredOrder = nil
	r.pins = make(map[string]pinRecord)
	r.pinSeqSeen = make(map[string]pinSeen)
	r.releasedAt = make(map[string]releasedMark)
	r.snapOrder = nil
	dir, lock := r.spoolDir, r.spoolDirLock
	r.spoolDir, r.spoolDirLock = "", nil
	r.spools = make(map[uint64]*transcriptSpool)
	r.spoolIndex = make(map[spoolKey]*spoolRef)
	r.spoolBytes = 0
	r.spoolClosed = true
	removeAll := r.spoolRemoveAll
	r.mu.Unlock()
	if removeAll == nil {
		removeAll = os.RemoveAll
	}
	removed := true
	if dir != "" {
		if err := removeAll(dir); err != nil {
			removed = false
			diag.Diagf("sub-agent transcript: shutdown remove %s: %v", dir, err)
		} else if _, err := os.Stat(dir); err == nil {
			removed = false
		}
	}
	if lock != nil {
		_ = lock.release()
		if removed {
			if err := os.Remove(lock.path); err != nil && !errors.Is(err, os.ErrNotExist) {
				diag.Diagf("sub-agent transcript: shutdown remove lock %s: %v", lock.path, err)
			}
		}
	}
}
