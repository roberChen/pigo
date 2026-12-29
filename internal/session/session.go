// Package session implements local JSONL session persistence and resume
// (US-024, #43). A session is stored as a single append-only JSONL file: the
// first line is a SessionHeader (schema version + metadata), and every
// subsequent line is one persisted message (user / assistant / toolResult),
// using the same "role"-discriminated encoding as agentcore.MessageList.
//
// The format is internally self-consistent and deliberately NOT wire-compatible
// with pi's session files (spec #16, session-format decision #5): pigo owns the schema
// and versions it via SessionHeader.Version so future migrations have a hook.
//
// A persisted session round-trips into an agentcore.AgentContext via Load, so a
// run can be resumed by feeding the reconstructed context to a fresh run and the
// transcript replays correctly in the REPL.
package session

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/perf"
)

// SchemaVersion is the current session file schema version. It is written into
// every SessionHeader and checked on read; an unknown (higher) version is a
// hard error so a newer file is never silently misread by an older binary.
//
// v2 adds the inline "compaction" message role (US-003): a compaction
// checkpoint persisted as one message line.
//
// v3 gives every persisted entry an id/parentId, forming a tree (US-005, #121)
// — the prerequisite for fork/clone/tree navigation. Each message line is
// wrapped as {"id","parentId","timestamp","message":{…}}. v1/v2 files (bare
// message lines) remain fully readable: readSession migrates them on load by
// synthesizing ids and chaining parentId to the previous entry, so old sessions
// still load and resume.
const SchemaVersion = 3

// maxSessionLineBytes is the single C9 limit for a complete physical session
// JSONL line (including its trailing newline), shared by readers and writers.
const maxSessionLineBytes = 64 << 20

// ErrSessionLineTooLarge reports a session line exceeding maxSessionLineBytes
// on read; ErrSessionEntryTooLarge reports a line that would exceed it on write.
var (
	ErrSessionLineTooLarge  = errors.New("session: line exceeds maxSessionLineBytes")
	ErrSessionEntryTooLarge = errors.New("session: entry exceeds maxSessionLineBytes")
)

// readJSONLine reads one physical JSONL line, counting the trailing newline.
// Oversized lines fail without returning any partial content.
func readJSONLine(br *bufio.Reader) ([]byte, bool, error) {
	var line []byte
	for {
		frag, err := br.ReadSlice('\n')
		if len(line)+len(frag) > maxSessionLineBytes {
			return nil, false, ErrSessionLineTooLarge
		}
		line = append(line, frag...)
		switch err {
		case nil:
			return trimLineEnd(line), true, nil
		case bufio.ErrBufferFull:
			continue
		case io.EOF:
			if len(line) == 0 {
				return nil, false, nil
			}
			return trimLineEnd(line), true, nil
		default:
			return nil, false, err
		}
	}
}

func trimLineEnd(line []byte) []byte {
	if n := len(line); n > 0 && line[n-1] == '\n' {
		line = line[:n-1]
	}
	if n := len(line); n > 0 && line[n-1] == '\r' {
		line = line[:n-1]
	}
	return line
}

// encodeSessionLines pre-encodes the header and every entry as complete
// physical lines (including the trailing newline) so every write path enforces
// the same Durable invariant before touching the target file.
func encodeSessionLines(header SessionHeader, entries []Entry) ([][]byte, error) {
	lines := make([][]byte, 0, len(entries)+1)
	encode := func(v any, what string) error {
		b, err := json.Marshal(v)
		if err != nil {
			return fmt.Errorf("session: encode %s: %w", what, err)
		}
		b = append(b, '\n')
		if len(b) > maxSessionLineBytes {
			return fmt.Errorf("%s (%d bytes): %w", what, len(b), ErrSessionEntryTooLarge)
		}
		lines = append(lines, b)
		return nil
	}
	if err := encode(header, "header"); err != nil {
		return nil, err
	}
	for i, e := range entries {
		if err := encode(e, fmt.Sprintf("entry[%d]", i)); err != nil {
			return nil, err
		}
	}
	return lines, nil
}

func writeEncodedLines(w io.Writer, lines [][]byte) error {
	for _, line := range lines {
		if _, err := w.Write(line); err != nil {
			return err
		}
	}
	return nil
}

// SessionHeader is the first line of a session file: schema version plus the
// metadata needed to list and resume a session without reading its messages.
type SessionHeader struct {
	// Version is the schema version (SchemaVersion at write time).
	Version int `json:"version"`
	// ID is the session identifier, also the file stem (see FileName).
	ID string `json:"id"`
	// CreatedAt is when the session file was created (RFC 3339, UTC).
	CreatedAt time.Time `json:"createdAt"`
	// UpdatedAt is when the session was last appended to.
	UpdatedAt time.Time `json:"updatedAt"`
	// Model / Provider record what the session ran against, for display and to
	// re-establish the run configuration on resume. Optional.
	Model    string `json:"model,omitempty"`
	Provider string `json:"provider,omitempty"`
	// SystemPrompt is the system prompt the session ran under. Persisted so the
	// resumed context is faithful. Optional.
	SystemPrompt string `json:"systemPrompt,omitempty"`
	// ParentSession is the id of the session this one was forked/cloned from
	// (US-006, #122). Empty for a session created from scratch. It records
	// lineage only; a fork is otherwise a fully independent session file.
	ParentSession string `json:"parentSession,omitempty"`
	// Cwd is the absolute working directory the session ran in, recorded so a
	// session can be attributed to a project (its stable project id derives from
	// this path). Used by /dream distillation to select the current project's
	// recent sessions (SPEC §5.3 / §11.3). Optional and additive: older schemas
	// omit it and still load; a session with an empty Cwd is treated as
	// unattributed and never matches a project-scoped distill.
	Cwd string `json:"cwd,omitempty"`
	// ContextFrom is the id of the session this one inherited its collapsed
	// context from (#480, "infinite context"). Empty when the session started
	// with no inherited checkpoint. Optional and additive: older schemas (v1/v2/v3)
	// omit it and still load.
	ContextFrom string `json:"contextFrom,omitempty"`
	// ContextWatermark is the message index up to which context was collapsed
	// into an inherited checkpoint (#480). Messages before this index live in the
	// checkpoint summary rather than the replayed transcript. Optional/additive.
	ContextWatermark int `json:"contextWatermark,omitempty"`
	// SubAgent names the custom agent / sub-agent tool that ran in this session.
	// Empty for a normal (top-level) conversation. A sub-agent session is a full
	// session — persisted exactly like any other, parented to the conversation
	// that dispatched it — but it is not a standalone conversation: it is hidden
	// from the resume listings and can only be continued by its parent agent.
	// Optional and additive: older schemas omit it and load as top-level.
	SubAgent string `json:"subAgent,omitempty"`
	// Title is the session's user-visible name (spec-acp-osc §3.12 / §4.5). It
	// is an additive v3 field: the schema version is unchanged and an older
	// reader simply ignores it. Title is owned exclusively by SetTitle and
	// SetTitleSeed — Save/SaveEntries never overwrite a persisted title — and a
	// rename never touches UpdatedAt, so listing order stays "recently used".
	Title string `json:"title,omitempty"`
}

