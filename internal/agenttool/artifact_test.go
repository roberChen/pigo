package agenttool

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/session"
)

// This file implements artifact URI regressions for read/view_image (SPEC A1).

func t0() time.Time { return time.Unix(1700000000, 0).UTC() }

func testArtifactStore(t *testing.T) (*session.ArtifactStore, string) {
	t.Helper()
	base := filepath.Join(t.TempDir(), "state")
	store, err := session.NewArtifactStore(base)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store, base
}

func pngBytes(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestReadToolArtifactURI(t *testing.T) {
	store, _ := testArtifactStore(t)
	ref, err := store.Put("document", "text/plain", []byte("alpha\nbeta\n"), t0())
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	tool := &ReadTool{Root: work, Artifacts: store}
	res, err := tool.Execute(context.Background(), "c", json.RawMessage(`{"path":"`+ref.URI+`"}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	text := resultText(res)
	if !strings.Contains(text, "     1\talpha") || !strings.Contains(text, "     2\tbeta") {
		t.Fatalf("artifact read output = %q", text)
	}

	// Without a resolver the URI is rejected with a clear error, not treated as
	// a workspace path.
	plain := &ReadTool{Root: work}
	res, err = plain.Execute(context.Background(), "c", json.RawMessage(`{"path":"`+ref.URI+`"}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(resultText(res), "artifact resolution is unavailable") {
		t.Fatalf("no-resolver read result = %q", resultText(res))
	}
}

func TestViewImageToolArtifactURI(t *testing.T) {
	store, _ := testArtifactStore(t)
	data := pngBytes(t)
	ref, err := store.Put("image", "image/png", data, t0())
	if err != nil {
		t.Fatal(err)
	}
	tool := &ViewImageTool{Root: t.TempDir(), Artifacts: store}
	res, err := tool.Execute(context.Background(), "c", json.RawMessage(`{"path":"`+ref.URI+`"}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Content) != 2 {
		t.Fatalf("view_image artifact content = %d blocks", len(res.Content))
	}
	img, ok := res.Content[0].(agentcore.ImageContent)
	if !ok || img.MimeType != "image/png" {
		t.Fatalf("view_image artifact block = %#v", res.Content[0])
	}
	decoded, err := base64.StdEncoding.DecodeString(img.Data)
	if err != nil || !bytes.Equal(decoded, data) {
		t.Fatalf("view_image artifact bytes mismatch: err=%v", err)
	}
	if !strings.Contains(resultText(res), ref.URI) {
		t.Fatalf("view_image artifact descriptor = %q", resultText(res))
	}
}

func TestReadToolArtifactURIRejectsEscapingPath(t *testing.T) {
	store, _ := testArtifactStore(t)
	tool := &ReadTool{Root: t.TempDir(), Artifacts: store}
	res, err := tool.Execute(context.Background(), "c", json.RawMessage(`{"path":"artifact:../../escape"}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(resultText(res), "invalid URI") {
		t.Fatalf("bad artifact URI result = %q", resultText(res))
	}
}

func TestReadAndWriteRejectSymlinkEscape(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	read := &ReadTool{Root: root}
	res, err := read.Execute(context.Background(), "c", json.RawMessage(`{"path":"link/secret.txt"}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(resultText(res), "outside the workspace root") {
		t.Fatalf("read symlink escape result = %q", resultText(res))
	}
	write := &WriteTool{Root: root}
	res, err = write.Execute(context.Background(), "c", json.RawMessage(`{"path":"link/new.txt","content":"x"}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(resultText(res), "outside the workspace root") {
		t.Fatalf("write symlink escape result = %q", resultText(res))
	}
}

func TestWriteRejectsDanglingSymlinkTarget(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	cases := []struct {
		name   string
		target string
	}{
		{"absolute", filepath.Join(outside, "victim.txt")},
		{"relative", filepath.Join("..", filepath.Base(outside), "victim.txt")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			link := filepath.Join(root, "escape-"+tc.name)
			if err := os.Symlink(tc.target, link); err != nil {
				t.Fatal(err)
			}
			write := &WriteTool{Root: root}
			res, err := write.Execute(context.Background(), "c", json.RawMessage(`{"path":"escape-`+tc.name+`","content":"x"}`), nil)
			if err != nil {
				t.Fatal(err)
			}
			if resultText(res) == "" || strings.Contains(resultText(res), "Wrote") {
				t.Fatalf("write dangling symlink result = %q, want error", resultText(res))
			}
			victim := filepath.Join(outside, "victim.txt")
			if _, err := os.Stat(victim); !os.IsNotExist(err) {
				t.Fatalf("write followed dangling symlink outside root; victim stat err = %v", err)
			}
		})
	}
}

func TestWriteCreatesFileUnderMissingExtraRoot(t *testing.T) {
	root := t.TempDir()
	extra := filepath.Join(t.TempDir(), "missing-skills")
	write := &WriteTool{Root: root, ExtraRoots: []string{extra}}
	target := filepath.Join(extra, "new", "SKILL.md")
	res, err := write.Execute(context.Background(), "c", json.RawMessage(`{"path":`+mustJSONString(target)+`,"content":"skill"}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(resultText(res), "outside the workspace root") || strings.Contains(resultText(res), "invalid root") {
		t.Fatalf("missing extra root write failed: %q", resultText(res))
	}
	data, err := os.ReadFile(target)
	if err != nil || string(data) != "skill" {
		t.Fatalf("missing extra root target = %q, err=%v", data, err)
	}
}

func mustJSONString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestWriteAndEditRejectArtifactURIs(t *testing.T) {
	uri := "artifact:" + strings.Repeat("a", 64)
	root := t.TempDir()
	write := &WriteTool{Root: root}
	res, err := write.Execute(context.Background(), "c", json.RawMessage(`{"path":`+mustJSONString(uri)+`,"content":"x"}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(resultText(res), "artifact URIs are read-only") {
		t.Fatalf("write artifact URI result = %q", resultText(res))
	}
	if _, err := os.Stat(filepath.Join(root, uri)); !os.IsNotExist(err) {
		t.Fatalf("write created a literal artifact URI file: %v", err)
	}
	edit := &EditTool{Root: root}
	res, err = edit.Execute(context.Background(), "c", json.RawMessage(`{"path":`+mustJSONString(uri)+`,"old_string":"a","new_string":"b"}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(resultText(res), "artifact URIs are read-only") {
		t.Fatalf("edit artifact URI result = %q", resultText(res))
	}
}

func TestWriteRejectsMissingExtraRootWithSymlinkedAncestor(t *testing.T) {
	cases := []struct {
		name      string
		makeExtra func(t *testing.T) (extra, victim string)
	}{
		{
			name: "immediate-symlink",
			makeExtra: func(t *testing.T) (string, string) {
				base := t.TempDir()
				outside := t.TempDir()
				link := filepath.Join(base, "link")
				if err := os.Symlink(outside, link); err != nil {
					t.Fatal(err)
				}
				return filepath.Join(link, "missing-skills"), filepath.Join(outside, "missing-skills", "new", "SKILL.md")
			},
		},
		{
			name: "intermediate-symlink",
			makeExtra: func(t *testing.T) (string, string) {
				base := t.TempDir()
				outside := t.TempDir()
				link := filepath.Join(base, "link")
				if err := os.Symlink(outside, link); err != nil {
					t.Fatal(err)
				}
				return filepath.Join(link, "nested", "missing-skills"), filepath.Join(outside, "nested", "missing-skills", "new", "SKILL.md")
			},
		},
		{
			name: "dangling-ancestor",
			makeExtra: func(t *testing.T) (string, string) {
				base := t.TempDir()
				outside := t.TempDir()
				link := filepath.Join(base, "dangling")
				if err := os.Symlink(filepath.Join(outside, "missing-target"), link); err != nil {
					t.Fatal(err)
				}
				return filepath.Join(link, "skills"), filepath.Join(outside, "missing-target", "skills", "new", "SKILL.md")
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			extra, victim := tc.makeExtra(t)
			write := &WriteTool{Root: t.TempDir(), ExtraRoots: []string{extra}}
			target := filepath.Join(extra, "new", "SKILL.md")
			res, err := write.Execute(context.Background(), "c", json.RawMessage(`{"path":`+mustJSONString(target)+`,"content":"x"}`), nil)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(resultText(res), "invalid root") && !strings.Contains(resultText(res), "symlink") && !strings.Contains(resultText(res), "outside the workspace root") {
				t.Fatalf("symlinked missing root result = %q, want boundary error", resultText(res))
			}
			if _, err := os.Stat(victim); !os.IsNotExist(err) {
				t.Fatalf("write escaped through missing-root ancestor; victim stat err = %v", err)
			}
		})
	}
}
