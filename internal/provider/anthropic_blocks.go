// This file implements Anthropic unmodeled content-block placeholders (SPEC
// C13): an unknown block is preserved as an isolated text block instead of
// leaking its deltas into an adjacent answer or pretending to be a tool call.
package provider

import (
	"fmt"
	"strings"
	"unicode"
)

const unsupportedAnthropicBlockPrefix = "[unsupported anthropic block:"

// unsupportedAnthropicBlockPlaceholder renders the isolated text used for an
// Anthropic content block pigo does not model. Type/model are reduced to one
// bounded line so an upstream-controlled value cannot inject extra blocks or a
// fake tool/signature through the placeholder.
func unsupportedAnthropicBlockPlaceholder(blockType, model string) string {
	blockType = sanitizeAnthropicBlockLabel(blockType)
	if blockType == "" {
		blockType = "unknown"
	}
	model = sanitizeAnthropicBlockLabel(model)
	if model != "" {
		return fmt.Sprintf("%s %s; model=%s]", unsupportedAnthropicBlockPrefix, blockType, model)
	}
	return fmt.Sprintf("%s %s]", unsupportedAnthropicBlockPrefix, blockType)
}

func sanitizeAnthropicBlockLabel(s string) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case unicode.IsControl(r):
			return ' '
		case r == ']':
			return ')'
		default:
			return r
		}
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	runes := []rune(s)
	if len(runes) > 64 {
		s = string(runes[:64])
	}
	return s
}

// StripUnsupportedAnthropicBlocks removes the isolated placeholders from text
// before it enters the user-instruction ledger (they are provider diagnostics,
// not something the human asked for).
func StripUnsupportedAnthropicBlocks(text string) string {
	for {
		i := strings.Index(text, unsupportedAnthropicBlockPrefix)
		if i < 0 {
			return text
		}
		end := strings.IndexByte(text[i:], ']')
		if end < 0 {
			return text[:i]
		}
		text = text[:i] + text[i+end+1:]
	}
}
