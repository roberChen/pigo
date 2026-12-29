// Package hostcmd implements the `pigo serve` and `pigo attach` subcommands:
// the host daemon and its line-based client (docs/architecture.md §6).
//
//	pigo serve                         # run the host in the foreground
//	pigo serve --daemon                # detach it and return immediately
//	pigo serve status                  # pid, socket, live session count
//	pigo serve stop                    # graceful shutdown
//	pigo attach [session-id]           # talk to a running host
//
// The split exists so a UI never assembles providers, tools or sessions itself:
// `serve` owns execution and persistence, `attach` is a thin client over
// internal/hostclient.
package hostcmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/roberChen/pigo/internal/cli/run"
	"github.com/roberChen/pigo/internal/diag"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostclient"
	"github.com/roberChen/pigo/internal/hostmanager"
	"github.com/roberChen/pigo/internal/hostpath"
	"github.com/roberChen/pigo/internal/hostserver"
)

// serveHostConfig maps the CLI options onto the host server's configuration.
//
// The TTLs are only written when they were set: a zero ServeOptions field means
// "use the protocol default", and writing a zero into Limits would advertise 0
// on hello. The HTTP policy fields go to the server, which owns the manager
// where they are enforced (§5.4 item 4).
func serveHostConfig(opts ServeOptions, dir string) hostserver.Config {
	cfg := hostserver.Config{
		Dir:                   dir,
		SpecFactory:           opts.Factory,
		Approve:               opts.Approve,
		PermissionTimeout:     opts.PermissionTimeout,
		AskTimeout:            opts.AskTimeout,
		Daemon:                os.Getenv(daemonChildEnv) == "1",
		Build:                 opts.Build,
		HTTPAddr:              opts.HTTPAddr,
		HTTPAllowRemote:       opts.HTTPAllowRemote,
		HTTPTLSCertFile:       opts.HTTPTLSCertFile,
		HTTPTLSKeyFile:        opts.HTTPTLSKeyFile,
		HTTPAllowedOrigins:    opts.HTTPAllowedOrigins,
		HTTPInvokeAllow:       opts.HTTPInvokeAllow,
		HTTPAllowShell:        opts.HTTPAllowShell,
		HTTPDenySideEffects:   opts.HTTPDenySideEffects,
		HTTPTokenFile:         opts.HTTPTokenFile,
		HTTPTokenRole:         opts.HTTPTokenRole,
		HTTPObserverTokenFile: opts.HTTPObserverTokenFile,
		HTTPObserverHistory:   opts.HTTPObserverHistory,
		AllowedCwds:           opts.HTTPAllowedCwds,
		ReconnectGrace:        opts.ReconnectGrace,
		SessionCloseGrace:     opts.SessionCloseGrace,
		EventTicketTTL:        opts.EventTicketTTL,
	}
	// LeaseTTL and SubTTL are wire-visible limits (hello.limits), so they live
	// in Limits rather than in a manager knob of their own.
	if opts.LeaseTTL > 0 || opts.SessionIdleTTL > 0 || opts.SubTTL > 0 {
		limits := hostapi.DefaultLimits()
		if opts.LeaseTTL > 0 {
			limits.LeaseTTLMs = int(opts.LeaseTTL / time.Millisecond)
		}
		if opts.SessionIdleTTL > 0 {
			limits.SessionIdleTTLMs = int(opts.SessionIdleTTL / time.Millisecond)
		}
		if opts.SubTTL > 0 {
			limits.SubTTLMs = int(opts.SubTTL / time.Millisecond)
		}
		cfg.Limits = limits
	}
	return cfg
}

// warnHTTPPolicy prints the two policy warnings of §5.4 to the startup output
// AND the diagnostic sink, so they land in a daemon's server.log as well as on a
// terminal. Neither combination fails the start: both are legal configurations
// whose consequence the operator has to know.
func warnHTTPPolicy(opts ServeOptions, out io.Writer) {
	if opts.HTTPAddr == "" {
		return
	}
	if opts.Approve {
		warn(out, "pigo serve: warning: --approve only applies to local socket sessions; HTTP sessions never pre-approve side-effect tools (Spec.Approve stays false).")
	}
	if opts.HTTPAllowRemote {
		warn(out, "pigo serve: warning: --http-allow-remote exposes the HTTP endpoint to other hosts; keep it behind TLS (--http-tls-cert/--http-tls-key) and an SSH tunnel or reverse proxy, never plaintext.")
	}
}

