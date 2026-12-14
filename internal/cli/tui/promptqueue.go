// This file renders the pending-input preview shown above the composer. The
// queue itself lives in the host (spec-tui-host-split §4.4): a front-end mirrors
// the last QueueUpdate it was given and draws a bounded summary from it, so what
// the operator sees and what the loop will drain are the same list.
package tui

import (
	"fmt"
	"strings"

	"github.com/roberChen/pigo/internal/agenthost"
)

// promptQueueView renders a bounded, always-visible summary above the composer.
// Full prompts remain in the transcript and queue; only the preview is clipped.
func promptQueueView(items []agenthost.QueuedPrompt, width int, compacting bool) string {
	if len(items) == 0 || width <= 0 {
		return ""
	}
	hint := "next tool boundary or turn end"
	if compacting {
		hint = "held until compaction succeeds"
	}
	lines := []string{fmt.Sprintf("Queued messages (%d) · %s", len(items), hint)}
	const maxPreview = 3
	for i, item := range items {
		if i == maxPreview {
			lines = append(lines, fmt.Sprintf("… %d more", len(items)-maxPreview))
			break
		}
		preview := strings.Join(strings.Fields(item.Display), " ")
		if preview == "" {
			preview = "(empty preview)"
		}
		lines = append(lines, fmt.Sprintf("%d. %s", i+1, preview))
	}
	for i := range lines {
		lines[i] = TruncateToWidth(lines[i], width)
	}
	return strings.Join(lines, "\n")
}

// promptQueueRows reserves the rows the preview occupies in the shell layout.
func promptQueueRows(items []agenthost.QueuedPrompt) int {
	if len(items) == 0 {
		return 0
	}
	rows := 1 + len(items)
	if len(items) > 3 {
		rows = 1 + 3 + 1
	}
	return rows
}
