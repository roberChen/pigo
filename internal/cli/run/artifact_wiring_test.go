package run

import (
	"os"
	"path/filepath"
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
}

func containsString(xs []string, want string) bool {
	for _, x := range xs {
		if x == want {
			return true
		}
	}
	return false
}
