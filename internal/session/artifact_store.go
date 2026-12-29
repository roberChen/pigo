// This file implements the session-state ArtifactStore (SPEC A1): durable,
// content-addressed, path-independent artifact storage with per-use metadata.
// All file access is anchored on an os.Root handle so replacing the artifacts
// directory with a symlink after construction cannot escape the directory tree.
package session

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/imageload"
)

const (
	artifactDirPerm  os.FileMode = 0o700
	artifactFilePerm os.FileMode = 0o600
)

var (
	ErrArtifactNotFound     = errors.New("artifact: not found")
	ErrArtifactCorrupt      = errors.New("artifact: corrupt")
	ErrArtifactMetaMissing  = errors.New("artifact: metadata missing")
	ErrArtifactAmbiguous    = errors.New("artifact: ambiguous use metadata")
	ErrArtifactTooLarge     = errors.New("artifact: content too large")
	ErrArtifactMetaConflict = errors.New("artifact: metadata conflict")
	ErrArtifactKindMismatch = errors.New("artifact: kind mismatch")
)

// ArtifactStore stores immutable artifacts under one session state's
// artifacts/ directory. The zero value is unusable.
type ArtifactStore struct {
	rootPath string
	root     *os.Root
	mu       sync.Mutex
}

// SessionStateBase returns the per-session state directory under a session
// store root: <sessionStoreDir>/state/<sessionID>.
func SessionStateBase(sessionStoreDir, sessionID string) string {
	return filepath.Join(sessionStoreDir, "state", sessionID)
}

// NewArtifactStore opens/creates the artifact store rooted at
// <stateBase>/artifacts.
func NewArtifactStore(stateBase string) (*ArtifactStore, error) {
	if strings.TrimSpace(stateBase) == "" {
		return nil, fmt.Errorf("artifact: state base must not be empty")
	}
	stateBase = filepath.Clean(stateBase)
	if err := rejectSymlinkDir(stateBase); err != nil {
		return nil, fmt.Errorf("artifact: state base: %w", err)
	}
	rootPath := filepath.Join(stateBase, "artifacts")
	if err := mkdirAllAbsDurable(rootPath, artifactDirPerm); err != nil {
		return nil, fmt.Errorf("artifact: create artifacts root: %w", err)
	}
	rf, err := openRootNoSymlinks(rootPath)
	if err != nil {
		return nil, fmt.Errorf("artifact: open artifacts root: %w", err)
	}
	return &ArtifactStore{rootPath: rootPath, root: rf}, nil
}

// NewArtifactStoreForSession derives the state base from a session store
// directory and session id, then opens its artifact store.
func NewArtifactStoreForSession(sessionStoreDir, sessionID string) (*ArtifactStore, error) {
	if err := ValidateID(sessionID); err != nil {
		return nil, err
	}
	return NewArtifactStore(SessionStateBase(sessionStoreDir, sessionID))
}

// Root returns the artifacts directory path for diagnostics/tests only; no
// persisted reference may embed it.
func (s *ArtifactStore) Root() string {
	if s == nil {
		return ""
	}
	return s.rootPath
}

// Close releases the anchored root handle.
func (s *ArtifactStore) Close() error {
	if s == nil || s.root == nil {
		return nil
	}
	return s.root.Close()
}

