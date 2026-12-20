// Package hostconvert converts between the in-process session kernel
// (internal/agenthost) and the frozen v2 wire contract (internal/hostapi)
// (spec-host-standard-interface §3.2, §4.9.3).
//
// Two directions live here:
//
//   - Encoding (ToWire*): what hostmanager uses to project a host's snapshot,
//     state, events and results onto the wire.
//   - Decoding (FromWire*): what a remote client adapter (P7 hostremote) uses
//     to rebuild agenthost values from wire DTOs.
//
// The package deliberately imports only agenthost, hostapi, hostwire and the
// standard library. It never names agentcore types: every agentcore value it
// needs arrives from, or is produced by, hostwire, so the direct import set
// stays exactly the four packages the guard test allows.
//
// Encoding rules that are load-bearing (§4.9):
//
//   - every list is non-nil, so an empty collection serializes as [] and never
//     as null;
//   - timestamps are RFC3339Nano UTC strings, except WireMessage.timestamp
//     (Unix milliseconds) and subagent startedAt (also RFC3339Nano);
//   - ToolEnd details degrade through hostwire.ToWireDetails (256 KiB default
//     budget, detailsOmitted=true when unencodable or too large);
//   - ViewChanged is host-internal and produces no wire frame.
package hostconvert
