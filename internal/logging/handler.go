// This file implements the slog.Handler behind every logger this package hands
// out: it turns a slog.Record into the field tree the writer encodes as one
// JSONL line.
//
// The handler is immutable — WithAttrs and WithGroup return copies — so a logger
// built here is safe for concurrent use without sharing a lock. Record
// serialization, sequence numbering and file rotation all happen inside the
// writer, which is the single point that serializes writes.
//
// Attribute handling follows stdlib's slog.JSONHandler: a group becomes a nested
// JSON object, an empty-key group is inlined into its parent, an empty group and
// an empty attribute are dropped. A slog.Any value that is an error is logged as
// its redacted message rather than as "{}"; any other slog.Any is JSON-marshaled,
// redacted textually and validated, and an oversized one is replaced by a
// summary when the record is capped.
package logging

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"time"

	"github.com/roberChen/pigo/internal/redact"
)

// jsonlHandler is an immutable slog.Handler bound to one component and a
// configured writer.
type jsonlHandler struct {
	w         *writer
	level     slog.Leveler
	component string
	// groups are the group names opened by WithGroup, outermost first.
	groups []string
	// entries are the preformatted attributes from WithAttrs, already redacted
	// and tagged with the group depth open when they were added. Keeping the
	// depth (instead of pre-wrapping the field) lets an attribute added with
	// With and an attribute added with the log call land in the same group
	// object, which is what slog's own handlers do.
	entries []groupEntry
}

// groupEntry is one preformatted attribute and the group depth it belongs to.
type groupEntry struct {
	depth int
	field field
}

func newJSONLHandler(w *writer, level slog.Leveler, component string) *jsonlHandler {
	return &jsonlHandler{w: w, level: level, component: component}
}

// Enabled reports whether a record at level l would be written.
func (h *jsonlHandler) Enabled(_ context.Context, l slog.Level) bool {
	return l >= h.minLevel()
}

// minLevel resolves the configured leveler, defaulting to info when unset.
func (h *jsonlHandler) minLevel() slog.Level {
	if h.level == nil {
		return slog.LevelInfo
	}
	return h.level.Level()
}

// Handle encodes one record to the configured JSONL writer. The message and
// every string attribute are redacted before they reach the encoder.
func (h *jsonlHandler) Handle(_ context.Context, r slog.Record) error {
	if h.w == nil {
		return nil
	}
	var recordFields []field
	if r.NumAttrs() > 0 {
		recordFields = make([]field, 0, r.NumAttrs())
		r.Attrs(func(a slog.Attr) bool {
			recordFields = appendAttrFields(recordFields, a)
			return true
		})
	}
	fields := nestEntries(h.entries, recordFields, h.groups)
	t := r.Time
	if t.IsZero() {
		t = time.Now()
	}
	return h.w.writeRecord(r.Level, t, redact.Redact(r.Message), h.component, fields)
}

// WithAttrs returns a handler that adds attrs to every record. The receiver is
// never mutated.
func (h *jsonlHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if len(attrs) == 0 {
		return h
	}
	extra := make([]field, 0, len(attrs))
	for _, a := range attrs {
		extra = appendAttrFields(extra, a)
	}
	if len(extra) == 0 {
		return h
	}
	next := *h
	next.entries = make([]groupEntry, len(h.entries), len(h.entries)+len(extra))
	copy(next.entries, h.entries)
	depth := len(h.groups)
	for _, f := range extra {
		next.entries = append(next.entries, groupEntry{depth: depth, field: f})
	}
	return &next
}

// WithGroup returns a handler that nests subsequent attributes under name. An
// empty name is ignored, matching slog's own handlers.
func (h *jsonlHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	next := *h
	next.groups = make([]string, len(h.groups), len(h.groups)+1)
	copy(next.groups, h.groups)
	next.groups = append(next.groups, name)
	return &next
}

// nestEntries builds the record's field tree: attributes added at depth d sit
// in the object opened by groups[:d], and the attributes of the log call itself
// sit at the deepest open group. A group with no members in any layer is
// omitted, matching slog.JSONHandler.
func nestEntries(entries []groupEntry, recordFields []field, groups []string) []field {
	return buildGroup(entries, recordFields, groups, 0)
}

