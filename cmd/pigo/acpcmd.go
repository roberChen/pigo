// This file implements the `pigo acp` subcommand (spec-acp-osc §5, §4.1): a
// standalone flag surface beside `serve`/`attach`, the argument validation that
// rejects flags which make no sense for a stdio ACP server, and the production
// HostFactory that builds one agenthost.Host per ACP session through the same
// run.SetupEnvInContext + agenthost.NewContext path every other front-end uses.
//
// The protocol owns stdout: this file never prints to it except through
// acp.Server. Usage errors and startup failures go to stderr with exit 2/1;
// diagnostics go through diag.Diagf (silent unless PIGO_DEBUG is set).
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	flag "github.com/spf13/pflag"

	"github.com/roberChen/pigo/internal/acp"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/cli/run"
	"github.com/roberChen/pigo/internal/diag"
	"github.com/roberChen/pigo/internal/session"
	"github.com/roberChen/pigo/internal/trust"
)

// isACPSubcommand reports whether args selects the ACP server, i.e. `pigo acp`.
func isACPSubcommand(args []string) bool {
	return len(args) > 1 && args[1] == "acp"
}

// acpFlags is the `pigo acp` surface: every agent-assembly flag registerFlags
// knows plus --read-only, which exists only here.
type acpFlags struct {
	cliOptions
	readOnly bool
}

// acpRejectedFlags are the agent-mode flags that make no sense for a stdio ACP
// server and are refused when explicitly passed (spec §5). --cwd is on the list
// because each session/new names its own cwd; --help/--version stay allowed.
var acpRejectedFlags = []string{
	"print",
	"resume",
	"continue",
	"list-sessions",
	"no-tui",
	"image",
	"github-review",
	"github-webhook-secret-env",
	"github-webhook-addr",
	"github-webhook-repo",
	"subagent-rpc",
	"dream",
	"dream-dry-run",
	"cwd",
}

// acpRejectedArgs returns the usage error for arguments `pigo acp` does not
// accept, or "" when the invocation is valid. fs must have parsed the
// subcommand's flag set and opts the resolved configuration (so output-format
// can be judged after the config layers, not just the flag).
func acpRejectedArgs(fs *flag.FlagSet, opts cliOptions) string {
	if rest := fs.Args(); len(rest) > 0 {
		return fmt.Sprintf("unexpected positional argument %q: `pigo acp` speaks ACP over stdio and takes no prompt", rest[0])
	}
	for _, name := range acpRejectedFlags {
		if fs.Changed(name) {
			return fmt.Sprintf("--%s is not supported by `pigo acp`: %s", name, acpFlagHelp(name))
		}
	}
	if fs.Changed("output-format") && opts.outputFmt != "text" {
		return fmt.Sprintf("--output-format %q is not supported by `pigo acp`", opts.outputFmt)
	}
	if opts.outputFmt != "" && opts.outputFmt != "text" {
		return fmt.Sprintf("output_format %q from the configuration is not supported by `pigo acp`", opts.outputFmt)
	}
	return ""
}

