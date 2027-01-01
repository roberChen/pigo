// This file implements the ACP ↔ agentcore translation (spec-acp-osc §3.6,
// §3.8, §3.9): prompt content blocks to an agentcore.ContentList, tool names to
// ACP kinds, tool-call titles / rawInput / locations, the cumulative thinking
// diff and the TurnEnd catch-up, tool-result truncation and the nested
// permission outcome.
//
// It is the one place that sees both sides. protocol.go stays stdlib-only; the
// session and permission files call these helpers.
package acp

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/imageload"
)

// Tool-result and summary caps. The session transcript keeps the full result;
// these only bound what an editor is asked to render (spec §3.6).
const (
	// maxToolResultBytes caps one tool result sent as tool_call content.
	maxToolResultBytes = 64 << 10
	// toolResultTruncatedSuffix is appended when a result was cut.
	toolResultTruncatedSuffix = "\n… [truncated; full result is in the session transcript]"
	// maxToolSummaryRunes caps the parameter summary in a tool card title.
	maxToolSummaryRunes = 120
	// maxToolRawArgsRunes caps the raw-args fallback carried as {"raw": "..."}.
	maxToolRawArgsRunes = 2048
	// maxNoticeTitleRunes caps an ACP notice title.
	maxNoticeTitleRunes = 200
)

// promptBlockError is returned by translatePrompt for a block pigo cannot
// accept. It is already an InvalidParams *jsonrpc.Error so callers can return it
// as-is.
func promptBlockError(format string, args ...any) error {
	return errInvalidParams(format, args...)
}

// translatePrompt converts the ACP prompt blocks to the agentcore content list
// the host runs with, plus the one-line text display used for the transcript
// (spec §3.8). An empty prompt, an unsupported block or a malformed block is
// InvalidParams and never reaches the host.
func translatePrompt(blocks []ContentBlock) (agentcore.ContentList, string, error) {
	if len(blocks) == 0 {
		return nil, "", promptBlockError("prompt must contain at least one content block")
	}
	content := make(agentcore.ContentList, 0, len(blocks))
	var textParts []string
	for i, b := range blocks {
		switch b.Type {
		case ContentTypeText:
			content = append(content, agentcore.NewTextContent(b.Text))
			if b.Text != "" {
				textParts = append(textParts, b.Text)
			}
		case ContentTypeImage:
			img, err := imageContentFromBlock(b)
			if err != nil {
				return nil, "", promptBlockError("prompt[%d]: %s", i, err.Error())
			}
			content = append(content, img)
		case ContentTypeResource:
			res := b.Resource
			if res == nil {
				return nil, "", promptBlockError("prompt[%d]: resource block is missing its resource object", i)
			}
			c, text, err := resourceContent(b, *res)
			if err != nil {
				return nil, "", promptBlockError("prompt[%d]: %s", i, err.Error())
			}
			content = append(content, c)
			if text != "" {
				textParts = append(textParts, text)
			}
		case ContentTypeResourceLink:
			uri := strings.TrimSpace(b.URI)
			if uri == "" {
				return nil, "", promptBlockError("prompt[%d]: resource_link block is missing uri", i)
			}
			name := strings.TrimSpace(b.Name)
			if name == "" {
				name = uri
			}
			line := fmt.Sprintf("[resource_link: %s] %s", name, uri)
			content = append(content, agentcore.NewTextContent(line))
			textParts = append(textParts, line)
		case ContentTypeAudio:
			// pigo declares promptCapabilities.audio = false (spec §3.2, §3.8).
			return nil, "", promptBlockError("prompt[%d]: audio content is not supported", i)
		case "":
			return nil, "", promptBlockError("prompt[%d]: content block is missing its type", i)
		default:
			return nil, "", promptBlockError("prompt[%d]: unsupported content type %q", i, b.Type)
		}
	}
	return content, strings.Join(textParts, "\n"), nil
}

// imageContentFromBlock validates one ACP image block: an image/* mime type and
// non-empty base64 data (spec §3.8).
func imageContentFromBlock(b ContentBlock) (agentcore.ImageContent, error) {
	mime := strings.TrimSpace(b.MIMEType)
	if !strings.HasPrefix(strings.ToLower(mime), "image/") {
		return agentcore.ImageContent{}, fmt.Errorf("image block needs an image/* mimeType, got %q", mime)
	}
	data := strings.TrimSpace(b.Data)
	if data == "" {
		return agentcore.ImageContent{}, fmt.Errorf("image block is missing data")
	}
	if _, err := base64.StdEncoding.DecodeString(data); err != nil {
		return agentcore.ImageContent{}, fmt.Errorf("image data is not valid base64: %v", err)
	}
	img := agentcore.NewImageContent(data, mime)
	if err := imageload.CheckWire(img); err != nil {
		return agentcore.ImageContent{}, err
	}
	img.MimeType = imageload.CanonicalMIME(mime)
	return img, nil
}

