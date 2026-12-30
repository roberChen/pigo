// This file implements the subprocess side of process-isolated sub-agents
// (US-019, #135). Invoked as `pigo --subagent-rpc`, pigo speaks JSON-RPC 2.0
// over stdio: for each "subagent/run" request on stdin it runs a child agent
// loop and writes the result (or an error) to stdout, exiting when stdin
// closes. The parent (SubAgentTool in process mode, internal/runtime) drives it
// via internal/jsonrpc.
//
// It reuses internal/jsonrpc's message types (Request/Response/ID/Version) for
// (de)serialization so the wire format matches the client exactly; the agent
// execution itself is runtime.RunSubAgentOncePersisted (with runtime.RunSubAgentOnce
// as the no-session core).
package headless

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenttool"
	"github.com/roberChen/pigo/internal/cli/run"
	"github.com/roberChen/pigo/internal/diag"
	"github.com/roberChen/pigo/internal/jsonrpc"
	"github.com/roberChen/pigo/internal/logging"
	"github.com/roberChen/pigo/internal/provider"
	"github.com/roberChen/pigo/internal/runtime"
	"github.com/roberChen/pigo/internal/session"
	"github.com/roberChen/pigo/internal/sessionshell"
	"github.com/roberChen/pigo/internal/toolsafety"
)

var subAgentRPCReqSeq atomic.Int64

// RunSubAgentRPC is the `pigo --subagent-rpc` entry point. It reads
// newline-delimited JSON-RPC requests from in, runs each sub-agent request, and
// writes one response per request to out. It returns 0 (success) when stdin
// closes; a per-request failure is an RPC error response, not a non-zero exit,
// so the parent can distinguish "the child answered with an error" from "the
// child crashed" (the latter is detected by the parent's transport when stdout
// closes without a response).
func RunSubAgentRPC(ctx context.Context, in io.Reader, out, errOut io.Writer) int {
	scanner := bufio.NewScanner(in)
	// A sub-agent prompt can be large; match the jsonrpc client's line cap.
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	enc := json.NewEncoder(out)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var req jsonrpc.Request
		if err := json.Unmarshal(line, &req); err != nil {
			// A parse error carries no id, so the response id is null. The
			// jsonrpc client drops responses with a null id (it cannot correlate
			// them), so this is only observable on the child's stderr; in
			// practice the parent always sends well-formed requests.
			writeSubAgentError(enc, nil, -32700, "parse error: "+err.Error())
			continue
		}
		handleSubAgentRequest(ctx, enc, &req)
	}
	// A scanner error (e.g. a request line exceeding the 16 MiB cap) ends the
	// stream abnormally: surface it on stderr and exit non-zero so the parent's
	// transport sees a diagnostic rather than a silent clean exit.
	if err := scanner.Err(); err != nil {
		fmt.Fprintf(errOut, "pigo: subagent-rpc stdin: %v\n", err)
		return 1
	}
	return 0
}

