package runtime

import (
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
)

type pinRecord struct {
	targetID  string
	expiresAt time.Time
}

type pinSeen struct {
	seq uint64
	at  time.Time
}

type releasedMark struct {
	seq      uint64
	at       time.Time
	targetID string
}

type retiredChild struct {
	id        string
	instance  uint64
	rev       uint64
	blocks    []digestBlock
	desc      string
	activity  string
	tokens    int
	startedAt time.Time
	bytes     int
	spoolFile string
	retiredAt time.Time
	expiresAt time.Time
}

// snapshotBlock carries metadata/reference only, never body strings. Before a
// block is frozen its RAM strings exist in the transient transcriptState, not in
// an installed pinnedSnapshot.
type snapshotBlock struct {
	meta    agentcore.SubAgentTranscriptBlock
	rawLen  [4]int
	base    [4]uint64
	baseLen [4]int
	ref     *spoolRef
	esc     escLen
}

type pinnedSnapshot struct {
	key       string
	targetID  string
	instance  uint64
	watchID   string
	pageBytes int
	blocks    []snapshotBlock
	meta      agentcore.SubAgentTranscriptSnapshot
	createdAt time.Time
	expiresAt time.Time
}

func (r *SubAgentJobs) freezeRetired(retired *retiredChild) {
	if retired == nil {
		return
	}
	for i := range retired.blocks {
		fb := &retired.blocks[i]
		if fb.spilled != nil || blockBodyLen(fb.full) == 0 {
			continue
		}
		full := fb.full
		ref, err := r.appendBody(retired.instance, full, true)
		if err != nil || ref == nil {
			fb.full.Text, fb.full.Args, fb.full.Result, fb.full.Diff = "", "", "", ""
			fb.full.Omitted, fb.full.OmittedReason = true, spoolOmissionReason(err)
			fb.spilled = nil
		} else {
			fb.full.Text, fb.full.Args, fb.full.Result, fb.full.Diff = "", "", "", ""
			fb.spilled = ref
		}
	}
	// retired is not published until this function returns; all mutation above is
	// therefore private to the freezing goroutine. spilled refs already carry
	// their instance ownership from appendBody.
	retired.bytes = 0
	for _, fb := range retired.blocks {
		retired.bytes += len(fb.full.Text) + len(fb.full.Args) + len(fb.full.Result) + len(fb.full.Diff)
		if fb.spilled != nil {
			retired.bytes += fb.spilled.textLen + fb.spilled.argsLen + fb.spilled.resultLen + fb.spilled.diffLen
		}
	}
}

func (r *SubAgentJobs) pinProtectedLocked(id string, now time.Time) bool {
	for _, pin := range r.pins {
		if pin.targetID == id && pin.expiresAt.After(now) {
			return true
		}
	}
	return false
}

func (r *SubAgentJobs) snapshotProtectedLocked(snap *pinnedSnapshot, now time.Time) bool {
	if snap == nil || snap.watchID == "" {
		return false
	}
	pin, ok := r.pins[snap.watchID]
	return ok && pin.targetID == snap.targetID && pin.expiresAt.After(now)
}

func (r *SubAgentJobs) removeSnapshotLocked(key string) {
	snap := r.snapshots[key]
	if snap == nil {
		return
	}
	for _, block := range snap.blocks {
		r.releaseSnapshotRef(block.ref)
	}
	delete(r.snapshots, key)
	for i, existing := range r.snapOrder {
		if existing == key {
			r.snapOrder = append(r.snapOrder[:i], r.snapOrder[i+1:]...)
			break
		}
	}
}

func (r *SubAgentJobs) removeRetiredLocked(id string) {
	retired := r.retired[id]
	if retired == nil {
		return
	}
	delete(r.retired, id)
	for i, existing := range r.retiredOrder {
		if existing == id {
			r.retiredOrder = append(r.retiredOrder[:i], r.retiredOrder[i+1:]...)
			break
		}
	}
	for key, snap := range r.snapshots {
		if snap.targetID == id && !r.snapshotProtectedLocked(snap, r.nowLocked()) {
			r.removeSnapshotLocked(key)
		}
	}
	r.releaseInstanceSpoolLocked(retired.instance)
}