// resourceContent converts one embedded resource: inline text becomes a text
// block, an image blob an image block, a text blob (after UTF-8 validation) a
// text block, and any other binary InvalidParams (spec §3.8).
func resourceContent(b ContentBlock, res EmbeddedResource) (agentcore.Content, string, error) {
	mime := strings.TrimSpace(res.MIMEType)
	if mime == "" {
		mime = strings.TrimSpace(b.MIMEType)
	}
	uri := strings.TrimSpace(res.URI)
	prefix := ""
	if uri != "" {
		prefix = fmt.Sprintf("[resource: %s]\n", uri)
	}
	switch {
	case res.Text != "":
		text := prefix + res.Text
		return agentcore.NewTextContent(text), text, nil
	case strings.TrimSpace(res.Blob) != "":
		blob := strings.TrimSpace(res.Blob)
		raw, err := base64.StdEncoding.DecodeString(blob)
		if err != nil {
			return nil, "", fmt.Errorf("resource blob is not valid base64: %v", err)
		}
		lower := strings.ToLower(mime)
		switch {
		case strings.HasPrefix(lower, "image/"):
			img := agentcore.NewImageContent(blob, mime)
			if err := imageload.CheckWire(img); err != nil {
				return nil, "", err
			}
			img.MimeType = imageload.CanonicalMIME(mime)
			return img, "", nil
		case strings.HasPrefix(lower, "text/") || lower == "application/json" || lower == "application/xml":
			if !utf8.Valid(raw) {
				return nil, "", fmt.Errorf("text resource blob is not valid UTF-8")
			}
			text := prefix + string(raw)
			return agentcore.NewTextContent(text), text, nil
		default:
			return nil, "", fmt.Errorf("resource blob with mimeType %q is not supported (only image/* and text/* blobs are)", mime)
		}
	default:
		return nil, "", fmt.Errorf("resource block carries neither text nor blob")
	}
}

// ---------------------------------------------------------------------------
// streaming text / thinking (spec §3.6)
// ---------------------------------------------------------------------------

// thinkingDelta computes what to send when current is the provider's cumulative
// reasoning value (spec §3.6): a prefix-extension sends only the new suffix, an
// older value that is a prefix of what was already emitted is ignored, and a
// non-prefix value is treated as a provider reset and emitted whole.
func thinkingDelta(emitted, current string) (delta, next string, send bool) {
	if current == emitted {
		return "", emitted, false
	}
	if strings.HasPrefix(current, emitted) {
		return current[len(emitted):], current, true
	}
	if strings.HasPrefix(emitted, current) {
		return "", emitted, false
	}
	// Provider reset: the accumulated text does not extend what we emitted.
	return current, current, true
}

// turnCatchUp decides what suffix (if any) the TurnEnd final message still owes
// after the streamed deltas (spec §3.6): a prefix extension sends the suffix, an
// already-covered final text sends nothing, and an inconsistent pair only sends
// the full text when nothing was emitted yet (otherwise the caller logs a
// diagnostic and does not duplicate).
func turnCatchUp(emitted, full string) (suffix string, send bool, inconsistent bool) {
	if full == emitted {
		return "", false, false
	}
	if full == "" {
		return "", false, false
	}
	if strings.HasPrefix(full, emitted) {
		return full[len(emitted):], true, false
	}
	if strings.HasPrefix(emitted, full) {
		return "", false, false
	}
	if emitted == "" {
		return full, true, false
	}
	return "", false, true
}

// messageID builds the run-derived message id real-time chunks carry
// (spec §3.6: msg-<runID>-<turnIndex>; every chunk of one turn shares it).
func messageID(runID string, turn int) string {
	if runID == "" {
		runID = "run"
	}
	return fmt.Sprintf("msg-%s-%d", runID, turn)
}

// ---------------------------------------------------------------------------
// tool cards (spec §3.6)
// ---------------------------------------------------------------------------

// toolKind maps a pigo tool name to the ACP tool kind (spec §3.6). The mapping
// is a closed table: built-ins are matched case-insensitively, everything else
// (task, question, config, goal_*, schedule_*, MCP tools, plugins) is "other".
func toolKind(name string) string {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "read", "view_image", "ls":
		return ToolKindRead
	case "write", "edit":
		return ToolKindEdit
	case "bash", "bash_output", "kill_bash", "bash_jobs":
		return ToolKindExecute
	case "grep", "find", "memory_search", "schedule_list", "todo":
		return ToolKindSearch
	case "webfetch", "websearch":
		return ToolKindFetch
	default:
		return ToolKindOther
	}
}