// IsSubAgent reports whether this session belongs to a sub-agent run rather than
// a top-level conversation.
func (h SessionHeader) IsSubAgent() bool { return h.SubAgent != "" }

// ErrNotResumableSubAgent is returned by drivers when asked to resume a
// sub-agent session directly. Such a session is part of its parent conversation;
// the parent agent continues it through its sub-agent tool instead.
var ErrNotResumableSubAgent = errors.New("this is a sub-agent session: continue it from the parent agent instead of resuming it directly")

// Entry wraps one persisted message with the tree metadata introduced in schema
// v3 (US-005, #121): a stable ID plus the ParentID it descends from. A linear
// session is the degenerate tree where every entry's ParentID is the previous
// entry's ID; the first entry has an empty ParentID (a root). The wrapper is
// what lets a session fork/clone later — PathToLeaf walks the ParentID chain to
// reconstruct the linear conversation feeding any leaf.
type Entry struct {
	// ID is this entry's stable identifier (see newEntryID). Unique within a file.
	ID string
	// ParentID is the ID this entry descends from; empty for a root entry.
	ParentID string
	// Timestamp is when the entry was persisted (RFC 3339, UTC).
	Timestamp time.Time
	// Message is the wrapped agent message (user / assistant / toolResult / …).
	Message agentcore.Message
}

// entryWire is the on-disk JSON shape of an Entry: the message is carried as a
// raw object so it round-trips through MessageList's role-discriminated decoder
// (agentcore.Message is a sealed interface with no default unmarshaler).
type entryWire struct {
	ID        string          `json:"id"`
	ParentID  string          `json:"parentId,omitempty"`
	Timestamp time.Time       `json:"timestamp"`
	Message   json.RawMessage `json:"message"`
}

// MarshalJSON emits the entry as {"id","parentId","timestamp","message":{…}}.
func (e Entry) MarshalJSON() ([]byte, error) {
	mb, err := json.Marshal(e.Message)
	if err != nil {
		return nil, fmt.Errorf("session: encode entry message: %w", err)
	}
	return json.Marshal(entryWire{ID: e.ID, ParentID: e.ParentID, Timestamp: e.Timestamp, Message: mb})
}

// UnmarshalJSON decodes an entry line, decoding the inner message with the same
// discriminated logic as agentcore.MessageList (by wrapping it in a one-element
// array).
func (e *Entry) UnmarshalJSON(data []byte) error {
	var w entryWire
	if err := json.Unmarshal(data, &w); err != nil {
		return err
	}
	e.ID = w.ID
	e.ParentID = w.ParentID
	e.Timestamp = w.Timestamp
	if len(w.Message) == 0 {
		return fmt.Errorf("session: entry missing message")
	}
	var one agentcore.MessageList
	if err := json.Unmarshal([]byte("["+string(w.Message)+"]"), &one); err != nil {
		return fmt.Errorf("session: decode entry message: %w", err)
	}
	if len(one) != 1 {
		return fmt.Errorf("session: entry decoded to %d messages, want 1", len(one))
	}
	e.Message = one[0]
	return nil
}

// newEntryID returns a fresh 8-hex-character entry id (4 random bytes). This
// mirrors pi's generateEntryId (uuidv7().slice(-8)) in width; pigo does not need
// the time-ordering of uuidv7 because entry order is already given by the
// ParentID chain, so a simple random id suffices and collisions within a single
// file are astronomically unlikely.
func newEntryID() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand.Read never fails in practice; fall back to a timestamp-derived
		// id so a session write never aborts on this path.
		return fmt.Sprintf("%08x", time.Now().UnixNano()&0xffffffff)
	}
	return hex.EncodeToString(b[:])
}

// PathToLeaf walks the ParentID chain from the entry identified by leafID back
// to its root and returns the entries in root→leaf order — the linear
// conversation that feeds the given leaf (US-005 acceptance criterion c). An
// empty leafID (or an unknown one) yields nil. If the chain references a missing
// parent the walk stops at the last resolvable ancestor rather than failing, so
// a partially corrupt file still yields the recoverable prefix.
func PathToLeaf(entries []Entry, leafID string) []Entry {
	if leafID == "" {
		return nil
	}
	byID := make(map[string]Entry, len(entries))
	for _, e := range entries {
		byID[e.ID] = e
	}
	var rev []Entry
	seen := make(map[string]bool, len(entries))
	for id := leafID; id != ""; {
		e, ok := byID[id]
		if !ok || seen[id] {
			break // missing parent or a cycle: stop at the last good ancestor
		}
		seen[id] = true
		rev = append(rev, e)
		id = e.ParentID
	}
	// rev is leaf→root; reverse to root→leaf.
	for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
		rev[i], rev[j] = rev[j], rev[i]
	}
	return rev
}

// FileName returns the on-disk file name for a session id (id + ".jsonl").
func FileName(id string) string { return id + ".jsonl" }

// MaxIDLen caps a session id, in bytes (the allowed alphabet is ASCII, so this
// is also its rune length).
const MaxIDLen = 128

