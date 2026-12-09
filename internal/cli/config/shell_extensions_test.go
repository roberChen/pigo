// This file tests the session shell's harness-facing commands: vfs reads the
// virtual tree, sandbox reports the boundary honestly, and agent list answers
// from the session's live configuration.
package config

import (
	"context"
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/builtinskills"
	"github.com/roberChen/pigo/internal/sessionshell"
)

// runCapture runs one command on the session shell and returns its status and
// combined output.
func runCapture(t *testing.T, sess *Session, script string) (int, string) {
	t.Helper()
	var out strings.Builder
	code := sess.Shell.Run(context.Background(), script, sessionshell.RunOptions{Stdout: &out, Stderr: &out})
	return code, out.String()
}

func TestVfsReadsTheVirtualTree(t *testing.T) {
	sess, err := NewSession(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Shell.Close()

	code, out := runCapture(t, sess, `vfs ls`)
	if code != 0 {
		t.Fatalf("vfs ls exited %d: %s", code, out)
	}
	names := builtinskills.BuiltinSkillNames()
	if len(names) == 0 {
		t.Skip("no built-in skills in this build")
	}
	if !strings.Contains(out, names[0]+"/") {
		t.Errorf("vfs ls = %q, want %q", out, names[0]+"/")
	}

	code, out = runCapture(t, sess, `vfs cat `+builtinskills.VirtualPath(names[0], "SKILL.md"))
	if code != 0 || strings.TrimSpace(out) == "" {
		t.Errorf("vfs cat exited %d with %d bytes", code, len(out))
	}

	if code, out := runCapture(t, sess, `vfs cat pigo://skills/nope/SKILL.md`); code == 0 {
		t.Errorf("vfs cat of a missing file succeeded: %q", out)
	}
	if code, out := runCapture(t, sess, `vfs frobnicate`); code != 2 {
		t.Errorf("unknown vfs subcommand exited %d: %q", code, out)
	}
}

func TestSandboxStatusIsHonest(t *testing.T) {
	sess, err := NewSession(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Shell.Close()

	code, out := runCapture(t, sess, `sandbox status`)
	if code != 0 {
		t.Fatalf("sandbox status exited %d: %s", code, out)
	}
	if !strings.Contains(out, "no path restrictions are enforced") {
		t.Errorf("sandbox status = %q, want it to say the boundary is not enforced", out)
	}
	// A subcommand that is not implemented must say so, not pretend.
	if code, out := runCapture(t, sess, `sandbox deny /etc`); code != 1 || !strings.Contains(out, "not implemented") {
		t.Errorf("sandbox deny exited %d: %q", code, out)
	}
}

func TestAgentListFollowsTheSessionStore(t *testing.T) {
	sess, err := NewSession(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Shell.Close()

	if code, out := runCapture(t, sess, `agent list`); code != 0 || !strings.Contains(out, "no agents") {
		t.Fatalf("agent list on an empty session exited %d: %q", code, out)
	}
	if code, out := runCapture(t, sess, `agent add researcher --description "reads" --tools read,grep`); code != 0 {
		t.Fatalf("agent add exited %d: %q", code, out)
	}
	code, out := runCapture(t, sess, `agent list`)
	if code != 0 || !strings.Contains(out, "researcher") || !strings.Contains(out, "tools=read,grep") {
		t.Errorf("agent list = %q (exit %d), want the agent just added", out, code)
	}
	// Managing a running sub-agent is not wired into the shell yet, and says so.
	if code, out := runCapture(t, sess, `agent run researcher --prompt hi`); code != 1 || !strings.Contains(out, "not implemented") {
		t.Errorf("agent run exited %d: %q", code, out)
	}
}
