package agentcore

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode"
)

// ProjectToolResultText projects content in ContentList order: text is copied
// verbatim, an image contributes an in-place one-line placeholder, and other
// content kinds are skipped. It never performs another tool-result truncation.
func ProjectToolResultText(list ContentList) string {
	var b strings.Builder
	for _, content := range list {
		switch c := content.(type) {
		case TextContent:
			b.WriteString(c.Text)
		case *TextContent:
			if c != nil {
				b.WriteString(c.Text)
			}
		case ImageContent:
			fmt.Fprintf(&b, "[image %s · %d bytes]\n", c.MimeType, DecodedBase64Len(c.Data))
		case *ImageContent:
			if c != nil {
				fmt.Fprintf(&b, "[image %s · %d bytes]\n", c.MimeType, DecodedBase64Len(c.Data))
			}
		}
	}
	return b.String()
}

// DecodedBase64Len reports the decoded byte count without retaining decoded
// bytes. Whitespace is ignored. A well-formed standard-base64 length/padding
// shape gives an exact count; malformed input falls back to the n*3/4 estimate.
func DecodedBase64Len(data string) int {
	clean := strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, data)
	n := len(clean)
	if n%4 == 0 {
		pad := 0
		for i := n - 1; i >= 0 && clean[i] == '='; i-- {
			pad++
		}
		valid := pad <= 2
		for i := 0; valid && i < n-pad; i++ {
			c := clean[i]
			valid = c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '+' || c == '/'
		}
		if valid {
			return n/4*3 - pad
		}
	}
	return n * 3 / 4
}

// DetailsDiff extracts the unified diff from any supported Details shape.
func DetailsDiff(details any) (string, bool) {
	return detailsString(details, "diff", false)
}

// JobIDFromDetails extracts a non-empty asynchronous job id from Details.
// Invalid or unsupported shapes return "" and never panic.
func JobIDFromDetails(details any) string {
	value, _ := detailsString(details, "jobId", true)
	return value
}

func detailsString(details any, key string, nonEmpty bool) (string, bool) {
	if details == nil {
		return "", false
	}
	var m map[string]any
	switch d := details.(type) {
	case map[string]any:
		m = d
	case map[string]string:
		value, ok := d[key]
		if !ok || nonEmpty && value == "" {
			return "", false
		}
		return value, true
	case json.RawMessage:
		if err := json.Unmarshal([]byte(d), &m); err != nil {
			return "", false
		}
	case []byte:
		if err := json.Unmarshal(d, &m); err != nil {
			return "", false
		}
	default:
		raw, err := json.Marshal(details)
		if err != nil {
			return "", false
		}
		if err := json.Unmarshal(raw, &m); err != nil {
			return "", false
		}
	}
	value, ok := m[key].(string)
	if !ok || nonEmpty && value == "" {
		return "", false
	}
	return value, true
}
