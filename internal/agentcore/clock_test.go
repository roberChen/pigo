package agentcore

import "testing"

func TestMessageClockMonotonicAndRollback(t *testing.T) {
	c := &MessageClock{now: func() int64 { return 100 }}
	if got := c.Next(); got != 100 {
		t.Fatalf("first Next = %d, want 100", got)
	}
	c.now = func() int64 { return 50 } // wall clock moved backwards
	if got := c.Next(); got != 101 {
		t.Fatalf("rollback Next = %d, want 101 (last+1)", got)
	}
	c.Observe(500)
	if got := c.Next(); got != 501 {
		t.Fatalf("after Observe(500) Next = %d, want 501", got)
	}
}

func TestMaxMessageTimestamp(t *testing.T) {
	msgs := []Message{
		UserMessage{Timestamp: 10},
		AssistantMessage{Timestamp: 40},
		ToolResultMessage{Timestamp: 30},
		CompactionMessage{Timestamp: 20},
	}
	if got := MaxMessageTimestamp(msgs); got != 40 {
		t.Fatalf("MaxMessageTimestamp = %d, want 40", got)
	}
}
