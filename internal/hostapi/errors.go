// This file implements the v2 error model (spec-host-standard-interface §4.5):
// JSON-RPC standard codes, the host-specific 1xxx range, the WireError DTO and
// the Go sentinel errors that map to each code.
package hostapi

import (
	"encoding/json"
	"errors"
	"fmt"
)

// JSON-RPC standard error codes and the host-specific 1xxx range (§4.5).
const (
	CodeParse          = -32700
	CodeInvalidRequest = -32600
	CodeMethodNotFound = -32601
	CodeInvalidParams  = -32602
	CodeInternal       = -32603

	ErrCodeUnauthorized       = 1001
	ErrCodeNotFound           = 1002
	ErrCodeBusy               = 1003
	ErrCodeForbidden          = 1004
	ErrCodeUnavailable        = 1005
	ErrCodeConflict           = 1006
	ErrCodeClosed             = 1007
	ErrCodeDeadline           = 1008
	ErrCodeNotACommand        = 1009
	ErrCodeUnsupported        = 1010
	ErrCodeDetached           = 1011
	ErrCodeVersionUnsupported = 1012
	ErrCodeAttached           = 1013
	ErrCodeNoSuchCall         = 1014
	ErrCodeCancelled          = 1015
	ErrCodePayloadTooLarge    = 1016
	ErrCodeInternalTimeout    = 1017
	ErrCodeLeaseExpired       = 1018
	ErrCodeRunFailed          = 1019
	ErrCodePersistFailed      = 1020
)

// Error code names used in schema output and diagnostics.
func CodeName(code int) string {
	switch code {
	case CodeParse:
		return "PARSE_ERROR"
	case CodeInvalidRequest:
		return "INVALID_REQUEST"
	case CodeMethodNotFound:
		return "METHOD_NOT_FOUND"
	case CodeInvalidParams:
		return "INVALID_PARAMS"
	case CodeInternal:
		return "INTERNAL_ERROR"
	case ErrCodeUnauthorized:
		return "ERR_UNAUTHORIZED"
	case ErrCodeNotFound:
		return "ERR_NOT_FOUND"
	case ErrCodeBusy:
		return "ERR_BUSY"
	case ErrCodeForbidden:
		return "ERR_FORBIDDEN"
	case ErrCodeUnavailable:
		return "ERR_UNAVAILABLE"
	case ErrCodeConflict:
		return "ERR_CONFLICT"
	case ErrCodeClosed:
		return "ERR_CLOSED"
	case ErrCodeDeadline:
		return "ERR_DEADLINE"
	case ErrCodeNotACommand:
		return "ERR_NOT_A_COMMAND"
	case ErrCodeUnsupported:
		return "ERR_UNSUPPORTED"
	case ErrCodeDetached:
		return "ERR_DETACHED"
	case ErrCodeVersionUnsupported:
		return "ERR_VERSION_UNSUPPORTED"
	case ErrCodeAttached:
		return "ERR_ATTACHED"
	case ErrCodeNoSuchCall:
		return "ERR_NO_SUCH_CALL"
	case ErrCodeCancelled:
		return "ERR_CANCELLED"
	case ErrCodePayloadTooLarge:
		return "ERR_PAYLOAD_TOO_LARGE"
	case ErrCodeInternalTimeout:
		return "ERR_INTERNAL_TIMEOUT"
	case ErrCodeLeaseExpired:
		return "ERR_LEASE_EXPIRED"
	case ErrCodeRunFailed:
		return "ERR_RUN_FAILED"
	case ErrCodePersistFailed:
		return "ERR_PERSIST_FAILED"
	default:
		return fmt.Sprintf("CODE_%d", code)
	}
}

// WireError is the JSON-RPC error object. Message is user-facing; Data is
// optional structured detail and must never carry secrets (tokens, keys,
// provider bodies, local image paths).
type WireError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

// Error implements the error interface so *WireError can cross Go API seams.
func (e *WireError) Error() string {
	if e == nil {
		return ""
	}
	if len(e.Data) > 0 {
		return fmt.Sprintf("%s (%d): %s", e.Message, e.Code, string(e.Data))
	}
	return fmt.Sprintf("%s (%d)", e.Message, e.Code)
}

// NewError builds a *WireError with a code and user-facing message.
func NewError(code int, message string) *WireError {
	return &WireError{Code: code, Message: message}
}

// NewErrorData builds a *WireError carrying structured JSON data. The data is
// serialized with encoding/json; a serialization failure drops the payload
// rather than losing the error.
func NewErrorData(code int, message string, data any) *WireError {
	we := &WireError{Code: code, Message: message}
	if data != nil {
		if raw, err := json.Marshal(data); err == nil {
			we.Data = raw
		}
	}
	return we
}

