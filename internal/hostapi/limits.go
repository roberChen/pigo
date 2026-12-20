// This file defines the v2 protocol limits reported in hello (§4.2) and the
// constants enforced by transports and the manager (frame size, batch size,
// replay buffers, history page budgets, timeouts).
package hostapi

// Default and hard protocol limits (§4.2/§4.9).
const (
	// DefaultMaxFrameBytes is the default socket line / HTTP body cap: 32 MiB.
	DefaultMaxFrameBytes = 32 << 20
	// MaxDetailsBytes is the default per-field Details budget: 256 KiB.
	MaxDetailsBytes = 256 << 10
	// DefaultMaxInlineImageBytes is the default total inline image budget: 8 MiB.
	DefaultMaxInlineImageBytes = 8 << 20
	// DefaultMaxInlineImages is the default maximum number of inline images per prompt.
	DefaultMaxInlineImages = 4
	// DefaultMaxHistoryPageBytes is the session.history soft page budget: 4 MiB.
	DefaultMaxHistoryPageBytes = 4 << 20
	// MinHistoryPageBytes is the lower clamp for a caller-supplied maxBytes.
	MinHistoryPageBytes = 1 << 10
	// MaxHistoryPageMessages is the upper clamp for limitMessages.
	MaxHistoryPageMessages = 1000
	// DefaultHistoryPageMessages is the default limitMessages.
	DefaultHistoryPageMessages = 200
	// DefaultMaxHistorySnapshots is the bounded history-snapshot cache size.
	DefaultMaxHistorySnapshots = 32
	// DefaultMaxReplayEvents is the default bounded replay ring size in events.
	DefaultMaxReplayEvents = 4096
	// DefaultMaxReplayBytes is the default bounded replay ring size in bytes.
	DefaultMaxReplayBytes = 8 << 20
	// DefaultMaxSubscriberEvents is the default subscription queue size in events.
	DefaultMaxSubscriberEvents = 4096
	// DefaultMaxSubscriberBytes is the default subscription queue size in bytes.
	DefaultMaxSubscriberBytes = 8 << 20
	// DefaultPermissionTimeoutMs is the default permission.request timeout: 60s.
	DefaultPermissionTimeoutMs = 60000
	// DefaultAskTimeoutMs is the default ask.request timeout: 300s.
	DefaultAskTimeoutMs = 300000
	// DefaultLeaseTTLMs is the default sliding lease TTL: 60s.
	DefaultLeaseTTLMs = 60000
	// DefaultSessionIdleTTLMs is the default ownerless idle TTL: 5m.
	DefaultSessionIdleTTLMs = 300000
	// DefaultSubTTLMs is the default subscription first-open window: 30s.
	DefaultSubTTLMs = 30000
	// DefaultReconnectGraceMs is the default SSE reconnect grace: 30s.
	DefaultReconnectGraceMs = 30000
	// DefaultSessionCloseGraceMs is the default close grace: 15s.
	DefaultSessionCloseGraceMs = 15000
	// DefaultHistorySnapshotTTLMs is the default history-snapshot TTL: 5m.
	DefaultHistorySnapshotTTLMs = 300000
	// DefaultEventTicketTTLMs is the default SSE ticket TTL: 10m.
	DefaultEventTicketTTLMs = 600000
	// DefaultControlQueueItems is the default bounded control queue size.
	DefaultControlQueueItems = 64
	// DefaultControlQueueBytes is the default bounded control queue byte cap.
	DefaultControlQueueBytes = 256 << 10
	// InlineStateLimitBytes is the largest inline `state` payload in
	// state.changed before it is omitted and fetched via session.state.
	InlineStateLimitBytes = 64 << 10
	// DefaultSSEWriteTimeoutMs is the per-frame SSE write deadline: 15s.
	DefaultSSEWriteTimeoutMs = 15000
	// DefaultSSEHeartbeatMs is the SSE keep-alive comment interval: 15s.
	DefaultSSEHeartbeatMs = 15000
	// ToolInputMaxItems is the per-attachment bounded input FIFO length.
	ToolInputMaxItems = 4096
	// ToolInputMaxBytes is the per-attachment bounded input byte cap: 1 MiB.
	ToolInputMaxBytes = 1 << 20
)

// Limits is the hello.limits object (§4.2). Every field has an explicit JSON
// tag so the frozen field set cannot drift silently.
type Limits struct {
	MaxFrameBytes       int `json:"maxFrameBytes"`
	MaxReplayEvents     int `json:"maxReplayEvents"`
	MaxReplayBytes      int `json:"maxReplayBytes"`
	MaxSubscriberEvents int `json:"maxSubscriberEvents"`
	MaxSubscriberBytes  int `json:"maxSubscriberBytes"`
	MaxHistoryPageBytes int `json:"maxHistoryPageBytes"`
	MaxInlineImageBytes int `json:"maxInlineImageBytes"`
	MaxInlineImages     int `json:"maxInlineImages"`
	MaxHistorySnapshots int `json:"maxHistorySnapshots"`
	MaxDetailsBytes     int `json:"maxDetailsBytes"`
	PermissionTimeoutMs int `json:"permissionTimeoutMs"`
	AskTimeoutMs        int `json:"askTimeoutMs"`
	Batch               int `json:"batch"`
	LeaseTTLMs          int `json:"leaseTtlMs"`
	SessionIdleTTLMs    int `json:"sessionIdleTtlMs"`
	SubTTLMs            int `json:"subTtlMs"`
}

// DefaultLimits returns the default limits object reported in hello.
func DefaultLimits() Limits {
	return Limits{
		MaxFrameBytes:       DefaultMaxFrameBytes,
		MaxReplayEvents:     DefaultMaxReplayEvents,
		MaxReplayBytes:      DefaultMaxReplayBytes,
		MaxSubscriberEvents: DefaultMaxSubscriberEvents,
		MaxSubscriberBytes:  DefaultMaxSubscriberBytes,
		MaxHistoryPageBytes: DefaultMaxHistoryPageBytes,
		MaxInlineImageBytes: DefaultMaxInlineImageBytes,
		MaxInlineImages:     DefaultMaxInlineImages,
		MaxHistorySnapshots: DefaultMaxHistorySnapshots,
		MaxDetailsBytes:     MaxDetailsBytes,
		PermissionTimeoutMs: DefaultPermissionTimeoutMs,
		AskTimeoutMs:        DefaultAskTimeoutMs,
		Batch:               MaxBatch,
		LeaseTTLMs:          DefaultLeaseTTLMs,
		SessionIdleTTLMs:    DefaultSessionIdleTTLMs,
		SubTTLMs:            DefaultSubTTLMs,
	}
}
