// This file implements the durable per-session sub-agent outcome inbox and
// per-outcome delivery leases (subagent dispatch reliability §3.4.1). Store I/O
// runs under the store's own mutex, never under agenthost stateMu or
// SubAgentJobs.mu.
package runtime

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/roberChen/pigo/internal/processlock"
	"github.com/roberChen/pigo/internal/session"
)

var errOutcomeStoreClosed = errors.New("outcome store: closed")

// outcomeSyncDir is the directory fsync seam used by Commit; tests override it
// to exercise a post-rename fsync failure without root/filesystem tricks.
var outcomeSyncDir = syncDir

// outcomePendingWriteHook is a test-only barrier called after a durable pending
// record has been written and fsynced. Production leaves it nil.
var outcomePendingWriteHook func()

const (
	outcomeStoreVersion      = 1
	outcomeInboxMaxBytes     = int64(256 << 20)
	outcomeInboxMaxFiles     = 10000
	outcomeDeliveredMaxFiles = 1000
	outcomeDeliveredTTL      = 7 * 24 * time.Hour
	outcomeTentativeTTL      = time.Hour
	outcomeLeaseTTL          = 5 * time.Minute
	outcomeMaxIDLen          = 128
)

// validOutcomeID accepts only the opaque IDs pigo itself writes. It is used on
// every filesystem path construction and on recovered JSON IDs to prevent path
// traversal and separator injection.
func validOutcomeID(id string) bool {
	if id == "" || len(id) > outcomeMaxIDLen {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
			continue
		}
		return false
	}
	return true
}

type outcomeFileRecord struct {
	Version int              `json:"version"`
	Outcome *SubAgentOutcome `json:"outcome"`
}

type outcomeLeaseRecord struct {
	Version       int       `json:"version"`
	OutcomeID     string    `json:"outcome_id"`
	LeaseToken    string    `json:"lease_token"`
	OwnerInstance string    `json:"owner_instance"`
	OwnerLockPath string    `json:"owner_lock_path"`
	OwnerPID      int       `json:"owner_pid"`
	OwnerRunID    string    `json:"owner_run_id,omitempty"`
	ToolCallID    string    `json:"tool_call_id,omitempty"`
	ReservedAt    time.Time `json:"reserved_at"`
	ExpiresAt     time.Time `json:"expires_at"`
	HeartbeatAt   time.Time `json:"heartbeat_at"`
}

// SubAgentOutcomeStore is one session's durable outcome inbox. A nil/empty
// session id or an unavailable state base yields a memory-only, non-durable
// store (Durable=false with PersistError set) so outcomes are never dropped.
type SubAgentOutcomeStore struct {
	sessionID    string
	stateBase    string
	pendingDir   string
	reservedDir  string
	deliveredDir string
	ownersDir    string
	tentativeDir string

	mu           sync.Mutex
	memory       map[string]*SubAgentOutcome
	memoryLeases map[string]string
	owner        *processlock.Lock
	ownerMeta    processlock.OwnerMeta
	ownerPath    string
	durable      bool
	persistErr   string
	closed       bool
}

// newMemoryOutcomeStore returns a non-durable store retaining outcomes only in
// process memory.
func newMemoryOutcomeStore(sessionID string, err error) *SubAgentOutcomeStore {
	s := &SubAgentOutcomeStore{sessionID: sessionID, memory: make(map[string]*SubAgentOutcome), durable: false}
	if err != nil {
		s.persistErr = err.Error()
	}
	return s
}