// WithData returns a copy of e carrying the raw JSON data.
func (e *WireError) WithData(data json.RawMessage) *WireError {
	if e == nil {
		return nil
	}
	out := *e
	out.Data = cloneRaw(data)
	return &out
}

// GenericInternalMessage is the user-facing text for an unknown internal error;
// details go to diagnostics rather than the wire (§4.5).
const GenericInternalMessage = "internal error"

// The Go sentinel errors named by §4.5. Each maps to one code through
// ErrorCode; an unknown error maps to -32603 with the generic message.
var (
	ErrUnauthorized       = errors.New("unauthorized")
	ErrNotFound           = errors.New("not found")
	ErrBusy               = errors.New("busy")
	ErrForbidden          = errors.New("forbidden")
	ErrUnavailable        = errors.New("unavailable")
	ErrConflict           = errors.New("conflict")
	ErrClosed             = errors.New("closed")
	ErrCloseTimeout       = errors.New("deadline exceeded")
	ErrNotACommand        = errors.New("not a command")
	ErrUnsupported        = errors.New("unsupported")
	ErrDetached           = errors.New("detached")
	ErrVersionUnsupported = errors.New("version unsupported")
	ErrAttached           = errors.New("attached")
	ErrNoSuchCall         = errors.New("no such call")
	ErrCancelled          = errors.New("cancelled")
	ErrPayloadTooLarge    = errors.New("payload too large")
	ErrInternalTimeout    = errors.New("internal timeout")
	ErrLeaseExpired       = errors.New("lease expired")
	ErrRunFailed          = errors.New("run failed")
	ErrPersistFailed      = errors.New("persist failed")
)

// sentinelCodeTable is the complete sentinel → code mapping of §4.5. It is
// exported through Sentinels() so the protocol guard test can walk it.
var sentinelCodeTable = []struct {
	err  error
	code int
}{
	{ErrUnauthorized, ErrCodeUnauthorized},
	{ErrNotFound, ErrCodeNotFound},
	{ErrBusy, ErrCodeBusy},
	{ErrForbidden, ErrCodeForbidden},
	{ErrUnavailable, ErrCodeUnavailable},
	{ErrConflict, ErrCodeConflict},
	{ErrClosed, ErrCodeClosed},
	{ErrCloseTimeout, ErrCodeDeadline},
	{ErrNotACommand, ErrCodeNotACommand},
	{ErrUnsupported, ErrCodeUnsupported},
	{ErrDetached, ErrCodeDetached},
	{ErrVersionUnsupported, ErrCodeVersionUnsupported},
	{ErrAttached, ErrCodeAttached},
	{ErrNoSuchCall, ErrCodeNoSuchCall},
	{ErrCancelled, ErrCodeCancelled},
	{ErrPayloadTooLarge, ErrCodePayloadTooLarge},
	{ErrInternalTimeout, ErrCodeInternalTimeout},
	{ErrLeaseExpired, ErrCodeLeaseExpired},
	{ErrRunFailed, ErrCodeRunFailed},
	{ErrPersistFailed, ErrCodePersistFailed},
}

// Sentinel is one row of the sentinel → error-code table.
type Sentinel struct {
	Err  error
	Code int
}

// Sentinels returns the frozen sentinel → code mapping in §4.5 order.
func Sentinels() []Sentinel {
	out := make([]Sentinel, len(sentinelCodeTable))
	for i, row := range sentinelCodeTable {
		out[i] = Sentinel{Err: row.err, Code: row.code}
	}
	return out
}

// ErrorCode maps an error to its wire code. A *WireError keeps its own code;
// a wrapped sentinel uses errors.Is; anything else is -32603.
func ErrorCode(err error) int {
	if err == nil {
		return 0
	}
	var we *WireError
	if errors.As(err, &we) && we.Code != 0 {
		return we.Code
	}
	for _, row := range sentinelCodeTable {
		if errors.Is(err, row.err) {
			return row.code
		}
	}
	return CodeInternal
}

// ToWireError converts an error to a *WireError. A *WireError is returned as a
// copy (its message is already user-facing). A known sentinel uses its code and
// the error text; an unknown error uses the generic internal message so no
// internal detail crosses the wire (§4.5). A nil error returns nil.
func ToWireError(err error) *WireError {
	if err == nil {
		return nil
	}
	var we *WireError
	if errors.As(err, &we) && we.Code != 0 {
		cp := *we
		return &cp
	}
	code := ErrorCode(err)
	if code == CodeInternal {
		return NewError(CodeInternal, GenericInternalMessage)
	}
	return NewError(code, err.Error())
}

// Unwrap returns the sentinel matching e's code, so a *WireError can be matched
// with errors.Is(err, hostapi.ErrNotFound) after crossing the wire.
func (e *WireError) Unwrap() error {
	if e == nil {
		return nil
	}
	for _, row := range sentinelCodeTable {
		if row.code == e.Code {
			return row.err
		}
	}
	return nil
}
