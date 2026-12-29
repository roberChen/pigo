// This file implements C14's run-level monotonic message clock: every message
// produced during a run gets a real millisecond timestamp that never moves
// backwards even if the wall clock does.
package agentcore

import (
	"sync"
	"time"
)

// MessageClock issues monotonically increasing Unix-millisecond timestamps.
// A run initializes it from the newest timestamp in the loaded history so a
// resume continues after the last persisted message; Next is max(now, last+1).
type MessageClock struct {
	mu   sync.Mutex
	last int64
	now  func() int64
}

// NewMessageClock returns a clock starting at initial (the maximum timestamp
// already present in the loaded messages, or 0 for a fresh session).
func NewMessageClock(initial int64) *MessageClock {
	return &MessageClock{last: initial, now: time.Now().UnixMilli}
}

// Next returns the next strictly increasing timestamp.
func (c *MessageClock) Next() int64 {
	if c == nil {
		return time.Now().UnixMilli()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	n := c.now()
	if n <= c.last {
		n = c.last + 1
	}
	c.last = n
	return n
}

// Observe advances the clock past ts when ts is ahead of it.
func (c *MessageClock) Observe(ts int64) {
	if c == nil || ts <= 0 {
		return
	}
	c.mu.Lock()
	if ts > c.last {
		c.last = ts
	}
	c.mu.Unlock()
}

// Last returns the last issued or observed timestamp.
func (c *MessageClock) Last() int64 {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.last
}

// MaxMessageTimestamp returns the greatest timestamp present in msgs, or 0.
func MaxMessageTimestamp(msgs []Message) int64 {
	var max int64
	for _, m := range msgs {
		var ts int64
		switch v := m.(type) {
		case UserMessage:
			ts = v.Timestamp
		case AssistantMessage:
			ts = v.Timestamp
		case ToolResultMessage:
			ts = v.Timestamp
		case CompactionMessage:
			ts = v.Timestamp
		}
		if ts > max {
			max = ts
		}
	}
	return max
}