// openOutcomeStore opens/creates a session's durable outcome store. An empty
// storeDir/sessionID returns a memory store. Any layout or owner-lock failure
// also degrades to a memory store with Durable=false/PersistError.
func openOutcomeStore(storeDir, sessionID string) *SubAgentOutcomeStore {
	if strings.TrimSpace(sessionID) == "" || strings.TrimSpace(storeDir) == "" {
		return newMemoryOutcomeStore(sessionID, errors.New("subagent outcome store: no parent session"))
	}
	if err := session.ValidateID(sessionID); err != nil {
		return newMemoryOutcomeStore(sessionID, fmt.Errorf("outcome store session id: %w", err))
	}
	base := session.SessionStateBase(storeDir, sessionID)
	dirs := []string{
		base, filepath.Join(base, "pending"), filepath.Join(base, "reserved"),
		filepath.Join(base, "delivered"), filepath.Join(base, "owners"), filepath.Join(base, "tentative"),
	}
	for _, d := range dirs {
		if err := ensureOutcomeDir(d); err != nil {
			return newMemoryOutcomeStore(sessionID, fmt.Errorf("outcome store dir %s: %w", d, err))
		}
	}
	s := &SubAgentOutcomeStore{
		sessionID: sessionID, stateBase: base,
		pendingDir: filepath.Join(base, "pending"), reservedDir: filepath.Join(base, "reserved"),
		deliveredDir: filepath.Join(base, "delivered"), ownersDir: filepath.Join(base, "owners"),
		tentativeDir: filepath.Join(base, "tentative"), memory: make(map[string]*SubAgentOutcome),
	}
	if err := s.acquireOwner(); err != nil {
		return newMemoryOutcomeStore(sessionID, fmt.Errorf("outcome store owner: %w", err))
	}
	s.durable = true
	// Best effort: remove crash leftovers no parent will merge, and cap the
	// tentative directory so a long-lived session cannot grow it without bound.
	s.mu.Lock()
	s.pruneDeliveredLocked()
	s.mu.Unlock()
	return s
}

func (s *SubAgentOutcomeStore) acquireOwner() error {
	now := time.Now().UTC()
	var rb [8]byte
	_, _ = rand.Read(rb[:])
	inst := fmt.Sprintf("%d-%d-%s", os.Getpid(), now.UnixNano(), hex.EncodeToString(rb[:4]))
	lockPath := filepath.Join(s.ownersDir, inst+".lock")
	lock, ok, err := processlock.TryLock(lockPath)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("owner lock already held")
	}
	meta := processlock.OwnerMeta{Version: processlock.MetaVersion, PID: os.Getpid(), Instance: inst, Start: now, Heartbeat: now}
	if err := processlock.WriteMeta(filepath.Join(s.ownersDir, inst+".meta"), meta); err != nil {
		_ = lock.Release()
		return err
	}
	s.owner = lock
	s.ownerMeta = meta
	s.ownerPath = lockPath
	return nil
}

func (s *SubAgentOutcomeStore) heartbeat() {
	if s == nil || !s.durable || s.owner == nil {
		return
	}
	s.ownerMeta.Heartbeat = time.Now().UTC()
	_ = processlock.WriteMeta(filepath.Join(s.ownersDir, s.ownerMeta.Instance+".meta"), s.ownerMeta)
}

// Close releases the store's owner lock.
func (s *SubAgentOutcomeStore) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	if s.owner != nil {
		err := s.owner.Release()
		s.owner = nil
		return err
	}
	return nil
}

// StateBase returns the durable state base (empty for a memory store).
func (s *SubAgentOutcomeStore) StateBase() string {
	if s == nil {
		return ""
	}
	return s.stateBase
}

// Durable reports whether writes go to the per-session state directory.
func (s *SubAgentOutcomeStore) Durable() bool { return s != nil && s.durable }

