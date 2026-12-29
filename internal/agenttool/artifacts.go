// This file implements the read-only artifact resolution seam shared by the
// read and view_image tools (SPEC A1). ArtifactStore supplies the concrete
// implementation; the interface keeps the tool package independent of session
// persistence and lets drivers bind one session's store per run.
package agenttool

import "github.com/roberChen/pigo/internal/agentcore"

// ArtifactResolver resolves canonical artifact: URIs for one session and reads
// the selected immutable content after verification.
type ArtifactResolver interface {
	ResolveFor(uri string, hint *agentcore.ArtifactRef, wantKind string) (agentcore.ArtifactRef, error)
	Read(ref agentcore.ArtifactRef) ([]byte, error)
}
