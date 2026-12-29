package runtime

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/roberChen/pigo/internal/agentcore"
)

type transcriptCursor struct {
	V int    `json:"v"`
	S string `json:"s"`
	B int    `json:"b"`
	T int    `json:"t"`
	A int    `json:"a"`
	R int    `json:"r"`
	D int    `json:"d"`
	M int    `json:"m"`
}

type pinGateResult struct {
	pinned     bool
	mayMutate  bool
	mayDelete  bool
	suppressed bool
}

type transcriptPageBuilder struct {
	r        *SubAgentJobs
	ctx      context.Context
	targetID string
	state    transcriptState
	blocks   []snapshotBlock
	start    transcriptCursor
	budget   int
	key      string
	resync   bool
	pinned   bool
	first    bool
}

// Transcript returns a consistent live/retired view. Non-cursor work is bounded
// by two slots; cursor retries are idempotent and read only intersecting records.
func (r *SubAgentJobs) Transcript(ctx context.Context, id string, q agentcore.SubAgentTranscriptQuery) (agentcore.SubAgentTranscriptSnapshot, error) {
	id = agentcore.CanonicalSubAgentID(id)
	empty := agentcore.SubAgentTranscriptSnapshot{ID: id, Blocks: []agentcore.SubAgentTranscriptBlock{}}
	if err := ctx.Err(); err != nil {
		return empty, fmt.Errorf("runtime: sub-agent transcript: %w", err)
	}
	if r == nil {
		return empty, agentcore.ErrNoSuchSubAgent
	}
	if len(q.WatchID) > agentcore.SubAgentTranscriptMaxWatchIDBytes {
		q.WatchID = ""
	}
	defer r.removeSpoolPaths()
	r.mu.Lock()
	r.ensureTranscriptMapsLocked()
	now := r.nowLocked()
	r.pruneLocked(now)
	if q.Release {
		r.releaseWatchLocked(q.WatchID, id, q, now)
		if !q.Pin {
			r.mu.Unlock()
			return empty, nil
		}
	}
	r.mu.Unlock()

	if q.Cursor != "" {
		return r.transcriptCursorPage(ctx, id, q)
	}
	if r.transcriptSlots == nil {
		r.mu.Lock()
		r.ensureTranscriptMapsLocked()
		r.mu.Unlock()
	}
	select {
	case r.transcriptSlots <- struct{}{}:
		defer func() { <-r.transcriptSlots }()
	case <-ctx.Done():
		return empty, ctx.Err()
	}

	// Validate the target before any pin acquisition or movement.
	r.mu.Lock()
	child := r.live[id]
	retired := r.retired[id]
	if child == nil && retired == nil {
		r.mu.Unlock()
		return empty, agentcore.ErrNoSuchSubAgent
	}
	gate := r.applyPinGateLocked(id, &q, now)
	pinned := gate.pinned
	r.mu.Unlock()

	var state transcriptState
	if child != nil {
		state = child.digest.transcriptState()
	} else {
		state = transcriptState{instance: retired.instance, rev: retired.rev, done: true,
			desc: retired.desc, activity: retired.activity, tokens: retired.tokens,
			startedAt: retired.startedAt, blocks: cloneRetiredBlocks(retired.blocks)}
	}
	blocks := snapshotBlocksFromDigest(state.blocks)
	base := snapshotForState(id, state, pinned)
	base.Blocks = []agentcore.SubAgentTranscriptBlock{}
	if q.Rev != 0 && q.Instance == state.instance && q.Rev == state.rev {
		base.Unchanged = true
		return base, nil
	}
	pageBytes := q.PageBytes
	if pageBytes <= 0 {
		pageBytes = agentcore.SubAgentTranscriptPageBytes
	}
	if q.Rev != 0 && q.Instance == state.instance && q.Rev < state.rev {
		delta, size, err := r.buildDelta(ctx, base, state, blocks, q, pageBytes)
		if err == nil && size <= pageBytes {
			return delta, nil
		}
		if err != nil && !errors.Is(err, agentcore.ErrTranscriptTooLarge) {
			return empty, err
		}
		// An over-budget delta upgrades to full sync before any body is returned.
	}
	return r.fullTranscript(ctx, id, state, blocks, q, gate, pageBytes)
}

func cloneRetiredBlocks(in []digestBlock) []digestBlock {
	out := make([]digestBlock, len(in))
	copy(out, in)
	return out
}

func snapshotForState(id string, state transcriptState, pinned bool) agentcore.SubAgentTranscriptSnapshot {
	return agentcore.SubAgentTranscriptSnapshot{ID: agentcore.CanonicalSubAgentID(id), Instance: state.instance,
		Description: agentcore.NormalizeUTF8(state.desc), Activity: agentcore.NormalizeUTF8(state.activity), Tokens: state.tokens,
		StartedAt: state.startedAt, Rev: state.rev, Done: state.done, Pinned: pinned,
		Blocks: []agentcore.SubAgentTranscriptBlock{}}
}