func (s *SubAgentOutcomeStore) isClosed() bool {
	if s == nil {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

// PersistError returns the reason a store degraded to memory-only.
func (s *SubAgentOutcomeStore) PersistError() string {
	if s == nil {
		return ""
	}
	return s.persistErr
}

// PutPending persists a terminal outcome idempotently. On failure it keeps the
// outcome in memory and sets Durable=false/PersistError on the outcome.
func (s *SubAgentOutcomeStore) PutPending(o *SubAgentOutcome) (bool, error) {
	if s == nil || o == nil {
		return false, errors.New("outcome store: nil outcome")
	}
	o = normalizeOutcome(o)
	if !validOutcomeID(o.OutcomeID) {
		o.Durable = false
		o.PersistError = "invalid outcome id"
		return false, errors.New("outcome store: invalid outcome id")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		o.Durable = false
		o.PersistError = errOutcomeStoreClosed.Error()
		return false, errOutcomeStoreClosed
	}
	s.memory[o.OutcomeID] = o
	if !s.durable {
		o.Durable = false
		o.PersistError = s.persistErr
		if o.PersistError == "" {
			o.PersistError = "outcome store unavailable"
		}
		return false, errors.New(o.PersistError)
	}
	target := filepath.Join(s.pendingDir, o.OutcomeID+".json")
	if _, err := os.Lstat(target); err == nil {
		// Existing pending records must still decode as the same valid outcome;
		// a corrupt or symlinked regular file is not an idempotent success.
		if _, rerr := readOutcomeFileAt(s.pendingDir, o.OutcomeID); rerr != nil {
			o.Durable = false
			o.PersistError = rerr.Error()
			return false, rerr
		}
		if delivered, _ := s.existsLocked(s.deliveredDir, o.OutcomeID); delivered {
			o.Durable = true
			o.PersistError = ""
			return true, nil
		}
		o.Durable = true
		o.PersistError = ""
		s.heartbeat()
		return true, nil
	}
	raw, err := json.Marshal(outcomeFileRecord{Version: outcomeStoreVersion, Outcome: o})
	if err != nil {
		o.Durable = false
		o.PersistError = err.Error()
		return false, err
	}
	if len(raw) > MaxOutcomeJSONBytes {
		err := fmt.Errorf("outcome store: record exceeds %d bytes (%d)", MaxOutcomeJSONBytes, len(raw))
		o.Durable = false
		o.PersistError = err.Error()
		return false, err
	}
	if err := s.checkQuotaLocked(int64(len(raw))); err != nil {
		o.Durable = false
		o.PersistError = err.Error()
		return false, err
	}
	if err := writeFileNoReplace(target, raw, 0o600); err != nil && !os.IsExist(err) {
		o.Durable = false
		o.PersistError = err.Error()
		return false, err
	}
	if err := syncDir(s.pendingDir); err != nil {
		o.Durable = false
		o.PersistError = err.Error()
		return false, err
	}
	if outcomePendingWriteHook != nil {
		outcomePendingWriteHook()
	}
	o.Durable = true
	o.PersistError = ""
	s.heartbeat()
	return true, nil
}

func (s *SubAgentOutcomeStore) checkQuotaLocked(addBytes int64) error {
	var bytes int64
	count := 0
	for _, dir := range []string{s.pendingDir, s.tentativeDir} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return err
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
				continue
			}
			info, ierr := e.Info()
			if ierr != nil {
				continue
			}
			count++
			bytes += info.Size()
		}
	}
	if count+1 > outcomeInboxMaxFiles {
		return fmt.Errorf("%w: %d inbox files (max %d)", ErrOutcomeInboxFull, count, outcomeInboxMaxFiles)
	}
	if bytes+addBytes > outcomeInboxMaxBytes {
		return fmt.Errorf("%w: %d inbox bytes (max %d)", ErrOutcomeInboxFull, bytes+addBytes, outcomeInboxMaxBytes)
	}
	return nil
}

// cleanupTentativeLocked removes only temporary fragments (never committed
// tentative outcomes, which recovery promotes to pending before deletion).
func (s *SubAgentOutcomeStore) cleanupTentativeLocked() {
	if s == nil || !s.durable || s.tentativeDir == "" {
		return
	}
	entries, err := os.ReadDir(s.tentativeDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".tmp-") {
			_ = os.Remove(filepath.Join(s.tentativeDir, name))
		}
	}
}