// warn writes one warning to both the startup output and diag.
func warn(out io.Writer, line string) {
	fmt.Fprintln(out, line)
	diag.Diagf("%s", line)
}

// httpEndpointLine is the startup line for the HTTP listener: the effective
// address and the token FILE paths. The token values themselves are never
// printed (§5.2, §5.4 item 6).
func httpEndpointLine(scheme, addr, ownerPath, observerPath string) string {
	if scheme == "" {
		scheme = "http"
	}
	parts := make([]string, 0, 2)
	if ownerPath != "" {
		parts = append(parts, "owner token file: "+ownerPath)
	}
	if observerPath != "" {
		parts = append(parts, "observer token file: "+observerPath)
	}
	detail := strings.Join(parts, "; ")
	if detail == "" {
		detail = "token injected"
	}
	return fmt.Sprintf("pigo HTTP endpoint: %s://%s (%s)", scheme, addr, detail)
}

// statusTimeout bounds the host.status probe `serve status` makes.
const statusTimeout = 5 * time.Second

// stopTimeout bounds the host.shutdown RPC. The host finalizes its sessions
// before answering (the session close grace defaults to 15s), so this must be
// comfortably longer than that.
const stopTimeout = 60 * time.Second

// ServeOptions is the resolved configuration for `pigo serve`.
type ServeOptions struct {
	// Dir is the host state directory; empty means hostpath.DefaultDir().
	Dir string
	// Daemon asks the parent process to detach the host and exit.
	Daemon bool
	// Approve mirrors --approve: a session the host creates for a local client is
	// seeded as trusted for its working directory, so the first-launch trust
	// prompt is skipped. It is handed to the manager (Config.Approve) instead of
	// being written into the shared trust store at startup: a serve must not grant
	// persistent trust on its own, and the manager clears the per-session grant
	// whenever the owner changes (§6.2).
	Approve bool
	// PermissionTimeout bounds how long a tool permission request may wait for
	// its owning client (Spec.PermissionTimeout). Zero uses the protocol default
	// (60s); a negative value waits until the client answers or the turn is
	// cancelled; a positive value is the explicit bound (§4.7, §7.3).
	PermissionTimeout time.Duration
	// AskTimeout bounds an ask.request (Spec.AskTimeout). Zero uses the protocol
	// default (300s); a negative value waits until the client answers or the
	// turn is cancelled.
	AskTimeout time.Duration
	// Build is reported to clients.
	Build string
	// Factory assembles the agent behind each session. Required.
	Factory hostmanager.SpecFactory
	// LogPath is where a daemon's stdout/stderr go. Empty means the default
	// under Dir.
	LogPath string
	// ReadyFile, when set, is created once the daemon is listening. It is the
	// parent's signal that the child is up (tests use it too).
	ReadyFile string
	// ChildArgs is the parent's own argv after "serve", replayed for the daemon
	// child minus --daemon. The parent fills it from os.Args.
	ChildArgs []string

	// HTTPAddr is --http: the address the HTTP + SSE transport listens on
	// (§5.2). Empty (the default) means HTTP is disabled and the host serves
	// the local endpoint only.
	HTTPAddr string
	// HTTPAllowRemote is --http-allow-remote. A non-loopback address needs it
	// AND TLS; without both the start fails (§5.4 item 1).
	HTTPAllowRemote bool
	// HTTPTLSCertFile / HTTPTLSKeyFile are --http-tls-cert / --http-tls-key.
	HTTPTLSCertFile string
	HTTPTLSKeyFile  string
	// HTTPAllowedOrigins is --http-cors-origins: the exact cross-origin
	// allowlist. Empty means no cross-origin request is accepted.
	HTTPAllowedOrigins []string
	// HTTPInvokeAllow is --http-invoke-allow: the command allowlist for
	// session.invoke. Empty grants no invoke, and /trust is never reachable.
	HTTPInvokeAllow []string
	// HTTPAllowShell is --http-allow-shell: the second switch /sh needs on top
	// of an allowlist entry.
	HTTPAllowShell bool
	// HTTPAllowedCwds is --http-allowed-cwds: the directories HTTP sessions may
	// work in. Empty means the host's startup directory only.
	HTTPAllowedCwds []string
	// HTTPDenySideEffects is --http-deny-side-effects: HTTP sessions may run
	// read-only tools only, whatever the owner approves.
	HTTPDenySideEffects bool
	// HTTPTokenFile is --http-token-file: an existing owner token file to use
	// instead of generating <Dir>/http.token.
	HTTPTokenFile string
	// HTTPTokenRole is --http-token-role: "owner" (default) or "observer" for
	// the main token.
	HTTPTokenRole string
	// HTTPObserverTokenFile is --http-observer-token-file: an existing observer
	// token file; empty generates <Dir>/http.observer.token.
	HTTPObserverTokenFile string
	// HTTPObserverHistory is --http-observer-history: it grants the observer
	// role session.history (and nothing else).
	HTTPObserverHistory bool

	// LeaseTTL is --lease-ttl: the HTTP lease's sliding TTL. Zero uses the
	// protocol default (60s).
	LeaseTTL time.Duration
	// ReconnectGrace is --reconnect-grace: how long a dropped SSE stream is kept
	// for a reconnect. Zero uses the protocol default (30s).
	ReconnectGrace time.Duration
	// SessionIdleTTL is --session-idle-ttl: how long an ownerless session
	// survives before it is reclaimed. Zero uses the protocol default (5m).
	SessionIdleTTL time.Duration
	// SessionCloseGrace is --session-close-grace: how long one session.close
	// waits for finalization. Zero uses the protocol default (15s).
	SessionCloseGrace time.Duration
	// SubTTL is --sub-ttl: the subscription first-open window. Zero uses the
	// protocol default (30s).
	SubTTL time.Duration
	// EventTicketTTL is --event-ticket-ttl: the maximum lifetime of an SSE event
	// ticket. Zero uses the protocol default (10m).
	EventTicketTTL time.Duration
}

