package runtime

import (
	"strings"
	"time"
	"unicode/utf8"

	"github.com/roberChen/pigo/internal/agentcore"
)

// This file contains the full-transcript side of subAgentDigest. Keeping these
// helpers separate leaves the long-standing bounded progress/token logic easy to
// audit while both views share the same mutation points.

type transcriptField uint8

const (
	transcriptFieldText transcriptField = iota
	transcriptFieldArgs
	transcriptFieldResult
	transcriptFieldDiff
)

func fullFromContent(c agentcore.Content, kind string, done bool) agentcore.SubAgentTranscriptBlock {
	full := agentcore.SubAgentTranscriptBlock{Kind: agentcore.NormalizeUTF8(kind), Done: done}
	switch c := c.(type) {
	case agentcore.TextContent:
		full.Text = agentcore.NormalizeUTF8(c.Text)
	case agentcore.ThinkingContent:
		full.Text = agentcore.NormalizeUTF8(c.Thinking)
	case agentcore.ToolCallContent:
		full.ToolCallID, full.ToolName, full.Args = agentcore.CanonicalSubAgentID(c.ID), agentcore.NormalizeUTF8(c.Name), agentcore.NormalizeUTF8(string(c.Arguments))
	case agentcore.ImageContent:
		full.ImageMime, full.ImageBytes = agentcore.NormalizeUTF8(c.MimeType), agentcore.DecodedBase64Len(c.Data)
	}
	return full
}

func normalizeTranscriptBlock(b agentcore.SubAgentTranscriptBlock) agentcore.SubAgentTranscriptBlock {
	b.Kind = agentcore.NormalizeUTF8(b.Kind)
	b.ToolCallID = agentcore.CanonicalSubAgentID(b.ToolCallID)
	b.ToolName = agentcore.NormalizeUTF8(b.ToolName)
	b.Text = agentcore.NormalizeUTF8(b.Text)
	b.Args = agentcore.NormalizeUTF8(b.Args)
	b.Result = agentcore.NormalizeUTF8(b.Result)
	b.Diff = agentcore.NormalizeUTF8(b.Diff)
	b.OmittedReason = agentcore.NormalizeUTF8(b.OmittedReason)
	b.ImageMime = agentcore.NormalizeUTF8(b.ImageMime)
	return b
}

func blockBodyLen(full agentcore.SubAgentTranscriptBlock) int {
	return len(full.Text) + len(full.Args) + len(full.Result) + len(full.Diff)
}

// touchBlock commits a visible block change exactly once. Callers hold d.mu.
func (d *subAgentDigest) touchBlock(idx int) {
	d.rev++
	d.fblocks[idx].full.Rev = d.rev
	d.fblocks[idx].esc.valid = false
}

// setWholeBlock compares every visible full-block field before committing. It is
// used for flags and authoritative replacement; body bases are always reset.
func (d *subAgentDigest) setWholeBlock(idx int, next agentcore.SubAgentTranscriptBlock) {
	if idx < 0 || idx >= len(d.fblocks) {
		return
	}
	next = normalizeTranscriptBlock(next)
	fb := &d.fblocks[idx]
	if fb.full == next {
		return
	}
	oldLen := blockBodyLen(fb.full)
	oldBaseRev := [4]uint64{fb.textBaseRev, fb.argsBaseRev, fb.resultBaseRev, fb.diffBaseRev}
	oldBaseLen := [4]int{fb.textBaseLen, fb.argsBaseLen, fb.resultBaseLen, fb.diffBaseLen}
	oldBody := [4]string{fb.full.Text, fb.full.Args, fb.full.Result, fb.full.Diff}
	next.Seq, next.Rev = fb.full.Seq, fb.full.Rev
	fb.full = next
	d.bytes += blockBodyLen(next) - oldLen
	fb.textBaseRev, fb.argsBaseRev, fb.resultBaseRev, fb.diffBaseRev = 0, 0, 0, 0
	fb.textBaseLen, fb.argsBaseLen, fb.resultBaseLen, fb.diffBaseLen = 0, 0, 0, 0
	d.touchBlock(idx)
	// A replacement establishes a new base at its complete new length. Only a
	// client already at this block revision may append from here.
	fb.textBaseRev, fb.argsBaseRev, fb.resultBaseRev, fb.diffBaseRev = fb.full.Rev, fb.full.Rev, fb.full.Rev, fb.full.Rev
	fb.textBaseLen, fb.argsBaseLen, fb.resultBaseLen, fb.diffBaseLen = len(next.Text), len(next.Args), len(next.Result), len(next.Diff)
	newBody := [4]string{next.Text, next.Args, next.Result, next.Diff}
	for field := 0; field < 4; field++ {
		if newBody[field] == oldBody[field] || oldBaseRev[field] != 0 && strings.HasPrefix(newBody[field], oldBody[field]) {
			switch transcriptField(field) {
			case transcriptFieldText:
				fb.textBaseRev, fb.textBaseLen = oldBaseRev[field], oldBaseLen[field]
			case transcriptFieldArgs:
				fb.argsBaseRev, fb.argsBaseLen = oldBaseRev[field], oldBaseLen[field]
			case transcriptFieldResult:
				fb.resultBaseRev, fb.resultBaseLen = oldBaseRev[field], oldBaseLen[field]
			case transcriptFieldDiff:
				fb.diffBaseRev, fb.diffBaseLen = oldBaseRev[field], oldBaseLen[field]
			}
		}
	}
}