// pruneDeliveredLocked keeps delivered records bounded by age and count. The
// caller holds s.mu.
func (s *SubAgentOutcomeStore) pruneDeliveredLocked() {
	if s == nil || !s.durable || s.deliveredDir == "" {
		return
	}
	entries, err := os.ReadDir(s.deliveredDir)
	if err != nil {
		return
	}
	type item struct {
		path string
		mod  time.Time
	}
	var items []item
	now := time.Now()
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		info, ierr := e.Info()
		if ierr != nil {
			continue
		}
		p := filepath.Join(s.deliveredDir, e.Name())
		if now.Sub(info.ModTime()) > outcomeDeliveredTTL {
			_ = os.Remove(p)
			continue
		}
		items = append(items, item{path: p, mod: info.ModTime()})
	}
	if len(items) > outcomeDeliveredMaxFiles {
		sort.Slice(items, func(i, j int) bool { return items[i].mod.Before(items[j].mod) })
		for _, it := range items[:len(items)-outcomeDeliveredMaxFiles] {
			_ = os.Remove(it.path)
		}
	}
}

func (s *SubAgentOutcomeStore) existsLocked(dir, id string) (bool, error) {
	if !validOutcomeID(id) {
		return false, errors.New("outcome store: invalid outcome id")
	}
	info, err := os.Lstat(filepath.Join(dir, id+".json"))
	if err != nil {
		return false, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return false, fmt.Errorf("outcome store: %s is not a regular file", id)
	}
	return true, nil
}

// Get returns an outcome from delivered, pending, or memory.
func (s *SubAgentOutcomeStore) Get(id string) (*SubAgentOutcome, bool) {
	if s == nil || !validOutcomeID(id) {
		return nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, false
	}
	if o, ok := s.memory[id]; ok {
		return o, true
	}
	if s.durable {
		for _, dir := range []string{s.deliveredDir, s.pendingDir} {
			if o, err := readOutcomeFileAt(dir, id); err == nil && o != nil {
				s.memory[id] = o
				return o, true
			}
		}
	}
	return nil, false
}

// LoadPending returns all pending outcomes for recovery, ordered by start time
// then outcome id. Read errors are swallowed for compatibility; callers that
// need to retry transient failures use LoadPendingWithError.
func (s *SubAgentOutcomeStore) LoadPending() []*SubAgentOutcome {
	out, _ := s.LoadPendingWithError()
	return out
}

// LoadPendingWithError is LoadPending with an error result for transient store
// failures (so recovery is not permanently marked done on a failed scan).
func (s *SubAgentOutcomeStore) LoadPendingWithError() ([]*SubAgentOutcome, error) {
	if s == nil {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, errOutcomeStoreClosed
	}
	if !s.durable {
		out := make([]*SubAgentOutcome, 0, len(s.memory))
		for _, o := range s.memory {
			if o.Status != "" && !o.Durable {
				out = append(out, o)
			}
		}
		return out, nil
	}
	entries, err := os.ReadDir(s.pendingDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	if len(entries) > outcomeInboxMaxFiles*2 {
		return nil, fmt.Errorf("%w: %d entries", ErrOutcomeInboxFull, len(entries))
	}
	var out []*SubAgentOutcome
	var firstErr error
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		id := strings.TrimSuffix(e.Name(), ".json")
		if !validOutcomeID(id) {
			if firstErr == nil {
				firstErr = fmt.Errorf("outcome store: invalid pending file name %q", e.Name())
			}
			continue
		}
		if len(out) >= outcomeInboxMaxFiles {
			if firstErr == nil {
				firstErr = fmt.Errorf("%w: pending scan cap %d reached", ErrOutcomeInboxFull, outcomeInboxMaxFiles)
			}
			break
		}
		o, rerr := readOutcomeFileAt(s.pendingDir, id)
		if rerr != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("outcome store: read pending %s: %w", id, rerr)
			}
			continue
		}
		if o == nil {
			continue
		}
		s.memory[o.OutcomeID] = o
		out = append(out, o)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].StartedAt.Equal(out[j].StartedAt) {
			return out[i].StartedAt.Before(out[j].StartedAt)
		}
		return out[i].OutcomeID < out[j].OutcomeID
	})
	return out, firstErr
}

