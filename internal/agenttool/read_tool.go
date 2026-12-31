// This file implements the read tool (US-015): read a file's contents by path,
// with optional line offset/limit, numbered output, and large-file truncation.
// Paths are resolved against a Root and rejected if they escape it (path
// traversal guard) or do not exist.
package agenttool

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/builtinskills"
	"github.com/roberChen/pigo/internal/imageload"
)

// readToolMaxLines caps how many lines a single read returns before truncating
// (protects the model's context from huge files). Callers page with offset.
const readToolMaxLines = 2000

// readToolMaxBytes is the companion byte cap: a file with 2000 long lines can
// otherwise reach the executor's much larger backstop (~25k tokens). Whichever
// of the two limits is hit first stops the read.
const readToolMaxBytes = 50 * 1024

// readToolMaxLineLen caps how many bytes of a single line are returned; longer
// lines are truncated with a marker.
const readToolMaxLineLen = 2000

// scanBufInit is the initial per-line scanner buffer (it grows on demand up to
// the max). readScanBufMax is generous — a read may page through a file with
// very long lines (minified JS, JSON) that must not error out mid-read.
const (
	scanBufInit    = 64 * 1024
	readScanBufMax = 16 * 1024 * 1024
	grepScanBufMax = 1 * 1024 * 1024
)

// filePerm / dirPerm are the modes new files and parent directories are created
// with by the write/edit tools (standard non-executable file, traversable dir).
const (
	filePerm os.FileMode = 0o644
	dirPerm  os.FileMode = 0o755
)

// ReadTool reads text files under Root. It is the first concrete AgentTool.
type ReadTool struct {
	// Root is the directory that bounds all reads. A path resolving outside Root
	// is rejected. Empty Root defaults to the current working directory.
	Root string
	// ExtraRoots are additional trusted directories a read may target even though
	// they lie outside Root. It exists for the skills directory: pigo advertises
	// each skill's absolute SKILL.md path in the system prompt and tells the model
	// to read it, so the read tool must permit those paths (they are otherwise
	// outside the workspace and rejected).
	ExtraRoots []string
	// Artifacts resolves canonical artifact: URIs for this session. Nil means
	// artifact reads are unavailable (the model gets a clear error), preserving
	// the workspace-only behavior of old callers.
	Artifacts ArtifactResolver
	// ImagesSupported reports whether the active model accepts image input. It is
	// called per execution rather than captured at assembly, so a /model switch
	// takes effect immediately. Nil means "assume supported": the permissive
	// default each built-in model has always had.
	ImagesSupported func() bool
}

// SetImagesSupported installs the capability probe used by Execute. It exists so
// a driver that rebuilds its tool set can attach the current model's capability
// without knowing the concrete type.
func (t *ReadTool) SetImagesSupported(f func() bool) { t.ImagesSupported = f }

// readToolArgs is the decoded argument shape for ReadTool.
type readToolArgs struct {
	// Path is the file to read, relative to Root (or absolute within Root).
	Path string `json:"path"`
	// Offset is the 1-based line to start reading from. 0/1 both mean line 1.
	Offset int `json:"offset,omitempty"`
	// Limit is the maximum number of lines to return. 0 means the default cap.
	Limit int `json:"limit,omitempty"`
}

// Name implements AgentTool.
func (t *ReadTool) Name() string { return "read" }

// Description implements AgentTool.
func (t *ReadTool) Description() string {
	return "Read a text file's contents by path, with optional line offset/limit. " +
		"Output is line-numbered; very large files are truncated. A `pigo://` path " +
		"reads a read-only built-in skill file. An image file " +
		"(PNG, JPEG, GIF or WebP under 8 MiB) is returned as an image block the model " +
		"can see, not as text; other image formats are rejected with a conversion hint."
}