// toolSummaryKeys are the argument members the card title summarizes, in
// priority order (spec §3.6).
var toolSummaryKeys = []string{"command", "path", "file_path", "pattern", "query", "description"}

// toolSummary extracts a one-line parameter summary from a decoded tool input:
// the first present summary key, else the first non-empty line of rawArgs.
func toolSummary(input map[string]any, rawArgs string) string {
	for _, key := range toolSummaryKeys {
		if input == nil {
			break
		}
		v, ok := input[key]
		if !ok || v == nil {
			continue
		}
		if s, ok := v.(string); ok {
			if s = collapseInline(s); s != "" {
				return truncateRunes(s, maxToolSummaryRunes)
			}
			continue
		}
		// Non-string summary values (e.g. an object) are rendered compactly.
		if raw, err := json.Marshal(v); err == nil {
			if s := collapseInline(string(raw)); s != "" {
				return truncateRunes(s, maxToolSummaryRunes)
			}
		}
	}
	for _, line := range strings.Split(rawArgs, "\n") {
		if s := collapseInline(line); s != "" {
			return truncateRunes(s, maxToolSummaryRunes)
		}
	}
	return ""
}

// toolTitle renders "<tool>: <summary>" (or just the tool name without a
// summary), truncated to the card-title budget (spec §3.6).
func toolTitle(name string, input map[string]any, rawArgs string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		name = "tool"
	}
	summary := toolSummary(input, rawArgs)
	if summary == "" {
		return name
	}
	return truncateRunes(name+": "+summary, maxToolSummaryRunes+len(name)+2)
}

// permissionToolTitle renders the title of the pending card a permission request
// announces: "<tool>: <preview>" truncated (spec §3.9 item 2).
func permissionToolTitle(toolName, preview string) string {
	toolName = strings.TrimSpace(toolName)
	if toolName == "" {
		toolName = "tool"
	}
	preview = collapseInline(preview)
	if preview == "" {
		return truncateRunes(toolName, maxToolSummaryRunes)
	}
	return truncateRunes(toolName+": "+preview, maxToolSummaryRunes+len(toolName)+2)
}

// toolRawInput renders the rawInput member of a tool card (spec §3.6): the
// decoded Input object when there is one, else the RawArgs text when it is a
// JSON object, else {"raw": "<truncated>"}. It returns nil when there is
// nothing to show.
func toolRawInput(input map[string]any, rawArgs string) json.RawMessage {
	if input != nil {
		if raw, err := json.Marshal(input); err == nil {
			return raw
		}
	}
	trimmed := bytes.TrimSpace([]byte(rawArgs))
	if len(trimmed) > 0 && trimmed[0] == '{' && json.Valid(trimmed) {
		var compact bytes.Buffer
		if err := json.Compact(&compact, trimmed); err == nil {
			return json.RawMessage(compact.Bytes())
		}
		return json.RawMessage(trimmed)
	}
	if s := strings.TrimSpace(rawArgs); s != "" {
		if raw, err := json.Marshal(map[string]string{"raw": truncateRunes(s, maxToolRawArgsRunes)}); err == nil {
			return raw
		}
	}
	return nil
}

// permissionRawInput renders the {"preview": "..."} rawInput a pending
// permission card carries (spec §3.9 item 2); InputPreview is a plain string,
// not structured arguments, and the adapter never invents one.
func permissionRawInput(preview string) json.RawMessage {
	raw, err := json.Marshal(map[string]string{"preview": preview})
	if err != nil {
		return nil
	}
	return raw
}

// toolLocations resolves the file location(s) a tool input names inside the
// session cwd (spec §3.6): path/file_path is joined to cwd when relative, kept
// only when it stays inside cwd and exists, and an optional 1-based line comes
// from line/start_line. Anything unresolvable is omitted rather than guessed.
func toolLocations(cwd string, input map[string]any) []ToolCallLocation {
	if input == nil || strings.TrimSpace(cwd) == "" {
		return nil
	}
	var p string
	for _, key := range []string{"path", "file_path"} {
		if v, ok := input[key]; ok {
			if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
				p = strings.TrimSpace(s)
				break
			}
		}
	}
	if p == "" {
		return nil
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(cwd, p)
	}
	p = filepath.Clean(p)
	root := filepath.Clean(cwd)
	if p != root && !strings.HasPrefix(p, root+string(filepath.Separator)) {
		return nil
	}
	if info, err := os.Stat(p); err != nil || info.IsDir() {
		return nil
	}
	loc := ToolCallLocation{Path: p}
	if line := intFromAny(input["line"]); line > 0 {
		loc.Line = &line
	} else if line := intFromAny(input["start_line"]); line > 0 {
		loc.Line = &line
	}
	return []ToolCallLocation{loc}
}

