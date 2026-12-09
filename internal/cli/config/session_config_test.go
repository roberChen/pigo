// This file tests the session's live configuration store: the pigorc DSL works in
// any command of the session (not only inside a pigorc file), records land in the
// store as they happen, and the harness is notified so it can apply them.
package config

import (
	"context"
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/sessionshell"
)

// runOnSession runs one command on the session's shell, the way the bash tool, a
// hook or /sh would.
func runOnSession(t *testing.T, sess *Session, script string) {
	t.Helper()
	var out strings.Builder
	code := sess.Shell.Run(context.Background(), script, sessionshell.RunOptions{Stdout: &out, Stderr: &out})
	if code != 0 {
		t.Fatalf("command %q exited with %d: %s", script, code, out.String())
	}
}

// TestSessionDSLWorksInAnyCommand is the point of the session store: a config
// command typed in the bash tool (or /sh, or a hook) is the same command a pigorc
// file would run, and it configures the session.
func TestSessionDSLWorksInAnyCommand(t *testing.T) {
	sess, err := NewSession(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Shell.Close()

	runOnSession(t, sess, `option model glm-5.4`)
	runOnSession(t, sess, `hook add PreToolUse --command 'echo guard'`)
	runOnSession(t, sess, `agent add researcher --description "reads" --tools read,grep`)
	runOnSession(t, sess, `provider add mycorp --base-url https://llm.example --model m1`)

	p := sess.Config.Pigorc()
	if got := p.Options["model"]; got != "glm-5.4" {
		t.Errorf("model option = %q, want glm-5.4", got)
	}
	if len(p.Hooks["PreToolUse"]) != 1 {
		t.Errorf("PreToolUse hooks = %v, want one", p.Hooks["PreToolUse"])
	}
	if len(p.Agents) != 1 || p.Agents[0].Name != "researcher" {
		t.Errorf("agents = %+v, want researcher", p.Agents)
	}
	if len(p.Providers) != 1 || p.Providers[0].Name != "mycorp" {
		t.Errorf("providers = %+v, want mycorp", p.Providers)
	}
}

// TestSessionStoreNotifies verifies the harness hears about every record, with a
// snapshot it can read without racing the next one.
func TestSessionStoreNotifies(t *testing.T) {
	sess, err := NewSession(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Shell.Close()

	var seen []string
	sess.Config.SetOnChange(func(p *Pigorc) {
		seen = append(seen, p.Options["model"])
	})

	runOnSession(t, sess, `option model first`)
	runOnSession(t, sess, `option model second`)

	if len(seen) != 2 || seen[0] != "first" || seen[1] != "second" {
		t.Errorf("listener saw %v, want [first second]", seen)
	}
	// A snapshot is a copy: mutating it must not reach the store.
	snap := sess.Config.Pigorc()
	snap.Options["model"] = "tampered"
	if got := sess.Config.Pigorc().Options["model"]; got != "second" {
		t.Errorf("store model = %q, want second (snapshots must be copies)", got)
	}
}

// TestEmitKeepsRecordsOnOneLine verifies a value containing a newline cannot
// forge a second record.
func TestEmitKeepsRecordsOnOneLine(t *testing.T) {
	store := NewSessionConfig()
	store.Emit("option", "model", "a\noption thinking-level high")
	p := store.Pigorc()
	if got := p.Options["model"]; !strings.HasPrefix(got, "a option thinking-level high") {
		t.Errorf("model = %q, want the newline folded into one value", got)
	}
	if _, ok := p.Options["thinking-level"]; ok {
		t.Error("a newline in a value produced a second record")
	}
}

// TestSessionShellStateSurvivesPigorc verifies the DSL functions stay defined in
// the session shell after an evaluation, so a later command can still call them.
func TestSessionShellStateSurvivesPigorc(t *testing.T) {
	sess, err := NewSession(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Shell.Close()

	runOnSession(t, sess, `option model before`)
	runOnSession(t, sess, `option model after`)
	if got := sess.Config.Pigorc().Options["model"]; got != "after" {
		t.Errorf("model = %q, want after", got)
	}
}
