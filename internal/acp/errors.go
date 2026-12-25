// This file implements the ACP error mapping (spec-acp-osc §3.1, D16): one place
// that constructs the JSON-RPC errors the server answers with, that renders
// -32002 with its required data: {"sessionId": "<id>"} payload, and that maps
// agenthost sentinels onto protocol codes.
//
// The codes themselves live in protocol.go and are frozen by the contract test.
// Everything here is only the bridge from an internal failure to one of them:
//
//	-32700 ParseError       non-JSON lines and overlong lines (jsonrpc.Conn)
//	-32600 InvalidRequest   malformed request objects, pre-initialize requests,
//	                        a repeated initialize (jsonrpc.Conn + server.go)
//	-32601 MethodNotFound   methods pigo does not implement
//	-32602 InvalidParams    bad arguments: ids, cwd, modes, config values, prompt
//	                        blocks, MCP definitions, sub-agent session ids
//	-32603 InternalError    run, storage and shutdown failures
//	-32800 RequestCancelled a session/new|load|resume aborted by $/cancel_request
//	-32002 ResourceNotFound an unknown or inactive session (+ data.sessionId)
//	-32900 SessionBusy      busy lifecycle state or host ErrBusy (pigo's own code)
package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/jsonrpc"
)

// maxErrorMessageRunes caps a message copied out of an internal error so a
// provider or storage failure cannot dump a wall of text (or an echoed
// credential) into the JSON-RPC stream. Newlines and tabs are folded to spaces
// so a message is always one line.
const maxErrorMessageRunes = 400

// rpcError builds one protocol error with a code and a message.
func rpcError(code int, message string) *jsonrpc.Error {
	return &jsonrpc.Error{Code: code, Message: message}
}

// rpcErrorf builds one protocol error with a formatted message.
func rpcErrorf(code int, format string, args ...any) *jsonrpc.Error {
	return &jsonrpc.Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

// errInvalidParams reports a malformed argument (spec §3.1: missing or
// ill-typed fields, a bad id, an unknown mode or config value, a bad prompt
// block, a bad MCP server, a sub-agent session).
func errInvalidParams(format string, args ...any) *jsonrpc.Error {
	return rpcErrorf(CodeInvalidParams, format, args...)
}

// errInternal reports a run, storage or shutdown failure. The message is
// sanitized: single line, bounded length.
func errInternal(message string) *jsonrpc.Error {
	return rpcError(CodeInternalError, sanitizeErrorMessage(message))
}

// errResourceNotFound reports an unknown or inactive session. It always carries
// data: {"sessionId": "<id>"} — the one structured error payload ACP asks for
// (spec §3.1, §9).
func errResourceNotFound(sessionID string) *jsonrpc.Error {
	data, err := json.Marshal(struct {
		SessionID string `json:"sessionId"`
	}{SessionID: sessionID})
	if err != nil {
		// A session id is a JSON-safe string by the time it reaches here
		// (ValidateID); this branch only guards against a future change.
		data = json.RawMessage(`{}`)
	}
	return &jsonrpc.Error{
		Code:    CodeResourceNotFound,
		Message: fmt.Sprintf("session not found: %s", sessionID),
		Data:    data,
	}
}

// errSessionBusy reports a busy session (lifecycle state or host ErrBusy).
func errSessionBusy(format string, args ...any) *jsonrpc.Error {
	return rpcErrorf(CodeSessionBusy, format, args...)
}

// errRequestCancelled is the -32800 answer to a session/new|load|resume whose
// request context was cancelled through $/cancel_request or a close (a
// cancelled session/prompt answers stopReason "cancelled" instead).
func errRequestCancelled() *jsonrpc.Error {
	return rpcError(CodeRequestCancelled, "request cancelled")
}

// errMethodNotFound answers any method the server does not implement
// (session/options, session/fork, session/set_model, fs/*, terminal/*).
func errMethodNotFound(method string) *jsonrpc.Error {
	return rpcErrorf(CodeMethodNotFound, "method not found: %s", method)
}

// errSubAgentSession answers any non-cancel request that names a sub-agent
// session (spec §3.1: pigo does not publish subagent_update, so the client is
// told the id is not addressable).
func errSubAgentSession(sessionID string) *jsonrpc.Error {
	return errInvalidParams("session %s is a sub-agent session and cannot be addressed directly", sessionID)
}

// mapSubmitError maps a host.Submit refusal onto a protocol code (spec §3.5
// step 4): a closed host is resource-not-found, a busy one is session-busy, and
// everything else is an internal error.
func mapSubmitError(err error, sessionID string) *jsonrpc.Error {
	switch {
	case err == nil:
		return errInternal("host refused the prompt")
	case errors.Is(err, agenthost.ErrClosed):
		return errResourceNotFound(sessionID)
	case errors.Is(err, agenthost.ErrBusy):
		return errSessionBusy("session is busy")
	default:
		return errInternal(err.Error())
	}
}

// isContextError reports whether err is a context cancellation or deadline.
func isContextError(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// sanitizeErrorMessage folds an error message onto one bounded line. It never
// echoes a credential: the ACP layer never has one to begin with, and provider
// error text is passed through the host unchanged, so there is nothing extra to
// splice in. Truncation is UTF-8 safe.
func sanitizeErrorMessage(msg string) string {
	msg = strings.TrimSpace(msg)
	if msg == "" {
		return "internal error"
	}
	var b strings.Builder
	b.Grow(len(msg))
	space := false
	for _, r := range msg {
		switch r {
		case '\n', '\r', '\t', '\v', '\f':
			if !space {
				b.WriteByte(' ')
				space = true
			}
		default:
			b.WriteRune(r)
			space = false
		}
	}
	out := strings.TrimSpace(b.String())
	runes := []rune(out)
	if len(runes) > maxErrorMessageRunes {
		out = string(runes[:maxErrorMessageRunes]) + "…"
	}
	if out == "" {
		return "internal error"
	}
	return out
}

// decodeParams unmarshals request params into dst, mapping a malformed body to
// InvalidParams. An absent or null params member leaves dst untouched (the
// caller's own validation then reports the missing field), matching the loose
// superset the protocol contract freezes for optional members.
func decodeParams(raw json.RawMessage, dst any) error {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return errInvalidParams("invalid params: %s", sanitizeErrorMessage(err.Error()))
	}
	return nil
}
