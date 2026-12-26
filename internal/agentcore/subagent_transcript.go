package agentcore

import (
	"errors"
	"time"
)

// Page budgets, hard limits and memory budgets for full sub-agent transcripts.
// This leaf package is their single source of truth; the host protocol re-exports
// the same values rather than defining a second set.
const (
	// SubAgentTranscriptPageBytes is the default serialized JSON page budget (1 MiB).
	SubAgentTranscriptPageBytes = 1 << 20
	// MinSubAgentTranscriptPageBytes is the lower bound used by the host for a caller-supplied budget.
	MinSubAgentTranscriptPageBytes = 64 << 10
	// SubAgentTranscriptKnownMax bounds the client's tail of known block versions.
	SubAgentTranscriptKnownMax = 16
	// SubAgentTranscriptFrameReserve reserves bytes for the JSON-RPC response envelope.
	// The frame guarantee covers request ids of at most 64 bytes.
	SubAgentTranscriptFrameReserve = 512

	SubAgentTranscriptMaxIDBytes      = 256
	SubAgentTranscriptMaxWatchIDBytes = 64
	SubAgentTranscriptMaxCursorBytes  = 512
	SubAgentTranscriptMaxMetaRunes    = 512

	// SubAgentTranscriptActiveBlockCap bounds one live preview field block (2 MiB).
	// Authoritative MessageEnd/ToolExecutionEnd events replace a capped prefix.
	SubAgentTranscriptActiveBlockCap = 2 << 20
	// SubAgentTranscriptSpoolQuota is the per-registry current-file-occupancy quota.
	SubAgentTranscriptSpoolQuota = 256 << 20
	// SubAgentTranscriptSpoolReserve is unavailable to ordinary live overflow and
	// remains available to retired and paging-snapshot freezes.
	SubAgentTranscriptSpoolReserve = 64 << 20
	SubAgentTranscriptSlots        = 2

	SubAgentTranscriptChildBudget     = 32 << 20
	SubAgentTranscriptAggregateBudget = 128 << 20

	SubAgentPinTTL = 60 * time.Second
	SubAgentPinMax = 8
	// SubAgentReleasedWatchGrace bounds suppression of late pins after Release.
	SubAgentReleasedWatchGrace = 5 * time.Second
	// SubAgentSpoolReapGrace is the minimum sibling-lock age before an orphan can be reaped.
	SubAgentSpoolReapGrace = 10 * time.Minute

	SubAgentRetiredCap   = 4
	SubAgentRetiredTTL   = 60 * time.Second
	SubAgentRetiredBytes = 16 << 20

	SubAgentSnapshotCap   = 8
	SubAgentSnapshotTTL   = 60 * time.Second
	SubAgentCursorVersion = 1
)

// Shared transcript sentinels. Callers use errors.Is and never substitute
// same-named errors with different values.
var (
	ErrNoSuchSubAgent          = errors.New("agentcore: no such sub-agent")
	ErrTranscriptCursorExpired = errors.New("agentcore: transcript cursor expired")
	ErrTranscriptTooLarge      = errors.New("agentcore: transcript fragment exceeds frame limit")
)

// SubAgentBlockVersion is a caller's known revision of one block. Lengths are
// raw byte offsets and are used only for same-block prefix-append optimization.
type SubAgentBlockVersion struct {
	Seq       int    `json:"seq"`
	Rev       uint64 `json:"rev"`
	TextLen   int    `json:"textLen,omitempty"`
	ArgsLen   int    `json:"argsLen,omitempty"`
	ResultLen int    `json:"resultLen,omitempty"`
	DiffLen   int    `json:"diffLen,omitempty"`
}

// SubAgentTranscriptQuery is the runtime query DTO. The host wire package
// constructs it from wire parameters; it is not itself a wire type.
type SubAgentTranscriptQuery struct {
	Rev       uint64                 // committed top-level revision; zero requests a full sync
	Instance  uint64                 // digest instance belonging to the caller's view; zero is unknown
	Known     []SubAgentBlockVersion // bounded known tail, used only for append suffixes
	Cursor    string                 // immutable paging snapshot cursor
	PageBytes int                    // zero selects SubAgentTranscriptPageBytes
	WatchID   string                 // inspector-session identity used for pins and Release
	Pin       bool                   // acquire, renew or move this watcher's target pin
	Release   bool                   // release this watcher's pins/snapshots, never instance spools
	PinSeq    uint64                 // per-watch monotonically increasing request sequence
}

// SubAgentTranscriptBlock is one complete content block. In paged responses the
// four body fields carry absolute raw-byte offsets and fragment flags. Rev is the
// top-level digest revision at which this block last visibly changed.
type SubAgentTranscriptBlock struct {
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

	ImageMime   string `json:"imageMime,omitempty"`
	ImageBytes  int    `json:"imageBytes,omitempty"`
	Failed      bool   `json:"failed,omitempty"`
	Done        bool   `json:"done,omitempty"`
	ResultDone  bool   `json:"resultDone,omitempty"`
	Interrupted bool   `json:"interrupted,omitempty"`
	Tokens      int    `json:"tokens,omitempty"`
	More        bool   `json:"more,omitempty"`
	// Omitted means a spool failure/quota honestly discarded this block's body;
	// ordinary truncation never sets it. OmittedReason is at most 160 runes.
	Omitted       bool   `json:"omitted,omitempty"`
	OmittedReason string `json:"omittedReason,omitempty"`
	// LiveCapped marks a live prefix retained before an authoritative settle.
	// markDone preserves it; MessageEnd/ToolExecutionEnd replace and clear it.
	LiveCapped bool `json:"liveCapped,omitempty"`
}

// SubAgentTranscriptSnapshot is a query result. Its field order and JSON tags
// deliberately match the host wire result byte-for-byte. Blocks is always an array.
type SubAgentTranscriptSnapshot struct {
	ID          string                    `json:"id"`
	Instance    uint64                    `json:"instance,omitempty"`
	Description string                    `json:"description,omitempty"`
	Activity    string                    `json:"activity,omitempty"`
	Tokens      int                       `json:"tokens"`
	StartedAt   time.Time                 `json:"startedAt"`
	Rev         uint64                    `json:"rev"`
	Done        bool                      `json:"done,omitempty"`
	Unchanged   bool                      `json:"unchanged,omitempty"`
	Resync      bool                      `json:"resync,omitempty"`
	Blocks      []SubAgentTranscriptBlock `json:"blocks"`
	HasMore     bool                      `json:"hasMore,omitempty"`
	NextCursor  string                    `json:"nextCursor,omitempty"`
	Pinned      bool                      `json:"pinned,omitempty"`
}