func (d *subAgentDigest) field(idx int, field transcriptField) string {
	full := d.fblocks[idx].full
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

func (d *subAgentDigest) setField(idx int, field transcriptField, value string, authoritative bool) {
	if idx < 0 || idx >= len(d.fblocks) {
		return
	}
	value = agentcore.NormalizeUTF8(value)
	old := d.field(idx, field)
	if old == value {
		return
	}
	fb := &d.fblocks[idx]
	if fb.spilled != nil {
		// Authoritative settles can replace spilled content. Live partials of an
		// already-spilled settled block are ignored by their callers. Releasing
		// instance ownership leaves snapshot readers intact and charges dead bytes.
		// The release takes the registry lock, so it is queued here and drained by
		// observe after d.mu is unlocked: d.mu -> r.mu would invert the documented
		// r.mu -> d.mu lock order (spec §6.2).
		if d.owner != nil {
			d.releasedRefs = append(d.releasedRefs, fb.spilled)
		}
		fb.spilled = nil
	}
	prefix := !authoritative && strings.HasPrefix(value, old)
	d.bytes += len(value) - len(old)
	switch field {
	case transcriptFieldText:
		fb.full.Text = value
	case transcriptFieldArgs:
		fb.full.Args = value
	case transcriptFieldResult:
		fb.full.Result = value
	case transcriptFieldDiff:
		fb.full.Diff = value
	}
	if !prefix {
		d.resetBase(fb, field)
	}
	if authoritative {
		fb.full.LiveCapped = false
		d.resetBase(fb, field)
	}
	d.touchBlock(idx)
	if prefix {
		d.setBaseIfZero(fb, field)
	}
}

func (d *subAgentDigest) resetBase(fb *digestBlock, field transcriptField) {
	switch field {
	case transcriptFieldText:
		fb.textBaseRev, fb.textBaseLen = 0, 0
	case transcriptFieldArgs:
		fb.argsBaseRev, fb.argsBaseLen = 0, 0
	case transcriptFieldResult:
		fb.resultBaseRev, fb.resultBaseLen = 0, 0
	case transcriptFieldDiff:
		fb.diffBaseRev, fb.diffBaseLen = 0, 0
	}
}

func (d *subAgentDigest) setBaseIfZero(fb *digestBlock, field transcriptField) {
	rev := fb.full.Rev
	switch field {
	case transcriptFieldText:
		if fb.textBaseRev == 0 {
			fb.textBaseRev, fb.textBaseLen = rev, len(fb.full.Text)
		}
	case transcriptFieldArgs:
		if fb.argsBaseRev == 0 {
			fb.argsBaseRev, fb.argsBaseLen = rev, len(fb.full.Args)
		}
	case transcriptFieldResult:
		if fb.resultBaseRev == 0 {
			fb.resultBaseRev, fb.resultBaseLen = rev, len(fb.full.Result)
		}
	case transcriptFieldDiff:
		if fb.diffBaseRev == 0 {
			fb.diffBaseRev, fb.diffBaseLen = rev, len(fb.full.Diff)
		}
	}
}

func (d *subAgentDigest) setImage(idx int, mime string, bytes int) {
	full := d.fblocks[idx].full
	if full.ImageMime != mime || full.ImageBytes != bytes {
		full.ImageMime, full.ImageBytes = mime, bytes
		d.setWholeBlock(idx, full)
	}
}

func transcriptMeta(s string) string {
	// Fields() collapses all whitespace (including newlines) to one space. No
	// ellipsis is added: the 512-rune cap is an envelope bound, not body clipping.
	s = strings.Join(strings.Fields(agentcore.NormalizeUTF8(s)), " ")
	runes := []rune(s)
	if len(runes) > agentcore.SubAgentTranscriptMaxMetaRunes {
		s = string(runes[:agentcore.SubAgentTranscriptMaxMetaRunes])
	}
	return s
}

func (d *subAgentDigest) setInstance(instance uint64) {
	d.mu.Lock()
	d.instance = instance
	d.mu.Unlock()
}

// setOwner binds the owning registry. watchChild calls it while holding r.mu,
// honoring the r.mu -> d.mu order; fit reads it under d.mu.
func (d *subAgentDigest) setOwner(owner *SubAgentJobs) {
	d.mu.Lock()
	d.owner = owner
	d.mu.Unlock()
}

func (d *subAgentDigest) setIdentity(desc string, started time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	desc = transcriptMeta(desc)
	if d.desc == desc && d.startedAt.Equal(started) {
		return
	}
	d.desc, d.startedAt = desc, started
	d.rev++
}

func (d *subAgentDigest) noteActivity(activity string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	activity = transcriptMeta(activity)
	if d.activity == activity {
		return
	}
	d.activity = activity
	d.rev++
}

// markDone is the only place that sets Interrupted. In particular, MessageEnd
// only marks the call's arguments done; its result is still legitimately running.
func (d *subAgentDigest) markDone() {
	d.mu.Lock()
	defer d.mu.Unlock()
	doneChanged := !d.done
	d.done = true
	for i := range d.fblocks {
		full := d.fblocks[i].full
		if full.Kind == agentcore.SubAgentBlockToolCall && !full.ResultDone && !full.Interrupted {
			full.Interrupted = true
			d.setWholeBlock(i, full)
		}
	}
	if doneChanged {
		// Interrupted block transitions each advanced the revision above; Done is
		// committed with them. With no interrupted blocks it needs its own step.
		d.rev++
	}
}

func compactionAccepted(e agentcore.CompactionEvent) bool {
	return e.ErrorMessage == "" && e.TokensAfter > 0
}

type transcriptState struct {
	instance  uint64
	rev       uint64
	done      bool
	desc      string
	activity  string
	tokens    int
	startedAt time.Time
	blocks    []digestBlock
}

func (d *subAgentDigest) transcriptState() transcriptState {
	d.mu.Lock()
	defer d.mu.Unlock()
	state := transcriptState{
		instance: d.instance, rev: d.rev, done: d.done, desc: d.desc,
		activity: d.activity, tokens: d.usage + d.trailing + d.pending,
		startedAt: d.startedAt, blocks: make([]digestBlock, len(d.fblocks)),
	}
	for i, fb := range d.fblocks {
		fb.full.TextStart, fb.full.ArgsStart, fb.full.ResultStart, fb.full.DiffStart = 0, 0, 0, 0
		fb.full.TextPresent, fb.full.ArgsPresent, fb.full.ResultPresent, fb.full.DiffPresent = false, false, false, false
		fb.full.TextMore, fb.full.ArgsMore, fb.full.ResultMore, fb.full.DiffMore = false, false, false, false
		fb.full.More = false
		if fb.spilled != nil {
			fb.full.Text, fb.full.Args, fb.full.Result, fb.full.Diff = "", "", "", ""
		}
		state.blocks[i] = fb
	}
	return state
}

// fit deterministically spills settled blocks oldest-first, then caps active
// blocks newest-first. Registry/digest locks are never held across spool I/O.
func (d *subAgentDigest) fit(childCap int) {
	if d == nil {
		return
	}
	d.fitMu.Lock()
	defer d.fitMu.Unlock()
	// owner is written by watchChild under r.mu -> d.mu and must be read under
	// d.mu here; activeBlockCap is then read under the registry lock with d.mu
	// released so the documented lock order stays intact.
	d.mu.Lock()
	owner := d.owner
	d.mu.Unlock()
	activeCap := agentcore.SubAgentTranscriptActiveBlockCap
	if owner != nil {
		owner.mu.Lock()
		if owner.activeBlockCap > 0 {
			activeCap = owner.activeBlockCap
		}
		owner.mu.Unlock()
	}
	if childCap < 0 {
		childCap = 0
	}
	for {
		d.mu.Lock()
		if d.bytes <= childCap {
			// Active previews also have an independent per-block ceiling, even when
			// the child/aggregate memory budget is otherwise satisfied.
			changed := d.capActiveLocked(childCap, activeCap)
			d.mu.Unlock()
			if changed {
				continue
			}
			return
		}
		idx := -1
		for i := range d.fblocks {
			full := d.fblocks[i].full
			settled := full.Done && (full.Kind != agentcore.SubAgentBlockToolCall || full.ResultDone)
			if settled && d.fblocks[i].spilled == nil && blockBodyLen(full) > 0 && !full.Omitted {
				idx = i
				break
			}
		}
		if idx < 0 {
			d.capActiveLocked(childCap, activeCap)
			d.mu.Unlock()
			return
		}
		candidate := d.fblocks[idx].full
		instance := d.instance
		d.mu.Unlock()

		if owner == nil {
			// A standalone digest still obeys its memory bound honestly: without an
			// owning registry no spool can be created, so an over-cap settled body
			// becomes an explicit omission instead of silently disappearing.
			d.omitSettled(idx, candidate.Rev, "transcript spool unavailable")
			continue
		}
		ref, err := owner.appendBody(instance, candidate, false)
		d.mu.Lock()
		if idx >= len(d.fblocks) || d.fblocks[idx].full.Rev != candidate.Rev {
			d.mu.Unlock()
			continue
		}
		if err != nil || ref == nil {
			d.mu.Unlock()
			d.omitSettled(idx, candidate.Rev, spoolOmissionReason(err))
			continue
		}
		fb := &d.fblocks[idx]
		d.bytes -= blockBodyLen(fb.full)
		fb.full.Text, fb.full.Args, fb.full.Result, fb.full.Diff = "", "", "", ""
		fb.spilled = ref
		d.mu.Unlock()
	}
}

func spoolOmissionReason(err error) string {
	if err == errSpoolQuota {
		return "transcript spool quota exceeded"
	}
	return "transcript spool unavailable"
}

func (d *subAgentDigest) omitSettled(idx int, rev uint64, reason string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if idx < 0 || idx >= len(d.fblocks) || d.fblocks[idx].full.Rev != rev {
		return
	}
	fb := &d.fblocks[idx]
	d.bytes -= blockBodyLen(fb.full)
	fb.full.Text, fb.full.Args, fb.full.Result, fb.full.Diff = "", "", "", ""
	fb.full.Omitted, fb.full.OmittedReason = true, reason
	d.touchBlock(idx)
}

func (d *subAgentDigest) capActiveLocked(childCap, activeCap int) bool {
	changed := false
	for i := len(d.fblocks) - 1; i >= 0; i-- {
		fb := &d.fblocks[i]
		full := fb.full
		settled := full.Done && (full.Kind != agentcore.SubAgentBlockToolCall || full.ResultDone)
		if settled || fb.spilled != nil || full.Omitted || blockBodyLen(full) <= activeCap {
			continue
		}
		changed = true
		d.capOneActiveLocked(i, activeCap)
	}
	for i := len(d.fblocks) - 1; i >= 0 && d.bytes > childCap; i-- {
		fb := &d.fblocks[i]
		full := fb.full
		settled := full.Done && (full.Kind != agentcore.SubAgentBlockToolCall || full.ResultDone)
		if settled || fb.spilled != nil || full.Omitted {
			continue
		}
		changed = true
		remaining := childCap - d.bytes + blockBodyLen(full)
		limit := activeCap
		if remaining < limit {
			limit = remaining
		}
		d.capOneActiveLocked(i, limit)
	}
	return changed
}

func (d *subAgentDigest) capOneActiveLocked(i, limit int) {
	if limit < 0 {
		limit = 0
	}
	fb := &d.fblocks[i]
	for _, field := range []transcriptField{transcriptFieldText, transcriptFieldArgs, transcriptFieldResult, transcriptFieldDiff} {
		value := d.field(i, field)
		if len(value) <= limit {
			limit -= len(value)
			continue
		}
		cut := runePrefixWithin(value, limit)
		d.bytes -= len(value) - cut
		switch field {
		case transcriptFieldText:
			fb.full.Text = value[:cut]
		case transcriptFieldArgs:
			fb.full.Args = value[:cut]
		case transcriptFieldResult:
			fb.full.Result = value[:cut]
		case transcriptFieldDiff:
			fb.full.Diff = value[:cut]
		}
		limit = 0
	}
	fb.full.LiveCapped = true
	fb.textBaseRev, fb.argsBaseRev, fb.resultBaseRev, fb.diffBaseRev = 0, 0, 0, 0
	fb.textBaseLen, fb.argsBaseLen, fb.resultBaseLen, fb.diffBaseLen = 0, 0, 0, 0
	d.touchBlock(i)
}

func runePrefixWithin(s string, max int) int {
	if max <= 0 {
		return 0
	}
	if len(s) <= max {
		return len(s)
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return cut
}