func snapshotBlocksFromDigest(in []digestBlock) []snapshotBlock {
	out := make([]snapshotBlock, len(in))
	for i, fb := range in {
		rawLen := [4]int{len(fb.full.Text), len(fb.full.Args), len(fb.full.Result), len(fb.full.Diff)}
		if fb.spilled != nil {
			// transcriptState has cleared spilled bodies; recover raw lengths from
			// the shared record when available, preserving cursor bounds.
			rawLen = [4]int{fb.spilled.rawTextLen, fb.spilled.rawArgsLen, fb.spilled.rawResultLen, fb.spilled.rawDiffLen}
		}
		out[i] = snapshotBlock{meta: fb.full, ref: fb.spilled, esc: fb.esc,
			rawLen:  rawLen,
			base:    [4]uint64{fb.textBaseRev, fb.argsBaseRev, fb.resultBaseRev, fb.diffBaseRev},
			baseLen: [4]int{fb.textBaseLen, fb.argsBaseLen, fb.resultBaseLen, fb.diffBaseLen}}
		// RAM strings live only in the transient state, not in this metadata list.
		out[i].meta.Text, out[i].meta.Args, out[i].meta.Result, out[i].meta.Diff = "", "", "", ""
	}
	return out
}

// applyPinGateLocked implements the one decision table for all WatchID requests,
// including Pin=false reads and cursor continuations.
func (r *SubAgentJobs) applyPinGateLocked(id string, q *agentcore.SubAgentTranscriptQuery, now time.Time) pinGateResult {
	if q.WatchID == "" {
		return pinGateResult{mayMutate: true, mayDelete: true}
	}
	seen := r.pinSeqSeen[q.WatchID]
	pin, hasPin := r.pins[q.WatchID]
	if hasPin && !pin.expiresAt.After(now) {
		delete(r.pins, q.WatchID)
		hasPin = false
	}
	category := "legacy"
	if q.PinSeq != 0 {
		switch {
		case q.PinSeq < seen.seq:
			category = "stale"
		case q.PinSeq == seen.seq:
			category = "repeat"
		default:
			category = "new"
		}
	}
	mayMutate := category == "legacy" || category == "new"
	mayDelete := mayMutate
	mayRefresh := mayMutate || category == "repeat" && hasPin && pin.targetID == id
	if category == "new" {
		seen.seq, seen.at = q.PinSeq, now
		r.pinSeqSeen[q.WatchID] = seen
	} else if category == "legacy" || category == "repeat" {
		// The decision table refreshes `at` for legacy and repeat requests even
		// when a repeat targets another id and no pin expiresAt is refreshed.
		seen.at = now
		r.pinSeqSeen[q.WatchID] = seen
	}
	suppressed := false
	if q.Pin {
		if released, ok := r.releasedAt[q.WatchID]; ok && now.Sub(released.at) < agentcore.SubAgentReleasedWatchGrace {
			if q.PinSeq != 0 && q.PinSeq <= released.seq || q.PinSeq == 0 && released.targetID == id {
				suppressed = true
			}
		}
		if !suppressed && q.Pin && (mayMutate || mayRefresh) {
			switch {
			case hasPin && pin.targetID == id:
				pin.expiresAt = now.Add(agentcore.SubAgentPinTTL)
				r.pins[q.WatchID] = pin
			case hasPin && mayMutate:
				pin.targetID, pin.expiresAt = id, now.Add(agentcore.SubAgentPinTTL)
				r.pins[q.WatchID] = pin
				if mayDelete {
					for key, snap := range r.snapshots {
						if snap.watchID == q.WatchID {
							r.removeSnapshotLocked(key)
						}
					}
				}
			case !hasPin && mayMutate && len(r.pins) < agentcore.SubAgentPinMax:
				r.pins[q.WatchID] = pinRecord{targetID: id, expiresAt: now.Add(agentcore.SubAgentPinTTL)}
			}
		}
	}
	pinned := false
	if pin, ok := r.pins[q.WatchID]; ok && pin.targetID == id && pin.expiresAt.After(now) {
		pinned = true
	}
	r.boundWatchHistoryLocked(now, q.WatchID)
	return pinGateResult{pinned: pinned, mayMutate: mayMutate && !suppressed, mayDelete: mayDelete && !suppressed, suppressed: suppressed}
}

func (r *SubAgentJobs) transcriptCursorPage(ctx context.Context, id string, q agentcore.SubAgentTranscriptQuery) (agentcore.SubAgentTranscriptSnapshot, error) {
	empty := agentcore.SubAgentTranscriptSnapshot{ID: id, Blocks: []agentcore.SubAgentTranscriptBlock{}}
	var cur transcriptCursor
	raw, err := base64.RawURLEncoding.DecodeString(q.Cursor)
	if err != nil || len(q.Cursor) > agentcore.SubAgentTranscriptMaxCursorBytes || json.Unmarshal(raw, &cur) != nil {
		return empty, agentcore.ErrTranscriptCursorExpired
	}
	r.mu.Lock()
	snap := r.snapshots[cur.S]
	now := r.nowLocked()
	if cur.V != agentcore.SubAgentCursorVersion || snap == nil || !snap.expiresAt.After(now) || snap.targetID != id {
		r.mu.Unlock()
		return empty, agentcore.ErrTranscriptCursorExpired
	}
	// Unowned snapshots accept the legacy empty watcher only; owned snapshots
	// require their owner. Pin sequencing still applies independently to every
	// non-empty caller WatchID, including Pin=false cursor retries.
	if snap.watchID != q.WatchID && !(snap.watchID == "" && q.WatchID == "") {
		r.mu.Unlock()
		return empty, agentcore.ErrTranscriptCursorExpired
	}
	pinned := r.applyPinGateLocked(id, &q, now).pinned
	if err := validateCursor(cur, snap); err != nil {
		r.mu.Unlock()
		return empty, err
	}
	// Install a stable view before I/O. Only expiry is mutable in the snapshot.
	state := transcriptState{instance: snap.instance, rev: snap.meta.Rev, done: snap.meta.Done,
		desc: snap.meta.Description, activity: snap.meta.Activity, tokens: snap.meta.Tokens, startedAt: snap.meta.StartedAt}
	builder := &transcriptPageBuilder{r: r, ctx: ctx, targetID: id, state: state, blocks: snap.blocks,
		start: cur, budget: snap.pageBytes, key: cur.S, pinned: pinned}
	r.mu.Unlock()
	page, next, hasMore, err := builder.buildPage()
	if err != nil {
		return empty, err
	}
	r.mu.Lock()
	if current := r.snapshots[cur.S]; current == snap {
		current.expiresAt = now.Add(agentcore.SubAgentSnapshotTTL)
	}
	r.mu.Unlock()
	page.Resync = false
	page.HasMore, page.NextCursor = hasMore, encodeCursor(next, hasMore)
	return page, nil
}