// handleSubAgentRequest dispatches one JSON-RPC request to the sub-agent runner
// and writes the response. Unknown methods, bad params, provider-resolution
// failures, and failed child runs are all RPC errors so the parent surfaces them
// as tool errors; only a successful run yields a result with the child's text.
func handleSubAgentRequest(ctx context.Context, enc *json.Encoder, req *jsonrpc.Request) {
	if req.Method != runtime.SubAgentRPCMethod {
		writeSubAgentError(enc, req.ID, -32601, "method not found: "+req.Method)
		return
	}
	var params runtime.SubAgentRunParams
	if len(req.Params) > 0 {
		if err := json.Unmarshal(req.Params, &params); err != nil {
			writeSubAgentError(enc, req.ID, -32602, "invalid params: "+err.Error())
			return
		}
	}
	if params.Prompt == "" || params.Model == "" {
		writeSubAgentError(enc, req.ID, -32602, "invalid params: prompt and model are required")
		return
	}
	if params.RPCVersion != 0 && params.RPCVersion != 2 {
		writeSubAgentError(enc, req.ID, -32602, fmt.Sprintf("invalid params: unsupported rpcVersion %d", params.RPCVersion))
		return
	}
	if params.TimeoutMS < 0 {
		writeSubAgentError(enc, req.ID, -32602, "invalid params: negative timeoutMs")
		return
	}
	if err := validateSubAgentRPCPaths(params); err != nil {
		writeSubAgentError(enc, req.ID, -32602, "invalid params: "+err.Error())
		return
	}
	// Each request configures its own logger from explicit RPC fields (never the
	// default ~/.pigo/logs in a scrubbed child process). Failed or cancelled runs
	// still return a structured JSON-RPC result so the parent can merge partial
	// report/session/stderr metadata.
	reqCtx := ctx
	var logHandle *logging.Handle
	var reqLogger *slog.Logger = logging.Logger("subagent.rpc")
	if params.LogDir != "" {
		seq := int(subAgentRPCReqSeq.Add(1))
		level, _ := logging.LevelFromString(params.LogLevel)
		opt := logging.Options{Dir: params.LogDir, ReqSeq: seq, Component: "subagent.rpc"}
		if params.LogLevel != "" {
			opt.Level = level
		}
		if h, l, err := logging.Open(opt); err != nil {
			diag.Diagf("subagent-rpc logging: %v", err)
		} else {
			logHandle = h
			reqLogger = l
			defer func() { _ = h.Close() }()
		}
	}
	reqCtx = logging.WithLogger(reqCtx, reqLogger.With(
		"correlation", params.Correlation, "outcome_id", params.OutcomeID,
		"tool_call_id", params.ToolCallID, "job_id", params.JobID,
		"parent_session_id", firstNonEmpty(params.ParentSessionID, params.ParentSession),
	))
	ctx = reqCtx
	if params.TimeoutMS > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeoutCause(ctx, time.Duration(params.TimeoutMS)*time.Millisecond, runtime.ErrSubAgentTimeout)
		defer cancel()
	}
	if params.ScopeKind != "" {
		parentSID := firstNonEmpty(params.ParentSessionID, params.ParentSession)
		ctx = runtime.WithSubAgentScope(ctx, runtime.SubAgentScope{
			Kind: params.ScopeKind, SessionID: parentSID, OriginSessionID: parentSID, Token: params.ScopeToken,
		})
	}
	// Resolve the provider the same way the CLI does, so the subprocess targets
	// the same gateway the parent's NewRunConfig encoded. Credentials come from
	// the inherited environment (the parent's env vars). An explicit Provider is
	// forwarded from the parent's resolved task target and wins over inference;
	// without one, a bare provider name selects that provider's default model
	// (#564) and the canonical id feeds both driver and wire request.
	model := params.Model
	if strings.TrimSpace(params.Provider) == "" {
		model = provider.CanonicalizeModel(model)
	}
	prov, providerName, err := provider.ResolveProvider(model, params.BaseURL, params.Protocol, strings.TrimSpace(params.Provider), os.Getenv)
	if err != nil {
		writeSubAgentError(enc, req.ID, -32603, "resolve provider: "+err.Error())
		return
	}
	cwd, _ := os.Getwd()
	// One shell per child run: this process serves many requests, and a child
	// must not see what another one exported.
	sh, shErr := sessionshell.New(sessionshell.Options{Dir: cwd})
	if shErr != nil {
		writeSubAgentError(enc, req.ID, -32603, "session shell: "+shErr.Error())
		return
	}
	defer sh.Close()
	tools, runCfg := subAgentChildConfig(cwd, sh, model, providerName, prov, params.Tools, subAgentChildPaths{
		LogDir: params.LogDir, SessionDir: params.SessionDir,
	})
	// Children compact like top-level runs (and like goroutine children): resolve
	// the same plan, honoring the forwarded window and, when the parent sent one,
	// its exact policy. Without this a long process child would never compact and
	// would overflow the model window instead of checkpointing.
	plan := run.PlanCompaction(providerName, model, run.WithShell(sh), run.WithContextWindow(params.ContextWindow), run.WithOverheadTokens(run.EstimateOverheadTokens(params.SystemPrompt, tools)))
	if params.Compaction != nil {
		plan.Settings = params.Compaction.Settings()
		plan = run.ResolvePlanBudget(plan)
	}
	run.AttachCompaction(&runCfg, plan)
	// Wire hooks uniformly with every other driver (#425): the child sub-agent runs
	// its own PreToolUse/PostToolUse (and Stop) hooks from the trust-gated hook set
	// rooted at its working directory. Hooks are installed before the child session
	// is opened, so SessionID is empty (omitted from HookInput). A malformed hook
	// layer disables hooks with a warning rather than failing the child run.
	if set, herr := run.ResolveHookSet(cwd, run.Trusted(cwd)); herr != nil {
		diag.Diagf("hooks disabled: %v", herr)
	} else {
		run.InstallHooks(&runCfg, set, run.HookDeps{ProjectDir: cwd, WarnLog: diag.Writer(), Shell: sh})
	}
	parentSession := firstNonEmpty(params.ParentSessionID, params.ParentSession)
	res, err := runtime.RunSubAgentOncePersisted(ctx, params.SystemPrompt, params.Prompt, tools, runCfg, runtime.SubAgentSessionRun{
		ParentSession: parentSession,
		ContinueID:    params.SessionID,
		AgentName:     params.Agent,
		StoreDir:      params.SessionDir,
	})
	if logHandle != nil {
		res.LogDir = logHandle.ProcessDir()
		if res.LogDir != "" {
			res.LogPath = res.LogDir + "/" + logging.PartFileName(1)
		}
	}
	if params.TentativeDir != "" && params.OutcomeID != "" {
		if terr := runtime.WriteTentativeOutcome(params.TentativeDir, params.OutcomeID, res); terr != nil {
			diag.Diagf("subagent-rpc tentative outcome: %v", terr)
		}
	}
	if err != nil && res.Status == "" {
		// Setup/validation failures before the loop have no structured child
		// result; keep them as RPC errors.
		writeSubAgentError(enc, req.ID, -32000, err.Error())
		return
	}
	result, _ := json.Marshal(res)
	_ = enc.Encode(jsonrpc.Response{JSONRPC: jsonrpc.Version, ID: req.ID, Result: result})
}