// runACPSubcommand parses `pigo acp`, resolves the configuration layers once
// and runs the ACP server until stdin closes or a signal arrives.
func runACPSubcommand(args []string, buildVersion string, out, errOut io.Writer) int {
	defer configureCLILogging()()
	var af acpFlags
	fs := flag.NewFlagSet("acp", flag.ContinueOnError)
	fs.SetOutput(errOut)
	// The same flags as a normal run, so `pigo acp -m X --provider Y` means
	// exactly what it means everywhere else.
	registerFlags(fs, &af.cliOptions)
	fs.BoolVar(&af.readOnly, "read-only", false, "run ACP sessions read-only: only the plan mode is offered, side-effecting tools are denied, and switching back to default is refused")
	if err := fs.Parse(args[2:]); err != nil {
		if err == flag.ErrHelp {
			// pflag already printed the full help to errOut and the exit stays
			// clean; stdout is never touched (spec §5).
			return 0
		}
		// pflag's ContinueOnError does not print the parse error itself, so a
		// malformed invocation (`-p` with no value, `--bogus`) would exit 2 with
		// an empty stderr. SPEC §5 wants a usage error on stderr: print the
		// parse error plus the one-line usage, and keep stdout protocol-only.
		fmt.Fprintf(errOut, "pigo acp: %v\n%s\n", err, acpUsageLine)
		return 2
	}
	if af.showVersion {
		// --version is a standalone action, allowed before the protocol starts.
		fmt.Fprintf(out, "pigo %s (commit %s, built %s)\n", buildVersion, commit, date)
		return 0
	}

	// The configuration layers are read once, here: loadConfigLayers inside
	// resolveConfigWithChanged publishes providers, pigorc env, the MCP table
	// and the memory settings for the whole process (spec §5). Do not call
	// loadConfigLayers again; a second publish would leak duplicate state.
	cwd, _ := os.Getwd()
	resolved, messages := resolveConfigWithChanged(af.cliOptions, cwd, nil, fs.Changed)
	for _, msg := range messages {
		diag.Diagf("pigo acp: %s", msg)
	}
	if msg := acpRejectedArgs(fs, resolved); msg != "" {
		fmt.Fprintf(errOut, "pigo acp: %s\n", msg)
		fmt.Fprintln(errOut, acpUsageLine)
		return 2
	}

	store, err := session.OpenDefaultStore()
	if err != nil {
		// The host opens its own store when none is injected, so a failure here
		// only costs the sessions their persistence: it is a diagnostic, not a
		// startup error.
		diag.Diagf("pigo acp: cannot open the default session store: %v", err)
		store = nil
	}
	var trustMgr *trust.Manager
	if m, terr := trust.NewManager(trust.DefaultPath()); terr == nil {
		trustMgr = m
	} else {
		diag.Diagf("pigo acp: cannot open the trust store: %v", terr)
	}

	factory := newACPHostFactory(acpFactoryConfig{
		model:              resolved.model,
		baseURL:            resolved.baseURL,
		protocol:           resolved.protocol,
		provider:           resolved.provider,
		apiKey:             resolved.apiKey,
		thinkingLevel:      resolved.thinkingLevel,
		noTools:            resolved.noTools,
		noSkills:           resolved.noSkills,
		memoryEnabled:      resolved.memory.Memory.Enabled,
		policy:             run.NewToolPolicy(resolved.allowedTools, resolved.disallowedTools),
		systemPrompt:       resolved.systemPrompt,
		appendSystemPrompt: resolved.appendSystemPrompt,
		configPrompts:      resolved.configPrompts,
		cliPrompts:         resolved.promptTemplates,
		noPromptTemplates:  resolved.noPromptTemplates,
		approve:            resolved.approve,
		readOnly:           af.readOnly,
		store:              store,
		trust:              trustMgr,
	})

	// stdin EOF ends Serve on its own; SIGINT/SIGTERM cancel the context, which
	// closes the connection and lets Shutdown drain every session.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := acp.Run(ctx, acp.Options{
		Version:  buildVersion,
		Factory:  factory,
		Store:    store,
		ReadOnly: af.readOnly,
	}, os.Stdin, out); err != nil {
		fmt.Fprintf(errOut, "pigo acp: %v\n", err)
		return 1
	}
	return 0
}

// acpFactoryConfig is what the production host factory captures from the
// process's resolved CLI/configuration once at startup; a request only adds the
// per-session cwd, id, MCP servers, policy and interaction adapters.
type acpFactoryConfig struct {
	model              string
	baseURL            string
	protocol           string
	provider           string
	apiKey             string
	thinkingLevel      string
	noTools            bool
	noSkills           bool
	memoryEnabled      bool
	policy             run.ToolPolicy
	systemPrompt       string
	appendSystemPrompt []string
	configPrompts      []string
	cliPrompts         []string
	noPromptTemplates  bool
	approve            bool
	readOnly           bool
	store              *session.Store
	trust              *trust.Manager
}

