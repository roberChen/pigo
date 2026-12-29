// This file implements the host manager's principal model, the SpecFactory
// seam and the rpc gate (spec-host-standard-interface §5.4, §6.2, §3.4).
//
// A Principal is the server-side identity of one authenticated connection. It
// is never built from client input: the socket transport asks for a local
// principal, the HTTP transport asks for an HTTP principal (owner or observer
// token). The capability vocabulary is hostapi's: Role is owner/observer and
// the optional capabilities are the protocol strings (history, invoke, shell,
// models.fetch, reports, skills).
package hostmanager

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"time"

	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/trust"
)

// Principal is the server-side identity of one connection. It is the lease
// owner identity: sessions are owned by the principal's lease, and the rpc gate
// reads its role and capabilities.
type Principal struct {
	// ID identifies the connection. Unique per connection.
	ID string
	// Identity is the stable identity of the principal across connections: the
	// token identity for an HTTP principal, the connection id for a local socket
	// principal. A hello may only renew a lease minted for the same Identity and
	// Transport (§4.2, §6.3); an empty Identity falls back to ID, and the fallback
	// is resolved once when the lease is minted so the lease's copy keeps it.
	Identity string
	// Role is hostapi.RoleOwner or hostapi.RoleObserver.
	Role string
	// Transport is the transport label ("socket" or "http").
	Transport string
	// Capabilities is the granted capability set in hostapi's vocabulary
	// (CapHistory, CapInvoke, CapShell, CapModelsFetch, ...).
	Capabilities []string
	// Local marks a trusted local socket principal: it resolves trust through
	// the store, it may use --approve, it is not subject to
	// --http-deny-side-effects, and /trust is reachable.
	Local bool

	// CwdAllow is the principal's cwd allowlist in cleaned absolute form. Empty
	// with CwdUnrestricted=false means "only the host's startup cwd" (§5.4).
	CwdAllow []string
	// CwdUnrestricted lifts the allowlist (a local socket principal unless
	// RestrictLocalCwd is set).
	CwdUnrestricted bool
	// InvokeAllow is the exact first-token command allowlist. It grants nothing
	// when empty; InvokeAll lifts the check for a local socket principal.
	InvokeAllow []string
	// InvokeAll lifts the invoke allowlist (local socket default).
	InvokeAll bool
	// AllowShell reports whether /sh may be invoked. On HTTP it is the
	// --http-allow-shell switch AND the token's shell capability: §3.4, §4.2 and
	// §6.2 fix /sh as an AND of the command allowlist (--http-invoke-allow), the
	// server switch (--http-allow-shell) and the `shell` capability, so the switch
	// alone never makes /sh callable; a local socket principal is always true.
	AllowShell bool

	// SessionIDs is the optional session scope of a dynamically issued token
	// (§4.3 host.issueToken): the session ids the request named, none of which
	// the issuing caller could not already reach. Empty or nil means
	// unrestricted — every static owner/observer token and every local socket
	// connection runs with the field unset, so this only narrows an issued
	// token's principal. The session lookup helpers enforce it.
	SessionIDs []string
}

// AllLocalCapabilities is the full capability set of a local socket principal.
func AllLocalCapabilities() []string {
	return []string{
		hostapi.CapHistory, hostapi.CapReports, hostapi.CapSkills, hostapi.CapQueue,
		hostapi.CapObserver, hostapi.CapPermission, hostapi.CapAsk, hostapi.CapInvoke,
		hostapi.CapShell, hostapi.CapModelsFetch, hostapi.CapClientDetach,
		hostapi.CapToolsAttach,
	}
}

// NewLocalPrincipal returns the principal of one local socket connection. id
// must be unique per connection. A local socket connection is an owner token
// (§6.1) and may invoke any command (§5.4).
func (m *Manager) NewLocalPrincipal(id string) *Principal {
	p := &Principal{
		ID:              id,
		Identity:        id,
		Role:            hostapi.RoleOwner,
		Transport:       transportSocket,
		Capabilities:    AllLocalCapabilities(),
		Local:           true,
		CwdUnrestricted: !m.cfg.RestrictLocalCwd,
		InvokeAll:       true,
		AllowShell:      true,
	}
	if m.cfg.RestrictLocalCwd {
		p.CwdAllow = append([]string(nil), m.cfg.AllowedCwds...)
	}
	return p
}

