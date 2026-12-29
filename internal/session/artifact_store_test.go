// This file tests the session-state ArtifactStore (SPEC A1): full-64 URIs,
// content/meta verification, multi-use metadata, and resolution.
package session

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
)

func newTestArtifactStore(t *testing.T) (*ArtifactStore, string) {
	t.Helper()
	dir := t.TempDir()
	s, err := NewArtifactStoreForSession(dir, "s-test")
	if err != nil {
		t.Fatal(err)
	}
	return s, dir
}

func TestArtifactPutVerifyReadRoundTrip(t *testing.T) {
	s, _ := newTestArtifactStore(t)
	data := []byte("hello artifact")
	ref, err := s.Put("file-manifest", "text/plain", data, time.Unix(123, 0))
	if err != nil {
		t.Fatal(err)
	}
	if len(ref.URI) != len("artifact:")+64 || ref.SHA256 != ref.URI[len("artifact:"):] {
		t.Fatalf("unexpected URI/SHA: %+v", ref)
	}
	if ref.Bytes != int64(len(data)) || ref.Kind != "file-manifest" || ref.Mime != "text/plain" {
		t.Fatalf("unexpected ref: %+v", ref)
	}
	if err := s.Verify(ref); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	got, err := s.Read(ref)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("read mismatch: %q", got)
	}
	gotRef, err := s.Resolve(ref.URI, nil)
	if err != nil {
		t.Fatal(err)
	}
	if gotRef.URI != ref.URI || gotRef.Kind != ref.Kind || gotRef.Mime != ref.Mime || gotRef.Bytes != ref.Bytes {
		t.Fatalf("resolved mismatch: %+v vs %+v", gotRef, ref)
	}
}