// Run dispatches a `serve` invocation. args are the positional arguments that
// followed the subcommand (empty, "start", "status", "stop").
func Run(args []string, opts ServeOptions, out, errOut io.Writer) int {
	action := "start"
	if len(args) > 0 {
		action = args[0]
	}
	switch action {
	case "start":
		return runStart(opts, out, errOut)
	case "status":
		return runStatus(opts, out, errOut)
	case "stop":
		return runStop(opts, out, errOut)
	default:
		fmt.Fprintf(errOut, "pigo serve: unknown action %q (want start, status or stop)\n", action)
		return 2
	}
}

// runStart starts the host, in the foreground or detached.
func runStart(opts ServeOptions, out, errOut io.Writer) int {
	dir := opts.Dir
	if dir == "" {
		dir = hostpath.DefaultDir()
	}
	if dir == "" {
		fmt.Fprintln(errOut, "pigo serve: cannot resolve the state directory (set PIGO_HOME)")
		return 1
	}
	if opts.Daemon {
		return startDaemon(opts, dir, out, errOut)
	}

	// The warnings come before anything is started: they have to be in the
	// startup log (and in a daemon's server.log), not only on a terminal the
	// operator may never see (§5.4 items 4 and 7).
	warnHTTPPolicy(opts, out)

	// The host is the v2 local transport over the host manager: the manager owns
	// sessions, leases, subscriptions and the shared trust store (it loads the
	// store itself, so the CLI no longer builds one or pre-grants anything).
	//
	// A detached start is a re-exec of this same path (daemon.go), so the daemon
	// child — and only it — carries the marker in its environment. That is what
	// host.status reports as `daemon` (§4.2): the foreground start and the child
	// run identical code, and only the marker tells them apart.
	srv, err := hostserver.NewServer(serveHostConfig(opts, dir))
	if err != nil {
		fmt.Fprintf(errOut, "pigo serve: %v\n", err)
		return 1
	}
	if err := srv.Listen(); err != nil {
		fmt.Fprintf(errOut, "pigo serve: %v\n", err)
		return 1
	}
	if opts.ReadyFile == "" {
		opts.ReadyFile = readyPathFromEnv()
	}
	if opts.ReadyFile != "" {
		_ = os.WriteFile(opts.ReadyFile, []byte(srv.Socket()), 0o600)
	}
	fmt.Fprintf(out, "pigo host listening on %s (pid %d)\n", srv.Socket(), os.Getpid())
	if srv.HTTPAddr() != "" {
		// Token FILE paths only: the token values never reach a log line
		// (§5.2, §5.4 item 6).
		fmt.Fprintln(out, httpEndpointLine(srv.HTTPScheme(), srv.HTTPAddr(), srv.OwnerTokenPath(), srv.ObserverTokenPath()))
	}

	// A stop signal shuts the host down gracefully so attached clients get a
	// reason and the endpoint/token/state files are removed.
	ctx, stop := signal.NotifyContext(context.Background(), shutdownSignals()...)
	defer stop()
	if err := srv.Serve(ctx); err != nil {
		fmt.Fprintf(errOut, "pigo serve: %v\n", err)
		return 1
	}
	return 0
}