// intFromAny reads an integral JSON number out of a decoded map value.
func intFromAny(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case int64:
		return int(n)
	case json.Number:
		i, err := n.Int64()
		if err == nil {
			return int(i)
		}
	}
	return 0
}

// toolResultContent wraps one tool result string as ACP tool-call content,
// truncated UTF-8 safely to 64 KiB with the explanatory suffix (spec §3.6).
func toolResultContent(text string) []ToolCallContent {
	truncated := truncateBytesUTF8(text, maxToolResultBytes)
	if truncated != text {
		truncated += toolResultTruncatedSuffix
	}
	return []ToolCallContent{{
		Type:    ToolContentTypeContent,
		Content: &ContentBlock{Type: ContentTypeText, Text: truncated},
	}}
}

// toolResultText renders a ToolResultMessage's content blocks as plain text for
// a tool card (TurnEnd results carry text and image blocks; images are named
// rather than inlined so a card stays readable).
func toolResultText(msg agentcore.ToolResultMessage) string {
	var parts []string
	for _, c := range msg.Content {
		switch v := c.(type) {
		case agentcore.TextContent:
			if v.Text != "" {
				parts = append(parts, v.Text)
			}
		case agentcore.ImageContent:
			parts = append(parts, fmt.Sprintf("[image: %s]", v.MimeType))
		}
	}
	return strings.Join(parts, "\n")
}

// noticeTitle renders a host Notice as an ACP notice title: whitespace folded,
// trimmed, truncated, and never empty (the schema's minLength is 1) (spec §3.6).
func noticeTitle(text string) string {
	s := collapseInline(text)
	if s == "" {
		return DefaultNoticeTitle
	}
	return truncateRunes(s, maxNoticeTitleRunes)
}

// permissionOptions returns the fixed three permission options (spec §3.9 item
// 3/5): allow_once, allow_always and reject_once. reject_always is deliberately
// absent — pigo has no "never ask again" decision to record.
func permissionOptions() []PermissionOption {
	return []PermissionOption{
		{OptionID: OptionIDAllowOnce, Name: "Allow once", Kind: PermissionAllowOnce},
		{OptionID: OptionIDAllowAlways, Name: "Allow all side-effecting tools for this session", Kind: PermissionAllowAlways},
		{OptionID: OptionIDRejectOnce, Name: "Reject", Kind: PermissionRejectOnce},
	}
}

// parsePermissionOutcome maps the nested permission outcome onto a decision
// (spec §3.9 item 4):
//
//	{"outcome":"selected","optionId":"allow_once"}   -> Allow, once
//	{"outcome":"selected","optionId":"allow_always"} -> Allow, session-wide
//	{"outcome":"selected","optionId":"reject_once"}  -> deny
//	{"outcome":"selected","optionId":"reject_always"} -> deny (never offered, still a refusal)
//	{"outcome":"cancelled"}                          -> error (fail-closed)
//	unknown optionId / missing outcome               -> error (fail-closed)
//
// A flat outcome string never reaches here: decoding it into the nested
// RequestPermissionResponse already fails in jsonrpc.Conn's decoder, which the
// approver turns into the same fail-closed error.
func parsePermissionOutcome(resp RequestPermissionResponse) (allow, always bool, err error) {
	switch resp.Outcome.Outcome {
	case OutcomeSelected:
		switch resp.Outcome.OptionID {
		case OptionIDAllowOnce:
			return true, false, nil
		case OptionIDAllowAlways:
			return true, true, nil
		case OptionIDRejectOnce:
			return false, false, nil
		case PermissionRejectAlways:
			// pigo never offers reject_always, but a client that answers it
			// anyway means "deny": honour the denial rather than erroring, so
			// the call is refused either way (spec §3.9 item 5).
			return false, false, nil
		case "":
			return false, false, fmt.Errorf("permission outcome selected without an optionId")
		default:
			return false, false, fmt.Errorf("permission outcome selected an unknown optionId %q", resp.Outcome.OptionID)
		}
	case OutcomeCancelled:
		return false, false, fmt.Errorf("permission request was cancelled by the client")
	case "":
		return false, false, fmt.Errorf("permission response is missing its outcome")
	default:
		return false, false, fmt.Errorf("permission response has an unknown outcome %q", resp.Outcome.Outcome)
	}
}

// collapseInline folds every run of whitespace (newlines and tabs included) to
// one space and trims the result.
func collapseInline(s string) string {
	fields := strings.FieldsFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	})
	return strings.Join(fields, " ")
}

// truncateRunes cuts s to at most max runes without splitting a UTF-8 sequence.
func truncateRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	runes := []rune(s)
	return string(runes[:max])
}

// truncateBytesUTF8 cuts s to at most max bytes on a rune boundary. It returns
// the input unchanged when it already fits, which is how callers detect
// truncation.
func truncateBytesUTF8(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