func TestArtifactMultiUseMetaAndResolution(t *testing.T) {
	s, _ := newTestArtifactStore(t)
	data := []byte("same bytes")
	a, err := s.Put("injection", "application/json", data, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.Put("hit-manifest", "application/json", data, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if a.SHA256 != b.SHA256 || a.URI != b.URI {
		t.Fatalf("same bytes should share URI: %+v %+v", a, b)
	}
	if _, err := s.Resolve(a.URI, nil); !errors.Is(err, ErrArtifactAmbiguous) {
		t.Fatalf("bare URI with two non-image uses should be ambiguous, got %v", err)
	}
	got, err := s.ResolveFor(a.URI, nil, "hit-manifest")
	if err != nil {
		t.Fatal(err)
	}
	if got.Mime != "application/json" {
		t.Fatalf("wrong use resolved: %+v", got)
	}
	// A hint selects an exact use even when the bare URI is ambiguous.
	imgBytes := []byte("\x89PNG\r\n\x1a\nimage")
	img, err := s.Put("image", "image/png", imgBytes, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	gotImg, err := s.Resolve(img.URI, &agentcore.ArtifactRef{Kind: "image", Mime: "image/png"})
	if err != nil || gotImg.Kind != "image" {
		t.Fatalf("hint resolve: %+v err=%v", gotImg, err)
	}
	// A second image use is ambiguous for image resolution but read can still
	// select the unique non-image use.
	_, err = s.Put("image", "image/webp", imgBytes, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ResolveFor(img.URI, nil, "image"); !errors.Is(err, ErrArtifactAmbiguous) {
		t.Fatalf("two image uses should be ambiguous, got %v", err)
	}
	gotRead, err := s.ResolveFor(img.URI, nil, "")
	if !errors.Is(err, ErrArtifactKindMismatch) && !errors.Is(err, ErrArtifactAmbiguous) {
		t.Fatalf("image-only bare read should not pick an image use: %+v %v", gotRead, err)
	}
}

func TestArtifactHalfStateRepairAndCorruption(t *testing.T) {
	s, _ := newTestArtifactStore(t)
	data := []byte("repair-me")
	ref, err := s.Put("image", "image/png", data, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	metaPath := filepath.Join(s.Root(), ref.SHA256+".meta", artifactUseKey("image", "image/png")+".json")
	raw, err := os.ReadFile(metaPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(metaPath); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Resolve(ref.URI, &agentcore.ArtifactRef{Kind: "image", Mime: "image/png"}); !errors.Is(err, ErrArtifactNotFound) {
		t.Fatalf("missing meta should fail resolution, got %v", err)
	}
	// Put repairs the missing metadata and verifies.
	repaired, err := s.Put("image", "image/png", data, time.Time{})
	if err != nil || repaired.URI != ref.URI {
		t.Fatalf("repair put: %+v err=%v", repaired, err)
	}
	// A corrupt content file fails verification; a correct Put repairs it.
	contentPath := filepath.Join(s.Root(), ref.SHA256)
	if err := os.WriteFile(contentPath, []byte("bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.Verify(repaired); !errors.Is(err, ErrArtifactCorrupt) {
		t.Fatalf("corrupt content should fail verify, got %v", err)
	}
	if _, err := s.Put("image", "image/png", data, time.Time{}); err != nil {
		t.Fatalf("re-put after corruption: %v", err)
	}
	if err := s.Verify(repaired); err != nil {
		t.Fatalf("verify after repair: %v", err)
	}
	if len(raw) == 0 {
		t.Fatal("fixture meta unexpectedly empty")
	}
}

func TestArtifactSingleImageBareReadAndLegacyViewImage(t *testing.T) {
	s, _ := newTestArtifactStore(t)
	imgBytes := []byte("\x89PNG\r\n\x1a\nsingle")
	img, err := s.Put("image", "image/png", imgBytes, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ResolveFor(img.URI, nil, ""); !errors.Is(err, ErrArtifactKindMismatch) {
		t.Fatalf("single image bare read must not resolve as read: %v", err)
	}
	if _, err := s.ResolveFor(img.URI, &img, ""); !errors.Is(err, ErrArtifactKindMismatch) {
		t.Fatalf("read with image hint must be rejected: %v", err)
	}
	got, err := s.ResolveFor(img.URI, nil, "image")
	if err != nil || got.Kind != "image" {
		t.Fatalf("view_image resolve: %+v err=%v", got, err)
	}
	legacy := []byte("legacy text")
	sha := sha256Hex(legacy)
	if err := os.WriteFile(filepath.Join(s.Root(), sha), legacy, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ResolveFor("artifact:"+sha, nil, "image"); err == nil {
		t.Fatal("legacy no-meta content must not resolve as view_image")
	}
}

func TestArtifactConcurrentPutPreservesFirstMeta(t *testing.T) {
	dir := t.TempDir()
	s1, err := NewArtifactStoreForSession(dir, "s-concurrent")
	if err != nil {
		t.Fatal(err)
	}
	s2, err := NewArtifactStoreForSession(dir, "s-concurrent")
	if err != nil {
		t.Fatal(err)
	}
	data := []byte("concurrent-meta")
	t1 := time.Unix(11, 0)
	t2 := time.Unix(22, 0)
	type result struct {
		ref agentcore.ArtifactRef
		err error
	}
	ch := make(chan result, 2)
	go func() { r, e := s1.Put("injection", "application/json", data, t1); ch <- result{r, e} }()
	go func() { r, e := s2.Put("injection", "application/json", data, t2); ch <- result{r, e} }()
	r1 := <-ch
	r2 := <-ch
	if r1.err != nil || r2.err != nil {
		t.Fatalf("concurrent put: %v / %v", r1.err, r2.err)
	}
	if !r1.ref.CreatedAt.Equal(r2.ref.CreatedAt) {
		t.Fatalf("concurrent Put changed first CreatedAt: %v vs %v", r1.ref.CreatedAt, r2.ref.CreatedAt)
	}
	if !r1.ref.CreatedAt.Equal(t1) && !r1.ref.CreatedAt.Equal(t2) {
		t.Fatalf("unexpected CreatedAt %v", r1.ref.CreatedAt)
	}
}

func TestArtifactRejectsSymlinkRootAndMetaDir(t *testing.T) {
	base := t.TempDir()
	outside := t.TempDir()
	stateBase := filepath.Join(base, "state", "s-link")
	if err := os.MkdirAll(stateBase, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(stateBase, "artifacts")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if _, err := NewArtifactStore(stateBase); err == nil {
		t.Fatal("symlink artifacts root accepted")
	}
	// meta directory symlink
	stateBase2 := filepath.Join(base, "state", "s-link2")
	s, err := NewArtifactStore(stateBase2)
	if err != nil {
		t.Fatal(err)
	}
	data := []byte("meta-symlink")
	sha := sha256Hex(data)
	if err := os.WriteFile(filepath.Join(s.Root(), sha), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(s.Root(), sha+".meta")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if _, err := s.Put("injection", "application/json", data, time.Time{}); err == nil {
		t.Fatal("symlink meta dir accepted")
	}
}

func TestArtifactExactUseCaseAndRequiredSHA(t *testing.T) {
	s, _ := newTestArtifactStore(t)
	data := []byte("case-sensitive")
	a, err := s.Put("Use", "application/x-demo;token=ABC", data, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.Put("use", "application/x-demo;token=abc", data, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if a.Kind == b.Kind || a.Mime == b.Mime {
		t.Fatalf("case-distinct uses collapsed: %+v / %+v", a, b)
	}
	if _, err := s.Resolve(a.URI, nil); !errors.Is(err, ErrArtifactAmbiguous) {
		t.Fatalf("case-distinct uses should be ambiguous, got %v", err)
	}
	bad := a
	bad.SHA256 = ""
	if err := s.Verify(bad); !errors.Is(err, ErrArtifactCorrupt) {
		t.Fatalf("missing SHA accepted: %v", err)
	}
}

func TestArtifactReadRejectsMetaBytesMismatch(t *testing.T) {
	s, _ := newTestArtifactStore(t)
	ref, err := s.Put("file-manifest", "text/plain", []byte("hello"), time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	metaPath := filepath.Join(s.Root(), ref.SHA256+".meta", artifactUseKey("file-manifest", "text/plain")+".json")
	raw, err := os.ReadFile(metaPath)
	if err != nil {
		t.Fatal(err)
	}
	var rec map[string]any
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatal(err)
	}
	rec["bytes"] = 6
	bad, _ := json.Marshal(rec)
	if err := os.WriteFile(metaPath, bad, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.Verify(ref); !errors.Is(err, ErrArtifactCorrupt) {
		t.Fatalf("verify meta bytes mismatch: %v", err)
	}
	if _, err := s.Read(ref); !errors.Is(err, ErrArtifactCorrupt) {
		t.Fatalf("read meta bytes mismatch: %v", err)
	}
}

func TestArtifactAnchoredRootRejectsPostConstructionSymlink(t *testing.T) {
	s, _ := newTestArtifactStore(t)
	data := []byte("anchored")
	ref, err := s.Put("file-manifest", "text/plain", data, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	root := s.Root()
	old := root + ".old"
	if err := os.Rename(root, old); err != nil {
		t.Skipf("rename root unsupported: %v", err)
	}
	outside := t.TempDir()
	// Place decoy content/meta at the symlink target with different bytes.
	decoy := []byte("DECOY-DATA-THAT-MUST-NOT-BE-READ")
	decoySHA := sha256Hex(decoy)
	if err := os.WriteFile(filepath.Join(outside, decoySHA), decoy, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, root); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	got, err := s.Read(ref)
	if err != nil {
		t.Fatalf("anchored read failed after root path replacement: %v", err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("read escaped anchored root: got %q", got)
	}
	if err := s.Verify(ref); err != nil {
		t.Fatalf("anchored verify failed after root replacement: %v", err)
	}
}

func TestArtifactLegacyNoMetaAndImageRejects(t *testing.T) {
	s, _ := newTestArtifactStore(t)
	// A legacy non-image content without metadata is readable as unknown/octet.
	legacy := []byte("legacy text")
	sha := sha256Hex(legacy)
	if err := os.WriteFile(filepath.Join(s.Root(), sha), legacy, 0o600); err != nil {
		t.Fatal(err)
	}
	ref, err := s.ResolveFor("artifact:"+sha, nil, "")
	if err != nil || ref.Kind != "unknown" || ref.Mime != "application/octet-stream" {
		t.Fatalf("legacy resolve: %+v err=%v", ref, err)
	}
	if got, err := s.Read(ref); err != nil || !bytes.Equal(got, legacy) {
		t.Fatalf("legacy read after resolve: %q err=%v", got, err)
	}
	// Image bytes without metadata must not be guessed.
	img := []byte("\x89PNG\r\n\x1a\nraw")
	imgSHA := sha256Hex(img)
	if err := os.WriteFile(filepath.Join(s.Root(), imgSHA), img, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Resolve("artifact:"+imgSHA, nil); !errors.Is(err, ErrArtifactMetaMissing) {
		t.Fatalf("legacy image without meta should fail, got %v", err)
	}
	bmp := []byte("BM\x00\x00\x00\x00bmp")
	bmpSHA := sha256Hex(bmp)
	if err := os.WriteFile(filepath.Join(s.Root(), bmpSHA), bmp, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Resolve("artifact:"+bmpSHA, nil); !errors.Is(err, ErrArtifactMetaMissing) {
		t.Fatalf("legacy BMP without meta should fail, got %v", err)
	}
}

func TestArtifactRejectsBadURIAndOversize(t *testing.T) {
	s, _ := newTestArtifactStore(t)
	for _, uri := range []string{"artifact:short", "/tmp/x", "artifact:zz" + string(bytes.Repeat([]byte("0"), 62))} {
		if _, err := s.Resolve(uri, nil); err == nil {
			t.Fatalf("invalid URI %q accepted", uri)
		}
	}
	tooBig := make([]byte, agentcore.MaxArtifactBytes+1)
	if _, err := s.Put("file-manifest", "application/octet-stream", tooBig, time.Time{}); !errors.Is(err, ErrArtifactTooLarge) {
		t.Fatalf("oversize put: %v", err)
	}
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