// writeSubAgentError writes a JSON-RPC error response with the given id (which
// may be nil for a parse error on an unidentifiable request) and code/message.
func writeSubAgentError(enc *json.Encoder, id *jsonrpc.ID, code int, msg string) {
	_ = enc.Encode(jsonrpc.Response{
		JSONRPC: jsonrpc.Version,
		ID:      id,
		Error:   &jsonrpc.Error{Code: code, Message: msg},
	})
}

// subAgentChildConfig builds the guarded child tool set and loop config shared by
// every process-isolated sub-agent request (spec-host-standard-interface §3.3
// item 3): the builtins minus the delegation and question tools, narrowed to the
// requested tool names, on the request's own shell.
//
// It also installs the fail-closed permission gate: process-isolated children
// have no permission-forwarding RPC yet, so only read_only built-in tools may run
// and session/side_effect calls are denied with an explanatory result instead of
// bypassing the parent's gate. Forwarding to the parent's owner pending table
// replaces this once the permission RPC exists.
type subAgentChildPaths struct {
	LogDir     string
	SessionDir string
}

func subAgentChildConfig(cwd string, sh *sessionshell.Shell, model, providerName string, prov provider.Provider, toolNames []string, pathOpts ...subAgentChildPaths) ([]agentcore.AgentTool, runtime.RunConfig) {
	tools := filterBuiltinTools(run.ChildToolSetIn(cwd, run.ToolPolicy{}, sh), toolNames)
	logDir, sessionDir := "", ""
	if len(pathOpts) > 0 {
		logDir = pathOpts[0].LogDir
		sessionDir = pathOpts[0].SessionDir
	} else {
		// Compatibility for config-only callers/tests that opened an independent
		// logging handle: use its root when no request paths were supplied.
		logDir = logging.LastOpenedRootDir()
	}
	for _, tl := range tools {
		switch v := tl.(type) {
		case *runtime.LogReadTool:
			v.LogDir = logDir
			v.SessionDir = sessionDir
		case *runtime.SessionLogTool:
			v.SessionDir = sessionDir
		}
	}
	reg := run.ToolRegistry(tools)
	creds := provider.NewCredentialStore(nil) // env-resolved
	runCfg := runtime.RunConfig{
		LoopConfig: runtime.LoopConfig{
			Model:     model,
			Provider:  providerName,
			Stream:    provider.StreamFnFromProvider(prov),
			GetAPIKey: creds.GetAPIKey,
		},
		Batch: agenttool.BatchConfig{ToolExecutorConfig: agenttool.ToolExecutorConfig{
			Registry:          reg,
			AuthorizeToolCall: toolsafety.FailClosedAuthorizer(),
		}},
	}
	return tools, runCfg
}