func validateCursor(cur transcriptCursor, snap *pinnedSnapshot) error {
	bad := cur.B < 0 || cur.B > len(snap.blocks) || cur.T < 0 || cur.A < 0 || cur.R < 0 || cur.D < 0 || cur.M < 0 || cur.M > 31
	if cur.B == len(snap.blocks) {
		bad = bad || cur.T != 0 || cur.A != 0 || cur.R != 0 || cur.D != 0 || cur.M != 0
	} else if !bad {
		lengths := snapshotFieldLengths(snap.blocks[cur.B])
		bad = bad || cur.T > lengths[0] || cur.A > lengths[1] || cur.R > lengths[2] || cur.D > lengths[3]
		// A non-nil ref has immutable content; read only after the cheap bounds
		// checks, in bodyForBlock, which also verifies every rune boundary.
	}
	if bad {
		return agentcore.ErrTranscriptCursorExpired
	}
	return nil
}

func snapshotFieldLengths(block snapshotBlock) [4]int {
	return block.rawLen
}

func (r *SubAgentJobs) buildDelta(ctx context.Context, base agentcore.SubAgentTranscriptSnapshot, state transcriptState, blocks []snapshotBlock, q agentcore.SubAgentTranscriptQuery, budget int) (agentcore.SubAgentTranscriptSnapshot, int, error) {
	known := knownVersions(q.Known)
	base.Resync = false
	// Conservative metadata-only upper bound. Escaped spool lengths minus a raw
	// known offset safely overestimate an append suffix; no body read occurs if
	// this alone proves the delta needs full paging.
	baseRaw, err := json.Marshal(base)
	if err != nil {
		return base, 0, err
	}
	upperSize := len(baseRaw)
	firstBlock := true
	for _, block := range blocks {
		if block.meta.Rev <= q.Rev {
			continue
		}
		out := block.meta
		k := known[out.Seq]
		starts := [4]int{}
		for field := transcriptFieldText; field <= transcriptFieldDiff; field++ {
			setTranscriptField(&out, field, "", 0, true, false)
		}
		emptyRaw, err := json.Marshal(out)
		if err != nil {
			return base, 0, err
		}
		if !firstBlock {
			upperSize++ // array comma
		}
		firstBlock = false
		upperSize += len(emptyRaw)
		for field := transcriptFieldText; field <= transcriptFieldDiff; field++ {
			length := block.rawLen[field]
			escaped := length
			if block.ref != nil {
				switch field {
				case transcriptFieldText:
					escaped = block.ref.textLen
				case transcriptFieldArgs:
					escaped = block.ref.argsLen
				case transcriptFieldResult:
					escaped = block.ref.resultLen
				case transcriptFieldDiff:
					escaped = block.ref.diffLen
				}
			} else {
				// A RAM-resident body escapes in the wire form, so its raw length is
				// not an upper bound when it contains quotes, newlines, controls or
				// HTML-sensitive runes. Use the escaped length whenever the block's
				// cache matches its revision; otherwise fall back to a conservative
				// 2x+6x bound so the no-read guarantee still holds before the exact
				// marshal decides.
				escaped = deltaEscapedLen(block, field, length)
			}
			knownLen := knownFieldLen(k, field)
			if k.Rev >= block.base[field] && knownLen >= block.baseLen[field] && knownLen >= 0 && knownLen <= length {
				starts[field] = knownLen
			}
			upperLen := escaped - starts[field]
			if upperLen > 0 {
				upperSize += upperLen
			}
			if starts[field] != 0 {
				upperSize += deltaStartCost(out, field, starts[field])
			}
		}
	}
	if upperSize > budget {
		return base, upperSize, agentcore.ErrTranscriptTooLarge
	}
	for i, block := range blocks {
		if block.meta.Rev <= q.Rev {
			continue
		}
		if err := ctx.Err(); err != nil {
			return base, 0, err
		}
		out := block.meta
		body, err := r.transientBody(ctx, state.blocks[i], block)
		if err != nil {
			return base, 0, err
		}
		values := [4]string{body.Text, body.Args, body.Result, body.Diff}
		k := known[out.Seq]
		for field := transcriptFieldText; field <= transcriptFieldDiff; field++ {
			knownLen := knownFieldLen(k, field)
			start := 0
			if k.Rev >= block.base[field] && knownLen >= block.baseLen[field] && knownLen >= 0 && knownLen <= len(values[field]) && (knownLen == len(values[field]) || knownLen >= 0 && utf8.RuneStart(values[field][knownLen])) {
				start = knownLen
			}
			setTranscriptField(&out, field, values[field][start:], start, true, false)
		}
		base.Blocks = append(base.Blocks, out)
	}
	raw, err := json.Marshal(base)
	return base, len(raw), err
}

