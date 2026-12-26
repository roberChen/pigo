// This file implements the controlled JSON-RPC 2.0 message layer
// (spec-host-standard-interface §4.1): protocol version and method names, the
// request/response/notification envelopes, batch parsing rules (requests only,
// max 64, hello standalone) and the server-initiated reverse-request id
// convention.
package hostapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
)

const (
	// Version is the protocol version carried by hello.
	Version = 2
	// MinVersion is the lowest protocol version this host speaks. v1 and v2 do
	// not coexist; a v1 hello gets ERR_VERSION_UNSUPPORTED.
	MinVersion = 2
	// JSONRPCVersion is the only accepted jsonrpc member value.
	JSONRPCVersion = "2.0"
	// MaxBatch is the maximum number of items in one request batch.
	MaxBatch = 64
)

// JSON-RPC 2.0 notification method used for every server→client event. The
// payload's `type` field discriminates the event kind (§4.4).
const (
	MethodEvent = "event"
)

// Client → server and server → client method names (§4.3). Matching is
// case-sensitive; an unknown method answers -32601 and never closes the
// connection.
const (
	MethodHello = "hello"

	MethodHostStatus           = "host.status"
	MethodHostShutdown         = "host.shutdown"
	MethodHostIssueEventTicket = "host.issueEventTicket"
	MethodHostIssueToken       = "host.issueToken"

	MethodClientDetach  = "client.detach"
	MethodSessionDetach = "session.detach"

	MethodSessionCreate        = "session.create"
	MethodSessionList          = "session.list"
	MethodSessionResume        = "session.resume"
	MethodSessionClose         = "session.close"
	MethodSessionState         = "session.state"
	MethodSessionCommands      = "session.commands"
	MethodSessionHistory       = "session.history"
	MethodSessionView          = "session.view"
	MethodSessionReport        = "session.report"
	MethodSessionPrompt        = "session.prompt"
	MethodSessionCancel        = "session.cancel"
	MethodSessionCompact       = "session.compact"
	MethodSessionRebuild       = "session.rebuild"
	MethodSessionReload        = "session.reload"
	MethodSessionSetModel      = "session.setModel"
	MethodSessionSetThinking   = "session.setThinking"
	MethodSessionSetMCP        = "session.setMCP"
	MethodSessionFetchModels   = "session.fetchModels"
	MethodSessionListModels    = "session.listModels"
	MethodSessionListSkills    = "session.listSkills"
	MethodSessionSkillDetail   = "session.skillDetail"
	MethodSessionComposePrompt = "session.composePrompt"
	MethodSessionInvoke        = "session.invoke"
	// MethodSessionSubagentTranscript is the optional-host, history-gated full
	// transcript pull. It intentionally has no HostMethodWireMap entry because
	// the frozen agenthost.Host interface does not contain this optional seam.
	MethodSessionSubagentTranscript = "session.subagentTranscript"

	MethodToolAttach = "tool.attach"
	MethodToolInput  = "tool.input"
	MethodToolDetach = "tool.detach"

	// Reverse requests (server → client, id prefixed "srv-").
	MethodAskRequest        = "ask.request"
	MethodPermissionRequest = "permission.request"
)

// Wire event type discriminants carried by WireEvent.Type (§4.4).
const (
	EventTypeRunStarted         = "run.started"
	EventTypeTextDelta          = "text.delta"
	EventTypeThinkingDelta      = "thinking.delta"
	EventTypeTurnEnd            = "turn.end"
	EventTypeToolStart          = "tool.start"
	EventTypeToolEnd            = "tool.end"
	EventTypeSubAgentProgress   = "subagent.progress"
	EventTypeSubAgentEnd        = "subagent.end"
	EventTypeCompactionStart    = "compaction.start"
	EventTypeCompactionProgress = "compaction.progress"
	EventTypeCompaction         = "compaction"
	EventTypeTelemetry          = "telemetry"
	EventTypeDone               = "done"
	EventTypeNotice             = "notice"
	EventTypeQueueUpdate        = "queue.update"
	EventTypeReloadNotice       = "reload.notice"
	EventTypeSessionClosed      = "session.closed"
	// Control notifications (no seq, not replayed).
	EventTypeStateChanged   = "state.changed"
	EventTypeResyncRequired = "resync.required"
	EventTypeStreamReady    = "stream.ready"
	EventTypeToolView       = "tool.view"
	EventTypeToolClosed     = "tool.closed"
	EventTypeServerShutdown = "server.shutdown"
)