// Put stores content bytes and one immutable (Kind, Mime) use. The returned ref
// carries the canonical full-64-hex URI and is fully verified before return.
func (s *ArtifactStore) Put(kind, mime string, data []byte, createdAt time.Time) (agentcore.ArtifactRef, error) {
	if s == nil || s.root == nil {
		return agentcore.ArtifactRef{}, fmt.Errorf("artifact: nil store")
	}
	if int64(len(data)) > agentcore.MaxArtifactBytes {
		return agentcore.ArtifactRef{}, fmt.Errorf("%w: %d bytes (max %d)", ErrArtifactTooLarge, len(data), agentcore.MaxArtifactBytes)
	}
	kind, mime = agentcore.NormalizeArtifactUse(kind, mime)
	if !utf8.ValidString(kind) || !utf8.ValidString(mime) {
		return agentcore.ArtifactRef{}, fmt.Errorf("artifact: kind/mime must be valid UTF-8")
	}
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	sum := sha256.Sum256(data)
	sha := hex.EncodeToString(sum[:])
	ref := agentcore.ArtifactRef{URI: agentcore.ArtifactURI(sha), SHA256: sha, Bytes: int64(len(data)), Kind: kind, Mime: mime, CreatedAt: createdAt.UTC()}

	s.mu.Lock()
	defer s.mu.Unlock()
	unlock, err := lockArtifactRoot(s.root)
	if err != nil {
		return agentcore.ArtifactRef{}, err
	}
	defer unlock()
	needWrite := true
	info, lerr := s.root.Lstat(sha)
	if lerr == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return agentcore.ArtifactRef{}, fmt.Errorf("%w: content path is not a regular file", ErrArtifactCorrupt)
		}
		if err := verifyContentRoot(s.root, sha, sha, int64(len(data))); err == nil {
			needWrite = false
		}
	} else if !os.IsNotExist(lerr) {
		return agentcore.ArtifactRef{}, fmt.Errorf("artifact: stat content: %w", lerr)
	}
	if needWrite {
		if err := writeFileAtomicRoot(s.root, sha, data); err != nil {
			return agentcore.ArtifactRef{}, fmt.Errorf("artifact: write content: %w", err)
		}
		if err := syncDirRoot(s.root, "."); err != nil {
			return agentcore.ArtifactRef{}, fmt.Errorf("artifact: fsync artifacts root: %w", err)
		}
		if err := verifyContentRoot(s.root, sha, sha, int64(len(data))); err != nil {
			return agentcore.ArtifactRef{}, err
		}
	}
	metaDir := sha + ".meta"
	if err := mkdirAllRoot(s.root, metaDir, artifactDirPerm); err != nil {
		return agentcore.ArtifactRef{}, fmt.Errorf("artifact: create meta dir: %w", err)
	}
	metaRel := filepath.Join(metaDir, artifactUseKey(kind, mime)+".json")
	if existing, err := readMetaRoot(s.root, metaRel, sha, kind, mime); err == nil {
		ref.CreatedAt = existing.CreatedAt
		if err := s.verifyRef(ref); err != nil {
			return agentcore.ArtifactRef{}, err
		}
		return ref, nil
	} else if !errors.Is(err, ErrArtifactNotFound) {
		return agentcore.ArtifactRef{}, err
	}
	rec := artifactMetaRecord{Version: 1, SHA256: sha, Bytes: int64(len(data)), Kind: kind, Mime: mime, CreatedAt: createdAt.UTC()}
	raw, err := json.Marshal(rec)
	if err != nil {
		return agentcore.ArtifactRef{}, fmt.Errorf("artifact: encode meta: %w", err)
	}
	if len(raw) > 1<<20 {
		return agentcore.ArtifactRef{}, fmt.Errorf("artifact: metadata too large")
	}
	if existing, err := writeMetaNoReplaceRoot(s.root, metaRel, raw, sha, kind, mime); err != nil {
		return agentcore.ArtifactRef{}, err
	} else if existing != nil {
		ref.CreatedAt = existing.CreatedAt
	}
	if err := syncDirRoot(s.root, "."); err != nil {
		return agentcore.ArtifactRef{}, fmt.Errorf("artifact: fsync artifacts root after meta: %w", err)
	}
	if err := s.verifyRef(ref); err != nil {
		return agentcore.ArtifactRef{}, err
	}
	return ref, nil
}

// Verify checks content bytes and the use-specific metadata of ref.
func (s *ArtifactStore) Verify(ref agentcore.ArtifactRef) error {
	if s == nil || s.root == nil {
		return fmt.Errorf("artifact: nil store")
	}
	return s.verifyRef(ref)
}