func deltaStartCost(block agentcore.SubAgentTranscriptBlock, field transcriptField, start int) int {
	// The key was absent in the zero-start template. `:"N"` plus the preceding
	// comma is the exact addition; the key itself is fixed by field.
	key := ""
	switch field {
	case transcriptFieldText:
		key = "textStart"
	case transcriptFieldArgs:
		key = "argsStart"
	case transcriptFieldResult:
		key = "resultStart"
	case transcriptFieldDiff:
		key = "diffStart"
	}
	return len(key) + len(strconv.Itoa(start)) + 4
}

// deltaEscapedLen returns an upper bound on the JSON-escaped byte length of one
// RAM-resident field of a changed block. A cached escape length matching the
// block's revision is exact; otherwise each byte may expand to at most six
// output bytes (a control byte or an invalid UTF-8 byte), which keeps the
// metadata-only pass free of body reads.
func deltaEscapedLen(block snapshotBlock, field transcriptField, rawLen int) int {
	if block.esc.valid && block.esc.rev == block.meta.Rev {
		switch field {
		case transcriptFieldText:
			if block.esc.textLen >= rawLen {
				return block.esc.textLen
			}
		case transcriptFieldArgs:
			if block.esc.argsLen >= rawLen {
				return block.esc.argsLen
			}
		case transcriptFieldResult:
			if block.esc.resultLen >= rawLen {
				return block.esc.resultLen
			}
		case transcriptFieldDiff:
			if block.esc.diffLen >= rawLen {
				return block.esc.diffLen
			}
		}
	}
	return rawLen * 6
}

func knownVersions(in []agentcore.SubAgentBlockVersion) map[int]agentcore.SubAgentBlockVersion {
	if len(in) > agentcore.SubAgentTranscriptKnownMax {
		in = in[len(in)-agentcore.SubAgentTranscriptKnownMax:]
	}
	out := make(map[int]agentcore.SubAgentBlockVersion, len(in))
	for _, known := range in {
		if known.Seq > 0 {
			out[known.Seq] = known
		}
	}
	return out
}

func knownFieldLen(k agentcore.SubAgentBlockVersion, field transcriptField) int {
	switch field {
	case transcriptFieldText:
		return k.TextLen
	case transcriptFieldArgs:
		return k.ArgsLen
	case transcriptFieldResult:
		return k.ResultLen
	default:
		return k.DiffLen
	}
}

func (r *SubAgentJobs) transientBody(ctx context.Context, original digestBlock, meta snapshotBlock) (agentcore.SubAgentTranscriptBlock, error) {
	if original.spilled == nil {
		return original.full, nil
	}
	body, err := r.readBody(ctx, original.spilled)
	if err != nil {
		out := meta.meta
		out.Text, out.Args, out.Result, out.Diff = "", "", "", ""
		out.TextPresent, out.ArgsPresent, out.ResultPresent, out.DiffPresent = false, false, false, false
		out.TextMore, out.ArgsMore, out.ResultMore, out.DiffMore = false, false, false, false
		out.Omitted, out.OmittedReason = true, "transcript spool unavailable"
		return out, nil
	}
	return body, nil
}

