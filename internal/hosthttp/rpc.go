// This file implements POST /v2/rpc (spec-host-standard-interface §4.1, §4.5,
// §4.7, §5.2, TC-HTTP-004..007, TC-HTTP-013, TC-HTTP-021, TC-HTTP-023).
//
// One endpoint receives the three client payloads of the controlled JSON-RPC
// 2.0 profile: a single request (hello or a manager method), a batch of
// requests, or a pure response to a server reverse request. HTTP-level errors
// use the status codes of §4.5; every JSON-RPC application error is HTTP 200
// with an error object; a pure response is always 204.
package hosthttp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostmanager"
)

// nullID is the JSON-RPC id of an error that has no recoverable request id.
var nullID = json.RawMessage("null")

// rpcOutcome is the result of dispatching one client message item.
type rpcOutcome struct {
	// resp is the response to write; nil means "no response item" (a
	// notification, or a batch item that was a notification).
	resp *hostapi.Response
	// unauthorized asks for HTTP 401: a hello whose params.token does not match
	// the Bearer credential presented with the request (§5.2).
	unauthorized bool
}

// handleRPC serves POST /v2/rpc.
func (s *Server) handleRPC(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", s.allowForPath(r.URL.Path))
		writePlain(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	p, bearer, ok := s.authenticate(r)
	if !ok {
		writePlain(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if !isJSONContentType(r) {
		writePlain(w, http.StatusUnsupportedMediaType, "unsupported media type")
		return
	}

	// Rate and concurrency limits are per principal (one token identity) and
	// run before the body is read, so a refused request has no side effect.
	identity := p.IdentityKey()
	if !s.rate.allow(identity) {
		writeBusyJSON(w, rateLimitExceededText)
		return
	}
	if !s.inRPC.acquire(identity) {
		writeBusyJSON(w, tooManyRequestsText)
		return
	}
	defer s.inRPC.release(identity)

	limit := int64(s.mgr.Limits().MaxFrameBytes)
	if limit <= 0 {
		limit = hostapi.DefaultMaxFrameBytes
	}
	if r.ContentLength > limit {
		writePlain(w, http.StatusRequestEntityTooLarge, "payload too large")
		return
	}
	body := http.MaxBytesReader(w, r.Body, limit)
	data, readErr := io.ReadAll(body)
	if readErr != nil {
		var maxErr *http.MaxBytesError
		if errors.As(readErr, &maxErr) {
			writePlain(w, http.StatusRequestEntityTooLarge, "payload too large")
			return
		}
		writePlain(w, http.StatusBadRequest, "bad request")
		return
	}

	// Anything that is not a JSON value at all cannot be a JSON-RPC message:
	// 400 with a -32700 parse error (§4.5). A value that is valid JSON but not
	// a request object or batch is handled below and answered 400 with -32600
	// (no recoverable id).
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || !json.Valid(trimmed) {
		writeJSONBytes(w, http.StatusBadRequest,
			marshalResponse(hostapi.ErrorResponse(nullID, hostapi.NewError(hostapi.CodeParse, "parse error"))))
		return
	}

	msg, werr := hostapi.ParseClientMessage(trimmed)
	if werr != nil {
		// A parse-level error keeps HTTP 200 when the request object still
		// carries a usable id (the client can correlate the error); without one
		// the answer is 400, with the same JSON-RPC error object as the body so
		// the code (-32600 for a bad batch, -32700 for a malformed message) is
		// still visible (§4.5).
		if id := recoverRequestID(trimmed); id != nil {
			writeJSONBytes(w, http.StatusOK, marshalResponse(hostapi.ErrorResponse(id, werr)))
			return
		}
		writeJSONBytes(w, http.StatusBadRequest, marshalResponse(hostapi.ErrorResponse(nullID, werr)))
		return
	}

	switch msg.Kind {
	case hostapi.KindResponse:
		// A pure reverse-request response is accepted, duplicated, late or
		// unknown with the same 204: pending state is never leaked (§4.1, §4.7).
		s.resolveReverseResponse(r, p, msg.Response)
		w.WriteHeader(http.StatusNoContent)
		return

	case hostapi.KindRequest:
		out := s.dispatchItem(r, p, bearer, msg.Requests[0])
		if out.unauthorized {
			writePlain(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		if out.resp == nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		writeJSONBytes(w, http.StatusOK, marshalResponse(*out.resp))
		return

	case hostapi.KindBatch:
		// Items run strictly sequentially in input order; notifications produce
		// no response item. A panic in one item is answered -32603 for that item
		// only and never loses the rest of the batch.
		responses := make([]json.RawMessage, 0, len(msg.Requests))
		for _, req := range msg.Requests {
			if req.IsNotification() {
				continue
			}
			out := s.dispatchItem(r, p, bearer, req)
			if out.resp == nil {
				continue
			}
			raw, err := json.Marshal(out.resp)
			if err != nil {
				s.cfg.Diagf("hosthttp: marshal batch item response: %v", err)
				continue
			}
			responses = append(responses, raw)
		}
		if len(responses) == 0 {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		raw, err := json.Marshal(responses)
		if err != nil {
			s.cfg.Diagf("hosthttp: marshal batch response: %v", err)
			writePlain(w, http.StatusInternalServerError, "internal error")
			return
		}
		writeJSONBytes(w, http.StatusOK, raw)
		return
	}
	writePlain(w, http.StatusBadRequest, "bad request")
}

// resolveReverseResponse settles one pending reverse request from a pure
// response POST. The lease named by X-Pigo-Lease must be live AND belong to the
// authenticated principal; anything else is ignored (the caller still answers
// 204). A ticket can never reach here: it fails Bearer authentication with 401.
func (s *Server) resolveReverseResponse(r *http.Request, p *hostmanager.Principal, resp *hostapi.Response) {
	leaseID := r.Header.Get("X-Pigo-Lease")
	if leaseID == "" || resp == nil || p == nil {
		return
	}
	identity, role, ok := s.mgr.LeaseIdentity(leaseID)
	if !ok || identity != p.IdentityKey() || role != p.Role {
		return
	}
	// The manager ignores an unknown, duplicate, late or cross-lease answer and
	// reports false; either way the HTTP answer is 204.
	_ = s.mgr.ResolveResponse(leaseID, resp)
}

// dispatchItem dispatches one client request (never a notification: the caller
// filters those). A panic inside the manager is recovered here, logged, and
// turned into -32603 for this item alone (§4.5).
func (s *Server) dispatchItem(r *http.Request, p *hostmanager.Principal, bearer string, req hostapi.Request) (out rpcOutcome) {
	defer func() {
		if rec := recover(); rec != nil {
			s.cfg.Diagf("hosthttp: panic in %s: %v", req.Method, rec)
			resp := hostapi.ErrorResponse(req.ID, hostapi.NewError(hostapi.CodeInternal, hostapi.GenericInternalMessage))
			out = rpcOutcome{resp: &resp}
		}
	}()
	if req.IsNotification() {
		// Client notifications are not accepted: ignored, never dispatched, no
		// response item (§4.1).
		return rpcOutcome{}
	}
	if req.Method == hostapi.MethodHello {
		return s.dispatchHello(r, p, bearer, req)
	}
	leaseID := r.Header.Get("X-Pigo-Lease")
	if leaseID == "" {
		leaseID = leaseIDFromParams(req.Params)
	}
	// The manager call runs on a background context: a client disconnect must
	// not cancel host work (the session's own close/cancel paths do that), the
	// same rule the socket transport follows (§4.6).
	res, err := s.mgr.CallFor(context.Background(), p, leaseID, req.Method, req.Params)
	if err != nil {
		resp := hostapi.ErrorResponse(req.ID, hostapi.ToWireError(err))
		return rpcOutcome{resp: &resp}
	}
	raw, merr := json.Marshal(res)
	if merr != nil {
		s.cfg.Diagf("hosthttp: marshal %s result: %v", req.Method, merr)
		resp := hostapi.ErrorResponse(req.ID, hostapi.NewError(hostapi.CodeInternal, hostapi.GenericInternalMessage))
		return rpcOutcome{resp: &resp}
	}
	resp := hostapi.SuccessResponse(req.ID, raw)
	return rpcOutcome{resp: &resp}
}

// dispatchHello handles hello on HTTP (§4.2, §5.2). On HTTP the request is
// already authenticated by its Bearer token; hello only creates or renews the
// lease. A params.token that is present must equal the presented Bearer
// credential (otherwise 401), the X-Pigo-Lease header wins over params.leaseId,
// and a malformed params object is -32602.
func (s *Server) dispatchHello(r *http.Request, p *hostmanager.Principal, bearer string, req hostapi.Request) rpcOutcome {
	var params hostapi.WireHelloParams
	trimmed := bytes.TrimSpace(req.Params)
	if len(trimmed) > 0 && !bytes.Equal(trimmed, nullID) {
		if err := json.Unmarshal(trimmed, &params); err != nil {
			resp := hostapi.ErrorResponse(req.ID, hostapi.NewError(hostapi.CodeInvalidParams, "invalid params"))
			return rpcOutcome{resp: &resp}
		}
	}
	if params.Token != "" && !tokenHashEqual(params.Token, bearer) {
		return rpcOutcome{unauthorized: true}
	}
	if header := r.Header.Get("X-Pigo-Lease"); header != "" {
		params.LeaseID = header
	}
	res, err := s.mgr.Hello(p, params)
	if err != nil {
		resp := hostapi.ErrorResponse(req.ID, hostapi.ToWireError(err))
		return rpcOutcome{resp: &resp}
	}
	raw, merr := json.Marshal(res)
	if merr != nil {
		s.cfg.Diagf("hosthttp: marshal hello result: %v", merr)
		resp := hostapi.ErrorResponse(req.ID, hostapi.NewError(hostapi.CodeInternal, hostapi.GenericInternalMessage))
		return rpcOutcome{resp: &resp}
	}
	resp := hostapi.SuccessResponse(req.ID, raw)
	return rpcOutcome{resp: &resp}
}

// leaseIDFromParams reads the optional string params.leaseId a client may send
// instead of the X-Pigo-Lease header (§4.2). A missing, non-object or
// non-string value simply yields "" (the manager then answers 1018).
func leaseIDFromParams(params json.RawMessage) string {
	trimmed := bytes.TrimSpace(params)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return ""
	}
	var probe struct {
		LeaseID *string `json:"leaseId"`
	}
	if err := json.Unmarshal(trimmed, &probe); err != nil || probe.LeaseID == nil {
		return ""
	}
	return *probe.LeaseID
}

// recoverRequestID extracts a usable JSON-RPC id from a request object whose
// shape failed to parse, so the parse-level error can still be correlated. It
// returns nil when the payload is not an object, has no id, or the id is not a
// string or number.
func recoverRequestID(data []byte) json.RawMessage {
	if len(data) == 0 || data[0] != '{' {
		return nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(data, &obj); err != nil {
		return nil
	}
	raw, ok := obj["id"]
	if !ok {
		return nil
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	switch trimmed[0] {
	case '"':
		return trimmed
	case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		var n json.Number
		if json.Unmarshal(trimmed, &n) == nil {
			return trimmed
		}
	}
	return nil
}

// marshalResponse serializes one JSON-RPC response. The value is already a
// *hostapi.Response; a marshal failure cannot happen for the concrete types in
// play, but a nil result degrades to a -32603 error instead of panicking.
func marshalResponse(resp hostapi.Response) []byte {
	raw, err := json.Marshal(resp)
	if err == nil {
		return raw
	}
	fallback, ferr := json.Marshal(hostapi.ErrorResponse(nullID,
		hostapi.NewError(hostapi.CodeInternal, hostapi.GenericInternalMessage)))
	if ferr != nil {
		return []byte(`{"jsonrpc":"2.0","id":null,"error":{"code":-32603,"message":"internal error"}}`)
	}
	return fallback
}
