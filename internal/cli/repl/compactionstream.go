// This file implements the REPL's live rendering of a compaction summary
// stream: the line front-end prints only the new suffix of each cumulative
// snapshot (reasoning dim, answer text plain) so a compaction streams like an
// ordinary reply instead of appearing only when the summary is finished.
//
// The state is a pair of cursors — how much of the cumulative reasoning and
// answer has already been printed — plus the last byte written, so the final
// report can start on a fresh line. It is shared by the automatic path (an
// OnEvent handler in streamRun) and the manual /compact and /rebuild commands,
// which run outside a loop and receive the same summaries through a progress
// callback.
package repl

import (
	"fmt"
	"io"
	"strings"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/cli/ui"
)

// compactionStream tracks and prints one compaction's cumulative summary
// snapshots. The zero value is ready to use (nothing printed yet).
type compactionStream struct {
	out      io.Writer
	thinking string
	text     string
	// pending is true when something has been printed since the last newline, so
	// the next report line must begin with one.
	pending bool
}

// reset discards the cursors and closes any partial line still open, so a new
// attempt (or a retried one) starts its output on a fresh line.
func (s *compactionStream) reset() {
	s.finish()
}

// finish closes an open partial line and clears the cursors. The final
// compaction report is printed after it, so the report never shares a line with
// streamed summary text.
func (s *compactionStream) finish() {
	if s.pending {
		fmt.Fprintln(s.out)
	}
	s.pending = false
	s.thinking = ""
	s.text = ""
}

// progress prints the new suffixes of one cumulative snapshot: reasoning dimmed
// and answer text plain, leaving the cursors at the lengths already printed.
func (s *compactionStream) progress(thinking, text string) {
	if delta := newSuffix(s.thinking, thinking); delta != "" {
		fmt.Fprint(s.out, ui.Colorize(ui.Enabled(), ui.Dim, delta))
		s.pending = !strings.HasSuffix(delta, "\n")
	}
	s.thinking = thinking
	if delta := newSuffix(s.text, text); delta != "" {
		fmt.Fprint(s.out, delta)
		s.pending = !strings.HasSuffix(delta, "\n")
	}
	s.text = text
}

// event renders one agent event for the compaction display and reports whether
// it was a compaction event (so a caller's own switch can skip it). It is the
// single place the REPL turns compaction events into output, shared by the
// automatic path in streamRun and by tests.
func (s *compactionStream) event(ev agentcore.AgentEvent) bool {
	switch e := ev.(type) {
	case agentcore.CompactionStartEvent:
		// A fresh attempt: close any partial line (and drop the previous attempt's
		// cursors) before the indicator line.
		s.reset()
		fmt.Fprintln(s.out, ui.Colorize(ui.Enabled(), ui.Dim, "Compacting conversation…"))
		return true
	case agentcore.CompactionProgressEvent:
		s.progress(e.Thinking, e.Text)
		return true
	case agentcore.CompactionEvent:
		// The report starts on its own line, after whatever summary text streamed in.
		s.finish()
		ui.RenderCompaction(s.out, e)
		return true
	}
	return false
}

// newSuffix returns the part of cur that has not been printed yet. A cur that
// no longer starts with prev is a replacement (a snapshot of a new attempt or a
// shortened partial), so the whole value is new.
func newSuffix(prev, cur string) string {
	if strings.HasPrefix(cur, prev) {
		return cur[len(prev):]
	}
	return cur
}