func (r *SubAgentJobs) fullTranscript(ctx context.Context, id string, state transcriptState, blocks []snapshotBlock, q agentcore.SubAgentTranscriptQuery, gate pinGateResult, budget int) (agentcore.SubAgentTranscriptSnapshot, error) {
	pinned := gate.pinned
	base := snapshotForState(id, state, pinned)
	base.Resync = true
	// Estimate whether no continuation will be needed. Exact paging remains the
	// final authority, but this avoids all spool writes for ordinary small views.
	// If the exact build still needs a continuation, fall through to the freeze
	// path so the emitted cursor always names a registered snapshot.
	if estimate, err := estimateFullSnapshot(base, state, blocks); err == nil && estimate <= budget {
		builder := &transcriptPageBuilder{r: r, ctx: ctx, targetID: id, state: state, blocks: blocks, budget: budget, resync: true, pinned: pinned, first: true}
		page, _, hasMore, err := builder.buildPage()
		if err != nil || !hasMore {
			return page, err
		}
	}

	r.mu.Lock()
	r.snapSeq++
	key := "s-" + strconv.FormatUint(r.snapSeq, 10)
	r.mu.Unlock()
	frozen := make([]snapshotBlock, len(blocks))
	copy(frozen, blocks)
	ownedRefs := make([]*spoolRef, 0)
	committed := false
	defer func() {
		if !committed {
			r.mu.Lock()
			for _, ref := range ownedRefs {
				r.releaseSnapshotRef(ref)
			}
			r.mu.Unlock()
		}
	}()
	for i := range frozen {
		if err := ctx.Err(); err != nil {
			return agentcore.SubAgentTranscriptSnapshot{}, err
		}
		if frozen[i].ref != nil {
			r.mu.Lock()
			if !frozen[i].ref.dead {
				frozen[i].ref.refs++
				ownedRefs = append(ownedRefs, frozen[i].ref)
			}
			r.mu.Unlock()
			continue
		}
		body := state.blocks[i].full
		ref, err := r.appendBodyContext(ctx, state.instance, body, true, true)
		if err != nil {
			frozen[i].meta.Omitted, frozen[i].meta.OmittedReason = true, spoolOmissionReason(err)
			continue
		}
		frozen[i].ref = ref
		ownedRefs = append(ownedRefs, ref)
	}
	builder := &transcriptPageBuilder{r: r, ctx: ctx, targetID: id, state: state, blocks: frozen,
		budget: budget, key: key, resync: true, pinned: pinned, first: true}
	page, next, hasMore, err := builder.buildPage()
	if err != nil {
		return agentcore.SubAgentTranscriptSnapshot{}, err
	}
	if !hasMore {
		return page, nil
	}
	now := time.Now()
	r.mu.Lock()
	now = r.nowLocked()
	// A pinned watcher owns at most one snapshot, which is what keeps the
	// snapshot table bounded by SubAgentPinMax + SubAgentSnapshotCap. A repeat
	// or stale request may still resolve to a live pin for this target; its new
	// protected snapshot must replace the watchID's own previous one, while
	// requests for other targets or suppressed late requests touch nothing
	// (those resolve to Pinned=false, so they cannot enter this branch).
	if pinned && q.WatchID != "" && !gate.suppressed {
		for oldKey, old := range r.snapshots {
			if old.watchID == q.WatchID {
				r.removeSnapshotLocked(oldKey)
			}
		}
	}
	for r.unprotectedSnapshotCountLocked(now) >= agentcore.SubAgentSnapshotCap {
		oldest := r.oldestUnprotectedSnapshotLocked(now)
		if oldest == "" {
			break
		}
		r.removeSnapshotLocked(oldest)
	}
	snap := &pinnedSnapshot{key: key, targetID: id, instance: state.instance, watchID: q.WatchID,
		pageBytes: budget, blocks: frozen, meta: base, createdAt: now, expiresAt: now.Add(agentcore.SubAgentSnapshotTTL)}
	r.snapshots[key] = snap
	r.snapOrder = append(r.snapOrder, key)
	committed = true
	r.mu.Unlock()
	page.HasMore, page.NextCursor = true, encodeCursor(next, true)
	return page, nil
}

func (r *SubAgentJobs) unprotectedSnapshotCountLocked(now time.Time) int {
	n := 0
	for _, snap := range r.snapshots {
		if !r.snapshotProtectedLocked(snap, now) {
			n++
		}
	}
	return n
}

func (r *SubAgentJobs) oldestUnprotectedSnapshotLocked(now time.Time) string {
	var oldest *pinnedSnapshot
	for _, key := range r.snapOrder {
		snap := r.snapshots[key]
		if snap != nil && !r.snapshotProtectedLocked(snap, now) && (oldest == nil || snap.createdAt.Before(oldest.createdAt)) {
			oldest = snap
		}
	}
	if oldest == nil {
		return ""
	}
	return oldest.key
}

func encodeCursor(cur transcriptCursor, more bool) string {
	if !more {
		return ""
	}
	raw, _ := json.Marshal(cur)
	return base64.RawURLEncoding.EncodeToString(raw)
}

func setTranscriptField(block *agentcore.SubAgentTranscriptBlock, field transcriptField, value string, start int, present, more bool) {
	switch field {
	case transcriptFieldText:
		block.Text, block.TextStart, block.TextPresent, block.TextMore = value, start, present, more
	case transcriptFieldArgs:
		block.Args, block.ArgsStart, block.ArgsPresent, block.ArgsMore = value, start, present, more
	case transcriptFieldResult:
		block.Result, block.ResultStart, block.ResultPresent, block.ResultMore = value, start, present, more
	case transcriptFieldDiff:
		block.Diff, block.DiffStart, block.DiffPresent, block.DiffMore = value, start, present, more
	}
}

func transcriptFieldValue(full agentcore.SubAgentTranscriptBlock, field transcriptField) string {
	switch field {
	case transcriptFieldText:
		return full.Text
	case transcriptFieldArgs:
		return full.Args
	case transcriptFieldResult:
		return full.Result
	default:
		return full.Diff
	}
}

// estimateFullSnapshot is conservative for delta upgrades but exact for ordinary
// valid UTF-8 fields; actual paging never relies on it for correctness.
func estimateFullSnapshot(base agentcore.SubAgentTranscriptSnapshot, state transcriptState, blocks []snapshotBlock) (int, error) {
	base.Resync = true
	raw, err := json.Marshal(base)
	if err != nil {
		return 0, err
	}
	size := len(raw)
	for i, meta := range blocks {
		block := meta.meta
		escaped := [4]int{}
		if meta.ref == nil {
			full := state.blocks[i].full
			escaped = [4]int{jsonStringLen(full.Text), jsonStringLen(full.Args), jsonStringLen(full.Result), jsonStringLen(full.Diff)}
		} else {
			escaped = [4]int{meta.ref.textLen, meta.ref.argsLen, meta.ref.resultLen, meta.ref.diffLen}
		}
		block.Text, block.Args, block.Result, block.Diff = "", "", "", ""
		block.TextPresent, block.ArgsPresent, block.ResultPresent, block.DiffPresent = true, true, true, true
		blockRaw, err := json.Marshal(block)
		if err != nil {
			return 0, err
		}
		if i > 0 {
			size++
		}
		size += len(blockRaw)
		for _, n := range escaped {
			if n > 0 {
				// A non-empty value adds `,"<field>":"…"` on top of the empty
				// template: comma + quoted field key + colon + 2 value quotes.
				size += n + transcriptFieldKeyOverhead
			}
		}
	}
	return size, nil
}