// runStatus reports the host without needing the token for the common case: a
// live connection when one is possible, otherwise the state file.
func runStatus(opts ServeOptions, out, errOut io.Writer) int {
	dir := opts.Dir
	if dir == "" {
		dir = hostpath.DefaultDir()
	}
	// A failed hostclient.Connect can mean three different things, and the
	// state-file fallback below is only right for one of them.
	//
	// A live v1 host is the trap: it keeps the same token/state files and answers
	// hello with -32602/-32601, so Connect fails and the state-file fallback
	// would call a perfectly healthy (if outdated) host "not responding" and tell
	// the operator to delete a live host's footprint (§4.2, §5.5, TC-COMPAT-006).
	// The client already knows it is a v1 host; say so and what to do instead.
	c, err := hostclient.Connect(hostclient.Options{Dir: dir, Client: "serve status"})
	if err == nil {
		defer c.Close()
		ctx, cancel := context.WithTimeout(context.Background(), statusTimeout)
		st, serr := c.ServerStatus(ctx)
		cancel()
		if serr == nil {
			fmt.Fprintf(out, "pid %d, up since %s, %d live session(s), socket %s%s\n",
				st.PID, st.StartedAt.Local().Format(time.RFC3339), st.Sessions, st.Socket, liveHTTPSuffix(st.HTTP))
			return 0
		}
	} else {
		var legacy *hostclient.ErrLegacyHost
		var nr hostclient.ErrNotRunning
		switch {
		case errors.As(err, &legacy):
			// The state file cannot tell a live v1 host from a crashed one, so
			// the legacy diagnosis is the answer — never the stale-state lines.
			fmt.Fprintln(out, legacy)
			return 1
		case errors.As(err, &nr):
			// Nobody is listening; the state file decides between "never ran"
			// and "died without cleaning up".
		default:
			// Any other refusal (an endpoint owned by another user, an
			// unauthorized or unsupported hello, a token file that cannot be
			// read) is the real reason and must not be relabeled as a stale host
			// or as "no host".
			fmt.Fprintf(out, "pigo serve status: %v\n", err)
			return 1
		}
	}
	st, rerr := hostpath.ReadState(dir)
	if rerr != nil {
		fmt.Fprintln(out, "no pigo host is running")
		return 1
	}
	// A state file without a live socket is what a crashed host leaves behind.
	// `serve stop` cannot help here — it has to reach the host to ask it to exit,
	// so it fails against exactly this state. Point at what does work: the next
	// start reclaims the leftover socket, or the files can be removed by hand.
	httpSuffix := ""
	if st.HTTP != nil {
		httpSuffix = httpStatusSuffix(st.HTTP.Scheme, st.HTTP.Addr)
	}
	fmt.Fprintf(out, "pigo host pid %d is not responding, so it has probably exited without cleaning up (socket %s%s)\n", st.PID, st.Socket, httpSuffix)
	fmt.Fprintf(out, "the next `pigo serve` reclaims it; remove %s to clear it now\n", dir)
	return 1
}

// liveHTTPSuffix is the ", http <scheme>://<addr>" tail of a status line, or ""
// when the host serves the local endpoint only. It carries no token and no lease
// (§7.3).
func liveHTTPSuffix(info *hostapi.WireHTTPInfo) string {
	if info == nil {
		return ""
	}
	return httpStatusSuffix(info.Scheme, info.Addr)
}

// httpStatusSuffix formats the HTTP part of a status line from a state file's
// http block.
func httpStatusSuffix(scheme, addr string) string {
	if strings.TrimSpace(addr) == "" {
		return ""
	}
	if scheme == "" {
		scheme = "http"
	}
	return fmt.Sprintf(", http %s://%s", scheme, addr)
}