// ServerRequestIDPrefix isolates server-generated reverse-request ids from
// client-generated request ids (§4.1/§4.7).
const ServerRequestIDPrefix = "srv-"

// ServerRequestID builds the JSON-RPC id for a reverse request from its
// server-generated requestId.
func ServerRequestID(requestID string) string {
	return ServerRequestIDPrefix + requestID
}

// ParseServerRequestID recovers the pending-table key from a response id.
// The second result is false when id is not a server-request id.
func ParseServerRequestID(id string) (string, bool) {
	if len(id) <= len(ServerRequestIDPrefix) {
		return "", false
	}
	if id[:len(ServerRequestIDPrefix)] != ServerRequestIDPrefix {
		return "", false
	}
	rest := id[len(ServerRequestIDPrefix):]
	if rest == "" {
		return "", false
	}
	return rest, true
}

// Request is a JSON-RPC 2.0 request or notification. ID must be preserved
// verbatim (string or number) and echoed in the response. A nil/absent (or
// null) ID marks a notification.
type Request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// IsNotification reports whether the request carries no usable id. Clients
// must send ids on RPCs; a client notification is ignored without a response.
func (r Request) IsNotification() bool {
	trimmed := bytes.TrimSpace(r.ID)
	return len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null"))
}

// MarshalJSON always emits jsonrpc "2.0" so a hand-built Request cannot drift
// from the protocol.
func (r Request) MarshalJSON() ([]byte, error) {
	type wire struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id,omitempty"`
		Method  string          `json:"method"`
		Params  json.RawMessage `json:"params,omitempty"`
	}
	return json.Marshal(wire{JSONRPC: JSONRPCVersion, ID: r.ID, Method: r.Method, Params: r.Params})
}

// Response is a JSON-RPC 2.0 response: exactly one of Result or Error is set.
// It answers either a client request or a server reverse request.
type Response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *WireError      `json:"error,omitempty"`
}

// MarshalJSON always emits jsonrpc "2.0".
func (r Response) MarshalJSON() ([]byte, error) {
	type wire struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id,omitempty"`
		Result  json.RawMessage `json:"result,omitempty"`
		Error   *WireError      `json:"error,omitempty"`
	}
	return json.Marshal(wire{JSONRPC: JSONRPCVersion, ID: r.ID, Result: r.Result, Error: r.Error})
}

// IsError reports whether the response carries an error object.
func (r Response) IsError() bool { return r.Error != nil }