// transcriptFieldKeyOverhead is the fixed JSON overhead of emitting a
// non-empty text/args/result/diff string next to the block's other fields:
// comma (1) + `"text"`/`"args"`/`"result"`/`"diff"` key with quotes (6..8) +
// colon (1) + the two value quotes (2). The longest key is `"result"` (8).
// A conservative per-field bound keeps the estimate an upper bound for all
// four fields; the exact paging path remains authoritative.
const transcriptFieldKeyOverhead = 12

// buildPage grows the final candidate by content units. Incremental tail sizing
// avoids whole-page remarshal per block; rune-boundary cuts use sparse escapes.
// Every successful return is still checked by one final full-page marshal.
func (b *transcriptPageBuilder) buildPage() (page agentcore.SubAgentTranscriptSnapshot, next transcriptCursor, more bool, err error) {
	defer func() {
		if err != nil {
			return
		}
		raw, marshalErr := json.Marshal(page)
		if marshalErr != nil || len(raw) > b.budget {
			page, next, more, err = agentcore.SubAgentTranscriptSnapshot{}, transcriptCursor{}, false, agentcore.ErrTranscriptTooLarge
		}
	}()
	page = snapshotForState(b.stateID(), b.state, b.pinned)
	page.Resync = b.resync
	page.Blocks = []agentcore.SubAgentTranscriptBlock{}
	sizer := newTranscriptPageSizer(page)
	start := b.start
	if start.B == len(b.blocks) {
		return page, transcriptCursor{}, false, nil
	}
	cur := transcriptCursor{V: agentcore.SubAgentCursorVersion, S: b.key, B: start.B, T: start.T, A: start.A, R: start.R, D: start.D, M: start.M}
	origin := cur
	for cur.B < len(b.blocks) {
		if err := b.ctx.Err(); err != nil {
			return page, cur, false, err
		}
		body, readErr := b.bodyForBlock(cur.B)
		if readErr != nil {
			if ctxErr := b.ctx.Err(); ctxErr != nil {
				return page, cur, false, ctxErr
			}
			body = agentcore.SubAgentTranscriptBlock{}
		}
		offsets := [4]int{cur.T, cur.A, cur.R, cur.D}
		if cur.B != start.B {
			offsets = [4]int{}
		}
		out := b.blocks[cur.B].meta
		out.More = false
		if readErr != nil {
			out.Omitted, out.OmittedReason = true, "transcript spool unavailable"
		}
		// Paged content fields are explicit only when unfinished at entry.
		for field := transcriptFieldText; field <= transcriptFieldDiff; field++ {
			value := transcriptFieldValue(body, field)
			off := offsets[field]
			if readErr != nil {
				setTranscriptField(&out, field, "", 0, false, false)
				continue
			}
			if off < 0 || off > len(value) || (off > 0 && off < len(value) && !utf8.RuneStart(value[off])) {
				return page, cur, false, agentcore.ErrTranscriptCursorExpired
			}
			if off == len(value) && cur.B == start.B {
				setTranscriptField(&out, field, "", 0, false, false)
			} else {
				setTranscriptField(&out, field, value[off:], off, true, false)
			}
		}
		// Try the remainder of this block. Sending the whole remaining body
		// always completes the block, so HasMore only depends on whether later
		// blocks exist; on the last block this trial is the exact final page
		// (no cursor/hasMore pricing) rather than a speculative continuation.
		trial := appendPageBlock(page, out)
		trial.HasMore = cur.B < len(b.blocks)-1
		next := nextAfterBlock(cur, body, offsets)
		trial.NextCursor = encodeCursor(next, trial.HasMore)
		trialSize, sizeOK := sizer.candidate(trial, out)
		if sizeOK && trialSize <= b.budget {
			sizer.commitTail()
			page = trial
			cur = next
			if cur.B >= len(b.blocks) {
				page.HasMore, page.NextCursor = false, ""
				return page, cur, false, nil
			}
			continue
		}

		// At least one rune must fit when this page is otherwise empty. Reset
		// every body field first: only the one field selected below may be sent
		// in this fragment, and the other fields keep their entry offsets.
		fragment := out
		for field := transcriptFieldText; field <= transcriptFieldDiff; field++ {
			setTranscriptField(&fragment, field, "", 0, false, false)
		}
		fragment.More = false
		progressed := false
		selectedField := transcriptFieldText
		selectedCut := 0
		for field := transcriptFieldText; field <= transcriptFieldDiff; field++ {
			value := transcriptFieldValue(body, field)
			off := offsets[field]
			if off >= len(value) {
				continue
			}
			cut := longestFittingFieldPrefix(page, fragment, field, value, off, b.budget, cur)
			if cut <= off {
				continue
			}
			setTranscriptField(&fragment, field, value[off:cut], off, true, cut < len(value))
			progressed = true
			selectedField, selectedCut = field, cut
			break
		}
		if !progressed {
			if len(page.Blocks) == 0 {
				return page, cur, false, agentcore.ErrTranscriptTooLarge
			}
			page.HasMore = true
			page.NextCursor = encodeCursor(cur, true)
			if sameCursor(cur, origin) {
				return page, cur, false, agentcore.ErrTranscriptTooLarge
			}
			return page, cur, true, nil
		}
		fragment.More = true
		page.Blocks = append(page.Blocks, fragment)
		next = cur
		setCursorOffset(&next, selectedField, selectedCut)
		next.M = fragmentMoreMask(fragment)
		page.HasMore = true
		page.NextCursor = encodeCursor(next, true)
		if size, ok := sizer.candidate(page, fragment); !ok || size > b.budget {
			return page, cur, false, agentcore.ErrTranscriptTooLarge
		}
		if sameCursor(next, origin) {
			return page, cur, false, agentcore.ErrTranscriptTooLarge
		}
		return page, next, true, nil
	}
	return page, cur, false, nil
}