// pruneLocked performs lazy TTL/size cleanup. Pins never get evicted to admit a
// newcomer, and protected retired/snapshot items are exempt from capacity trims.
func (r *SubAgentJobs) pruneLocked(now time.Time) {
	r.ensureTranscriptMapsLocked()
	for watchID, pin := range r.pins {
		if !pin.expiresAt.After(now) {
			delete(r.pins, watchID)
		}
	}
	for watchID, mark := range r.releasedAt {
		if _, pinned := r.pins[watchID]; !pinned && now.Sub(mark.at) > agentcore.SubAgentReleasedWatchGrace {
			delete(r.releasedAt, watchID)
		}
	}
	for watchID, seen := range r.pinSeqSeen {
		if _, pinned := r.pins[watchID]; !pinned && now.Sub(seen.at) > agentcore.SubAgentReleasedWatchGrace {
			delete(r.pinSeqSeen, watchID)
		}
	}
	for key, snap := range r.snapshots {
		if !snap.expiresAt.After(now) {
			r.removeSnapshotLocked(key)
		}
	}
	for _, id := range append([]string(nil), r.retiredOrder...) {
		retired := r.retired[id]
		if retired != nil && !retired.expiresAt.After(now) && !r.pinProtectedLocked(id, now) {
			r.removeRetiredLocked(id)
		}
	}
	for len(r.retired) > agentcore.SubAgentRetiredCap || r.retiredBytesLocked() > agentcore.SubAgentRetiredBytes {
		oldest := ""
		for _, id := range r.retiredOrder {
			if r.retired[id] != nil && !r.pinProtectedLocked(id, now) {
				oldest = id
				break
			}
		}
		if oldest == "" {
			break
		}
		r.removeRetiredLocked(oldest)
		if len(r.retired) == 1 && r.retiredBytesLocked() > agentcore.SubAgentRetiredBytes {
			// One oversized unprotected item remains until TTL/replacement, as the
			// retired contract explicitly permits.
			break
		}
	}
	r.boundWatchHistoryLocked(now, "")
}

func (r *SubAgentJobs) retiredBytesLocked() int64 {
	var bytes int64
	for _, retired := range r.retired {
		bytes += int64(retired.bytes)
	}
	return bytes
}

func (r *SubAgentJobs) boundWatchHistoryLocked(now time.Time, keep string) {
	const limit = 2 * agentcore.SubAgentPinMax
	for len(r.pinSeqSeen) > limit || len(r.releasedAt) > limit {
		oldest, oldestAt := "", now
		for watchID, seen := range r.pinSeqSeen {
			if watchID == keep {
				continue
			}
			if _, pinned := r.pins[watchID]; pinned {
				continue
			}
			if oldest == "" || seen.at.Before(oldestAt) {
				oldest, oldestAt = watchID, seen.at
			}
		}
		for watchID, released := range r.releasedAt {
			if watchID == keep {
				continue
			}
			if _, pinned := r.pins[watchID]; pinned {
				continue
			}
			if oldest == "" || released.at.Before(oldestAt) {
				oldest, oldestAt = watchID, released.at
			}
		}
		if oldest == "" {
			return
		}
		delete(r.pinSeqSeen, oldest)
		delete(r.releasedAt, oldest)
	}
}

func (r *SubAgentJobs) releaseWatchLocked(watchID, id string, q agentcore.SubAgentTranscriptQuery, now time.Time) {
	if watchID == "" {
		return
	}
	seen := r.pinSeqSeen[watchID]
	if q.PinSeq != 0 && q.PinSeq < seen.seq {
		return
	}
	delete(r.pins, watchID)
	for key, snap := range r.snapshots {
		if snap.watchID == watchID {
			r.removeSnapshotLocked(key)
		}
	}
	r.releasedAt[watchID] = releasedMark{seq: q.PinSeq, at: now, targetID: id}
	if q.PinSeq > seen.seq {
		seen.seq = q.PinSeq
	}
	seen.at = now
	r.pinSeqSeen[watchID] = seen
	r.boundWatchHistoryLocked(now, watchID)
}
