package run

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenttool"
)

// This file implements A1 ExtraRoots/artifact attachment regressions.

type nilArtifactResolver struct{}

func (nilArtifactResolver) ResolveFor(string, *agentcore.ArtifactRef, string) (agentcore.ArtifactRef, error) {
	return agentcore.ArtifactRef{}, nil
}
func (nilArtifactResolver) Read(agentcore.ArtifactRef) ([]byte, error) { return nil, nil }

func TestExtraRootsSplitAndSessionArtifactAttachment(t *testing.T) {
	state := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	readRoots := ReadOnlyExtraRoots(state)
	hasState := false
	for _, r := range readRoots {
		if r == state {
			hasState = true
		}
	}
	if !hasState {
		t.Fatalf("ReadOnlyExtraRoots(%q) = %v, missing state base", state, readRoots)
	}
	for _, r := range WritableExtraRoots() {
		if r == state {
			t.Fatalf("WritableExtraRoots includes session state base %q", state)
		}
	}
	read := &agenttool.ReadTool{Root: t.TempDir()}
	view := &agenttool.ViewImageTool{Root: t.TempDir()}
	write := &agenttool.WriteTool{Root: t.TempDir()}
	edit := &agenttool.EditTool{Root: t.TempDir()}
	tools := []agentcore.AgentTool{read, view, write, edit}
	if err := AttachSessionArtifacts(tools, nilArtifactResolver{}, state); err != nil {
		t.Fatal(err)
	}
	if read.Artifacts == nil || view.Artifacts == nil {
		t.Fatal("read/view_image did not receive the artifact resolver")
	}
	if write.ExtraRoots != nil || edit.ExtraRoots != nil {
		t.Fatalf("write/edit received extra roots: %v / %v", write.ExtraRoots, edit.ExtraRoots)
	}
	if !containsString(read.ExtraRoots, state) || !containsString(view.ExtraRoots, state) {
		t.Fatalf("read/view_image extra roots missing state: %v / %v", read.ExtraRoots, view.ExtraRoots)
	}
	link := filepath.Join(t.TempDir(), "state-link")
	if err := os.Symlink(state, link); err != nil {
		t.Fatal(err)
	}
	if err := AttachSessionArtifacts(tools, nilArtifactResolver{}, link); err == nil {
		t.Fatal("AttachSessionArtifacts accepted a symlinked state base")
	}
	if err := AttachSessionArtifacts(tools, nilArtifactResolver{}, state); err != nil {
		t.Fatalf("idempotent second attachment failed: %v", err)
	}
	if got := countString(read.ExtraRoots, state); got != 1 {
		t.Fatalf("state root attached %d times, want once", got)
	}
	fileBase := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(fileBase, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := AttachSessionArtifacts(tools, nilArtifactResolver{}, fileBase); err == nil {
		t.Fatal("AttachSessionArtifacts accepted a regular file as state base")
	}

	// Execution-level boundary: read reaches the attached state root, while
	// write/edit (which never receive that root) still reject it.
	stateFile := filepath.Join(state, "secret.txt")
	if err := os.WriteFile(stateFile, []byte("state"), 0o600); err != nil {
		t.Fatal(err)
	}
	rawPath, _ := json.Marshal(stateFile)
	res, err := read.Execute(context.Background(), "c", json.RawMessage(`{"path":`+string(rawPath)+`}`), nil)
	if err != nil || !strings.Contains(agentcore.ContentToText(res.Content), "state") {
		t.Fatalf("read attached state root: res=%+v err=%v", res, err)
	}
	res, err = write.Execute(context.Background(), "c", json.RawMessage(`{"path":`+string(rawPath)+`,"content":"x"}`), nil)
	if err != nil || !strings.Contains(agentcore.ContentToText(res.Content), "outside the workspace root") {
		t.Fatalf("write reached state root: res=%+v err=%v", res, err)
	}
}

func countString(xs []string, want string) int {
	n := 0
	for _, x := range xs {
		if x == want {
			n++
		}
	}
	return n
}

func containsString(xs []string, want string) bool {
	for _, x := range xs {
		if x == want {
			return true
		}
	}
	return false
}