func (b *transcriptPageBuilder) stateID() string {
	// meta.ID is carried separately in snapshots only through target id; the
	// builder's page ID is supplied from state via targetID below.
	return b.targetID
}

func (b *transcriptPageBuilder) bodyForBlock(idx int) (agentcore.SubAgentTranscriptBlock, error) {
	block := b.blocks[idx]
	if block.ref != nil {
		body, err := b.r.readBody(b.ctx, block.ref)
		if err != nil {
			return agentcore.SubAgentTranscriptBlock{}, err
		}
		return body, nil
	}
	if idx < len(b.state.blocks) && b.state.blocks[idx].spilled == nil {
		return b.state.blocks[idx].full, nil
	}
	return block.meta, nil
}

func appendPageBlock(page agentcore.SubAgentTranscriptSnapshot, block agentcore.SubAgentTranscriptBlock) agentcore.SubAgentTranscriptSnapshot {
	page.Blocks = append(append([]agentcore.SubAgentTranscriptBlock(nil), page.Blocks...), block)
	return page
}

// transcriptPageSizer measures only metadata and the changing tail block. It
// avoids re-marshaling every preceding block on each small-block candidate.
type transcriptPageSizer struct {
	baseSize   int
	priorBytes int
	priorCount int
	valid      bool
	lastRaw    []byte
}

func newTranscriptPageSizer(page agentcore.SubAgentTranscriptSnapshot) *transcriptPageSizer {
	base := page
	base.Blocks = []agentcore.SubAgentTranscriptBlock{}
	base.HasMore = false
	base.NextCursor = ""
	raw, err := json.Marshal(base)
	return &transcriptPageSizer{baseSize: len(raw), valid: err == nil}
}

func (s *transcriptPageSizer) candidate(page agentcore.SubAgentTranscriptSnapshot, tail agentcore.SubAgentTranscriptBlock) (int, bool) {
	if !s.valid {
		return 0, false
	}
	raw, err := json.Marshal(tail)
	if err != nil {
		return 0, false
	}
	s.lastRaw = raw
	size := s.baseSize + s.priorBytes + len(raw)
	if s.priorCount > 0 {
		size++ // comma before tail
	}
	if page.HasMore {
		size += len(`,"hasMore":true`)
	}
	if page.NextCursor != "" {
		size += len(`,"nextCursor":`) + jsonStringLen(page.NextCursor) + 2
	}
	return size, true
}

func (s *transcriptPageSizer) commitTail() {
	if s.priorCount > 0 {
		s.priorBytes++
	}
	s.priorBytes += len(s.lastRaw)
	s.priorCount++
	s.lastRaw = nil
}

func fieldsAtEnd(body agentcore.SubAgentTranscriptBlock, offsets [4]int) bool {
	return offsets[0] == len(body.Text) && offsets[1] == len(body.Args) && offsets[2] == len(body.Result) && offsets[3] == len(body.Diff)
}

func nextAfterBlock(cur transcriptCursor, body agentcore.SubAgentTranscriptBlock, offsets [4]int) transcriptCursor {
	// offsets are entry offsets, and a successful full-block trial means all
	// remaining fields have been sent.
	cur.B++
	cur.T, cur.A, cur.R, cur.D, cur.M = 0, 0, 0, 0, 0
	return cur
}

