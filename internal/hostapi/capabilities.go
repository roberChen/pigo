// This file defines the v2 capability strings and the lease/subscription
// vocabulary shared by hello, HTTP bindings and the hostmanager
// (spec-host-standard-interface §4.2).
package hostapi

import "fmt"

// Capability strings advertised by hello (lease-level) and GET /v2/host
// (principal-level). Capabilities are additive: a client only calls a method
// when the capability is present, and the server answers
// ERR_UNAVAILABLE/ERR_FORBIDDEN rather than silently degrading.
const (
	CapEventsSeq    = "events.seq"
	CapEventsReplay = "events.replay"
	CapEventsSSE    = "events.sse"
	CapLease        = "lease"
	CapSubscription = "subscription"
	CapPermission   = "permission"
	CapAsk          = "ask"
	CapQueue        = "queue"
	CapObserver     = "observer"
	CapHTTP         = "http"
	CapStatePush    = "state.push"
	CapHistoryPage  = "history.page"
	CapReports      = "reports"
	CapSkills       = "skills"
	CapModelsFetch  = "models.fetch"
	CapInvoke       = "invoke"
	CapShell        = "shell"
	CapTLS          = "tls"
	CapBatch        = "batch"
	CapToolsAttach  = "tools.attach"
	CapHistory      = "history"
	CapClientDetach = "client.detach"
)

// FixedCapabilities are the lease-level capabilities every P4 host grants
// unconditionally (§4.2). history.page is added separately because it depends
// on whether this lease may read history.
var FixedCapabilities = []string{
	CapEventsSeq,
	CapEventsReplay,
	CapLease,
	CapSubscription,
	CapQueue,
	CapObserver,
	CapStatePush,
	CapReports,
	CapSkills,
	CapPermission,
	CapAsk,
}

// FixedPrincipalCapabilities are the principal (token-role) capabilities every
// host reports on GET /v2/host. history.page is lease-level and deliberately
// absent here (§4.2/TC-SEC-013).
var FixedPrincipalCapabilities = []string{
	CapEventsSeq,
	CapEventsReplay,
	CapLease,
	CapSubscription,
	CapQueue,
	CapObserver,
	CapStatePush,
	CapReports,
	CapSkills,
	CapPermission,
	CapAsk,
}

// HasCapability reports whether list contains capability.
func HasCapability(list []string, capability string) bool {
	for _, c := range list {
		if c == capability {
			return true
		}
	}
	return false
}

// Token roles for HTTP principals (§5.4).
const (
	RoleOwner    = "owner"
	RoleObserver = "observer"
)

// Resume modes for session.resume (§6.1).
const (
	ResumeModeOwner    = "owner"
	ResumeModeObserver = "observer"
	ResumeModeAuto     = "auto"
)

// ValidResumeMode reports whether mode is one of owner/observer/auto.
func ValidResumeMode(mode string) bool {
	switch mode {
	case ResumeModeOwner, ResumeModeObserver, ResumeModeAuto:
		return true
	default:
		return false
	}
}

// session.closed reasons (§4.4).
const (
	CloseReasonClosed      = "closed"
	CloseReasonShutdown    = "shutdown"
	CloseReasonIdleExpired = "idle-expired"
	CloseReasonReplaced    = "replaced"
)

// resync.required reasons (§4.4).
const (
	ResyncOverflow      = "overflow"
	ResyncReplaced      = "replaced"
	ResyncDetached      = "detached"
	ResyncLeaseReleased = "lease-released"
	ResyncEpochMismatch = "epoch-mismatch"
	ResyncSequenceGap   = "sequence-gap"
)

// server.shutdown reasons (§4.4).
const (
	ShutdownReasonShutdown = "shutdown"
	ShutdownReasonSignal   = "signal"
)

// tool.closed reasons (§4.4).
const (
	ToolCloseEnded         = "ended"
	ToolCloseDetached      = "detached"
	ToolCloseClosed        = "closed"
	ToolCloseOverflow      = "overflow"
	ToolCloseLeaseReleased = "lease-released"
)

// Submit result states (§4.3/§4.10).
const (
	SubmitStateStarted        = "started"
	SubmitStateQueued         = "queued"
	SubmitStateAwaitingReload = "awaiting_reload"
)

// Cancel operation values (§4.3).
const (
	CancelOpRun            = "run"
	CancelOpCompactAttempt = "compact-attempt"
	CancelOpRebuild        = "rebuild"
	CancelOpShell          = "shell"
	CancelOpReload         = "reload"
	CancelOpMCP            = "mcp"
	CancelOpFetch          = "fetch"
	CancelOpNewResume      = "new-resume"
)

// Session report kinds (§4.3).
const (
	ReportKindStatus  = "status"
	ReportKindSession = "session"
	ReportKindMemory  = "memory"
	ReportKindPerf    = "perf"
)

// ValidReportKind reports whether kind is one of the four report kinds.
func ValidReportKind(kind string) bool {
	switch kind {
	case ReportKindStatus, ReportKindSession, ReportKindMemory, ReportKindPerf:
		return true
	default:
		return false
	}
}

// CheckProtocolVersion validates a client hello version (§4.2). Only
// Version (2) is accepted; any other version returns ERR_VERSION_UNSUPPORTED
// whose message states the supported range.
func CheckProtocolVersion(version int) *WireError {
	if version == Version {
		return nil
	}
	return NewError(ErrCodeVersionUnsupported,
		fmt.Sprintf("unsupported protocol version %d; supported versions: %d..%d", version, MinVersion, Version))
}

// CheckCapability enforces the additive capability gate (§4.2):
// a missing capability returns ERR_UNAVAILABLE rather than silently degrading.
func CheckCapability(granted []string, capability string) *WireError {
	if HasCapability(granted, capability) {
		return nil
	}
	return NewError(ErrCodeUnavailable, "capability not granted: "+capability)
}

// ValidateHelloResult reports whether a hello result looks like a v2 handshake.
// A v1 host's success payload lacks version/leaseId/capabilities field shapes;
// callers use this to surface LegacyHostHint instead of half-compat.
func ValidateHelloResult(r WireHelloResult) bool {
	return r.Version == Version && r.LeaseID != "" && r.Capabilities != nil
}