// ValidateID reports whether id is a safe session identifier (spec-acp-osc
// §4.5). A session id becomes a file name inside the store directory and is
// also accepted from remote clients (ACP's sessionId), so it must never be able
// to name anything outside the store: it has to be non-empty, at most MaxIDLen
// bytes, made only of [A-Za-z0-9._-], and free of the "." / ".." / ".."
// substring forms that a path join would resolve as a directory step.
// NewID always produces a valid id.
func ValidateID(id string) error {
	if id == "" {
		return fmt.Errorf("session: session id must not be empty")
	}
	if len(id) > MaxIDLen {
		return fmt.Errorf("session: session id is %d bytes, longer than the %d-byte limit", len(id), MaxIDLen)
	}
	if id == "." || id == ".." || strings.Contains(id, "..") {
		return fmt.Errorf("session: session id %q is not a valid name", id)
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '.', c == '_', c == '-':
		default:
			return fmt.Errorf("session: session id %q contains the invalid character %q", id, string(c))
		}
	}
	return nil
}

// TreeLine pairs one entry with its rendered display line, so a caller can print
// the tree AND map a 1-based selection index back to the entry it refers to (the
// slice order is the render order — a stable pre-order DFS). See RenderTreeLines.
type TreeLine struct {
	Entry Entry
	Text  string
}

// RenderTreeLines renders the entry forest as human-readable lines for a pure
// line REPL — no TUI, no cursor control (US-007, #123). Each entry becomes one
// line with ├─/└─ connectors showing structure; the entry whose id == leafID is
// tagged "← current" so the active branch is obvious. Roots (entries with an
// empty or dangling ParentID) anchor the forest; children are ordered by
// timestamp then id for stable output. The returned slice is in render order, so
// element i corresponds to the i-th printed line (and 1-based selector n → [n-1]).
func RenderTreeLines(entries []Entry, leafID string) []TreeLine {
	present := make(map[string]bool, len(entries))
	for _, e := range entries {
		present[e.ID] = true
	}
	childrenOf := make(map[string][]Entry, len(entries))
	var roots []Entry
	for _, e := range entries {
		if e.ParentID == "" || !present[e.ParentID] {
			roots = append(roots, e)
		} else {
			childrenOf[e.ParentID] = append(childrenOf[e.ParentID], e)
		}
	}
	sortEntries(roots)
	for k := range childrenOf {
		sortEntries(childrenOf[k])
	}

	var lines []TreeLine
	var walk func(e Entry, prefix string, isRoot, isLast bool)
	walk = func(e Entry, prefix string, isRoot, isLast bool) {
		connector := ""
		if !isRoot {
			if isLast {
				connector = "└─ "
			} else {
				connector = "├─ "
			}
		}
		marker := ""
		if e.ID == leafID {
			marker = "  ← current"
		}
		lines = append(lines, TreeLine{Entry: e, Text: prefix + connector + entrySummary(e) + marker})

		childPrefix := prefix
		if !isRoot {
			if isLast {
				childPrefix += "   "
			} else {
				childPrefix += "│  "
			}
		}
		kids := childrenOf[e.ID]
		for i, k := range kids {
			walk(k, childPrefix, false, i == len(kids)-1)
		}
	}
	for i, r := range roots {
		walk(r, "", true, i == len(roots)-1)
	}
	return lines
}

// sortEntries orders entries by timestamp, breaking ties by id so the render is
// deterministic even when entries share a timestamp (common within one turn).
func sortEntries(es []Entry) {
	sort.SliceStable(es, func(i, j int) bool {
		if !es[i].Timestamp.Equal(es[j].Timestamp) {
			return es[i].Timestamp.Before(es[j].Timestamp)
		}
		return es[i].ID < es[j].ID
	})
}

// entrySummary renders a one-line, role-tagged preview of an entry's message for
// the tree display (a full message would wrap and ruin the ASCII structure).
func entrySummary(e Entry) string {
	switch m := e.Message.(type) {
	case agentcore.UserMessage:
		return "user: " + treeOneLine(agentcore.ContentToText(m.Content))
	case agentcore.AssistantMessage:
		text := treeOneLine(agentcore.ContentToText(m.Content))
		calls := m.ToolCalls()
		if len(calls) > 0 {
			names := make([]string, len(calls))
			for i, c := range calls {
				names[i] = c.Name
			}
			tools := "[→ " + strings.Join(names, ", ") + "]"
			if text != "" {
				return "assistant: " + text + " " + tools
			}
			return "assistant " + tools
		}
		return "assistant: " + text
	case agentcore.ToolResultMessage:
		return "tool result: " + treeOneLine(agentcore.ContentToText(m.Content))
	case agentcore.CompactionMessage:
		return "compaction: " + treeOneLine(m.Text())
	default:
		return e.Message.Role()
	}
}

// treeOneLine collapses a possibly multi-line message into a single trimmed,
// truncated line so tree rows stay on one physical line.
func treeOneLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i] + " …"
	}
	const max = 72
	if len(s) > max {
		s = s[:max] + " …"
	}
	return s
}

// NewID returns a time-ordered session id: a UTC timestamp stem that sorts
// lexicographically by creation time (e.g. "20260710-142530-000123-a1b2c3d4").
// The random suffix prevents concurrent sessions in the same microsecond from
// sharing a file, including sub-agents created by different parent sessions.
func NewID(now time.Time) string {
	return fmt.Sprintf("%s-%06d-%s", now.UTC().Format("20060102-150405"), now.UTC().Nanosecond()/1000%1_000_000, newEntryID())
}

// DefaultDir returns the default session store directory: $PIGO_HOME/sessions,
// or ~/.pigo/sessions when PIGO_HOME is unset. An empty string is returned when
// the home directory cannot be resolved and no override is set.
func DefaultDir() string {
	if dir := os.Getenv("PIGO_HOME"); dir != "" {
		return filepath.Join(dir, "sessions")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".pigo", "sessions")
}

// OpenDefaultStore opens (creating if needed) the default session store. It is
// the shared seam for every driver and for the sub-agent tools, which persist
// their child sessions in the same store as top-level conversations.
func OpenDefaultStore() (*Store, error) {
	dir := DefaultDir()
	if dir == "" {
		return nil, fmt.Errorf("session: cannot resolve the default store directory")
	}
	return NewStore(dir)
}