func longestFittingFieldPrefix(page agentcore.SubAgentTranscriptSnapshot, block agentcore.SubAgentTranscriptBlock, field transcriptField, value string, off, budget int, cur transcriptCursor) int {
	// Test the complete remaining field as an exact candidate first. A field
	// that reaches the end of value omits its `,"<field>More":true` member, so
	// pricing it with the one-rune continuation baseline would over-charge and
	// can reject a legal exact-budget page. Measuring the real candidate once
	// keeps that boundary exact without marshaling every binary-search probe.
	full := block
	setTranscriptField(&full, field, value[off:], off, true, false)
	full.More = true
	fullNext := cur
	setCursorOffset(&fullNext, field, len(value))
	fullNext.M = fragmentMoreMask(full)
	fullPage := appendPageBlock(page, full)
	fullPage.HasMore = true
	fullPage.NextCursor = encodeCursor(fullNext, true)
	if raw, err := json.Marshal(fullPage); err == nil && len(raw) <= budget {
		return len(value)
	}

	// Every remaining candidate ends before len(value), so fieldMore stays true
	// exactly like the one-rune baseline; sparse arithmetic is then exact.
	_, firstSize := utf8.DecodeRuneInString(value[off:])
	firstEnd := off + firstSize
	if firstEnd >= len(value) {
		return off
	}
	one := block
	setTranscriptField(&one, field, value[off:firstEnd], off, true, true)
	one.More = true
	oneNext := cur
	setCursorOffset(&oneNext, field, firstEnd)
	oneNext.M = fragmentMoreMask(one)
	basePage := appendPageBlock(page, one)
	basePage.HasMore = true
	basePage.NextCursor = encodeCursor(oneNext, true)
	baseRaw, err := json.Marshal(basePage)
	if err != nil {
		return off
	}
	_, firstSpans := scanEscapes(value[off:firstEnd])
	baseLen := len(baseRaw) - jsonStringLenWithSpans(firstSize, firstSpans) - jsonStringLen(basePage.NextCursor) - 2

	// Build one sparse expansion list and a rune-boundary index for the suffix.
	// Searching boundary indices avoids raw-midpoint alignment cycles.
	suffix := value[off:]
	_, spans := scanEscapes(suffix)
	boundaries := make([]int, 1, utf8.RuneCountInString(suffix))
	boundaries[0] = off
	for i := off; i < len(value); {
		_, size := utf8.DecodeRuneInString(value[i:])
		i += size
		boundaries = append(boundaries, i)
	}
	// Exclude the full-field boundary: it was measured exactly above and failed.
	lo, hi := 1, len(boundaries)-2
	best := off
	for lo <= hi {
		i := lo + (hi-lo)/2
		mid := boundaries[i]
		next := cur
		setCursorOffset(&next, field, mid)
		trialBlock := one
		setTranscriptField(&trialBlock, field, suffix[:mid-off], off, true, true)
		next.M = fragmentMoreMask(trialBlock)
		nextCursor := encodeCursor(next, true)
		escaped := jsonStringLenWithSpans(mid-off, spans)
		size := baseLen + escaped + jsonStringLen(nextCursor) + 2
		if size <= budget {
			best = mid
			lo = i + 1
		} else {
			hi = i - 1
		}
	}
	return best
}

func setCursorOffset(cur *transcriptCursor, field transcriptField, off int) {
	switch field {
	case transcriptFieldText:
		cur.T = off
	case transcriptFieldArgs:
		cur.A = off
	case transcriptFieldResult:
		cur.R = off
	case transcriptFieldDiff:
		cur.D = off
	}
}

func fragmentMoreMask(block agentcore.SubAgentTranscriptBlock) int {
	mask := 0
	if block.TextMore {
		mask |= 1
	}
	if block.ArgsMore {
		mask |= 1 << 1
	}
	if block.ResultMore {
		mask |= 1 << 2
	}
	if block.DiffMore {
		mask |= 1 << 3
	}
	if block.More {
		mask |= 1 << 4
	}
	return mask
}

func sameCursor(a, b transcriptCursor) bool { return a == b }

// targetID is kept on the builder rather than encoded in snapshot identity.
// It is assigned by a small constructor helper below.

// invalidUTF8EscapedWidth is the number of output bytes encoding/json emits for
// one invalid UTF-8 byte. The jsonv2 encoder (the default in newer toolchains)
// substitutes the raw 3-byte UTF-8 form of U+FFFD, while the legacy encoder
// writes the six-byte \ufffd escape. Probing the linked encoder once keeps the
// page accounting byte-exact under either build mode without an estimate drift.
var invalidUTF8EscapedWidth = func() int {
	raw, err := json.Marshal(string([]byte{0xff}))
	if err != nil || len(raw) < 2 {
		return 6
	}
	return len(raw) - 2 // strip the surrounding quotes
}()

// jsonEscapeAt returns encoding/json's escaped width for the rune at i and the
// number of input bytes consumed. Invalid UTF-8 consumes one byte (3 output
// bytes on jsonv2, 6 on the legacy encoder), unlike a valid encoded U+FFFD
// which consumes three and emits itself.
func jsonEscapeAt(s string, i int) (outBytes, consumed int) {
	r, size := utf8.DecodeRuneInString(s[i:])
	if r == utf8.RuneError && size == 1 {
		return invalidUTF8EscapedWidth, 1
	}
	switch r {
	case '"', '\\', '\b', '\f', '\n', '\r', '\t':
		return 2, size
	case '<', '>', '&', '\u2028', '\u2029':
		return 6, size
	}
	if r < 0x20 {
		return 6, size
	}
	return size, size
}

func scanEscapes(s string) (int, []escSpan) {
	length := 0
	var spans []escSpan
	for i := 0; i < len(s); {
		out, consumed := jsonEscapeAt(s, i)
		if out != consumed {
			spans = append(spans, escSpan{at: i, extra: out - consumed})
		}
		length += out
		i += consumed
	}
	return length, spans
}

func jsonStringLen(s string) int {
	length, _ := scanEscapes(s)
	return length
}

func jsonStringLenWithSpans(prefixByteOff int, spans []escSpan) int {
	i := sort.Search(len(spans), func(i int) bool { return spans[i].at >= prefixByteOff })
	length := prefixByteOff
	for _, span := range spans[:i] {
		length += span.extra
	}
	return length
}

// sortedBlockSeqs is used by tests and diagnostics to verify snapshot ordering.
func sortedBlockSeqs(blocks []agentcore.SubAgentTranscriptBlock) []int {
	out := make([]int, len(blocks))
	for i, block := range blocks {
		out[i] = block.Seq
	}
	sort.Ints(out)
	return out
}
