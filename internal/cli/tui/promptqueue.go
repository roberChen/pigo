// This file implements the thread-safe FIFO behind run-time prompt steering.
// The Bubble Tea goroutine enqueues while the run goroutine drains at the
// runtime's steering/follow-up boundaries; AgentContext itself remains owned by
// the run goroutine.
package tui

import (
	"fmt"
	"strings"
	"sync"
)

// queuedPrompt is one accepted user input. prompt is the model-bound text (with
// image references and one-shot skills expanded); display is what the operator
// typed and what the transcript/queue preview shows.
type queuedPrompt struct {
	id      uint64
	prompt  string
	display string
}

// promptQueue is safe for concurrent enqueue, drain and snapshot. IDs are
// monotonic so a UI can correlate snapshots without comparing message text.
type promptQueue struct {
	mu     sync.Mutex
	nextID uint64
	items  []queuedPrompt
}

func (q *promptQueue) add(prompt, display string) queuedPrompt {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.nextID++
	item := queuedPrompt{id: q.nextID, prompt: prompt, display: display}
	q.items = append(q.items, item)
	return item
}

// pop removes the oldest prompt. It is used only when a run has already ended
// and its first queued prompt must start the next run.
func (q *promptQueue) pop() (queuedPrompt, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.items) == 0 {
		return queuedPrompt{}, false
	}
	item := q.items[0]
	copy(q.items, q.items[1:])
	q.items[len(q.items)-1] = queuedPrompt{}
	q.items = q.items[:len(q.items)-1]
	return item, true
}

// drain removes every currently queued prompt in submission order. Messages
// submitted after this snapshot remain queued for the next runtime boundary.
func (q *promptQueue) drain() []queuedPrompt {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.items) == 0 {
		return nil
	}
	items := append([]queuedPrompt(nil), q.items...)
	q.items = nil
	return items
}

func (q *promptQueue) snapshot() []queuedPrompt {
	q.mu.Lock()
	defer q.mu.Unlock()
	return append([]queuedPrompt(nil), q.items...)
}

func (q *promptQueue) len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.items)
}

// promptQueueView renders a bounded, always-visible summary above the composer.
// Full prompts remain in the transcript and queue; only the preview is clipped.
func promptQueueView(items []queuedPrompt, width int, compacting bool) string {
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
		preview := strings.Join(strings.Fields(item.display), " ")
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

func promptQueueRows(items []queuedPrompt) int {
	if len(items) == 0 {
		return 0
	}
	rows := 1 + len(items)
	if len(items) > 3 {
		rows = 1 + 3 + 1
	}
	return rows
}
