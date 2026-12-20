// This file implements the Details serialization and degradation rules
// (spec-host-standard-interface §4.9.4). Details is agentcore's opaque
// `any` payload on a tool result; on the wire it must become json.RawMessage,
// and when it cannot be serialized or exceeds the byte budget the original is
// withheld, detailsOmitted is set and a short generic note is sent instead.
package hostwire

import (
	"encoding/json"
	"fmt"

	"github.com/roberChen/pigo/internal/hostapi"
)

// DetailsOmittedPrefix leads the short note sent in place of an omitted Details
// payload. The note never names a Go type or includes the raw value.
const DetailsOmittedPrefix = "details omitted: "

// detailsBudget normalizes a caller-supplied Details budget; <=0 means the
// protocol default.
func detailsBudget(max int) int {
	if max <= 0 {
		return DefaultMaxDetailsBytes
	}
	return max
}

// ToWireDetails serializes a Details value under the default budget.
func ToWireDetails(details any, max int) (raw json.RawMessage, omitted bool) {
	if details == nil {
		return nil, false
	}
	limit := detailsBudget(max)
	encoded, reason := marshalDetails(details)
	if reason != "" {
		return omittedNote(reason), true
	}
	if limit > 0 && len(encoded) > limit {
		return omittedNote(fmt.Sprintf("exceeds %d bytes", limit)), true
	}
	return encoded, false
}

// marshalDetails JSON-encodes details without panicking. A non-empty reason
// means serialization failed (unsupported type, a cycle, or a panic); the
// reason is a generic phrase that never leaks type names or values.
func marshalDetails(details any) (encoded json.RawMessage, reason string) {
	defer func() {
		if recover() != nil {
			encoded = nil
			reason = "value could not be encoded"
		}
	}()
	raw, err := json.Marshal(details)
	if err != nil {
		return nil, "value could not be encoded"
	}
	return json.RawMessage(raw), ""
}

// omittedNote builds the short JSON string sent when Details is withheld. It
// is valid JSON so the field stays a json.RawMessage and clients that render
// details textually show why the payload is absent.
func omittedNote(reason string) json.RawMessage {
	note, err := json.Marshal(DetailsOmittedPrefix + reason)
	if err != nil {
		return nil
	}
	return json.RawMessage(note)
}

// DetailsOmittedCodecUpTo is a small helper used by tests and callers that
// want the effective budget for a limits object.
func DetailsOmittedCodecUpTo(limits hostapi.Limits) int {
	if limits.MaxDetailsBytes <= 0 {
		return DefaultMaxDetailsBytes
	}
	return limits.MaxDetailsBytes
}