// newACPHostFactory returns the acp.HostFactory that builds real hosts. It
// mirrors the TUI/REPL/daemon assembly: run.SetupEnvInContext with the request
// cwd and client MCP servers, then agenthost.NewContext. On any failure after
// SetupEnvInContext succeeded, the factory closes what the env owns before
// returning (spec §4.1); on success the host's finalizer owns it and the
// factory must not close it.
func newACPHostFactory(cfg acpFactoryConfig) acp.HostFactory {
	return func(ctx context.Context, req acp.HostRequest) (agenthost.Host, error) {
		servers := req.MCPServers
		if cfg.noTools && len(servers) > 0 {
			// --no-tools keeps its hard boundary: the client's servers are
			// ignored (never logged with their env/headers) rather than joined.
			diag.Diagf("pigo acp: --no-tools is set; ignoring %d client MCP server(s)", len(servers))
			servers = nil
		}
		var opts []run.Option
		if len(servers) > 0 {
			opts = append(opts, run.WithMCPServers(servers))
		}
		env, err := run.SetupEnvInContext(ctx, req.Cwd, cfg.model, cfg.baseURL, cfg.protocol, cfg.provider, cfg.apiKey,
			cfg.noTools, cfg.noSkills, cfg.systemPrompt, cfg.appendSystemPrompt, cfg.memoryEnabled, cfg.policy, opts...)
		if err != nil {
			// setupEnv already rolled back what it created on the error path.
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, err
		}
		if ctx.Err() != nil {
			_ = run.CloseEnv(env)
			return nil, ctx.Err()
		}
		thinking, err := run.ResolveThinkingLevel(cfg.thinkingLevel)
		if err != nil {
			_ = run.CloseEnv(env)
			return nil, err
		}

		spec := agenthost.Spec{
			Model:             cfg.model,
			ProviderName:      env.ProviderName,
			Provider:          env.Provider,
			BaseURL:           cfg.baseURL,
			APIKey:            cfg.apiKey,
			Protocol:          cfg.protocol,
			ThinkingLevel:     thinking,
			Tools:             env.Tools,
			SysPrompt:         env.SysPrompt,
			Cwd:               req.Cwd,
			Approve:           cfg.approve,
			Trust:             cfg.trust,
			Approver:          req.Approver,
			PermissionTimeout: -1, // no timeout: cancel/close end the wait (spec §3.9)
			AskTimeout:        -1, // same for elicitation (spec §3.10)
			DenySideEffects:   req.ReadOnly || cfg.readOnly,
			Skills:            env.Skills,
			Plugins:           env.Plugins,
			MCP:               env.MCP,
			ConfigPrompts:     cfg.configPrompts,
			CliPrompts:        cfg.cliPrompts,
			NoPromptTemplates: cfg.noPromptTemplates,
			SessionStore:      cfg.store,
		}
		if req.Resume {
			spec.ResumeID = req.SessionID
		} else {
			// The id the client saw in session/new is the id the transcript and
			// a later session/load use (spec §3.4, D3).
			spec.SessionID = req.SessionID
		}

		host, err := agenthost.NewContext(ctx, spec, req.Prompter)
		if err != nil {
			// NewContext did not take ownership; the env still belongs to us.
			if cerr := run.CloseEnv(env); cerr != nil {
				diag.Diagf("pigo acp: close env after assembly failure: %v", cerr)
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, err
		}
		return host, nil
	}
}

// acpUsageLine is the one-line usage printed on a bad `pigo acp` invocation.
const acpUsageLine = "usage: pigo acp [--read-only] [-m model] [--provider name] [--api-key key] [--approve]"

// acpFlagHelp renders the accepted flag names for diagnostics: a rejected flag
// message names what to use instead.
func acpFlagHelp(name string) string {
	switch strings.TrimSpace(name) {
	case "cwd":
		return "each session/new names its own cwd"
	case "print", "image":
		return "ACP clients send prompts over the protocol"
	case "resume", "continue", "list-sessions":
		return "session loading, listing and resume are protocol methods"
	case "no-tui":
		return "`pigo acp` has no terminal UI"
	case "output-format":
		return "stdout carries JSON-RPC only"
	case "github-review", "github-webhook-secret-env", "github-webhook-addr", "github-webhook-repo":
		return "run `pigo --github-review` separately"
	case "subagent-rpc", "dream", "dream-dry-run":
		return "internal modes cannot be combined with `acp`"
	}
	return "see `pigo acp --help`"
}