// NewHTTPPrincipal returns the principal of one HTTP token connection. role is
// hostapi.RoleOwner or hostapi.RoleObserver; caps is the token's optional
// capability set. The invoke/shell allowlists come from the host configuration.
//
// /sh stays an AND (§3.4, §4.2, §5.4, §6.2): the --http-invoke-allow entry, the
// --http-allow-shell switch and the token's `shell` capability must all be
// present, so AllowShell is the server switch AND the capability and the
// command allowlist is checked per call in invokeAllowed.
func (m *Manager) NewHTTPPrincipal(id, role string, caps ...string) *Principal {
	if role != hostapi.RoleObserver {
		role = hostapi.RoleOwner
	}
	// The HTTP transport is long-lived across requests (a lease outlives a
	// dropped SSE stream), so client.detach is part of the baseline grant
	// (§4.2, §4.3): every HTTP lease announces and may call it.
	granted := []string{
		hostapi.CapObserver, hostapi.CapQueue, hostapi.CapPermission, hostapi.CapAsk,
		hostapi.CapClientDetach,
	}
	if role == hostapi.RoleOwner {
		// Tool interaction is an owner capability (§4.2, P7): an observer token
		// never drives a tool attachment.
		granted = append(granted, hostapi.CapToolsAttach)
	}
	for _, c := range caps {
		if !hostapi.HasCapability(granted, c) {
			granted = append(granted, c)
		}
	}
	if !m.cfg.ModelFetch {
		granted = removeCap(granted, hostapi.CapModelsFetch)
	}
	allowShell := m.cfg.AllowShell && hostapi.HasCapability(granted, hostapi.CapShell)
	return &Principal{
		ID:           id,
		Identity:     id,
		Role:         role,
		Transport:    transportHTTP,
		Capabilities: granted,
		Local:        false,
		CwdAllow:     append([]string(nil), m.cfg.AllowedCwds...),
		InvokeAllow:  append([]string(nil), m.cfg.InvokeAllow...),
		AllowShell:   allowShell,
	}
}

// removeCap drops capability from caps.
func removeCap(caps []string, capability string) []string {
	out := make([]string, 0, len(caps))
	for _, c := range caps {
		if c != capability {
			out = append(out, c)
		}
	}
	return out
}

// PrincipalCapabilities returns the PRINCIPAL-level capability set reported by
// GET /v2/host (§4.2, §5.2, §5.4, TC-SEC-013). It is scoped to the token role
// and the host switches, never to one lease: history.page is lease-level only
// and is deliberately absent here (it appears in hello when the lease may read
// history). The list starts from hostapi.FixedPrincipalCapabilities and adds, in
// a stable order:
//
//   - http, events.sse when p is an HTTP principal;
//   - tls when the effective HTTP listener serves TLS;
//   - batch (a configuration capability, always granted);
//   - history when the principal holds the history capability;
//   - invoke when p.CanInvoke();
//   - shell when p is local or the shell switch AND the capability allow it;
//   - models.fetch when the host advertises it and p.CanModelFetch();
//   - client.detach when the principal was granted it.
//
// The result is deduplicated. A nil principal yields the host-wide subset (the
// fixed set plus the transport-independent switches).
func (m *Manager) PrincipalCapabilities(p *Principal) []string {
	caps := make([]string, 0, len(hostapi.FixedPrincipalCapabilities)+8)
	caps = append(caps, hostapi.FixedPrincipalCapabilities...)
	if p != nil && p.Transport == transportHTTP {
		caps = append(caps, hostapi.CapHTTP, hostapi.CapEventsSSE)
	}
	if m.httpTLS() {
		caps = append(caps, hostapi.CapTLS)
	}
	caps = append(caps, hostapi.CapBatch)
	if p != nil {
		if hostapi.HasCapability(p.Capabilities, hostapi.CapHistory) {
			caps = append(caps, hostapi.CapHistory)
		}
		if p.CanInvoke() {
			caps = append(caps, hostapi.CapInvoke)
		}
		if p.Local || p.AllowShell {
			caps = append(caps, hostapi.CapShell)
		}
		if m.cfg.ModelFetch && p.CanModelFetch() {
			caps = append(caps, hostapi.CapModelsFetch)
		}
		if hostapi.HasCapability(p.Capabilities, hostapi.CapClientDetach) {
			caps = append(caps, hostapi.CapClientDetach)
		}
		if hostapi.HasCapability(p.Capabilities, hostapi.CapToolsAttach) {
			caps = append(caps, hostapi.CapToolsAttach)
		}
	}
	// history.page is lease-level only and must never appear here (§4.2).
	return dedupeStrings(removeCap(caps, hostapi.CapHistoryPage))
}