// Store persists sessions as JSONL files under a directory (typically
// ~/.pigo/sessions). The zero value is unusable; construct with NewStore.
//
// Every write goes through one global, non-reentrant mutex (mu). A per-id lock
// was rejected on purpose: Fork touches two ids (source and destination) and
// would have to fix a lock order, while a single lock also makes "read the
// current header, merge Title/Cwd, write" one atomic step — which is what lets
// a concurrent rename (SetTitle) and a run's persistence (AppendBranch / Save)
// linearize instead of overwriting each other (spec-acp-osc §4.5).
//
// The convention every method follows: a public write method validates its
// arguments, takes mu, and calls the corresponding ...Locked helper; the
// helpers assume the lock is already held, so they never take it again (that is
// what keeps Append -> appendLocked -> saveLocked from self-deadlocking). Pure
// reads (Load*, Preview, Exists, List, Summaries) read outside the lock: a
// session file is replaced by an atomic rename, so a reader never sees a partial
// file, and listing does not need a consistent snapshot across files.
type Store struct {
	dir string
	mu  sync.Mutex
}

// NewStore returns a Store rooted at dir, creating the directory if needed.
func NewStore(dir string) (*Store, error) {
	if dir == "" {
		return nil, fmt.Errorf("session: store dir must not be empty")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("session: create store dir: %w", err)
	}
	return &Store{dir: dir}, nil
}

// Dir returns the store's root directory.
func (s *Store) Dir() string { return s.dir }

// path returns the on-disk path for a session id. Every caller validates the id
// first (ValidateID), so the join can never step outside the store directory.
func (s *Store) path(id string) string { return filepath.Join(s.dir, FileName(id)) }

// Exists reports whether a session file for id is on disk. A session that ran no
// turn has no file at all (message persistence is what creates one), so callers
// offering a way back to a session — the exit hint both front-ends print — check
// this first instead of advertising a command that would only fail. An id that
// is not a safe session id is not a session this store holds.
func (s *Store) Exists(id string) bool {
	if s == nil || ValidateID(id) != nil {
		return false
	}
	fi, err := os.Stat(s.path(id))
	return err == nil && fi.Mode().IsRegular()
}