func (s *ArtifactStore) verifyRef(ref agentcore.ArtifactRef) error {
	sha, err := agentcore.ParseArtifactURI(ref.URI)
	if err != nil {
		return err
	}
	if ref.SHA256 == "" || ref.SHA256 != sha {
		return fmt.Errorf("%w: ref sha %q does not match uri %q", ErrArtifactCorrupt, ref.SHA256, ref.URI)
	}
	if ref.Bytes < 0 {
		return fmt.Errorf("%w: invalid size %d", ErrArtifactCorrupt, ref.Bytes)
	}
	if ref.Bytes > agentcore.MaxArtifactBytes {
		return fmt.Errorf("%w: %d bytes (max %d)", ErrArtifactTooLarge, ref.Bytes, agentcore.MaxArtifactBytes)
	}
	if err := verifyContentRoot(s.root, sha, sha, ref.Bytes); err != nil {
		return err
	}
	kind, mime := agentcore.NormalizeArtifactUse(ref.Kind, ref.Mime)
	meta, err := readMetaRoot(s.root, filepath.Join(sha+".meta", artifactUseKey(kind, mime)+".json"), sha, kind, mime)
	if err != nil {
		if errors.Is(err, ErrArtifactNotFound) && kind == "unknown" && mime == "application/octet-stream" {
			ok, lerr := isLegacyNoMetaRoot(s.root, sha)
			if lerr != nil {
				return lerr
			}
			if ok {
				return nil
			}
		}
		return err
	}
	if meta.Bytes != ref.Bytes {
		return fmt.Errorf("%w: meta bytes %d != ref bytes %d", ErrArtifactCorrupt, meta.Bytes, ref.Bytes)
	}
	return nil
}

// Read verifies ref and returns its content bytes.
func (s *ArtifactStore) Read(ref agentcore.ArtifactRef) ([]byte, error) {
	if s == nil || s.root == nil {
		return nil, fmt.Errorf("artifact: nil store")
	}
	sha, err := agentcore.ParseArtifactURI(ref.URI)
	if err != nil {
		return nil, err
	}
	if ref.SHA256 == "" || ref.SHA256 != sha || ref.Bytes < 0 {
		return nil, fmt.Errorf("%w: invalid ref identity", ErrArtifactCorrupt)
	}
	if ref.Bytes > agentcore.MaxArtifactBytes {
		return nil, fmt.Errorf("%w: %d bytes (max %d)", ErrArtifactTooLarge, ref.Bytes, agentcore.MaxArtifactBytes)
	}
	data, err := readContentRoot(s.root, sha, sha, ref.Bytes)
	if err != nil {
		return nil, err
	}
	kind, mime := agentcore.NormalizeArtifactUse(ref.Kind, ref.Mime)
	meta, err := readMetaRoot(s.root, filepath.Join(sha+".meta", artifactUseKey(kind, mime)+".json"), sha, kind, mime)
	if err != nil {
		if errors.Is(err, ErrArtifactNotFound) && kind == "unknown" && mime == "application/octet-stream" {
			ok, lerr := isLegacyNoMetaRoot(s.root, sha)
			if lerr != nil {
				return nil, lerr
			}
			if ok {
				return data, nil
			}
		}
		return nil, err
	}
	if meta.Bytes != ref.Bytes {
		return nil, fmt.Errorf("%w: meta bytes %d != ref bytes %d", ErrArtifactCorrupt, meta.Bytes, ref.Bytes)
	}
	return data, nil
}

// Resolve maps a canonical artifact URI to a concrete use. A non-nil hint with
// Kind/Mime selects that exact use; a bare URI requires a unique use.
func (s *ArtifactStore) Resolve(uri string, hint *agentcore.ArtifactRef) (agentcore.ArtifactRef, error) {
	return s.resolve(uri, hint, "", false)
}

