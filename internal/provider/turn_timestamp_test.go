package provider

import "testing"

// TestTerminalMessageHasTimestamp guards C14's provider finalize timestamp: a
// decoded turn must not leave AssistantMessage.Timestamp at zero.
func TestTerminalMessageHasTimestamp(t *testing.T) {
	body := "data: {\"id\":\"c1\",\"model\":\"m1\",\"choices\":[{\"delta\":{\"content\":\"hello\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
	_, msg := feedSSE(t, NewOpenAIDecoder(), body)
	if msg.Timestamp <= 0 {
		t.Fatalf("terminal Timestamp = %d, want a real non-zero timestamp", msg.Timestamp)
	}
}
