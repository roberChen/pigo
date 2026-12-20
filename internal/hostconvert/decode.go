// This file implements the wire→agenthost decode helpers that must not name
// agentcore types (spec-host-standard-interface §3.2: hostconvert is limited to
// agenthost, hostapi, hostwire and the standard library).
//
// Two techniques keep the direct import set to those four packages:
//
//   - a generic destination pointer lets the compiler infer the concrete type
//     of the field being filled, so no type name appears in this file;
//   - the JSON round trip between the wire DTO and an agentcore projection
//     struct works because the wire field names match that struct's field names
//     case-insensitively (encoding/json's default matching rule).
package hostconvert

import (
	"encoding/json"

	"github.com/roberChen/pigo/internal/hostapi"
)

// decodeSubAgentBlocks fills dst (a slice of the agenthost sub-agent block
// projection type) from the wire block previews, preserving order. An empty
// input leaves dst nil, matching the projection's own zero value.
func decodeSubAgentBlocks[S ~[]E, E any](dst *S, in []hostapi.WireSubAgentBlock) {
	if len(in) == 0 {
		var zero S
		*dst = zero
		return
	}
	out := make(S, 0, len(in))
	for _, b := range in {
		raw, err := json.Marshal(b)
		if err != nil {
			continue
		}
		var e E
		if err := json.Unmarshal(raw, &e); err != nil {
			continue
		}
		out = append(out, e)
	}
	*dst = out
}

// decodeJSONInto fills dst from a wire DTO by JSON round trip. It is used for
// the two agentcore event payloads the wire carries as independent value DTOs
// (compaction, telemetry): the field names match case-insensitively.
func decodeJSONInto[T any](dst *T, src any) {
	raw, err := json.Marshal(src)
	if err != nil {
		return
	}
	_ = json.Unmarshal(raw, dst)
}

// setFromAny assigns v to *dst when v's dynamic type is dst's element type. The
// type argument is inferred from dst, so the concrete type never has to be
// named here.
func setFromAny[T any](dst *T, v any) bool {
	if typed, ok := v.(T); ok {
		*dst = typed
		return true
	}
	return false
}

// setSliceFromAny fills dst with the elements of v that match its element type,
// preserving order. It is how turn.end's assistant message and tool results are
// recovered from hostwire.ToAgentMessages without naming agentcore types.
func setSliceFromAny[S ~[]E, E any](dst *S, v []any) bool {
	out := make(S, 0, len(v))
	for _, item := range v {
		typed, ok := item.(E)
		if !ok {
			return false
		}
		out = append(out, typed)
	}
	*dst = out
	return true
}