// ResolveFor resolves a URI for one operation: wantKind "image" requires a
// unique image use; wantKind "" is read mode and requires a unique non-image use.
func (s *ArtifactStore) ResolveFor(uri string, hint *agentcore.ArtifactRef, wantKind string) (agentcore.ArtifactRef, error) {
	if wantKind == "" {
		return s.resolve(uri, hint, "", true)
	}
	return s.resolve(uri, hint, wantKind, false)
}

func (s *ArtifactStore) resolve(uri string, hint *agentcore.ArtifactRef, wantKind string, readMode bool) (agentcore.ArtifactRef, error) {
	if s == nil || s.root == nil {
		return agentcore.ArtifactRef{}, fmt.Errorf("artifact: nil store")
	}
	sha, err := agentcore.ParseArtifactURI(uri)
	if err != nil {
		return agentcore.ArtifactRef{}, err
	}
	if hint != nil && (hint.Kind != "" || hint.Mime != "") {
		if hint.SHA256 != "" && hint.SHA256 != sha {
			return agentcore.ArtifactRef{}, fmt.Errorf("%w: hint sha mismatch", ErrArtifactCorrupt)
		}
		kind, mime := agentcore.NormalizeArtifactUse(hint.Kind, hint.Mime)
		if wantKind != "" && kind != wantKind {
			return agentcore.ArtifactRef{}, fmt.Errorf("%w: hint kind %q != %q", ErrArtifactKindMismatch, kind, wantKind)
		}
		if readMode && kind == "image" {
			return agentcore.ArtifactRef{}, fmt.Errorf("%w: read cannot select an image use", ErrArtifactKindMismatch)
		}
		meta, err := readMetaRoot(s.root, filepath.Join(sha+".meta", artifactUseKey(kind, mime)+".json"), sha, kind, mime)
		if err != nil {
			if errors.Is(err, ErrArtifactNotFound) && kind == "unknown" && mime == "application/octet-stream" {
				legacy, lerr := rawLegacyNoMetaRoot(s.root, sha)
				if lerr != nil {
					return agentcore.ArtifactRef{}, lerr
				}
				if legacy != nil {
					ref := agentcore.ArtifactRef{URI: agentcore.ArtifactURI(sha), SHA256: sha, Bytes: legacy.Bytes, Kind: kind, Mime: mime}
					if verr := s.verifyRef(ref); verr != nil {
						return agentcore.ArtifactRef{}, verr
					}
					return ref, nil
				}
			}
			return agentcore.ArtifactRef{}, err
		}
		ref := agentcore.ArtifactRef{URI: agentcore.ArtifactURI(sha), SHA256: sha, Bytes: meta.Bytes, Kind: kind, Mime: mime, CreatedAt: meta.CreatedAt}
		if err := s.verifyRef(ref); err != nil {
			return agentcore.ArtifactRef{}, err
		}
		return ref, nil
	}
	metas, err := listMetaRoot(s.root, sha)
	if err != nil {
		return agentcore.ArtifactRef{}, err
	}
	if len(metas) == 0 {
		if wantKind != "" {
			if _, lerr := s.root.Lstat(sha); os.IsNotExist(lerr) {
				return agentcore.ArtifactRef{}, ErrArtifactNotFound
			}
			return agentcore.ArtifactRef{}, fmt.Errorf("%w: legacy artifact has no %q use", ErrArtifactMetaMissing, wantKind)
		}
		legacy, lerr := rawLegacyNoMetaRoot(s.root, sha)
		if lerr != nil {
			return agentcore.ArtifactRef{}, lerr
		}
		if legacy == nil {
			return agentcore.ArtifactRef{}, fmt.Errorf("%w: image artifact has no metadata", ErrArtifactMetaMissing)
		}
		return agentcore.ArtifactRef{URI: agentcore.ArtifactURI(sha), SHA256: sha, Bytes: legacy.Bytes, Kind: "unknown", Mime: "application/octet-stream"}, nil
	}
	var filtered []artifactMetaRecord
	for _, m := range metas {
		if wantKind != "" {
			if m.Kind != wantKind {
				continue
			}
		} else if readMode && m.Kind == "image" {
			continue
		}
		filtered = append(filtered, m)
	}
	if len(filtered) == 0 {
		if wantKind != "" {
			return agentcore.ArtifactRef{}, fmt.Errorf("%w: no %q use", ErrArtifactKindMismatch, wantKind)
		}
		return agentcore.ArtifactRef{}, fmt.Errorf("%w: no non-image use", ErrArtifactKindMismatch)
	}
	if len(filtered) > 1 {
		return agentcore.ArtifactRef{}, fmt.Errorf("%w: %d applicable uses", ErrArtifactAmbiguous, len(filtered))
	}
	return s.metaRef(filtered[0])
}