// Save writes header and messages to a session file, overwriting any existing
// file for the same id. The header's Version is forced to SchemaVersion;
// CreatedAt/UpdatedAt are left as the caller set them. Save is the whole-session
// write; Append adds messages to an existing file.
//
// For an existing file the persisted Title and Cwd win (spec-acp-osc §4.5): the
// title is owned by SetTitle/SetTitleSeed, and a non-empty persisted Cwd is
// never rolled back by a stale header copy. The merge and the write happen
// inside one hold of the store's write lock, so a rename that lands concurrently
// is linearized either before or after this write, never lost.
func (s *Store) Save(header SessionHeader, messages agentcore.MessageList) error {
	if err := ValidateID(header.ID); err != nil {
		return fmt.Errorf("session: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveLocked(header, messages)
}

// saveLocked is Save with the lock already held: merge the persisted Title/Cwd,
// then write.
func (s *Store) saveLocked(header SessionHeader, messages agentcore.MessageList) error {
	header, err := s.mergeHeaderLocked(header)
	if err != nil {
		return err
	}
	return s.writeSessionLocked(header, messages)
}

// writeSessionLocked writes header+messages without touching the persisted
// Title/Cwd (the caller already merged). The caller holds the write lock.
func (s *Store) writeSessionLocked(header SessionHeader, messages agentcore.MessageList) error {
	header.Version = SchemaVersion
	return s.atomicWrite(header.ID, func(w io.Writer) error {
		return writeSession(w, header, messages)
	})
}

// SaveEntries writes header plus the given entries verbatim — preserving each
// entry's id/parentId — to a session file, overwriting any existing file for
// header.ID. Unlike Save (which generates fresh ids and a linear chain from a
// MessageList), SaveEntries persists an already-known tree, which is what Fork
// needs: it copies a path of existing entries into a new session file without
// disturbing their identifiers. The header's Version is forced to SchemaVersion.
// The persisted Title/Cwd rules are the same as Save's.
func (s *Store) SaveEntries(header SessionHeader, entries []Entry) error {
	if err := ValidateID(header.ID); err != nil {
		return fmt.Errorf("session: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveEntriesLocked(header, entries)
}

// saveEntriesLocked is SaveEntries with the lock already held.
func (s *Store) saveEntriesLocked(header SessionHeader, entries []Entry) error {
	header, err := s.mergeHeaderLocked(header)
	if err != nil {
		return err
	}
	return s.writeEntriesLocked(header, entries)
}

// writeEntriesLocked writes header+entries verbatim without re-reading the
// persisted header. The caller holds the write lock.
func (s *Store) writeEntriesLocked(header SessionHeader, entries []Entry) error {
	header.Version = SchemaVersion
	return s.atomicWrite(header.ID, func(w io.Writer) error {
		return writeSessionEntries(w, header, entries)
	})
}

// mergeHeaderLocked applies the Title/Cwd ownership rules against the header
// currently on disk (spec-acp-osc §4.5, R3-06). The caller holds the write lock,
// so the read and the write it precedes are one atomic step.
func (s *Store) mergeHeaderLocked(in SessionHeader) (SessionHeader, error) {
	persisted, err := s.persistedHeaderLocked(in.ID)
	if err != nil {
		return in, err
	}
	return mergeHeader(in, persisted), nil
}

// persistedHeaderLocked returns the header currently on disk for id, or nil when
// there is no file yet. The caller holds the write lock.
//
// The one error it passes through is a header that names a *different* session:
// such a file is not this id's to overwrite (spec-acp-osc §4.5 — a header/stem
// mismatch is refused on write as well as on read), so Save and SaveEntries fail
// instead of silently replacing a forged or copied file. Any other read failure
// (no JSON header, missing version, a schema newer than we know, a truncated
// file) still reports nil, so the write repairs the damaged file rather than
// stranding the session on one corrupt line.
func (s *Store) persistedHeaderLocked(id string) (*SessionHeader, error) {
	h, err := s.loadHeader(id)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		var mismatch *headerMismatchError
		if errors.As(err, &mismatch) {
			return nil, err
		}
		return nil, nil
	}
	return &h, nil
}

// mergeHeader applies the Title and Cwd ownership rules:
//
//   - Title belongs to SetTitle/SetTitleSeed. For an existing file the persisted
//     title wins unconditionally — the incoming header's Title is ignored, even
//     when it is non-empty — so a stale header copy held by a running turn can
//     never roll back a rename. A brand-new file keeps the incoming title.
//   - Cwd is "persisted non-empty wins": a non-empty persisted Cwd is kept
//     whatever the input says, and the input's non-empty Cwd is adopted only
//     when the persisted one is empty (an old session that never recorded it).
//     Both empty stays empty.
//   - Every other field is taken from the input, unchanged.
func mergeHeader(in SessionHeader, persisted *SessionHeader) SessionHeader {
	if persisted == nil {
		return in
	}
	in.Title = persisted.Title
	if persisted.Cwd != "" {
		in.Cwd = persisted.Cwd
	}
	return in
}

// atomicWrite writes a session file for id by streaming through write into a
// temp file and atomically renaming it into place, so a concurrent reader never
// sees a half-written file. It is the shared write plumbing behind Save and
// SaveEntries.
func (s *Store) atomicWrite(id string, write func(w io.Writer) error) error {
	start := time.Now()
	var written int64
	defer func() {
		perf.RecordN("session.write", time.Since(start), int(written))
		if written > 0 {
			perf.SetGauge("session.bytes", written)
		}
	}()
	// One unique temp file per write (os.CreateTemp appends a random suffix to
	// "<id>.*.tmp"). A fixed "<id>.jsonl.tmp" name would let two writers — a
	// rename racing a turn's persist — truncate each other's half-written
	// file; the unique name plus the atomic rename is what makes concurrent
	// writers safe.
	f, err := os.CreateTemp(s.dir, id+".*.tmp")
	if err != nil {
		return fmt.Errorf("session: create temp file in %s: %w", s.dir, err)
	}
	tmp := f.Name()
	// Keep the long-standing readability of a session file (CreateTemp's 0600
	// would make existing files suddenly owner-only).
	if err := f.Chmod(0o644); err != nil {
		f.Close()
		os.Remove(tmp)
		return fmt.Errorf("session: chmod %s: %w", tmp, err)
	}
	bw := bufio.NewWriter(f)
	w := &countingWriter{w: bw, n: &written}
	if err := write(w); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := bw.Flush(); err != nil {
		f.Close()
		os.Remove(tmp)
		return fmt.Errorf("session: flush %s: %w", tmp, err)
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("session: close %s: %w", tmp, err)
	}
	// Atomic replace so a reader never sees a half-written file.
	if err := os.Rename(tmp, s.path(id)); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("session: commit %s: %w", id, err)
	}
	return nil
}

// countingWriter forwards writes to w and adds their size to n, so a session
// write can report how many bytes it rewrote (the whole file, every turn).
type countingWriter struct {
	w io.Writer
	n *int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	*c.n += int64(n)
	return n, err
}

// writeSession emits the header line followed by one entry line per message.
// Each message is wrapped in an Entry: ids are generated fresh and ParentID is
// chained to the previous entry so a linear session is persisted as a linear
// tree (schema v3). The chain is what PathToLeaf later walks.
func writeSession(w io.Writer, header SessionHeader, messages agentcore.MessageList) error {
	now := time.Now().UTC()
	entries := make([]Entry, 0, len(messages))
	parentID := ""
	for _, m := range messages {
		e := Entry{ID: newEntryID(), ParentID: parentID, Timestamp: now, Message: m}
		entries = append(entries, e)
		parentID = e.ID
	}
	return writeSessionEntries(w, header, entries)
}

// writeSessionEntries emits the header line followed by the given entries
// verbatim, preserving their ids and parentIds. It is the whole-tree counterpart
// to writeSession (which synthesizes a fresh linear chain from a MessageList).
func writeSessionEntries(w io.Writer, header SessionHeader, entries []Entry) error {
	lines, err := encodeSessionLines(header, entries)
	if err != nil {
		return err
	}
	return writeEncodedLines(w, lines)
}

// Load reads a session file and returns its header and messages. It validates
// the schema version (an unknown version is rejected) and decodes each entry
// line, returning the messages in file order (root→leaf for a linear session).
// Old v1/v2 files (bare message lines) are migrated transparently. Load is the
// linear view; LoadEntries exposes the id/parentId tree metadata.
func (s *Store) Load(id string) (SessionHeader, agentcore.MessageList, error) {
	header, entries, err := s.LoadEntries(id)
	if err != nil {
		return SessionHeader{}, nil, err
	}
	msgs := make(agentcore.MessageList, len(entries))
	for i, e := range entries {
		msgs[i] = e.Message
	}
	return header, msgs, nil
}

// LoadEntries reads a session file and returns its header plus the tree entries
// (id/parentId + message) in file order. v1/v2 files are migrated on load:
// every bare message line is wrapped in an Entry with a synthesized id and its
// ParentID chained to the previous entry, so old sessions load and resume
// exactly as they did before (US-005 acceptance criterion b/d).
func (s *Store) LoadEntries(id string) (SessionHeader, []Entry, error) {
	if err := ValidateID(id); err != nil {
		return SessionHeader{}, nil, fmt.Errorf("session: %w", err)
	}
	return s.loadEntriesLocked(id)
}

// loadEntriesLocked reads a session's header and entries. The "Locked" suffix
// marks it as a helper the write lock's owner calls; it takes no lock itself,
// and reads are safe without one (files are replaced by an atomic rename). It
// rejects a file whose header names a different session than its file name —
// a forged or copied header must never be able to stand in for another session.
func (s *Store) loadEntriesLocked(id string) (SessionHeader, []Entry, error) {
	f, err := os.Open(s.path(id))
	if err != nil {
		return SessionHeader{}, nil, fmt.Errorf("session: open %s: %w", id, err)
	}
	defer f.Close()
	header, entries, err := readSession(f)
	if err != nil {
		return SessionHeader{}, nil, err
	}
	if err := checkHeaderID(id, header); err != nil {
		return SessionHeader{}, nil, err
	}
	return header, entries, nil
}

// headerMismatchError is the "a file's header names a different session than
// its file name" failure. It is a type (not a bare string) so the write paths
// can tell it apart from a damaged file: spec-acp-osc §4.5 requires a mismatch
// to be refused on *both* read and write, while an unparseable file may still be
// repaired by overwriting it.
type headerMismatchError struct {
	// Stem is the session id the file name encodes.
	Stem string
	// HeaderID is the id the file's own header carries.
	HeaderID string
}

func (e *headerMismatchError) Error() string {
	return fmt.Sprintf("session: %s holds a header for a different session (%q)", e.Stem, e.HeaderID)
}

// checkHeaderID verifies that a file's header identifies the session its file
// name does. An empty header id is tolerated for pre-v3 fixtures that omitted
// it; anything else must match exactly.
func checkHeaderID(stem string, header SessionHeader) error {
	if header.ID != "" && header.ID != stem {
		return &headerMismatchError{Stem: stem, HeaderID: header.ID}
	}
	return nil
}

// readSession decodes a session stream: header line first, then entries. For
// schema v3 each line is an Entry ({id,parentId,timestamp,message}). For older
// v1/v2 files each line is a bare message; readSession migrates them by
// synthesizing ids and chaining parentId to the previous entry.
func readSession(r io.Reader) (SessionHeader, []Entry, error) {
	br := bufio.NewReader(r)
	rawHeader, ok, err := readJSONLine(br)
	if err != nil {
		return SessionHeader{}, nil, fmt.Errorf("session: read header: %w", err)
	}
	if !ok {
		return SessionHeader{}, nil, fmt.Errorf("session: empty file (no header)")
	}
	var header SessionHeader
	if err := json.Unmarshal(rawHeader, &header); err != nil {
		return SessionHeader{}, nil, fmt.Errorf("session: parse header: %w", err)
	}
	if header.Version == 0 {
		return SessionHeader{}, nil, fmt.Errorf("session: header missing version")
	}
	if header.Version > SchemaVersion {
		return SessionHeader{}, nil, fmt.Errorf("session: file schema version %d newer than supported %d", header.Version, SchemaVersion)
	}
	// v3+ lines are wrapped entries; v1/v2 lines are bare messages that we migrate.
	wrapped := header.Version >= 3

	var entries []Entry
	parentID := ""
	for line := 2; ; line++ {
		raw, ok, rerr := readJSONLine(br)
		if rerr != nil {
			return SessionHeader{}, nil, fmt.Errorf("session: read entry line %d: %w", line, rerr)
		}
		if !ok {
			break
		}
		if len(strings.TrimSpace(string(raw))) == 0 {
			continue // tolerate blank lines
		}
		var e Entry
		if wrapped {
			if err := json.Unmarshal(raw, &e); err != nil {
				return SessionHeader{}, nil, fmt.Errorf("session: parse entry line %d: %w", line, err)
			}
		} else {
			// Migrate a bare v1/v2 message line: reuse MessageList's discriminated
			// decoding, then synthesize the tree metadata (id + parentId chain).
			var one agentcore.MessageList
			if err := json.Unmarshal([]byte("["+string(raw)+"]"), &one); err != nil {
				return SessionHeader{}, nil, fmt.Errorf("session: parse message line %d: %w", line, err)
			}
			if len(one) != 1 {
				return SessionHeader{}, nil, fmt.Errorf("session: message line %d decoded to %d messages, want 1", line, len(one))
			}
			e = Entry{ID: newEntryID(), ParentID: parentID, Timestamp: header.UpdatedAt, Message: one[0]}
		}
		entries = append(entries, e)
		parentID = e.ID
	}
	return header, entries, nil
}

// List returns the headers of all sessions in the store — including sub-agent
// sessions — sorted by UpdatedAt descending (most recently used first). Files
// that fail to parse are skipped rather than failing the whole listing, so one
// corrupt session does not hide the rest. Callers that present conversations to
// the user want ListResumable instead.
func (s *Store) List() ([]SessionHeader, error) {
	headers, err := s.allHeaders()
	if err != nil {
		return nil, err
	}
	return headers, nil
}

// ListResumable returns the top-level conversations, newest first: everything
// List returns except sub-agent sessions. A sub-agent session is part of its
// parent conversation, so resuming it on its own would be a dangling half of a
// conversation; the parent agent continues it through the sub-agent tool
// instead.
func (s *Store) ListResumable() ([]SessionHeader, error) {
	headers, err := s.allHeaders()
	if err != nil {
		return nil, err
	}
	out := headers[:0]
	for _, h := range headers {
		if !h.IsSubAgent() {
			out = append(out, h)
		}
	}
	return out, nil
}

// allHeaders reads and sorts every session header in the store.
func (s *Store) allHeaders() ([]SessionHeader, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, fmt.Errorf("session: read store dir: %w", err)
	}
	var headers []SessionHeader
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		id := strings.TrimSuffix(e.Name(), ".jsonl")
		// A file whose stem is not a safe session id (a hand-edited name, a temp
		// file, an encoding artefact) is not a session this store addresses, so
		// listing skips it rather than surfacing an id no method would accept.
		if err := ValidateID(id); err != nil {
			continue
		}
		h, err := s.loadHeader(id)
		if err != nil {
			continue // skip unreadable/corrupt session
		}
		headers = append(headers, h)
	}
	sort.Slice(headers, func(i, j int) bool {
		return headers[i].UpdatedAt.After(headers[j].UpdatedAt)
	})
	return headers, nil
}