// readOutcomeFileAt opens dir/id.json through os.Root (confined to dir),
// rejects symlinks and non-regular files, bounds the read to MaxOutcomeJSONBytes
// and validates the embedded ID against the filename.
func readOutcomeFileAt(dir, id string) (*SubAgentOutcome, error) {
	if !validOutcomeID(id) {
		return nil, errors.New("outcome store: invalid outcome id")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	name := id + ".json"
	info, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("outcome store: refusing non-regular file")
	}
	if info.Size() > MaxOutcomeJSONBytes {
		return nil, fmt.Errorf("outcome store: file too large (%d bytes)", info.Size())
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > MaxOutcomeJSONBytes {
		return nil, fmt.Errorf("outcome store: refusing non-regular or oversized file")
	}
	raw, err := io.ReadAll(io.LimitReader(f, MaxOutcomeJSONBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > MaxOutcomeJSONBytes {
		return nil, fmt.Errorf("outcome store: file exceeds %d bytes", MaxOutcomeJSONBytes)
	}
	var rec outcomeFileRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, err
	}
	if rec.Outcome == nil || rec.Outcome.OutcomeID != id || !validOutcomeID(rec.Outcome.OutcomeID) {
		return nil, errors.New("outcome store: corrupt record or id mismatch")
	}
	if rec.Outcome.JobID != "" && !validOutcomeID(rec.Outcome.JobID) {
		return nil, errors.New("outcome store: invalid job id in record")
	}
	rec.Outcome.Durable = true
	return rec.Outcome, nil
}

// Reserve acquires a per-outcome lease for delivery. Delivered outcomes need no
// lease (explicit re-reads are allowed); pending outcomes get an exclusive
// reserved/<id>.lease published with no-replace atomicity. A lease whose owner
// lock is dead is reclaimed; a live owner's lease is never stolen by TTL.
func (s *SubAgentOutcomeStore) Reserve(id, ownerRunID, toolCallID string) (DeliveryLease, error) {
	if s == nil || !validOutcomeID(id) {
		return DeliveryLease{}, errors.New("outcome store: invalid outcome id")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return DeliveryLease{}, errOutcomeStoreClosed
	}
	if s.durable && s.owner == nil {
		return DeliveryLease{}, errOutcomeStoreClosed
	}
	lease := DeliveryLease{OutcomeID: id, OriginSessionID: s.sessionID}
	if s.durable {
		if done, _ := s.existsLocked(s.deliveredDir, id); done {
			return lease, nil
		}
		if ok, _ := s.existsLocked(s.pendingDir, id); !ok {
			return DeliveryLease{}, fmt.Errorf("outcome store: outcome %s not found", id)
		}
		leasePath := filepath.Join(s.reservedDir, id+".lease")
		for attempt := 0; attempt < 2; attempt++ {
			token := newLeaseToken()
			lease.LeaseToken = token
			rec := outcomeLeaseRecord{
				Version: outcomeStoreVersion, OutcomeID: id, LeaseToken: token,
				OwnerInstance: s.ownerMeta.Instance, OwnerLockPath: s.ownerPath, OwnerPID: os.Getpid(),
				OwnerRunID: ownerRunID, ToolCallID: toolCallID,
				ReservedAt: time.Now().UTC(), ExpiresAt: time.Now().UTC().Add(outcomeLeaseTTL), HeartbeatAt: time.Now().UTC(),
			}
			raw, err := json.Marshal(rec)
			if err != nil {
				return DeliveryLease{}, err
			}
			err = writeFileNoReplace(leasePath, raw, 0o600)
			if err == nil {
				_ = syncDir(s.reservedDir)
				s.heartbeat()
				return lease, nil
			}
			if !os.IsExist(err) {
				return DeliveryLease{}, err
			}
			old, rerr := readLease(leasePath)
			if rerr == nil && old.OwnerLockPath != "" {
				if alive, _ := processlock.Alive(old.OwnerLockPath); alive {
					return DeliveryLease{}, fmt.Errorf("%w: %s held by live owner", ErrOutcomeLeaseHeld, id)
				}
			}
			// Dead/malformed lease: remove and retry once.
			_ = os.Remove(leasePath)
		}
		return DeliveryLease{}, fmt.Errorf("%w: %s", ErrOutcomeLeaseHeld, id)
	}
	// Memory-only store: only outcomes actually recorded in memory can be
	// leased; an empty second store for the same session must not issue a
	// competing token for another owner's durable pending outcome.
	if _, ok := s.memory[id]; !ok {
		return DeliveryLease{}, fmt.Errorf("outcome store: outcome %s not found", id)
	}
	if s.memoryLeases == nil {
		s.memoryLeases = make(map[string]string)
	}
	if tok, held := s.memoryLeases[id]; held && tok != "" {
		return DeliveryLease{}, fmt.Errorf("%w: %s", ErrOutcomeLeaseHeld, id)
	}
	tok := newLeaseToken()
	s.memoryLeases[id] = tok
	lease.LeaseToken = tok
	return lease, nil
}

func readLease(path string) (*outcomeLeaseRecord, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, errors.New("lease is not a regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, 64<<10))
	if err != nil {
		return nil, err
	}
	var rec outcomeLeaseRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, err
	}
	return &rec, nil
}

func newLeaseToken() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%032x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

// Commit atomically marks outcomes delivered, regardless of whether an earlier
// lease token is still active: the parent session's persisted messages are the
// authority. Delivered IDs are idempotent.
func (s *SubAgentOutcomeStore) Commit(ids []string) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errOutcomeStoreClosed
	}
	var firstErr error
	recordErr := func(err error) {
		if err != nil && !os.IsNotExist(err) && firstErr == nil {
			firstErr = err
		}
	}
	for _, id := range ids {
		if id == "" {
			continue
		}
		if !validOutcomeID(id) {
			if firstErr == nil {
				firstErr = errors.New("outcome store: invalid outcome id")
			}
			continue
		}
		if s.durable {
			src := filepath.Join(s.pendingDir, id+".json")
			dst := filepath.Join(s.deliveredDir, id+".json")
			if _, err := os.Lstat(src); err == nil {
				if _, derr := os.Lstat(dst); derr == nil {
					recordErr(os.Remove(src))
				} else if err := os.Rename(src, dst); err != nil {
					recordErr(err)
				}
			}
			recordErr(os.Remove(filepath.Join(s.reservedDir, id+".lease")))
			recordErr(os.Remove(filepath.Join(s.tentativeDir, id+".json")))
			recordErr(outcomeSyncDir(s.deliveredDir))
			recordErr(outcomeSyncDir(s.pendingDir))
			recordErr(outcomeSyncDir(s.reservedDir))
		} else {
			delete(s.memoryLeases, id)
		}
		delete(s.memory, id)
	}
	if firstErr != nil {
		return firstErr
	}
	s.pruneDeliveredLocked()
	s.heartbeat()
	return nil
}