func (s *ArtifactStore) metaRef(meta artifactMetaRecord) (agentcore.ArtifactRef, error) {
	ref := agentcore.ArtifactRef{URI: agentcore.ArtifactURI(meta.SHA256), SHA256: meta.SHA256, Bytes: meta.Bytes, Kind: meta.Kind, Mime: meta.Mime, CreatedAt: meta.CreatedAt}
	if err := s.verifyRef(ref); err != nil {
		return agentcore.ArtifactRef{}, err
	}
	return ref, nil
}

type artifactMetaRecord struct {
	Version   int       `json:"version"`
	SHA256    string    `json:"sha256"`
	Bytes     int64     `json:"bytes"`
	Kind      string    `json:"kind"`
	Mime      string    `json:"mime"`
	CreatedAt time.Time `json:"createdAt,omitempty"`
}

func artifactUseKey(kind, mime string) string {
	kind, mime = agentcore.NormalizeArtifactUse(kind, mime)
	sum := sha256.Sum256([]byte(kind + "\x00" + mime))
	return hex.EncodeToString(sum[:])
}

func readMetaRoot(rf *os.Root, rel, sha, kind, mime string) (artifactMetaRecord, error) {
	dir := filepath.Dir(rel)
	if err := rejectSymlinkRootDir(rf, dir); err != nil {
		if _, statErr := rf.Lstat(dir); os.IsNotExist(statErr) {
			return artifactMetaRecord{}, ErrArtifactNotFound
		}
		return artifactMetaRecord{}, err
	}
	info, err := rf.Lstat(rel)
	if err != nil {
		if os.IsNotExist(err) {
			return artifactMetaRecord{}, ErrArtifactNotFound
		}
		return artifactMetaRecord{}, fmt.Errorf("artifact: stat metadata: %w", err)
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Size() > 1<<20 {
		return artifactMetaRecord{}, fmt.Errorf("%w: invalid metadata file", ErrArtifactCorrupt)
	}
	raw, err := readSmallFileRoot(rf, rel, 1<<20)
	if err != nil {
		return artifactMetaRecord{}, fmt.Errorf("artifact: read metadata: %w", err)
	}
	var rec artifactMetaRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return artifactMetaRecord{}, fmt.Errorf("%w: decode metadata: %v", ErrArtifactCorrupt, err)
	}
	rk, rm := agentcore.NormalizeArtifactUse(rec.Kind, rec.Mime)
	if rec.Version != 1 || rec.SHA256 != sha || rec.Bytes < 0 || rec.Bytes > agentcore.MaxArtifactBytes || rk != kind || rm != mime {
		return artifactMetaRecord{}, fmt.Errorf("%w: metadata mismatch for %s", ErrArtifactCorrupt, sha)
	}
	if filepath.Base(rel) != artifactUseKey(kind, mime)+".json" {
		return artifactMetaRecord{}, fmt.Errorf("%w: metadata filename mismatch", ErrArtifactCorrupt)
	}
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = time.Time{}
	} else {
		rec.CreatedAt = rec.CreatedAt.UTC()
	}
	return rec, nil
}