// SessionSummary is one row of a session-restore listing: the stored header
// plus a one-line preview of the conversation's first prompt, so a user can
// recognize a session before resuming it.
type SessionSummary struct {
	Header  SessionHeader
	Preview string
}

// Summaries describes the stored sessions, most recently updated first, each
// with its first-prompt preview. A limit <= 0 lists every session; otherwise
// only the newest limit are described. Unreadable sessions are skipped, exactly
// like List.
func (s *Store) Summaries(limit int) ([]SessionSummary, error) {
	headers, err := s.ListResumable()
	if err != nil {
		return nil, err
	}
	if limit > 0 && len(headers) > limit {
		headers = headers[:limit]
	}
	out := make([]SessionSummary, 0, len(headers))
	for _, h := range headers {
		out = append(out, SessionSummary{Header: h, Preview: s.Preview(h.ID)})
	}
	return out, nil
}

// Preview returns the first non-empty user prompt of a session collapsed onto
// one line, or "" when the session holds no user message. The scan stops at
// that message, so describing a session costs a few lines of I/O instead of a
// full transcript read even when the conversation is large.
func (s *Store) Preview(id string) string {
	if ValidateID(id) != nil {
		return ""
	}
	f, err := os.Open(s.path(id))
	if err != nil {
		return ""
	}
	defer f.Close()
	br := bufio.NewReader(f)
	rawHeader, ok, err := readJSONLine(br)
	if err != nil || !ok {
		return ""
	}
	var header SessionHeader
	if err := json.Unmarshal(rawHeader, &header); err != nil {
		return ""
	}
	// The same header/stem check every other read path makes (loadHeader,
	// loadEntriesLocked): a file whose header names another session has no
	// preview for this id, so it reads as empty rather than leaking the other
	// session's first prompt into a listing row (spec-acp-osc §4.5).
	if err := checkHeaderID(id, header); err != nil {
		return ""
	}
	// v3+ lines are wrapped entries; v1/v2 lines are bare messages (see
	// readSession). Decode whichever this file uses so old sessions preview too.
	wrapped := header.Version >= 3
	for {
		raw, ok, rerr := readJSONLine(br)
		if rerr != nil || !ok {
			break
		}
		if len(strings.TrimSpace(string(raw))) == 0 {
			continue
		}
		var msg agentcore.Message
		if wrapped {
			var e Entry
			if err := json.Unmarshal(raw, &e); err != nil {
				continue
			}
			msg = e.Message
		} else {
			var one agentcore.MessageList
			if err := json.Unmarshal([]byte("["+string(raw)+"]"), &one); err != nil || len(one) != 1 {
				continue
			}
			msg = one[0]
		}
		if u, ok := msg.(agentcore.UserMessage); ok {
			if text := oneLine(agentcore.ContentToText(u.Content)); text != "" {
				return text
			}
		}
	}
	return ""
}