// Schema implements AgentTool.
func (t *ReadTool) Schema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "path":   {"type": "string", "description": "File path to read, relative to the workspace root, or a pigo:// address for a built-in skill file."},
    "offset": {"type": "integer", "description": "1-based line number to start from.", "minimum": 0},
    "limit":  {"type": "integer", "description": "Maximum number of lines to return.", "minimum": 0}
  },
  "required": ["path"],
  "additionalProperties": false
}`)
}

// ExecutionMode implements AgentTool. Reads are side-effect free → parallel.
func (t *ReadTool) ExecutionMode() agentcore.ToolExecutionMode {
	return agentcore.ToolExecutionParallel
}

// resolvePath resolves p against Root (or any ExtraRoots) via the shared
// resolveWithin boundary policy, so every file tool enforces the same
// workspace-escape guard while the read tool can also reach trusted extra roots.
func (t *ReadTool) resolvePath(p string) (string, error) {
	if len(t.ExtraRoots) == 0 {
		return resolveWithin(t.Root, p)
	}
	return resolveWithinAny(append([]string{t.Root}, t.ExtraRoots...), p)
}

// Execute implements AgentTool. It never returns a Go error for a read failure
// (bad path, missing file); those are encoded as error results so the model can
// react. The returned error is reserved for argument decode failures.
func (t *ReadTool) Execute(ctx context.Context, id string, args json.RawMessage, onUpdate agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	a, bad := decodeArgs[readToolArgs](args, "read")
	if bad != nil {
		return *bad, nil
	}
	if a.Path == "" {
		return errorResult("read: path is required"), nil
	}
	// A `pigo://` address names a built-in skill file compiled into the binary,
	// not a path on disk, so it bypasses the workspace boundary entirely. The
	// tree is read-only and the address cannot escape it (see builtinskills).
	if builtinskills.IsVirtual(a.Path) {
		return readVirtualFile(a.Path, a.Offset, a.Limit), nil
	}
	if strings.HasPrefix(a.Path, "artifact:") {
		if t.Artifacts == nil {
			return errorResult("read: artifact resolution is unavailable for this session"), nil
		}
		ref, err := t.Artifacts.ResolveFor(a.Path, nil, "")
		if err != nil {
			return errorResult("read: " + err.Error()), nil
		}
		data, err := t.Artifacts.Read(ref)
		if err != nil {
			return errorResult("read: " + err.Error()), nil
		}
		text, tr := readNumbered(bytes.NewReader(data), a.Offset, a.Limit)
		if tr.Truncated {
			text += readTruncationNotice(tr)
		}
		return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent(text)}}, nil
	}
	full, err := t.resolvePath(a.Path)
	if err != nil {
		return errorResult("read: " + err.Error()), nil
	}
	info, err := os.Stat(full)
	if err != nil {
		if os.IsNotExist(err) {
			return errorResult(fmt.Sprintf("read: file %q does not exist", a.Path)), nil
		}
		return errorResult(fmt.Sprintf("read: cannot stat %q: %v", a.Path, err)), nil
	}
	if info.IsDir() {
		return errorResult(fmt.Sprintf("read: %q is a directory, not a file", a.Path)), nil
	}
	// An image file is returned as an image block rather than decoded as text:
	// scanning a PNG would emit megabytes of line-numbered binary, and a VL model
	// would still not see the picture. A model that reaches for `read` on
	// screenshot.png — the natural first attempt — gets the image instead of an
	// error, mirroring how Claude Code's Read handles image files. The extension
	// check is only a cheap pre-filter; imageload.Load has the final say and
	// reports anything that is not a real image.
	if imageload.LooksLikeImage(full) {
		img, err := imageload.Load(full)
		if err != nil {
			return errorResult("read: " + err.Error()), nil
		}
		// A model that cannot accept image input must not be handed one: the wire
		// would reject the request. Tell it what the file is instead, so it can
		// report the picture exists rather than failing the turn. Two causes are
		// covered by the shared check: not declared vision-capable, and a declared
		// model that refused the image at the wire earlier in this run.
		if reason := imageUnavailableReason(t.ImagesSupported); reason != "" {
			return agentcore.AgentToolResult{Content: agentcore.ContentList{
				agentcore.NewTextContent("read image " + imageload.Describe(a.Path, img) +
					" (image not shown: " + reason + ")"),
			}}, nil
		}
		return agentcore.AgentToolResult{Content: agentcore.ContentList{
			img,
			agentcore.NewTextContent("read image " + imageload.Describe(a.Path, img)),
		}}, nil
	}

	f, err := os.Open(full)
	if err != nil {
		return errorResult(fmt.Sprintf("read: cannot open %q: %v", a.Path, err)), nil
	}
	defer f.Close()

	text, tr := readNumbered(f, a.Offset, a.Limit)
	if tr.Truncated {
		text += readTruncationNotice(tr)
	}
	return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent(text)}}, nil
}