func listMetaRoot(rf *os.Root, sha string) ([]artifactMetaRecord, error) {
	dir := sha + ".meta"
	if err := rejectSymlinkRootDir(rf, dir); err != nil {
		if _, statErr := rf.Lstat(dir); os.IsNotExist(statErr) {
			return nil, nil
		}
		return nil, err
	}
	f, err := rf.Open(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("artifact: open metadata dir: %w", err)
	}
	entries, err := f.ReadDir(-1)
	_ = f.Close()
	if err != nil {
		return nil, fmt.Errorf("artifact: list metadata: %w", err)
	}
	var out []artifactMetaRecord
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		rel := filepath.Join(dir, e.Name())
		info, lerr := rf.Lstat(rel)
		if lerr != nil {
			return nil, fmt.Errorf("artifact: stat metadata: %w", lerr)
		}
		if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Size() > 1<<20 {
			return nil, fmt.Errorf("%w: invalid metadata file", ErrArtifactCorrupt)
		}
		raw, rerr := readSmallFileRoot(rf, rel, 1<<20)
		if rerr != nil {
			return nil, fmt.Errorf("artifact: read metadata: %w", rerr)
		}
		var rec artifactMetaRecord
		if uerr := json.Unmarshal(raw, &rec); uerr != nil {
			return nil, fmt.Errorf("%w: decode metadata: %v", ErrArtifactCorrupt, uerr)
		}
		rec.Kind, rec.Mime = agentcore.NormalizeArtifactUse(rec.Kind, rec.Mime)
		if rec.Version != 1 || rec.SHA256 != sha || rec.Bytes < 0 || rec.Bytes > agentcore.MaxArtifactBytes {
			return nil, fmt.Errorf("%w: invalid metadata record", ErrArtifactCorrupt)
		}
		if e.Name() != artifactUseKey(rec.Kind, rec.Mime)+".json" {
			return nil, fmt.Errorf("%w: metadata filename mismatch", ErrArtifactCorrupt)
		}
		out = append(out, rec)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return out[i].Mime < out[j].Mime
	})
	return out, nil
}

func readContentRoot(rf *os.Root, rel, wantSHA string, wantBytes int64) ([]byte, error) {
	info, err := rf.Lstat(rel)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrArtifactNotFound
		}
		return nil, fmt.Errorf("artifact: stat content: %w", err)
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%w: content is not a regular file", ErrArtifactCorrupt)
	}
	if info.Size() > agentcore.MaxArtifactBytes {
		return nil, ErrArtifactTooLarge
	}
	if wantBytes >= 0 && info.Size() != wantBytes {
		return nil, fmt.Errorf("%w: content size %d != expected %d", ErrArtifactCorrupt, info.Size(), wantBytes)
	}
	f, err := rf.Open(rel)
	if err != nil {
		return nil, fmt.Errorf("artifact: open content: %w", err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("artifact: fstat content: %w", err)
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: content is not a regular file", ErrArtifactCorrupt)
	}
	if st.Size() > agentcore.MaxArtifactBytes {
		return nil, ErrArtifactTooLarge
	}
	if wantBytes >= 0 && st.Size() != wantBytes {
		return nil, fmt.Errorf("%w: content size %d != expected %d", ErrArtifactCorrupt, st.Size(), wantBytes)
	}
	data, err := io.ReadAll(io.LimitReader(f, agentcore.MaxArtifactBytes+1))
	if err != nil {
		return nil, fmt.Errorf("artifact: read content: %w", err)
	}
	if int64(len(data)) > agentcore.MaxArtifactBytes {
		return nil, ErrArtifactTooLarge
	}
	if wantBytes >= 0 && int64(len(data)) != wantBytes {
		return nil, fmt.Errorf("%w: content length %d != expected %d", ErrArtifactCorrupt, len(data), wantBytes)
	}
	sum := sha256.Sum256(data)
	if got := hex.EncodeToString(sum[:]); got != wantSHA {
		return nil, fmt.Errorf("%w: content sha %s != expected %s", ErrArtifactCorrupt, got, wantSHA)
	}
	return data, nil
}