// Notification is a server → client JSON-RPC notification (no id). Events are
// delivered as notifications with Method == MethodEvent.
type Notification struct {
	JSONRPC string          `json:"jsonrpc"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// MarshalJSON always emits jsonrpc "2.0".
func (n Notification) MarshalJSON() ([]byte, error) {
	type wire struct {
		JSONRPC string          `json:"jsonrpc"`
		Method  string          `json:"method"`
		Params  json.RawMessage `json:"params,omitempty"`
	}
	return json.Marshal(wire{JSONRPC: JSONRPCVersion, Method: n.Method, Params: n.Params})
}

// NewRequest builds a client request with a string id (recommended by the
// spec) and raw JSON params.
func NewRequest(id, method string, params json.RawMessage) Request {
	rawID, _ := json.Marshal(id)
	return Request{JSONRPC: JSONRPCVersion, ID: rawID, Method: method, Params: params}
}

// NewNotification builds a server notification with raw JSON params.
func NewNotification(method string, params json.RawMessage) Notification {
	return Notification{JSONRPC: JSONRPCVersion, Method: method, Params: params}
}

// SuccessResponse builds a result response echoing id.
func SuccessResponse(id json.RawMessage, result json.RawMessage) Response {
	return Response{JSONRPC: JSONRPCVersion, ID: cloneRaw(id), Result: cloneRaw(result)}
}

// ErrorResponse builds an error response echoing id.
func ErrorResponse(id json.RawMessage, werr *WireError) Response {
	return Response{JSONRPC: JSONRPCVersion, ID: cloneRaw(id), Error: werr}
}

// MessageKind classifies one decoded client payload.
type MessageKind int

const (
	// KindRequest is one request or notification object.
	KindRequest MessageKind = iota
	// KindBatch is a non-empty array of request objects.
	KindBatch
	// KindResponse is a response to a server-initiated reverse request.
	KindResponse
)

// ClientMessage is the decoded result of ParseClientMessage.
type ClientMessage struct {
	Kind MessageKind
	// Requests holds the single request for KindRequest (len 1) or the batch
	// items for KindBatch. Notifications are included; the server emits no
	// response for them.
	Requests []Request
	// Response is set only for KindResponse.
	Response *Response
}

// IsBatch reports whether the payload was a batch array.
func (m ClientMessage) IsBatch() bool { return m.Kind == KindBatch }

// IsResponse reports whether the payload was a reverse-request response.
func (m ClientMessage) IsResponse() bool { return m.Kind == KindResponse }

// ParseClientMessage decodes one client payload under the controlled
// JSON-RPC 2.0 profile (§4.1):
//
//   - malformed JSON                     → -32700
//   - non-object/array, bad jsonrpc      → -32600
//   - empty batch, > 64 items            → -32600
//   - a response mixed into a batch      → -32600
//   - hello inside a batch               → -32600 (must be standalone)
//   - a response with no id or with both
//     result and error                   → -32600
//
// The returned *WireError is nil on success.
func ParseClientMessage(data []byte) (ClientMessage, *WireError) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return ClientMessage{}, NewError(CodeParse, "parse error: empty message")
	}
	switch trimmed[0] {
	case '{':
		kind, reqs, resp, werr := parseClientObject(trimmed)
		if werr != nil {
			return ClientMessage{}, werr
		}
		if kind == KindResponse {
			return ClientMessage{Kind: KindResponse, Response: resp}, nil
		}
		return ClientMessage{Kind: KindRequest, Requests: []Request{reqs[0]}}, nil
	case '[':
		var items []json.RawMessage
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return ClientMessage{}, NewError(CodeParse, "parse error: "+err.Error())
		}
		if len(items) == 0 {
			return ClientMessage{}, NewError(CodeInvalidRequest, "empty batch")
		}
		if len(items) > MaxBatch {
			return ClientMessage{}, NewError(CodeInvalidRequest, fmt.Sprintf("batch exceeds %d items", MaxBatch))
		}
		reqs := make([]Request, 0, len(items))
		for i, raw := range items {
			raw = bytes.TrimSpace(raw)
			if len(raw) == 0 || raw[0] != '{' {
				return ClientMessage{}, NewError(CodeInvalidRequest, fmt.Sprintf("batch item %d is not a request object", i))
			}
			kind, one, _, werr := parseClientObject(raw)
			if werr != nil {
				return ClientMessage{}, werr
			}
			if kind != KindRequest {
				return ClientMessage{}, NewError(CodeInvalidRequest, fmt.Sprintf("batch item %d is a response, not a request", i))
			}
			if one[0].Method == MethodHello {
				return ClientMessage{}, NewError(CodeInvalidRequest, "hello must be sent standalone, not inside a batch")
			}
			reqs = append(reqs, one[0])
		}
		return ClientMessage{Kind: KindBatch, Requests: reqs}, nil
	default:
		return ClientMessage{}, NewError(CodeInvalidRequest, "message must be a JSON object or batch array")
	}
}

// parseClientObject decodes one JSON object as a request, notification or
// reverse-request response.
func parseClientObject(raw []byte) (MessageKind, []Request, *Response, *WireError) {
	var probe struct {
		JSONRPC *string         `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Method  *string         `json:"method"`
		Params  json.RawMessage `json:"params"`
		Result  json.RawMessage `json:"result"`
		Error   json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil {
		if isSyntaxError(err) {
			return 0, nil, nil, NewError(CodeParse, "parse error: "+err.Error())
		}
		return 0, nil, nil, NewError(CodeInvalidRequest, "invalid request object: "+err.Error())
	}
	if probe.JSONRPC == nil || *probe.JSONRPC != JSONRPCVersion {
		return 0, nil, nil, NewError(CodeInvalidRequest, "jsonrpc must be \"2.0\"")
	}
	hasID := len(bytes.TrimSpace(probe.ID)) > 0 && !bytes.Equal(bytes.TrimSpace(probe.ID), []byte("null"))
	switch {
	case probe.Method != nil:
		if *probe.Method == "" {
			return 0, nil, nil, NewError(CodeInvalidRequest, "method must not be empty")
		}
		if len(probe.Result) > 0 || len(probe.Error) > 0 {
			return 0, nil, nil, NewError(CodeInvalidRequest, "request must not carry result or error")
		}
		// A request id, when present, must be a JSON string or number.
		if hasID && !validID(probe.ID) {
			return 0, nil, nil, NewError(CodeInvalidRequest, "id must be a string or number")
		}
		return KindRequest, []Request{{
			JSONRPC: JSONRPCVersion,
			ID:      cloneRaw(probe.ID),
			Method:  *probe.Method,
			Params:  cloneRaw(probe.Params),
		}}, nil, nil
	case len(probe.Result) > 0 || len(probe.Error) > 0:
		if !hasID {
			return 0, nil, nil, NewError(CodeInvalidRequest, "response must carry an id")
		}
		if !validID(probe.ID) {
			return 0, nil, nil, NewError(CodeInvalidRequest, "id must be a string or number")
		}
		if len(probe.Result) > 0 && len(probe.Error) > 0 {
			return 0, nil, nil, NewError(CodeInvalidRequest, "response must not carry both result and error")
		}
		resp := &Response{JSONRPC: JSONRPCVersion, ID: cloneRaw(probe.ID)}
		if len(probe.Result) > 0 {
			resp.Result = cloneRaw(probe.Result)
			return KindResponse, nil, resp, nil
		}
		var werr WireError
		if err := json.Unmarshal(probe.Error, &werr); err != nil || werr.Code == 0 && werr.Message == "" {
			return 0, nil, nil, NewError(CodeInvalidRequest, "invalid error object")
		}
		resp.Error = &werr
		return KindResponse, nil, resp, nil
	default:
		return 0, nil, nil, NewError(CodeInvalidRequest, "object is neither a request nor a response")
	}
}

// validID reports whether raw is a JSON string or number, the two id forms
// JSON-RPC permits.
func validID(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return false
	}
	switch trimmed[0] {
	case '"':
		return true
	case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		var n json.Number
		return json.Unmarshal(trimmed, &n) == nil
	default:
		return false
	}
}

// isSyntaxError reports whether json.Unmarshal failed because the bytes are
// not valid JSON (as opposed to a type mismatch on a valid document).
func isSyntaxError(err error) bool {
	var syn *json.SyntaxError
	if errors.As(err, &syn) {
		return true
	}
	var typ *json.UnmarshalTypeError
	return !errors.As(err, &typ)
}

// cloneRaw returns an independent copy of a raw JSON payload so a decoded
// message never aliases the read buffer.
func cloneRaw(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	out := make(json.RawMessage, len(raw))
	copy(out, raw)
	return out
}
