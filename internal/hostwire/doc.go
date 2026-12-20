// Package hostwire converts between the agentcore value types and the v2 wire
// DTOs (spec-host-standard-interface §3.2/§4.9.3).
//
// It is a leaf adapter: only hostapi, agentcore, trustdecision and stdlib are
// imported. It never imports agenthost, provider, runtime, trust or any CLI
// package, so the wire conversion can be tested and reused without pulling in
// the run assembly.
package hostwire