func verifyContentRoot(rf *os.Root, rel, wantSHA string, wantBytes int64) error {
	_, err := readContentRoot(rf, rel, wantSHA, wantBytes)
	return err
}

var errLegacyImage = fmt.Errorf("%w: legacy image has no metadata", ErrArtifactMetaMissing)

func rawLegacyNoMetaRoot(rf *os.Root, sha string) (*agentcore.ArtifactRef, error) {
	metas, err := listMetaRoot(rf, sha)
	if err != nil {
		return nil, err
	}
	if len(metas) != 0 {
		return nil, nil
	}
	info, err := rf.Lstat(sha)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrArtifactNotFound
		}
		return nil, fmt.Errorf("artifact: stat content: %w", err)
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%w: content is not a regular file", ErrArtifactCorrupt)
	}
	if info.Size() > agentcore.MaxArtifactBytes {
		return nil, ErrArtifactTooLarge
	}
	data, err := readContentRoot(rf, sha, sha, info.Size())
	if err != nil {
		return nil, err
	}
	if imageload.SniffMIME(headBytes(data, 1024)) != "" {
		return nil, errLegacyImage
	}
	return &agentcore.ArtifactRef{URI: agentcore.ArtifactURI(sha), SHA256: sha, Bytes: info.Size(), Kind: "unknown", Mime: "application/octet-stream"}, nil
}

func isLegacyNoMetaRoot(rf *os.Root, sha string) (bool, error) {
	ref, err := rawLegacyNoMetaRoot(rf, sha)
	if err != nil {
		if errors.Is(err, errLegacyImage) {
			return false, err
		}
		return false, err
	}
	return ref != nil, nil
}

func headBytes(data []byte, n int) []byte {
	if len(data) <= n {
		return data
	}
	return data[:n]
}

func readSmallFileRoot(rf *os.Root, rel string, max int64) ([]byte, error) {
	f, err := rf.Open(rel)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() || st.Size() > max {
		return nil, ErrArtifactCorrupt
	}
	data, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > max {
		return nil, ErrArtifactCorrupt
	}
	return data, nil
}
func writeFileAtomicRoot(rf *os.Root, rel string, data []byte) error {
	tmp, err := writeTempRoot(rf, ".", data)
	if err != nil {
		return err
	}
	defer rf.Remove(tmp)
	return rf.Rename(tmp, rel)
}

func writeTempRoot(rf *os.Root, dir string, data []byte) (string, error) {
	for i := 0; i < 10; i++ {
		var b [12]byte
		if _, err := rand.Read(b[:]); err != nil {
			return "", err
		}
		name := filepath.Join(dir, ".artifact-"+hex.EncodeToString(b[:])+".tmp")
		f, err := rf.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_RDWR, artifactFilePerm)
		if err != nil {
			if os.IsExist(err) {
				continue
			}
			return "", err
		}
		ok := false
		defer func() {
			if !ok {
				_ = f.Close()
				_ = rf.Remove(name)
			}
		}()
		if err := f.Chmod(artifactFilePerm); err != nil {
			return "", err
		}
		if _, err := f.Write(data); err != nil {
			return "", err
		}
		if err := f.Sync(); err != nil {
			return "", err
		}
		if err := f.Close(); err != nil {
			return "", err
		}
		ok = true
		return name, nil
	}
	return "", fmt.Errorf("artifact: cannot allocate temp file")
}

func writeMetaNoReplaceRoot(rf *os.Root, rel string, data []byte, sha, kind, mime string) (*artifactMetaRecord, error) {
	dir := filepath.Dir(rel)
	tmp, err := writeTempRoot(rf, dir, data)
	if err != nil {
		return nil, fmt.Errorf("artifact: write meta temp: %w", err)
	}
	defer rf.Remove(tmp)
	err = rf.Link(tmp, rel)
	if err == nil {
		if err := syncDirRoot(rf, dir); err != nil {
			return nil, fmt.Errorf("artifact: fsync meta dir: %w", err)
		}
		return nil, nil
	}
	if !errors.Is(err, os.ErrExist) {
		return nil, fmt.Errorf("artifact: publish meta: %w", err)
	}
	existing, rerr := readMetaRoot(rf, rel, sha, kind, mime)
	if rerr != nil {
		return nil, rerr
	}
	return &existing, nil
}