// Release drops a lease without consuming the outcome. It verifies the lease
// token when a lease file exists, so a stale owner cannot release a new lease.
func (s *SubAgentOutcomeStore) Release(lease DeliveryLease) error {
	if s == nil || lease.OutcomeID == "" {
		return nil
	}
	if !validOutcomeID(lease.OutcomeID) {
		return errors.New("outcome store: invalid outcome id")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errOutcomeStoreClosed
	}
	if s.durable {
		path := filepath.Join(s.reservedDir, lease.OutcomeID+".lease")
		rec, err := readLease(path)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if lease.LeaseToken != "" && rec.LeaseToken != lease.LeaseToken {
			return nil
		}
		return os.Remove(path)
	}
	if lease.LeaseToken == "" || s.memoryLeases[lease.OutcomeID] == lease.LeaseToken {
		delete(s.memoryLeases, lease.OutcomeID)
	}
	return nil
}

// writeFileNoReplace writes raw to a temp file in the target directory, fsyncs
// it, then publishes via no-replace link. Existing targets leave the temp
// removed and return os.ErrExist.
func writeFileNoReplace(path string, raw []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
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
	if err := os.Link(tmpName, path); err != nil {
		if os.IsExist(err) {
			return err
		}
		// Filesystems without hard links (or denying them) still need an
		// exclusive publish: fall back to O_CREATE|O_EXCL + write/fsync.
		dst, oerr := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
		if oerr != nil {
			return oerr
		}
		if _, werr := dst.Write(raw); werr != nil {
			_ = dst.Close()
			_ = os.Remove(path)
			return werr
		}
		if serr := dst.Sync(); serr != nil {
			_ = dst.Close()
			_ = os.Remove(path)
			return serr
		}
		if cerr := dst.Close(); cerr != nil {
			_ = os.Remove(path)
			return cerr
		}
	}
	return nil
}

