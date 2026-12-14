package agenthost

// TestG20_ReportGolden pins the *text* of the host's four reports against the
// goldens captured from the old implementation during P3 (spec-tui-host-split
// §8 P4, §9 G20; the capture inputs and the two normalisations are documented in
// testdata/g20/README.md).
//
// The goldens exist because every other report test goes through a fake host:
// once the TUI's /status, /memory, /perf and /session read Host methods, the
// four report *bodies* would have no coverage at all — a silent change to a line
// anyone can read in the TUI or the REPL would pass the whole suite.
//
// The test deliberately never calls cli/status, cli/memstatus or cli/perfcmd to
// compute the expected text: the host's own implementation calls those packages,
// so comparing against them would be a tautology (it would also be a tautology
// today and a false alarm the moment the host legitimately moved). It renders
// through the Host interface, normalises the two environment values the README
// names, and compares against the frozen file. Regenerate with:
//
//	go test ./internal/agenthost/ -run '^TestG20_ReportGolden$' -update

import (
	"context"
	"flag"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/perf"
	"github.com/roberChen/pigo/internal/session"
)

// g20Update rewrites the golden files from the host's current output. It is this
// test file's own flag on purpose: the repository has no -update convention, and
// a repo-wide one would let any golden test be rewritten by accident.
var g20Update = flag.Bool("update", false, "rewrite the G20 report goldens from the host's current output")

// g20PerfHeader matches the /perf header's two clock-derived fragments: the
// elapsed span and the wall clock at snapshot time.
var g20PerfHeader = regexp.MustCompile(`\(over [^,]+, snapshot [^)]+\)`)

// g20Normalize applies the two normalisations testdata/g20/README.md requires:
// the absolute working directory and the /perf header's span and clock. Nothing
// else is rewritten, so every other byte — including a changed label or a
// dropped line — fails the comparison.
func g20Normalize(t *testing.T, text string) string {
	t.Helper()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd: %v", err)
	}
	if cwd != "" {
		text = strings.ReplaceAll(text, cwd, "<CWD>")
	}
	return g20PerfHeader.ReplaceAllString(text, "(over <span>, snapshot <clock>)")
}

// newG20Host builds the host the goldens were captured from: model test-model on
// test-provider, thinking medium, system prompt "system prompt", --approve, and a
// resumed session whose header carries the fixed id and timestamps and whose two
// messages are the fixture's `hello` / `hi there` pair.
//
// It starts no run: every value in the four reports comes from the assembly and
// the resumed transcript, which is what makes the bodies reproducible.
func newG20Host(t *testing.T) *agentHost {
	t.Helper()
	t.Setenv("PIGO_HOME", t.TempDir())
	// The capture ran with stdout redirected to a file, so the renderers emitted
	// no ANSI colour; NO_COLOR makes that hold however the test is invoked.
	t.Setenv("NO_COLOR", "1")

	store, err := session.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("session.NewStore: %v", err)
	}
	created := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	header := session.SessionHeader{
		ID:           "session-fixed",
		CreatedAt:    created,
		UpdatedAt:    created,
		Model:        "test-model",
		Provider:     "test-provider",
		SystemPrompt: "system prompt",
		Cwd:          "/tmp/g20-project",
	}
	msgs := agentcore.MessageList{
		agentcore.UserMessage{
			RoleField: agentcore.RoleUser,
			Content:   agentcore.ContentList{agentcore.NewTextContent("hello")},
		},
		agentcore.AssistantMessage{
			RoleField:  agentcore.RoleAssistant,
			StopReason: agentcore.StopReasonEndTurn,
			Content:    agentcore.ContentList{agentcore.NewTextContent("hi there")},
		},
	}
	if _, err := store.AppendBranch(header, "", msgs); err != nil {
		t.Fatalf("AppendBranch: %v", err)
	}

	h, err := New(Spec{
		Model:         "test-model",
		ProviderName:  "test-provider",
		ThinkingLevel: agentcore.ThinkingMedium,
		SysPrompt:     "system prompt",
		Approve:       true,
		ResumeID:      header.ID,
		SessionStore:  store,
	}, nil)
	if err != nil {
		t.Fatalf("New(resume): %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	hh := h.(*agentHost)
	// The capture inputs: no skills, no plugins, no MCP servers, no memory store.
	if got := len(hh.Snapshot().Skills); got != 0 {
		t.Fatalf("the fixture loaded %d skills, want none (the goldens say skills: 0)", got)
	}
	if hh.Snapshot().MCP != nil {
		t.Fatalf("the fixture configured MCP servers: %+v", hh.Snapshot().MCP)
	}
	return hh
}

// TestG20_ReportGolden compares the host's four reports against the five frozen
// goldens: StatusReport, SessionReport, MemoryReport, and PerfReport twice (the
// plain form and the /perf reset form).
func TestG20_ReportGolden(t *testing.T) {
	h := newG20Host(t)
	dir := filepath.Join("testdata", "g20")

	cases := []struct {
		name  string
		file  string
		write func() (string, error)
	}{
		{"status", "status.golden", h.StatusReport},
		{"session", "session.golden", h.SessionReport},
		{"memory", "memory.golden", h.MemoryReport},
		// The capture cleared the process-wide counters before both perf reports
		// (testdata/g20/README.md), so no stage rows are present in the goldens.
		{"perf", "perf.golden", func() (string, error) {
			perf.Reset()
			return h.PerfReport(false)
		}},
		{"perf reset", "perf-reset.golden", func() (string, error) {
			perf.Reset()
			return h.PerfReport(true)
		}},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := c.write()
			if err != nil {
				t.Fatalf("report %s: %v", c.name, err)
			}
			if got == "" {
				t.Fatalf("report %s returned an empty body", c.name)
			}
			// Compare the normalised body line by line: the goldens were captured
			// with the same two substitutions, so anything else that moved is a
			// real change to a report the operator reads.
			gotNorm := g20Normalize(t, got)
			path := filepath.Join(dir, c.file)
			if *g20Update {
				if err := os.WriteFile(path, []byte(gotNorm), 0o600); err != nil {
					t.Fatalf("rewrite %s: %v", path, err)
				}
				return
			}
			wantBytes, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read golden %s: %v (run with -update to regenerate)", path, err)
			}
			want := string(wantBytes)
			if gotNorm == want {
				return
			}
			t.Errorf("report %s does not match %s\n--- got ---\n%s\n--- want ---\n%s\n%s",
				c.name, path, gotNorm, want, g20FirstDiff(want, gotNorm))
		})
	}
}

// g20FirstDiff reports the first differing line, so a failure names the line
// that moved instead of dumping two reports and leaving the reader to diff them.
func g20FirstDiff(want, got string) string {
	wantLines := strings.Split(want, "\n")
	gotLines := strings.Split(got, "\n")
	for i := 0; i < len(wantLines) || i < len(gotLines); i++ {
		var w, g string
		if i < len(wantLines) {
			w = wantLines[i]
		}
		if i < len(gotLines) {
			g = gotLines[i]
		}
		if w != g {
			return "first difference at line " + strconv.Itoa(i+1) + ":\n  want: " + w + "\n  got:  " + g
		}
	}
	return "no line difference (trailing whitespace?)"
}