// filterBuiltinTools returns the subset of tools whose Name is in names. An
// empty names list keeps all tools. It lets a process-isolated sub-agent
// restrict the child to a subset (e.g. a read-only researcher), matching
// goroutine mode's Tools filtering, without serializing in-process tool objects
// across the process boundary.
func filterBuiltinTools(tools []agentcore.AgentTool, names []string) []agentcore.AgentTool {
	if len(names) == 0 {
		return tools
	}
	want := make(map[string]bool, len(names))
	for _, n := range names {
		want[n] = true
	}
	var out []agentcore.AgentTool
	for _, t := range tools {
		if want[t.Name()] {
			out = append(out, t)
		}
	}
	return out
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// validateSubAgentRPCPaths enforces the parent's controlled-root whitelist on
// every path-bearing v2 field and pins InboxDir/TentativeDir to the parent
// session's state base when supplied.
func validateSubAgentRPCPaths(params runtime.SubAgentRunParams) error {
	roots, rootErr := trustedAllowedRoots()
	if rootErr != nil {
		return rootErr
	}
	paths := []struct {
		name string
		val  string
	}{
		{"logDir", params.LogDir},
		{"tentativeDir", params.TentativeDir},
		{"sessionDir", params.SessionDir},
		{"inboxDir", params.InboxDir},
	}
	for _, p := range paths {
		if strings.TrimSpace(p.val) == "" {
			continue
		}
		if len(roots) == 0 {
			return fmt.Errorf("%s is set without trusted allowed roots", p.name)
		}
		abs, err := filepath.Abs(p.val)
		if err != nil {
			return fmt.Errorf("%s: %w", p.name, err)
		}
		abs = filepath.Clean(abs)
		if !withinAnyAllowedRoot(abs, roots) {
			return fmt.Errorf("%s %q is outside allowedRoots", p.name, abs)
		}
		if err := rejectSymlinkPath(abs); err != nil {
			return fmt.Errorf("%s: %w", p.name, err)
		}
	}
	parentSession := firstNonEmpty(params.ParentSessionID, params.ParentSession)
	if parentSession == "" {
		if params.InboxDir != "" || params.TentativeDir != "" {
			return fmt.Errorf("inboxDir/tentativeDir require a parent session")
		}
		return nil
	}
	if params.InboxDir == "" && params.TentativeDir == "" {
		return nil
	}
	if params.SessionDir == "" {
		return fmt.Errorf("inboxDir/tentativeDir require sessionDir")
	}
	expectedBase := session.SessionStateBase(params.SessionDir, parentSession)
	if params.InboxDir != "" && filepath.Clean(params.InboxDir) != filepath.Clean(expectedBase) {
		return fmt.Errorf("inboxDir %q does not match parent session state base", params.InboxDir)
	}
	if params.TentativeDir != "" && filepath.Clean(params.TentativeDir) != filepath.Join(expectedBase, "tentative") {
		return fmt.Errorf("tentativeDir %q is not the parent session tentative directory", params.TentativeDir)
	}
	return nil
}

// trustedAllowedRoots reads the parent-supplied whitelist from the process
// environment (never from the RPC request). It rejects filesystem roots and
// non-directory/symlink roots.
func trustedAllowedRoots() ([]string, error) {
	raw := strings.TrimSpace(os.Getenv(runtime.SubAgentAllowedRootsEnv))
	if raw == "" {
		return nil, nil
	}
	var roots []string
	for _, entry := range filepath.SplitList(raw) {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		abs, err := filepath.Abs(entry)
		if err != nil {
			return nil, fmt.Errorf("trusted allowed root %q: %w", entry, err)
		}
		abs = filepath.Clean(abs)
		vol := filepath.VolumeName(abs)
		root := string(filepath.Separator)
		if vol != "" {
			root = vol + string(filepath.Separator)
		}
		if abs == root {
			return nil, fmt.Errorf("trusted allowed root %q is too broad", abs)
		}
		if info, err := os.Lstat(abs); err == nil {
			if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
				return nil, fmt.Errorf("trusted allowed root %q is not a real directory", abs)
			}
		}
		roots = append(roots, abs)
	}
	return roots, nil
}

func withinAnyAllowedRoot(abs string, roots []string) bool {
	for _, root := range roots {
		if abs == root {
			return true
		}
		rel, err := filepath.Rel(root, abs)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
			return true
		}
	}
	return false
}

func rejectSymlinkPath(abs string) error {
	clean := filepath.Clean(abs)
	sep := string(filepath.Separator)
	parts := strings.Split(strings.TrimPrefix(clean, sep), sep)
	cur := sep
	if filepath.VolumeName(clean) != "" {
		cur = filepath.VolumeName(clean) + sep
	}
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing symlink component %s", cur)
		}
	}
	return nil
}