// oneLine collapses runs of whitespace (including newlines) into single spaces
// and trims the result, so a multi-line prompt fits on one listing row.
func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// loadHeader reads only the header line of a session file (cheap for listing).
// An id that is not a safe session id is an error, so no listing or write path
// can be talked into touching a file outside the store.
func (s *Store) loadHeader(id string) (SessionHeader, error) {
	if err := ValidateID(id); err != nil {
		return SessionHeader{}, fmt.Errorf("session: %w", err)
	}
	f, err := os.Open(s.path(id))
	if err != nil {
		return SessionHeader{}, err
	}
	defer f.Close()
	raw, ok, err := readJSONLine(bufio.NewReader(f))
	if err != nil {
		return SessionHeader{}, err
	}
	if !ok {
		return SessionHeader{}, fmt.Errorf("session: empty file")
	}
	var header SessionHeader
	if err := json.Unmarshal(raw, &header); err != nil {
		return SessionHeader{}, err
	}
	if header.Version == 0 {
		return SessionHeader{}, fmt.Errorf("session: missing version")
	}
	if err := checkHeaderID(id, header); err != nil {
		return SessionHeader{}, err
	}
	return header, nil
}

// LoadHeader reads only the header line of a session. It is the cheap "who is
// this session?" lookup: a caller that must know the model, the parent or the
// sub-agent name does not have to replay the transcript.
func (s *Store) LoadHeader(id string) (SessionHeader, error) {
	return s.loadHeader(id)
}