func ensureOutcomeDir(path string) error {
	if path == "" {
		return errors.New("empty dir")
	}
	clean := filepath.Clean(path)
	// Walk from the root so an intermediate symlink cannot redirect the store.
	sep := string(filepath.Separator)
	var parts []string
	if filepath.IsAbs(clean) {
		parts = strings.Split(strings.TrimPrefix(clean, sep), sep)
	} else {
		parts = strings.Split(clean, sep)
	}
	cur := ""
	if filepath.IsAbs(clean) {
		cur = sep
	}
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if os.IsNotExist(err) {
			if err := os.Mkdir(cur, 0o700); err != nil && !os.IsExist(err) {
				return err
			}
			info, err = os.Lstat(cur)
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing symlink directory %s", cur)
		}
		if !info.IsDir() {
			return fmt.Errorf("path is not a directory: %s", cur)
		}
	}
	return nil
}

func syncDir(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	err = f.Sync()
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// sessionDefaultDir resolves the process session store root ($PIGO_HOME/sessions
// or ~/.pigo/sessions).
func sessionDefaultDir() string { return session.DefaultDir() }

// LoadDelivered returns every delivered outcome in the session store.
func (s *SubAgentOutcomeStore) LoadDelivered() []*SubAgentOutcome {
	out, _ := s.LoadDeliveredWithError()
	return out
}

// LoadDeliveredWithError is LoadDelivered with an error result for transient
// read failures.
func (s *SubAgentOutcomeStore) LoadDeliveredWithError() ([]*SubAgentOutcome, error) {
	if s == nil || !s.durable {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, errOutcomeStoreClosed
	}
	s.pruneDeliveredLocked()
	entries, err := os.ReadDir(s.deliveredDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []*SubAgentOutcome
	var firstErr error
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		if len(out) >= outcomeDeliveredMaxFiles {
			if firstErr == nil {
				firstErr = fmt.Errorf("%w: delivered scan cap %d reached", ErrOutcomeInboxFull, outcomeDeliveredMaxFiles)
			}
			break
		}
		id := strings.TrimSuffix(e.Name(), ".json")
		if !validOutcomeID(id) {
			continue
		}
		o, rerr := readOutcomeFileAt(s.deliveredDir, id)
		if rerr != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("outcome store: read delivered %s: %w", id, rerr)
			}
			continue
		}
		if o == nil {
			continue
		}
		s.memory[o.OutcomeID] = o
		out = append(out, o)
	}
	return out, firstErr
}
