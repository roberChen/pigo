package hostapi

import "time"

// Full sub-agent transcript protocol limits. hostapi is deliberately a
// standard-library-only package, so these independent declarations mirror the
// agentcore values; hostwire's conformance tests compare every value.
const (
	SubAgentTranscriptPageBytes    = 1 << 20
	MinSubAgentTranscriptPageBytes = 64 << 10
	SubAgentTranscriptKnownMax     = 16
	// SubAgentTranscriptFrameReserve reserves the JSON-RPC response envelope.
	// The resulting frame guarantee covers request ids of at most 64 bytes.
	SubAgentTranscriptFrameReserve = 512

	SubAgentTranscriptMaxIDBytes      = 256
	SubAgentTranscriptMaxWatchIDBytes = 64
	SubAgentTranscriptMaxCursorBytes  = 512
	SubAgentTranscriptMaxMetaRunes    = 512

	SubAgentTranscriptActiveBlockCap = 2 << 20
	SubAgentTranscriptSpoolQuota     = 256 << 20
	SubAgentTranscriptSpoolReserve   = 64 << 20
	SubAgentTranscriptSlots          = 2

	SubAgentTranscriptChildBudget     = 32 << 20
	SubAgentTranscriptAggregateBudget = 128 << 20

	// Durations are exported as integer seconds so hostapi remains free of
	// time.Duration-valued protocol constants and callers compare explicitly.
	SubAgentTranscriptPinTTLSeconds      = 60
	SubAgentTranscriptPinMax             = 8
	SubAgentTranscriptRetiredCap         = 4
	SubAgentTranscriptRetiredTTLSeconds  = 60
	SubAgentTranscriptRetiredBytes       = 16 << 20
	SubAgentTranscriptSnapshotCap        = 8
	SubAgentTranscriptSnapshotTTLSeconds = 60
	SubAgentCursorVersion                = 1
	SubAgentReasonNotFound               = "subagent_not_found"
	SubAgentReasonCursorExpired          = "transcript_cursor_expired"
	SubAgentReasonPayloadTooLarge        = "payload_too_large"
)

// WireSubAgentBlockVersion is the caller's known revision and raw body lengths
// for one block. The runtime uses it only for safe prefix-append deltas.
type WireSubAgentBlockVersion struct {
	Seq       int    `json:"seq"`
	Rev       uint64 `json:"rev"`
	TextLen   int    `json:"textLen,omitempty"`
	ArgsLen   int    `json:"argsLen,omitempty"`
	ResultLen int    `json:"resultLen,omitempty"`
	DiffLen   int    `json:"diffLen,omitempty"`
}

// WireSubAgentTranscriptParams addresses one session's sub-agent and carries
// the complete delta, paging and pin query.
type WireSubAgentTranscriptParams struct {
	SessionID string                     `json:"sessionId"`
	ID        string                     `json:"id"`
	Rev       uint64                     `json:"rev,omitempty"`
	Instance  uint64                     `json:"instance,omitempty"`
	Known     []WireSubAgentBlockVersion `json:"known,omitempty"`
	Cursor    string                     `json:"cursor,omitempty"`
	PageBytes int                        `json:"pageBytes,omitempty"`
	WatchID   string                     `json:"watchId,omitempty"`
	Pin       bool                       `json:"pin,omitempty"`
	Release   bool                       `json:"release,omitempty"`
	PinSeq    uint64                     `json:"pinSeq,omitempty"`
}

// WireSubAgentTranscriptBlock is one full block or one page fragment. Its
// fields and JSON tags deliberately match agentcore.SubAgentTranscriptBlock in
// declaration order so their encodings are byte-for-byte identical.
type WireSubAgentTranscriptBlock struct {
	Seq        int    `json:"seq"`
	Rev        uint64 `json:"rev"`
	Kind       string `json:"kind"`
	ToolCallID string `json:"toolCallId,omitempty"`
	ToolName   string `json:"toolName,omitempty"`

	Text        string `json:"text,omitempty"`
	TextStart   int    `json:"textStart,omitempty"`
	TextPresent bool   `json:"textPresent,omitempty"`
	TextMore    bool   `json:"textMore,omitempty"`

	Args        string `json:"args,omitempty"`
	ArgsStart   int    `json:"argsStart,omitempty"`
	ArgsPresent bool   `json:"argsPresent,omitempty"`
	ArgsMore    bool   `json:"argsMore,omitempty"`

	Result        string `json:"result,omitempty"`
	ResultStart   int    `json:"resultStart,omitempty"`
	ResultPresent bool   `json:"resultPresent,omitempty"`
	ResultMore    bool   `json:"resultMore,omitempty"`

	Diff        string `json:"diff,omitempty"`
	DiffStart   int    `json:"diffStart,omitempty"`
	DiffPresent bool   `json:"diffPresent,omitempty"`
	DiffMore    bool   `json:"diffMore,omitempty"`

	ImageMime     string `json:"imageMime,omitempty"`
	ImageBytes    int    `json:"imageBytes,omitempty"`
	Failed        bool   `json:"failed,omitempty"`
	Done          bool   `json:"done,omitempty"`
	ResultDone    bool   `json:"resultDone,omitempty"`
	Interrupted   bool   `json:"interrupted,omitempty"`
	Tokens        int    `json:"tokens,omitempty"`
	More          bool   `json:"more,omitempty"`
	Omitted       bool   `json:"omitted,omitempty"`
	OmittedReason string `json:"omittedReason,omitempty"`
	LiveCapped    bool   `json:"liveCapped,omitempty"`
}

// WireSubAgentTranscriptResult is one transcript page. Blocks is always an
// array; converters normalize it to non-nil even for metadata-only responses.
type WireSubAgentTranscriptResult struct {
	ID          string                        `json:"id"`
	Instance    uint64                        `json:"instance,omitempty"`
	Description string                        `json:"description,omitempty"`
	Activity    string                        `json:"activity,omitempty"`
	Tokens      int                           `json:"tokens"`
	StartedAt   time.Time                     `json:"startedAt"`
	Rev         uint64                        `json:"rev"`
	Done        bool                          `json:"done,omitempty"`
	Unchanged   bool                          `json:"unchanged,omitempty"`
	Resync      bool                          `json:"resync,omitempty"`
	Blocks      []WireSubAgentTranscriptBlock `json:"blocks"`
	HasMore     bool                          `json:"hasMore,omitempty"`
	NextCursor  string                        `json:"nextCursor,omitempty"`
	Pinned      bool                          `json:"pinned,omitempty"`
}