// Append adds messages to an existing session file and bumps its UpdatedAt to
// updatedAt. It is the incremental-persistence primitive: a driver that wants to
// grow a session turn-by-turn appends only the newly produced messages rather
// than rewriting the whole file itself. If the session does not exist it is an
// error — use Save to create one first.
//
// Because the header lives on the first line and JSONL is otherwise
// append-only, updating UpdatedAt requires rewriting the file; Append does a
// load-modify-save under the hood, which is simple and correct for the session
// sizes pigo produces.
func (s *Store) Append(id string, updatedAt time.Time, messages agentcore.MessageList) error {
	if err := ValidateID(id); err != nil {
		return fmt.Errorf("session: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.appendLocked(id, updatedAt, messages)
}

// appendLocked is Append with the lock held: load, append, rewrite. The header
// it writes back is the one it just read from the file, so the Title/Cwd merge
// is a no-op — but going through writeSessionLocked keeps one write path.
func (s *Store) appendLocked(id string, updatedAt time.Time, messages agentcore.MessageList) error {
	// Append round-trips the whole file (load-modify-save), so its cost is
	// proportional to the session's length. It runs once per turn, not per delta,
	// but with a long history it is a visible part of a short reply's latency —
	// /perf's session.append / session.write rows quantify it.
	start := time.Now()
	defer func() { perf.Record("session.append", time.Since(start)) }()
	header, entries, err := s.loadEntriesLocked(id)
	if err != nil {
		return err
	}
	existing := make(agentcore.MessageList, len(entries))
	for i, e := range entries {
		existing[i] = e.Message
	}
	header.UpdatedAt = updatedAt
	existing = append(existing, messages...)
	return s.writeSessionLocked(header, existing)
}

// AppendBranch appends messages as a chain descending from parentLeafID,
// preserving every existing entry — and therefore any other branches — in the
// session file (US-007, #123). It is the tree-aware counterpart to Append (which
// rewrites the file as a single linear chain): where Append flattens, AppendBranch
// grows the on-disk tree, so switching the active leaf to a historical entry and
// continuing produces a real sibling branch rather than truncating history.
//
// Each message becomes a fresh entry (new id, ParentID chained to the previous
// one, first chained to parentLeafID). An empty parentLeafID roots the new chain.
// header (Version forced to SchemaVersion, UpdatedAt as the caller set it) is
// rewritten as line 1. It returns the id of the new leaf — the last appended
// entry — so the caller can track the active branch. If the session file does not
// yet exist it is created (the fresh-session first-turn case).
func (s *Store) AppendBranch(header SessionHeader, parentLeafID string, messages agentcore.MessageList) (string, error) {
	if err := ValidateID(header.ID); err != nil {
		return "", fmt.Errorf("session: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.appendBranchLocked(header, parentLeafID, messages)
}

// appendBranchLocked is AppendBranch with the lock held. The read of the
// existing tree, the Title/Cwd merge and the write are one atomic step, so a
// concurrent SetTitle can never be overwritten by this append (and vice versa).
func (s *Store) appendBranchLocked(header SessionHeader, parentLeafID string, messages agentcore.MessageList) (string, error) {
	var (
		entries   []Entry
		persisted *SessionHeader
	)
	if h, existing, err := s.loadEntriesLocked(header.ID); err == nil {
		entries = existing
		persisted = &h
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	header = mergeHeader(header, persisted)
	now := time.Now().UTC()
	parent := parentLeafID
	leaf := parentLeafID
	for _, m := range messages {
		e := Entry{ID: newEntryID(), ParentID: parent, Timestamp: now, Message: m}
		entries = append(entries, e)
		parent = e.ID
		leaf = e.ID
	}
	if err := s.writeEntriesLocked(header, entries); err != nil {
		return "", err
	}
	return leaf, nil
}

// Fork creates a new session whose contents are the linear path from the root
// down to leafID in the source session, copied verbatim (each entry keeps its
// id/parentId). The new session gets a fresh id (derived from now) and its
// header carries ParentSession = sourceID so the lineage is recorded. It returns
// the new session's header and its entries.
//
// This is the primitive behind /fork and /clone (US-006, #122):
//
//   - /clone passes the current leaf id → the entire current conversation is
//     duplicated into an independent session (position "at").
//   - /fork passes a historical user message's PARENT id → the new session holds
//     everything up to but excluding that message, so the user re-prompts from
//     that point on a fresh branch (position "before").
//
// Because the copy lands in a brand-new file, appending to either the source or
// the fork never touches the other — the two branches are fully isolated. An
// empty leafID copies nothing but the header (an empty new session rooted at the
// source), which is the correct behavior for forking before the very first
// message.
func (s *Store) Fork(sourceID, leafID string, now time.Time) (SessionHeader, []Entry, error) {
	if err := ValidateID(sourceID); err != nil {
		return SessionHeader{}, nil, fmt.Errorf("session: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.forkLocked(sourceID, leafID, now)
}

// forkLocked is Fork with the lock held. One global lock is what made the
// two-id operation safe without a lock order between source and destination.
func (s *Store) forkLocked(sourceID, leafID string, now time.Time) (SessionHeader, []Entry, error) {
	srcHeader, entries, err := s.loadEntriesLocked(sourceID)
	if err != nil {
		return SessionHeader{}, nil, err
	}
	path := PathToLeaf(entries, leafID)
	newHeader := SessionHeader{
		ID:            NewID(now),
		CreatedAt:     now,
		UpdatedAt:     now,
		Model:         srcHeader.Model,
		Provider:      srcHeader.Provider,
		SystemPrompt:  srcHeader.SystemPrompt,
		ParentSession: sourceID,
	}
	// A fresh id names a file that does not exist yet, so the Title/Cwd merge is
	// a no-op; writing through the same helper keeps a single write path.
	if err := s.writeEntriesLocked(newHeader, path); err != nil {
		return SessionHeader{}, nil, err
	}
	return newHeader, path, nil
}

// SetTitle renames a session on disk (spec-acp-osc §3.12 / §4.5): it reads the
// current file, sets header.Title and rewrites it atomically, keeping the tree,
// the entries and every other header field exactly as they were. UpdatedAt is
// deliberately untouched — a rename does not change when a session was last
// used, so the "recently used" listing order stays stable.
//
// Title is normalized by the caller (trim, control characters, length); the
// store only refuses an empty one, because an empty title would clear the name
// rather than rename the session. Renaming does not need the session to be
// active: an idle on-disk session can be renamed directly, and the read of the
// current header happens inside the same lock hold as the write (no
// LoadHeader-then-write TOCTOU window).
//
// A missing file is reported as os.ErrNotExist (wrapped), which callers map to
// "unknown session".
func (s *Store) SetTitle(id, title string) error {
	if err := ValidateID(id); err != nil {
		return fmt.Errorf("session: %w", err)
	}
	if title == "" {
		return fmt.Errorf("session: title must not be empty")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.setTitleLocked(id, title)
}

// setTitleLocked is SetTitle with the write lock held: load, set the title,
// rewrite. UpdatedAt and Cwd are left exactly as the file has them.
func (s *Store) setTitleLocked(id, title string) error {
	header, entries, err := s.loadEntriesLocked(id)
	if err != nil {
		return err
	}
	header.Title = title
	return s.writeEntriesLocked(header, entries)
}

// SetTitleSeed is SetTitle for a session that may not have a file yet
// (spec-acp-osc §3.12): a fresh session is only persisted once its first turn
// ends, but a rename must be on disk before the response returns.
//
// If the file already exists — the session ran a turn, or a concurrent persist
// created it — this degrades to setTitleLocked, so the real header and tree are
// kept and the seed header is never written over them. If it does not exist, a
// header-only file is created from header plus title: no entries, Version
// SchemaVersion, CreatedAt/UpdatedAt kept (or filled with now when zero), and
// Cwd written only here — an existing file keeps its own persisted Cwd.
//
// The existence check and the create happen in one hold of the lock, so a
// persist that lands at the same moment either wins (and we rename its file) or
// sees our file and appends to it.
func (s *Store) SetTitleSeed(header SessionHeader, title string) error {
	if err := ValidateID(header.ID); err != nil {
		return fmt.Errorf("session: %w", err)
	}
	if title == "" {
		return fmt.Errorf("session: title must not be empty")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.setTitleSeedLocked(header, title)
}

// setTitleSeedLocked is SetTitleSeed with the write lock held.
func (s *Store) setTitleSeedLocked(header SessionHeader, title string) error {
	if _, _, err := s.loadEntriesLocked(header.ID); err == nil {
		// Already persisted: rename the real session, never replace it with the
		// seed header the caller is holding in memory.
		return s.setTitleLocked(header.ID, title)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	now := time.Now().UTC()
	seed := SessionHeader{
		Version:      SchemaVersion,
		ID:           header.ID,
		CreatedAt:    header.CreatedAt,
		UpdatedAt:    header.UpdatedAt,
		Model:        header.Model,
		Provider:     header.Provider,
		SystemPrompt: header.SystemPrompt,
		Cwd:          header.Cwd,
		Title:        title,
	}
	if seed.CreatedAt.IsZero() {
		seed.CreatedAt = now
	}
	if seed.UpdatedAt.IsZero() {
		seed.UpdatedAt = now
	}
	return s.writeEntriesLocked(seed, nil)
}

// Delete removes a session's JSONL file. A missing file is reported as
// os.ErrNotExist (wrapped) so the caller can treat "already gone" as success.
//
// Only the target file is deleted: sub-agent sessions live in the same store as
// files of their own and are never cascaded (spec-acp-osc D15), so deleting a
// conversation cannot destroy another session's transcript.
func (s *Store) Delete(id string) error {
	if err := ValidateID(id); err != nil {
		return fmt.Errorf("session: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.deleteLocked(id)
}

// deleteLocked is Delete with the write lock held.
func (s *Store) deleteLocked(id string) error {
	if err := os.Remove(s.path(id)); err != nil {
		return fmt.Errorf("session: delete %s: %w", id, err)
	}
	return nil
}