func buildGroup(entries []groupEntry, recordFields []field, groups []string, depth int) []field {
	out := make([]field, 0, len(entries)+1)
	var deeper []groupEntry
	for _, e := range entries {
		switch {
		case e.depth == depth:
			out = append(out, e.field)
		case e.depth > depth:
			deeper = append(deeper, e)
		}
	}
	if depth < len(groups) {
		if sub := buildGroup(deeper, recordFields, groups, depth+1); len(sub) > 0 {
			out = append(out, field{key: groups[depth], kind: kindGroup, group: sub})
		}
		return out
	}
	return append(out, recordFields...)
}

// appendAttrFields converts one slog.Attr into fields (or a nested group
// field), applying the stdlib rules: empty attributes are dropped, an empty-key
// group is inlined into its parent, and a group with no surviving members is
// dropped.
func appendAttrFields(dst []field, a slog.Attr) []field {
	a.Value = a.Value.Resolve()
	if a.Equal(slog.Attr{}) {
		return dst
	}
	if a.Value.Kind() == slog.KindGroup {
		members := a.Value.Group()
		if len(members) == 0 {
			return dst
		}
		sub := make([]field, 0, len(members))
		for _, m := range members {
			sub = appendAttrFields(sub, m)
		}
		if len(sub) == 0 {
			return dst
		}
		if a.Key == "" {
			return append(dst, sub...)
		}
		return append(dst, field{key: a.Key, kind: kindGroup, group: sub})
	}
	if a.Key == "" {
		// A keyless non-group attribute has nowhere to live in a JSON object.
		return dst
	}
	return append(dst, valueToField(a.Key, a.Value))
}

// valueToField converts a resolved slog value into a field. Strings are
// redacted here, which is the only place text enters a record.
func valueToField(key string, v slog.Value) field {
	switch v.Kind() {
	case slog.KindString:
		return field{key: key, kind: kindString, str: redact.Redact(v.String())}
	case slog.KindInt64:
		return field{key: key, kind: kindLiteral, str: strconv.FormatInt(v.Int64(), 10)}
	case slog.KindUint64:
		return field{key: key, kind: kindLiteral, str: strconv.FormatUint(v.Uint64(), 10)}
	case slog.KindFloat64:
		f := v.Float64()
		if math.IsNaN(f) || math.IsInf(f, 0) {
			// JSON has no NaN/Infinity literals; keep the record valid.
			return field{key: key, kind: kindLiteral, str: quoteJSONString(strconv.FormatFloat(f, 'g', -1, 64))}
		}
		return field{key: key, kind: kindLiteral, str: strconv.FormatFloat(f, 'g', -1, 64)}
	case slog.KindBool:
		return field{key: key, kind: kindLiteral, str: strconv.FormatBool(v.Bool())}
	case slog.KindDuration:
		return field{key: key, kind: kindString, str: v.Duration().String()}
	case slog.KindTime:
		return field{key: key, kind: kindLiteral, str: quoteJSONString(v.Time().UTC().Format(time.RFC3339Nano))}
	case slog.KindAny:
		return anyToField(key, v.Any())
	default:
		return field{key: key, kind: kindString, str: redact.Redact(fmt.Sprint(v.Any()))}
	}
}

// anyToField converts an arbitrary slog.Any value. Errors keep their message
// (redacted); everything else is marshaled to JSON, redacted textually and
// validated so a pattern that spans a JSON boundary can never make the line
// invalid.
func anyToField(key string, val any) field {
	if err, ok := val.(error); ok {
		if err == nil {
			return field{key: key, kind: kindLiteral, str: "null"}
		}
		return field{key: key, kind: kindString, str: redact.Redact(err.Error())}
	}
	raw, err := json.Marshal(val)
	if err != nil {
		return field{key: key, kind: kindString, str: redact.Redact(fmt.Sprintf("<unencodable %T: %v>", val, err))}
	}
	red := redact.Redact(string(raw))
	if !json.Valid([]byte(red)) {
		// Defensive: a redaction pattern should never break JSON, but if one
		// ever did, fall back to logging the text as a string.
		return field{key: key, kind: kindString, str: red}
	}
	return field{key: key, kind: kindRaw, str: red}
}