func mkdirAllRoot(rf *os.Root, rel string, perm os.FileMode) error {
	rel = filepath.Clean(rel)
	if rel == "." || rel == "" {
		return nil
	}
	parts := strings.Split(rel, string(filepath.Separator))
	cur := "."
	for _, p := range parts {
		if p == "" || p == "." {
			continue
		}
		next := filepath.Join(cur, p)
		info, err := rf.Lstat(next)
		if err == nil {
			if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
				return fmt.Errorf("artifact: %s is not a real directory", next)
			}
			cur = next
			continue
		}
		if !os.IsNotExist(err) {
			return err
		}
		if err := rf.Mkdir(next, perm); err != nil && !os.IsExist(err) {
			return err
		}
		if err := syncDirRoot(rf, cur); err != nil {
			return err
		}
		cur = next
	}
	return nil
}

func mkdirAllAbsDurable(path string, perm os.FileMode) error {
	path = filepath.Clean(path)
	var missing []string
	cur := path
	for {
		info, err := os.Lstat(cur)
		if err == nil {
			if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
				return fmt.Errorf("artifact: %s is not a real directory", cur)
			}
			break
		}
		if !os.IsNotExist(err) {
			return err
		}
		missing = append(missing, cur)
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	for i := len(missing) - 1; i >= 0; i-- {
		dir := missing[i]
		if err := os.Mkdir(dir, perm); err != nil && !os.IsExist(err) {
			return err
		}
		if err := rejectSymlinkDir(dir); err != nil {
			return err
		}
		if err := syncDirAbs(filepath.Dir(dir)); err != nil {
			return err
		}
	}
	return nil
}

func rejectSymlinkRootDir(rf *os.Root, rel string) error {
	rel = filepath.Clean(rel)
	if rel == "." || rel == "" {
		return nil
	}
	parts := strings.Split(rel, string(filepath.Separator))
	cur := "."
	for _, p := range parts {
		if p == "" || p == "." {
			continue
		}
		cur = filepath.Join(cur, p)
		info, err := rf.Lstat(cur)
		if err != nil {
			if os.IsNotExist(err) {
				return ErrArtifactNotFound
			}
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("artifact: %s is not a real directory", cur)
		}
	}
	return nil
}

func syncDirRoot(rf *os.Root, rel string) error {
	f, err := rf.Open(rel)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func openRootNoSymlinks(path string) (*os.Root, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	vol := filepath.VolumeName(abs)
	rootName := vol + string(filepath.Separator)
	if rootName == "" || rootName == string(filepath.Separator) {
		rootName = string(filepath.Separator)
	}
	rf, err := os.OpenRoot(rootName)
	if err != nil {
		return nil, err
	}
	rel := strings.TrimPrefix(abs, rootName)
	parts := strings.Split(rel, string(filepath.Separator))
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		info, lerr := rf.Lstat(part)
		if lerr != nil {
			_ = rf.Close()
			return nil, lerr
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			_ = rf.Close()
			return nil, fmt.Errorf("artifact: %s is not a real directory", part)
		}
		next, oerr := rf.OpenRoot(part)
		if oerr != nil {
			_ = rf.Close()
			return nil, oerr
		}
		st, serr := next.Stat(".")
		if serr != nil || !os.SameFile(info, st) {
			_ = next.Close()
			_ = rf.Close()
			return nil, fmt.Errorf("artifact: %s changed during open", part)
		}
		_ = rf.Close()
		rf = next
	}
	return rf, nil
}

func syncDirAbs(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