// dedupeStrings returns list without duplicates, preserving the first occurrence
// order.
func dedupeStrings(list []string) []string {
	out := make([]string, 0, len(list))
	seen := make(map[string]bool, len(list))
	for _, s := range list {
		if seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

// Can reports whether the principal holds every named capability.
func (p *Principal) Can(caps ...string) bool {
	if p == nil {
		return false
	}
	for _, want := range caps {
		if !hostapi.HasCapability(p.Capabilities, want) {
			return false
		}
	}
	return true
}

// IsOwner reports whether the principal holds the owner role.
func (p *Principal) IsOwner() bool {
	return p != nil && p.Role == hostapi.RoleOwner
}

// IdentityKey returns the principal's stable identity across connections: the
// token identity for an HTTP principal, the connection id for a local socket
// principal. It falls back to ID when Identity is unset. Lease renewal (§4.2)
// and the session.create idempotency table (§4.6) are both scoped to it.
func (p *Principal) IdentityKey() string {
	if p == nil {
		return ""
	}
	if p.Identity != "" {
		return p.Identity
	}
	return p.ID
}

// sameIdentity reports whether the calling principal p belongs to the same
// principal as the lease's principal q: the same stable identity, transport and
// role. A hello may only renew a lease it could have minted (§4.2, §6.3).
func (p *Principal) sameIdentity(q *Principal) bool {
	if p == nil || q == nil {
		return false
	}
	return p.IdentityKey() == q.IdentityKey() && p.Transport == q.Transport && p.Role == q.Role
}

// CanControl reports whether the principal may drive a session (prompt, cancel,
// compact, rebuild, reload, close, set*, attach, tool interaction).
func (p *Principal) CanControl() bool { return p.IsOwner() }

// CanReadHistory reports whether the principal may read session.history: an
// owner, or an observer explicitly granted the history capability (§5.4.4).
func (p *Principal) CanReadHistory() bool {
	return p != nil && (p.IsOwner() || hostapi.HasCapability(p.Capabilities, hostapi.CapHistory))
}

// CanView reports whether the principal may read session.view: owner only.
func (p *Principal) CanView() bool { return p.IsOwner() }

// CanReport reports whether the principal may read session.report: owner only.
func (p *Principal) CanReport() bool { return p.IsOwner() }

// CanInvoke reports whether the principal holds the invoke capability.
func (p *Principal) CanInvoke() bool {
	return p.IsOwner() && hostapi.HasCapability(p.Capabilities, hostapi.CapInvoke)
}

// CanModelFetch reports whether the principal may call session.fetchModels.
func (p *Principal) CanModelFetch() bool {
	return p.IsOwner() && hostapi.HasCapability(p.Capabilities, hostapi.CapModelsFetch)
}

// allowCwd reports whether cwd is inside the principal's allowlist (§5.4). A
// nil principal (host-internal work) is allowed.
func (m *Manager) allowCwd(p *Principal, cwd string) bool {
	if p == nil {
		return true
	}
	if p.CwdUnrestricted {
		return true
	}
	allow := p.CwdAllow
	if len(allow) == 0 {
		allow = []string{m.cfg.StartupCwd}
	}
	for _, root := range allow {
		if cwdWithin(resolveRoot(root), cwd) {
			return true
		}
	}
	return false
}

// resolveRoot normalizes one allowlist root the same way resolveCwd normalizes a
// candidate: absolute, cleaned and, when the path exists, symlink-resolved. The
// real-path comparison of §5.4 requires both sides to be resolved, otherwise an
// allowed root that passes through a symlink (macOS /var → /private/var, a
// t.TempDir(), a linked project dir) would never match its own real subtree and
// every request would fail closed.
func resolveRoot(p string) string {
	abs := cleanAbs(p)
	if abs == "" {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(resolved)
	}
	// A root that does not exist (or cannot be resolved) keeps its cleaned
	// absolute form: the comparison is still lexical and cannot widen access.
	return abs
}

// cwdWithin reports whether cwd is root or inside it. Both paths are cleaned
// and absolute; the caller resolves symlinks first (see resolveCwd).
func cwdWithin(root, cwd string) bool {
	root = cleanAbs(root)
	cwd = cleanAbs(cwd)
	if root == "" || cwd == "" {
		return false
	}
	if root == cwd {
		return true
	}
	rel, err := filepath.Rel(root, cwd)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// cleanAbs returns an absolute, cleaned path, or "" when p is empty.
func cleanAbs(p string) string {
	if p == "" {
		return ""
	}
	if abs, err := filepath.Abs(p); err == nil {
		return filepath.Clean(abs)
	}
	return filepath.Clean(p)
}

// resolveCwd normalizes a client-supplied cwd (§5.4): an empty cwd falls back
// to the host's startup cwd; the result is absolute, cleaned and, when the
// directory exists, symlink-resolved so the allowlist compares real paths.
func (m *Manager) resolveCwd(cwd string) (string, error) {
	if strings.TrimSpace(cwd) == "" {
		return m.cfg.StartupCwd, nil
	}
	abs := cleanAbs(cwd)
	if abs == "" {
		return "", hostapi.NewError(hostapi.CodeInvalidParams, "cwd is not a valid path")
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(resolved), nil
	}
	// The directory may not exist (a resume of a deleted project): the cleaned
	// path still goes through the allowlist check.
	return abs, nil
}

// invokeAllowed implements the remote invoke policy (§5.4.4): the exact
// first-token allowlist, AND-ed with the shell rule and the
// --http-deny-side-effects rule. /trust is never reachable remotely. For /sh the
// rule is a three-way AND (§3.4, §4.2, §6.2): the allowlist hit checked here,
// AllowShell (the --http-allow-shell switch AND the token's shell capability,
// see NewHTTPPrincipal) and the deny-side-effects switch. --http-allow-shell
// alone never makes /sh callable.
func (m *Manager) invokeAllowed(p *Principal, firstToken string) bool {
	if p == nil || !p.CanInvoke() {
		return false
	}
	token := strings.TrimPrefix(strings.TrimSpace(firstToken), "/")
	if token == "" {
		return false
	}
	if !p.Local {
		if token == "trust" {
			return false
		}
		if token == "sh" && (!p.AllowShell || m.cfg.DenySideEffects) {
			return false
		}
		if p.InvokeAll {
			return true
		}
		for _, allowed := range p.InvokeAllow {
			if strings.TrimPrefix(strings.TrimSpace(allowed), "/") == token {
				return true
			}
		}
		return false
	}
	return true
}

// ---------- SpecFactory ----------

// SessionConfig is everything the manager hands the factory when it assembles a
// session's runtime (§3.4). The client-influenced fields are only Cwd, Model,
// ProviderName, Title and SessionID: no client request can carry credentials,
// tools, policy or an approver.
//
// The remaining fields are server-side construction inputs the factory injects
// into the Spec, derived from the host configuration and the creating
// principal. They live here because the manager — not the transport — knows the
// principal and the host flags, and the factory is the only place that builds
// the Spec.
type SessionConfig struct {
	// Client-influenced (§3.4).
	Cwd          string
	Model        string
	ProviderName string
	Title        string
	SessionID    string

	// Resume asks the factory to restore the stored transcript for SessionID
	// (§3.4): it sets Spec.ResumeID = SessionID. agenthost loads the transcript
	// from the session store itself, so no history is handed over (that is the
	// "ResumeHistory, if any" of the design note).
	Resume bool

	// Server-side construction inputs, never client-supplied.
	Approve           bool
	DenySideEffects   bool
	PermissionTimeout time.Duration
	AskTimeout        time.Duration
	Trust             *trust.Manager
	// Prompter is handed to agenthost.New. The manager owns it (§3.3 item 3).
	Prompter agenthost.Prompter
	// ownerWatch is the manager-owned owner-attachment broadcast the production
	// factory wires into agenthost.Spec.OwnerAttached/OwnerWake. It is unexported
	// because only the package's own factory reads it; a custom SpecFactory may
	// ignore it and provide its own OwnerAttached/OwnerWake.
	ownerWatch *ownerWatch
	// Approver is handed to the Spec. The manager owns it (§3.3 item 3).
	Approver agenthost.Approver
	// OnSnapshotChanged is the hub's coalescing hint: the factory wires it into
	// whatever the runtime exposes, so a view revision change marks the hub's
	// state.changed dirty.
	OnSnapshotChanged func()
}

// SpecFactory builds one session runtime. The factory owns the Spec: it
// resolves the provider and model, attaches the tool registry, trust manager
// and policy, and returns an agenthost.Host ready to take prompt 1.
type SpecFactory interface {
	NewSession(ctx context.Context, cfg SessionConfig) (agenthost.Host, error)
}

// ---------- rpc gate ----------

// need is what a method requires of the calling principal.
type need int

const (
	// needAuth is any authenticated principal.
	needAuth need = iota
	// needObserve is a read-only call an observer may make (session.state,
	// session.list, session.attach/detach).
	needObserve
	// needOwner is a control or owner-only read call (§6.2).
	needOwner
	// needHistory is session.history: owner or an observer with the history
	// capability.
	needHistory
	// needInvoke is session.invoke: owner role, invoke capability, allowlist.
	needInvoke
	// needModelFetch is session.fetchModels: owner role + models.fetch.
	needModelFetch
	// needAdmin is a host-admin call: an owner token on any transport — a local
	// socket control connection or an HTTP owner token (§4.3 host.shutdown). An
	// observer token is refused.
	needAdmin
)

// allow reports whether p satisfies n.
func (n need) allow(p *Principal) bool {
	switch n {
	case needAuth, needObserve:
		return p != nil
	case needOwner, needAdmin:
		return p != nil && p.IsOwner()
	case needHistory:
		return p != nil && p.CanReadHistory()
	case needInvoke:
		return p != nil && p.CanInvoke()
	case needModelFetch:
		return p != nil && p.CanModelFetch()
	}
	return false
}

// msg is the ERR_FORBIDDEN message for a denied need.
func (n need) msg() string {
	switch n {
	case needHistory:
		return "observer role cannot read session history without the history capability"
	case needInvoke:
		return "session.invoke is not granted to this client"
	case needModelFetch:
		return "session.fetchModels requires the models.fetch capability"
	case needAdmin:
		return "host.shutdown requires an owner token"
	case needOwner:
		return "owner role required"
	default:
		return "not permitted"
	}
}

// methodPolicy describes one rpc method's gate (§4.2, §5.4.4, §6.2): the role
// and capability the calling principal must hold. Per-session ownership and the
// closing state are decided by the operation itself, because only it knows which
// session the request names.
type methodPolicy struct {
	need need
	// noLease marks a call that must not touch any lease (host.status); every
	// other method slides the calling principal's lease on success.
	noLease bool
}

// methodPolicies is the single source of truth for the rpc gate. Every method
// the manager dispatches appears here; a method missing from the table is
// refused with a documented code rather than running unguarded.
//
// host.status is lease-free (noLease): the HTTP binding polls it to check the
// host is alive, so it must neither require nor slide a lease (§5.2). It still
// resolves the calling lease through Manager.lease, so a socket connection's
// lease lives as long as the connection and an HTTP lease is not extended by a
// status poll (§6.2, TC-SESSION-019).
var methodPolicies = map[string]methodPolicy{
	hostapi.MethodHostStatus:   {need: needAuth, noLease: true},
	hostapi.MethodHostShutdown: {need: needAdmin},
	// host.issueToken is an owner-only call on any transport: an owner HTTP
	// token or a local socket control connection may mint one (§4.3, §5.4 item
	// 9, TC-SEC-019). An observer token is refused by the gate with
	// ERR_FORBIDDEN before the operation runs, which is what makes role
	// escalation impossible.
	hostapi.MethodHostIssueToken: {need: needOwner},
	// host.issueEventTicket needs a lease (the ticket is bound to it) but not
	// the owner role: an observer holding a subscription must be able to obtain
	// a ticket for its own stream (§4.3, §5.2, TC-HTTP-009). The operation
	// itself requires the HTTP transport and a live subscription of this lease.
	hostapi.MethodHostIssueEventTicket: {need: needObserve},

	hostapi.MethodClientDetach:  {need: needObserve},
	hostapi.MethodSessionDetach: {need: needObserve},

	hostapi.MethodSessionCreate:             {need: needOwner},
	hostapi.MethodSessionList:               {need: needObserve},
	hostapi.MethodSessionResume:             {need: needObserve},
	hostapi.MethodSessionClose:              {need: needOwner},
	hostapi.MethodSessionState:              {need: needObserve},
	hostapi.MethodSessionHistory:            {need: needHistory},
	hostapi.MethodSessionSubagentTranscript: {need: needHistory},
	hostapi.MethodSessionView:               {need: needOwner},
	hostapi.MethodSessionReport:             {need: needOwner},
	hostapi.MethodSessionCommands:           {need: needOwner},
	hostapi.MethodSessionPrompt:             {need: needOwner},
	hostapi.MethodSessionCancel:             {need: needOwner},
	hostapi.MethodSessionCompact:            {need: needOwner},
	hostapi.MethodSessionRebuild:            {need: needOwner},
	hostapi.MethodSessionReload:             {need: needOwner},
	hostapi.MethodSessionSetModel:           {need: needOwner},
	hostapi.MethodSessionSetThinking:        {need: needOwner},
	hostapi.MethodSessionSetMCP:             {need: needOwner},
	hostapi.MethodSessionFetchModels:        {need: needModelFetch},
	hostapi.MethodSessionListModels:         {need: needOwner},
	hostapi.MethodSessionListSkills:         {need: needOwner},
	hostapi.MethodSessionSkillDetail:        {need: needOwner},
	hostapi.MethodSessionComposePrompt:      {need: needOwner},
	// session.invoke needs the owner role in the gate; the invoke capability and
	// the command allowlist are checked inside the operation so a missing
	// capability answers ERR_UNAVAILABLE while a non-whitelisted command answers
	// ERR_FORBIDDEN (§4.2).
	hostapi.MethodSessionInvoke: {need: needOwner},

	// Tool interaction (§4.8): owner only. The tools.attach capability itself is
	// checked inside the operation (it can be absent on a host that does not
	// announce it), so an observer is refused with ERR_FORBIDDEN before any
	// session lookup.
	hostapi.MethodToolAttach: {need: needOwner},
	hostapi.MethodToolInput:  {need: needOwner},
	hostapi.MethodToolDetach: {need: needOwner},
}

// errorForbidden builds the ERR_FORBIDDEN error for a denied need.
func errorForbidden(n need) error {
	return hostapi.NewError(hostapi.ErrCodeForbidden, n.msg())
}

// wireErrorOf extracts the wire error from err. It never leaks a non-WireError
// message to the client unless it is a hostapi sentinel (§4.5, §4.9.14).
func wireErrorOf(err error) *hostapi.WireError {
	if err == nil {
		return nil
	}
	var we *hostapi.WireError
	if errors.As(err, &we) && we.Code != 0 {
		cp := *we
		return &cp
	}
	return hostapi.ToWireError(err)
}