// runStop asks the running host to shut down.
func runStop(opts ServeOptions, out, errOut io.Writer) int {
	dir := opts.Dir
	if dir == "" {
		dir = hostpath.DefaultDir()
	}
	c, err := hostclient.Connect(hostclient.Options{Dir: dir, Client: "serve stop"})
	if err != nil {
		// Same three cases as runStatus: a live v1 host is reported as such
		// (restart it), not as "no running host"; any other refusal is surfaced
		// instead of being mislabeled as an absent host.
		var legacy *hostclient.ErrLegacyHost
		var nr hostclient.ErrNotRunning
		switch {
		case errors.As(err, &legacy):
			fmt.Fprintf(errOut, "pigo serve stop: %v\n", legacy)
		case errors.As(err, &nr):
			fmt.Fprintln(errOut, "pigo serve stop: no running host")
		default:
			fmt.Fprintf(errOut, "pigo serve stop: %v\n", err)
		}
		return 1
	}
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), stopTimeout)
	res, err := c.Shutdown(ctx)
	cancel()
	if err != nil {
		fmt.Fprintf(errOut, "pigo serve stop: %v\n", err)
		return 1
	}
	if !res.OK {
		// host.shutdown answers a result rather than an RPC error when it timed
		// out or only partly finished (§6.4): report what the host said.
		switch {
		case res.TimedOut:
			fmt.Fprintln(errOut, "pigo serve stop: host did not finish shutting down within its grace period")
		case res.Error != nil:
			fmt.Fprintf(errOut, "pigo serve stop: %v\n", res.Error)
		default:
			fmt.Fprintln(errOut, "pigo serve stop: host reported an incomplete shutdown")
		}
		return 1
	}
	// Wait for the files to go away so `stop` returning means the host is gone.
	// Probing the socket is not enough: Shutdown closes the listener first (which
	// makes a dial fail immediately) and only removes the socket, state and token
	// afterwards, so a caller could otherwise observe a half-removed host.
	deadline := time.Now().Add(5 * time.Second)
	for hostpath.Probe(hostpath.SocketPath(dir), 100*time.Millisecond) || !hostFilesGone(dir) {
		if time.Now().After(deadline) {
			fmt.Fprintln(errOut, "pigo serve stop: host did not exit in time")
			return 1
		}
		time.Sleep(20 * time.Millisecond)
	}
	fmt.Fprintln(out, "pigo host stopped")
	return 0
}

// hostFilesGone reports whether the host's socket, state, token, HTTP token,
// lock and readiness files are all removed. It is what makes `serve stop` mean
// "fully shut down" rather than "stopped accepting" — including the HTTP bearer
// tokens, which must not outlive the host (§5.4 item 2).
func hostFilesGone(dir string) bool {
	for _, path := range []string{
		hostpath.SocketPath(dir), hostpath.StatePath(dir), hostpath.TokenPath(dir),
		hostpath.HTTPTokenPath(dir), hostpath.ObserverTokenPath(dir),
		hostpath.LockPath(dir), hostpath.ReadyPath(dir),
	} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			return false
		}
	}
	return true
}

// FactoryOptions carries everything the CLI resolved that the daemon needs to
// assemble sessions. It exists so the CLI keeps all provider/config knowledge
// and the host package never parses a flag.
type FactoryOptions struct {
	Model              string
	BaseURL            string
	Protocol           string
	Provider           string
	APIKey             string
	ThinkingLevel      string
	NoTools            bool
	NoSkills           bool
	Memory             bool
	Policy             run.ToolPolicy
	SystemPrompt       string
	AppendSystemPrompt []string
	// SubAgentAutoIdle is the server opt-in for idle sub-agent report runs on
	// remote sessions. False (the default) keeps them Deferred.
	SubAgentAutoIdle bool
}

// NewFactory builds the production session factory from the CLI's resolved
// settings. It is the manager's SpecFactory: the CLI keeps every provider and
// config decision, and the host package never parses a flag.
func NewFactory(o FactoryOptions) (hostmanager.SpecFactory, error) {
	level, err := run.ResolveThinkingLevel(o.ThinkingLevel)
	if err != nil {
		return nil, err
	}
	return hostmanager.NewProdFactory(hostmanager.ProdConfig{
		Model:              o.Model,
		BaseURL:            o.BaseURL,
		Protocol:           o.Protocol,
		Provider:           o.Provider,
		APIKey:             o.APIKey,
		Thinking:           level,
		NoTools:            o.NoTools,
		NoSkills:           o.NoSkills,
		Memory:             o.Memory,
		Policy:             o.Policy,
		SystemPrompt:       o.SystemPrompt,
		AppendSystemPrompt: o.AppendSystemPrompt,
		SubAgentAutoIdle:   o.SubAgentAutoIdle,
	}), nil
}