// readVirtualFile returns the contents of a `pigo://` address. It mirrors the
// disk path's shape — numbered lines, the same truncation notice — so a model
// reading a built-in skill cannot tell the two apart apart from the address.
func readVirtualFile(p string, offset, limit int) agentcore.AgentToolResult {
	data, err := builtinskills.ReadVirtual(p)
	if err != nil {
		return errorResult(fmt.Sprintf("read: %v", err))
	}
	text, tr := readNumbered(bytes.NewReader(data), offset, limit)
	if tr.Truncated {
		text += readTruncationNotice(tr)
	}
	return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent(text)}}
}

// readTruncation is the measured outcome of one readNumbered call: enough for
// the footer to tell the model exactly what stopped the read and which offset
// continues it, instead of always claiming the maximum line count.
type readTruncation struct {
	Truncated  bool
	By         string // "lines", "bytes", or "scan"
	NextOffset int
	Cap        int // lines cap or byte cap that stopped the read
	Err        string
}

// readTruncationNotice renders the footer appended to a truncated read.
func readTruncationNotice(tr readTruncation) string {
	if !tr.Truncated {
		return ""
	}
	if tr.By == "scan" {
		return fmt.Sprintf("\n... (read stopped after line %d: %s; the line is too long for the scanner)", tr.NextOffset-1, tr.Err)
	}
	unit := "lines"
	if tr.By == "bytes" {
		unit = "bytes"
	}
	if tr.NextOffset > 0 {
		return fmt.Sprintf("\n... (output truncated at %d %s; continue with offset %d)", tr.Cap, unit, tr.NextOffset)
	}
	return fmt.Sprintf("\n... (output truncated at %d %s)", tr.Cap, unit)
}

// readNumbered reads lines from r starting at 1-based offset, returning at most
// limit lines (capped at readToolMaxLines) and readToolMaxBytes of output, each
// line prefixed with its line number. The returned readTruncation reports
// whether a limit was hit and where the next page starts.
func readNumbered(r io.Reader, offset, limit int) (string, readTruncation) {
	if offset < 1 {
		offset = 1
	}
	max := limit
	if max <= 0 || max > readToolMaxLines {
		max = readToolMaxLines
	}

	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, scanBufInit), readScanBufMax)
	var b strings.Builder
	lineNo := 0
	emitted := 0
	tr := readTruncation{}
	for sc.Scan() {
		lineNo++
		if lineNo < offset {
			continue
		}
		if emitted >= max {
			tr = readTruncation{Truncated: true, By: "lines", NextOffset: lineNo, Cap: max}
			break
		}
		line := sc.Text()
		if len(line) > readToolMaxLineLen {
			line = truncateUTF8Bytes(line, readToolMaxLineLen) + "… (line truncated)"
		}
		row := fmt.Sprintf("%6d\t%s\n", lineNo, line)
		if b.Len()+len(row) > readToolMaxBytes {
			tr = readTruncation{Truncated: true, By: "bytes", NextOffset: lineNo, Cap: readToolMaxBytes}
			break
		}
		b.WriteString(row)
		emitted++
	}
	if err := sc.Err(); err != nil {
		tr = readTruncation{Truncated: true, By: "scan", NextOffset: lineNo + 1, Err: err.Error()}
	}
	return b.String(), tr
}

// truncateUTF8Bytes cuts s to at most max bytes without splitting a rune.
func truncateUTF8Bytes(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
