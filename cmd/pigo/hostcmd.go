// This file implements the `pigo serve` and `pigo attach` subcommand dispatch
// (docs/architecture.md §6): a standalone flag surface, separate from the
// agent-mode flags, that parses the subcommand, resolves the same configuration
// layers a normal run would, and hands the result to internal/cli/hostcmd.
//
// It lives beside main.go rather than inside it so main.go stays a dispatch
// table: "does this argv belong to a subcommand?" and nothing else.
package main

import (
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	flag "github.com/spf13/pflag"

	"github.com/roberChen/pigo/internal/cli/hostcmd"
	"github.com/roberChen/pigo/internal/cli/run"
	"github.com/roberChen/pigo/internal/diag"
)

// isHostSubcommand reports whether args selects the host verbs, i.e.
// `pigo serve ...` or `pigo attach ...`.
func isHostSubcommand(args []string) bool {
	if len(args) < 2 {
		return false
	}
	return args[1] == "serve" || args[1] == "attach"
}

// runHostSubcommand dispatches `serve`/`attach` and returns the process exit
// code. args is os.Args.
func runHostSubcommand(args []string, version string, out, errOut io.Writer) int {
	defer configureCLILogging()()
	switch args[1] {
	case "serve":
		return runServe(args[2:], version, out, errOut)
	case "attach":
		return runAttach(args[2:], out, errOut)
	}
	return 2
}

// serveFlags is the `pigo serve` surface. It embeds cliOptions so the agent
// flags that affect assembly (model, provider, tools, prompt) mean exactly what
// they mean in a normal run, and adds the host-only ones plus the HTTP
// transport flags of §7.3.
type serveFlags struct {
	cliOptions
	daemon            bool
	dir               string
	permissionTimeout time.Duration
	askTimeout        time.Duration

	httpAddr              string
	httpAllowRemote       bool
	httpTLSCert           string
	httpTLSKey            string
	httpInvokeAllow       []string
	httpAllowShell        bool
	httpAllowedCwds       []string
	httpDenySideEffects   bool
	httpCORSOrigins       []string
	httpTokenFile         string
	httpTokenRole         string
	httpObserverTokenFile string
	httpObserverHistory   bool
	leaseTTL              time.Duration
	reconnectGrace        time.Duration
	sessionIdleTTL        time.Duration
	sessionCloseGrace     time.Duration
	subTTL                time.Duration
	eventTicketTTL        time.Duration
	subAgentAutoIdle      bool
}

