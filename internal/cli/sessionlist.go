// This file implements the shared session-restore descriptions used by the
// /resume command in both front-ends (FR-16): the TUI picker and the line REPL
// render the same row text, so a stored conversation is described identically
// wherever it is listed.
package cli

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/roberChen/pigo/internal/session"
)

// DescribeSession renders the one-line description shown in a /resume listing:
// how long ago the session was updated, the project it ran in, the model, and
// the first prompt. Missing pieces are omitted rather than left as empty
// fields. now anchors the relative age so a listing looks consistent across
// rows.
func DescribeSession(sum session.SessionSummary, now time.Time) string {
	return DescribeSessionParts(sum.Header.UpdatedAt, sum.Header.Cwd, sum.Header.Model, sum.Preview, now)
}

// DescribeSessionParts is DescribeSession over plain values instead of a store's
// summary type, so a front-end that only holds a value DTO (the TUI's
// SessionSummary) renders the identical row.
func DescribeSessionParts(updatedAt time.Time, cwd, model, preview string, now time.Time) string {
	parts := []string{relativeAge(updatedAt, now)}
	if project := projectLabel(cwd); project != "" {
		parts = append(parts, project)
	}
	if model != "" {
		parts = append(parts, model)
	}
	if preview == "" {
		preview = "(no prompt yet)"
	}
	parts = append(parts, preview)
	return strings.Join(parts, " · ")
}

// ResolveSessionArg maps a /resume argument to a stored session id: a positive
// number selects the n-th row of the listing, a full id matches directly, and a
// unique id prefix is accepted for convenience. It returns ok=false when the
// argument selects nothing or is an ambiguous prefix.
func ResolveSessionArg(arg string, sums []session.SessionSummary) (string, bool) {
	ids := make([]string, 0, len(sums))
	for _, sum := range sums {
		ids = append(ids, sum.Header.ID)
	}
	return ResolveSessionID(arg, ids)
}

// ResolveSessionID is ResolveSessionArg over the session ids alone, so a
// front-end holding only a value DTO resolves an argument the same way.
func ResolveSessionID(arg string, ids []string) (string, bool) {
	arg = strings.TrimSpace(arg)
	if arg == "" {
		return "", false
	}
	if n, err := strconv.Atoi(arg); err == nil {
		if n < 1 || n > len(ids) {
			return "", false
		}
		return ids[n-1], true
	}
	match := ""
	for _, id := range ids {
		if id == arg {
			return arg, true
		}
		if strings.HasPrefix(id, arg) {
			if match != "" {
				return "", false // ambiguous prefix
			}
			match = id
		}
	}
	return match, match != ""
}

// relativeAge formats how long ago t was updated, coarsening with distance so a
// listing stays one short field: "just now", "12m ago", "3h ago", "2d ago", and
// a plain date for anything older than a month.
func relativeAge(t, now time.Time) string {
	if t.IsZero() {
		return "unknown"
	}
	d := now.Sub(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	case d < 30*24*time.Hour:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	default:
		return t.Local().Format("2006-01-02")
	}
}

// projectLabel reduces a session's working directory to its base name, which is
// what identifies the project in a listing. A directory that cannot be reduced
// (root, empty) is returned as-is.
func projectLabel(cwd string) string {
	if cwd == "" {
		return ""
	}
	base := filepath.Base(cwd)
	if base == "." || base == string(filepath.Separator) {
		return cwd
	}
	return base
}
