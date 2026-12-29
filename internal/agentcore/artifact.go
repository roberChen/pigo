// This file implements the path-independent artifact reference types used by
// the session state ArtifactStore (SPEC A1). Artifacts are addressed by their
// full SHA-256, never by a session id, root path, or short handle.
package agentcore

import (
	"encoding/hex"
	"fmt"
	"strings"
	"time"
)

// MaxArtifactBytes is the largest artifact the store accepts and hashes. It is
// shared by Put, Verify, and recovery scans (SPEC A1).
const MaxArtifactBytes int64 = 64 << 20

// ArtifactRef is a durable reference to one immutable artifact. URI is always
// "artifact:<full 64-hex sha256>"; Kind and Mime identify one use of the shared
// content bytes.
type ArtifactRef struct {
	URI       string    `json:"uri"`
	SHA256    string    `json:"sha256"`
	Bytes     int64     `json:"bytes"`
	Kind      string    `json:"kind"`
	Mime      string    `json:"mime,omitempty"`
	CreatedAt time.Time `json:"createdAt,omitempty"`
}

// NormalizeArtifactUse canonicalizes only empty artifact uses: empty Kind
// becomes "unknown" and empty Mime becomes "application/octet-stream".
// Non-empty Kind/Mime values are preserved exactly.
func NormalizeArtifactUse(kind, mime string) (string, string) {
	if kind == "" {
		kind = "unknown"
	}
	if mime == "" {
		mime = "application/octet-stream"
	}
	return kind, mime
}

// ArtifactURI returns the canonical URI for a full sha256 digest.
func ArtifactURI(sha string) string { return "artifact:" + strings.ToLower(sha) }

// ParseArtifactURI validates a canonical artifact URI and returns its lowercase
// 64-hex digest. It rejects paths, short handles, and any non-64-hex payload.
func ParseArtifactURI(uri string) (string, error) {
	if !strings.HasPrefix(uri, "artifact:") {
		return "", fmt.Errorf("artifact: invalid URI %q: must start with artifact:", uri)
	}
	sha := strings.TrimPrefix(uri, "artifact:")
	if len(sha) != 64 {
		return "", fmt.Errorf("artifact: invalid URI %q: digest must be 64 hex characters", uri)
	}
	if _, err := hex.DecodeString(sha); err != nil {
		return "", fmt.Errorf("artifact: invalid URI %q: %w", uri, err)
	}
	if sha != strings.ToLower(sha) {
		return "", fmt.Errorf("artifact: invalid URI %q: digest must be lowercase", uri)
	}
	return sha, nil
}

// ValidateArtifactSHA reports whether sha is a canonical lowercase 64-hex
// SHA-256 digest.
func ValidateArtifactSHA(sha string) error {
	if len(sha) != 64 {
		return fmt.Errorf("artifact: sha256 must be 64 lowercase hex characters, got %d", len(sha))
	}
	if sha != strings.ToLower(sha) {
		return fmt.Errorf("artifact: sha256 must be lowercase hex")
	}
	if _, err := hex.DecodeString(sha); err != nil {
		return fmt.Errorf("artifact: invalid sha256: %w", err)
	}
	return nil
}

// OmittedRange is the canonical record of one lossy compaction omission. The
// same shape is persisted in CompactionMessage and checkpoint metadata.
type OmittedRange struct {
	MsgIndex                int         `json:"msgIndex"`
	BlockIndex              int         `json:"blockIndex"`
	Offset                  int64       `json:"offset"`
	Len                     int64       `json:"len"`
	Reason                  string      `json:"reason"`
	Artifact                ArtifactRef `json:"artifact"`
	ExpectedSHA256          string      `json:"expectedSha256,omitempty"`
	ExpectedBytes           int64       `json:"expectedBytes,omitempty"`
	ReplacementMarkerSHA256 string      `json:"replacementMarkerSha256,omitempty"`
}