// splitFlagList flattens repeatable, comma-separated flag values into one list:
// every entry is trimmed and empty entries are dropped, so `--http-invoke-allow
// "/status, /sh"` and two separate flags mean the same thing.
func splitFlagList(values []string) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		for _, part := range strings.Split(value, ",") {
			if trimmed := strings.TrimSpace(part); trimmed != "" {
				out = append(out, trimmed)
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func runServe(args []string, version string, out, errOut io.Writer) int {
	var sf serveFlags
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(errOut)
	// Reusing registerFlags keeps the host's flag list, defaults and help text
	// identical to a normal run, so "pigo serve -m X" means what "-m X" means.
	registerFlags(fs, &sf.cliOptions)
	fs.BoolVar(&sf.daemon, "daemon", false, "detach: start the host in the background and return once it is listening")
	fs.StringVar(&sf.dir, "dir", "", "host state directory (socket, token, log); default $PIGO_HOME")
	fs.DurationVar(&sf.permissionTimeout, "permission-timeout", 0, "how long a tool permission request waits for its client before denial: 0 uses the protocol default (60s), a negative value waits until the client answers or the turn is cancelled")
	fs.DurationVar(&sf.askTimeout, "ask-timeout", 0, "how long an ask.request waits for its client before failing: 0 uses the protocol default (300s), a negative value waits until the client answers or the turn is cancelled")
	// The HTTP + SSE transport (§5.2, §5.4, §7.3). It is off unless --http is
	// given; every flag below is a policy knob whose default is the safe value.
	fs.StringVar(&sf.httpAddr, "http", "", "also serve the HTTP + SSE transport on this address (e.g. 127.0.0.1:8787, or 127.0.0.1:0 for a free port); empty serves the local socket only")
	fs.BoolVar(&sf.httpAllowRemote, "http-allow-remote", false, "allow binding a non-loopback --http address; requires --http-tls-cert and --http-tls-key too (the endpoint is then reachable from other hosts)")
	fs.StringVar(&sf.httpTLSCert, "http-tls-cert", "", "TLS certificate file for --http; must be set together with --http-tls-key")
	fs.StringVar(&sf.httpTLSKey, "http-tls-key", "", "TLS private key file for --http; must be set together with --http-tls-cert")
	fs.StringArrayVar(&sf.httpInvokeAllow, "http-invoke-allow", nil, "commands session.invoke may run over HTTP (repeatable, comma-separated); empty grants no invoke, /trust is never reachable and /sh also needs --http-allow-shell")
	fs.BoolVar(&sf.httpAllowShell, "http-allow-shell", false, "allow /sh over HTTP; only effective together with /sh in --http-invoke-allow")
	fs.StringArrayVar(&sf.httpAllowedCwds, "http-allowed-cwds", nil, "directories HTTP sessions may work in (repeatable, comma-separated); empty allows the host's startup directory only")
	fs.BoolVar(&sf.httpDenySideEffects, "http-deny-side-effects", false, "make HTTP sessions read-only: any tool beyond read_only is refused even with the owner's approval")
	fs.StringArrayVar(&sf.httpCORSOrigins, "http-cors-origins", nil, "exact origins allowed to call the HTTP endpoint cross-origin (repeatable, comma-separated); empty allows none")
	fs.StringVar(&sf.httpTokenFile, "http-token-file", "", "existing owner token file for --http (must be owner-only); empty generates <dir>/http.token")
	fs.StringVar(&sf.httpTokenRole, "http-token-role", "owner", "role of the main HTTP token: owner (default) or observer (single-token read-only deployment)")
	fs.StringVar(&sf.httpObserverTokenFile, "http-observer-token-file", "", "existing observer token file for --http; empty generates <dir>/http.observer.token")
	fs.BoolVar(&sf.httpObserverHistory, "http-observer-history", false, "additionally grant the observer role session.history (session.view stays owner-only)")
	fs.DurationVar(&sf.leaseTTL, "lease-ttl", 60*time.Second, "sliding TTL of an HTTP lease")
	fs.DurationVar(&sf.reconnectGrace, "reconnect-grace", 30*time.Second, "how long a dropped SSE stream is kept for a reconnect")
	fs.DurationVar(&sf.sessionIdleTTL, "session-idle-ttl", 5*time.Minute, "how long a session without an owner is kept before it is reclaimed")
	fs.DurationVar(&sf.sessionCloseGrace, "session-close-grace", 15*time.Second, "how long one session.close waits for the session to finalize")
	fs.DurationVar(&sf.subTTL, "sub-ttl", 30*time.Second, "how long a subscription may wait before its SSE stream is opened")
	fs.DurationVar(&sf.eventTicketTTL, "event-ticket-ttl", 10*time.Minute, "maximum lifetime of an SSE event ticket")
	fs.BoolVar(&sf.subAgentAutoIdle, "subagent-auto-idle", false, "allow attached-owner remote sessions to auto-run completed background sub-agent reports while idle (opt-in; default off = deferred)")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}

	// --cwd must take effect before anything cwd-derived is resolved, exactly as
	// in main: the host's sessions inherit it as their default root.
	if sf.cwd != "" {
		if err := os.Chdir(sf.cwd); err != nil {
			fmt.Fprintf(errOut, "pigo serve: --cwd: %v\n", err)
			return 2
		}
	}
	cwd, _ := os.Getwd()
	// The host serves many sessions, each with its own shell; the startup pigorc
	// runs on a throwaway one.
	resolved, messages := resolveConfig(sf.cliOptions, cwd, nil)
	for _, msg := range messages {
		// A layer complaint is a diagnostic, not output: silent by default, and
		// never painted onto a detaching parent's terminal.
		diag.Diagf("pigo serve: %s", msg)
	}

	factory, err := hostcmd.NewFactory(hostcmd.FactoryOptions{
		Model:              resolved.model,
		BaseURL:            resolved.baseURL,
		Protocol:           resolved.protocol,
		Provider:           resolved.provider,
		APIKey:             resolved.apiKey,
		ThinkingLevel:      resolved.thinkingLevel,
		NoTools:            resolved.noTools,
		NoSkills:           resolved.noSkills,
		Memory:             resolved.memory.Memory.Enabled,
		Policy:             run.NewToolPolicy(resolved.allowedTools, resolved.disallowedTools),
		SystemPrompt:       resolved.systemPrompt,
		AppendSystemPrompt: resolved.appendSystemPrompt,
		SubAgentAutoIdle:   sf.subAgentAutoIdle,
	})
	if err != nil {
		fmt.Fprintf(errOut, "pigo serve: %v\n", err)
		return 2
	}

	return hostcmd.Run(fs.Args(), hostcmd.ServeOptions{
		Dir:               sf.dir,
		Daemon:            sf.daemon,
		Approve:           resolved.approve,
		PermissionTimeout: sf.permissionTimeout,
		AskTimeout:        sf.askTimeout,
		Build:             version,
		Factory:           factory,
		// The daemon child re-execs with the same argv minus --daemon, so it
		// resolves the same providers, flags and config layers as the parent.
		//
		// --cwd is rewritten to the absolute directory this process switched to.
		// The child inherits that as its working directory, so replaying a
		// relative --cwd would apply it twice (pigo serve -C sub --daemon would
		// land in sub/sub).
		ChildArgs: hostcmd.AbsolutizeCwdFlag(args, cwd),

		HTTPAddr:              sf.httpAddr,
		HTTPAllowRemote:       sf.httpAllowRemote,
		HTTPTLSCertFile:       sf.httpTLSCert,
		HTTPTLSKeyFile:        sf.httpTLSKey,
		HTTPAllowedOrigins:    splitFlagList(sf.httpCORSOrigins),
		HTTPInvokeAllow:       splitFlagList(sf.httpInvokeAllow),
		HTTPAllowShell:        sf.httpAllowShell,
		HTTPAllowedCwds:       splitFlagList(sf.httpAllowedCwds),
		HTTPDenySideEffects:   sf.httpDenySideEffects,
		HTTPTokenFile:         sf.httpTokenFile,
		HTTPTokenRole:         sf.httpTokenRole,
		HTTPObserverTokenFile: sf.httpObserverTokenFile,
		HTTPObserverHistory:   sf.httpObserverHistory,
		LeaseTTL:              sf.leaseTTL,
		ReconnectGrace:        sf.reconnectGrace,
		SessionIdleTTL:        sf.sessionIdleTTL,
		SessionCloseGrace:     sf.sessionCloseGrace,
		SubTTL:                sf.subTTL,
		EventTicketTTL:        sf.eventTicketTTL,
	}, out, errOut)
}

// isHTTPURL reports whether a positional argument is an HTTP endpoint URL rather
// than a session id. It exists for the `pigo attach --http http://host:port`
// spelling: pflag leaves that value as a positional argument.
func isHTTPURL(arg string) bool {
	lower := strings.ToLower(arg)
	return strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://")
}

func runAttach(args []string, out, errOut io.Writer) int {
	var opts hostcmd.AttachOptions
	// tuiMode selects the full-screen front-end (internal/cli/tui over
	// internal/hostremote) instead of the line client. It stays a flag-local
	// because hostcmd.Attach owns the line protocol and nothing about it changes.
	var tuiMode bool
	fs := flag.NewFlagSet("attach", flag.ContinueOnError)
	fs.SetOutput(errOut)
	fs.StringVar(&opts.Dir, "dir", "", "host state directory; default $PIGO_HOME")
	fs.BoolVarP(&opts.List, "list", "l", false, "list this connection's sessions and exit")
	fs.BoolVar(&tuiMode, "tui", false, "run the full-screen TUI against the host instead of the line client")
	fs.StringVarP(&opts.Cwd, "cwd", "C", "", "root a new session in this directory (default: the host's directory)")
	fs.StringVarP(&opts.Model, "model", "m", "", "override the model for a new session")
	// --http switches the client to the host's HTTP + SSE transport (§7.3). It
	// takes an optional value: `--http` alone reads the address from the host's
	// server.json, `--http http://host:port` uses that endpoint.
	fs.StringVar(&opts.HTTPURL, "http", "", "talk to the host over HTTP: `--http` reads the address from server.json, `--http http://host:port` uses that URL")
	fs.Lookup("http").NoOptDefVal = "auto"
	fs.StringVar(&opts.TokenFile, "token-file", "", "HTTP bearer token file (default <dir>/http.token, the owner token a `pigo serve --http` generates)")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	rest := fs.Args()
	// pflag does not consume a separate value for a flag that has an optional
	// one, so `--http http://host:port` leaves the URL as a positional
	// argument. Recognise that spelling: both `--http URL` and `--http=URL` mean
	// the same endpoint, and only then may a positional be a session id (§7.3).
	if opts.HTTPURL == "auto" && len(rest) > 0 && isHTTPURL(rest[0]) {
		opts.HTTPURL = rest[0]
		rest = rest[1:]
	}
	switch len(rest) {
	case 0:
	case 1:
		opts.SessionID = rest[0]
	default:
		fmt.Fprintln(errOut, "usage: pigo attach [session-id] [--list] [--tui] [--dir DIR] [--http [URL]] [--token-file FILE]")
		return 2
	}
	if opts.List && opts.SessionID != "" {
		fmt.Fprintln(errOut, "pigo attach: --list does not take a session id")
		return 2
	}
	if opts.List && tuiMode {
		// --list prints a session table and exits; --tui owns the terminal until
		// the operator quits. Asking for both is a usage error rather than a
		// silent pick.
		fmt.Fprintln(errOut, "pigo attach: --tui cannot be combined with --list")
		return 2
	}
	if tuiMode {
		return runAttachTUI(opts, errOut)
	}
	return hostcmd.Attach(opts, os.Stdin, out, errOut)
}
