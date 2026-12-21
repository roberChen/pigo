package main

import (
	"encoding/json"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// metrics contains only lock-free counters. It is safe to read for periodic
// summaries while client goroutines and the mock server are active.
type metrics struct {
	clientsStarted  atomic.Int64
	reconnects      atomic.Int64
	prompts         atomic.Int64
	completed       atomic.Int64
	aborted         atomic.Int64
	providerErrors  atomic.Int64
	protocolErrors  atomic.Int64
	transportErrors atomic.Int64
	hostErrors      atomic.Int64
	duplicates      atomic.Int64
	// missingEvents is the number of observed gaps still unrepaired when the
	// final reconnect verification runs. gapsObserved is the number of missing
	// seqs ever detected at the moment a live stream jumped over them, and
	// gapsRepaired the subset later filled by a replayed or live event. A resume
	// with history can supersede an outstanding gap (dropping it from
	// missingEvents), but never from gapsObserved: an observed gap is a host
	// violation even if a later full rebuild makes the client whole again.
	missingEvents         atomic.Int64
	gapsObserved          atomic.Int64
	gapsRepaired          atomic.Int64
	queueOverflows        atomic.Int64
	replayTruncated       atomic.Int64
	adoptions             atomic.Int64
	verifications         atomic.Int64
	verificationSkips     atomic.Int64
	toolVerifications     atomic.Int64
	degradedResults       atomic.Int64
	subAgentProgress      atomic.Int64
	subAgentDone          atomic.Int64
	taskSessionsVerified  atomic.Int64
	taskFollowUpsVerified atomic.Int64
	taskLateReports       atomic.Int64
	taskOutputList        atomic.Int64
	taskOutputSingle      atomic.Int64
	taskOutputBatch       atomic.Int64
	taskOutputWaitAll     atomic.Int64
	turnsVerified         atomic.Int64
	turnsUnverified       atomic.Int64
	turnsDegraded         atomic.Int64
	turnsCompacted        atomic.Int64
	turnsLateReport       atomic.Int64
	lateReportStages      atomic.Int64
	transcriptsVerified   atomic.Int64
	modelSwitchVerified   atomic.Int64
	modelSwitchTurnsWrong atomic.Int64
	peakClients           atomic.Int64
	startGoroutines       int
	endGoroutines         int
	startHeapBytes        uint64
	endHeapBytes          uint64
}

// eventLog serializes state transitions as JSONL. It intentionally excludes
// streamed text, so a multi-hour run does not duplicate the whole transcript.
type eventLog struct {
	mu   sync.Mutex
	file *os.File
	enc  *json.Encoder
}

// openEventLog creates a JSONL artifact.
func openEventLog(path string) (*eventLog, error) {
	file, err := os.Create(path)
	if err != nil {
		return nil, err
	}
	return &eventLog{file: file, enc: json.NewEncoder(file)}, nil
}

// protocolLog keeps reliability violations in their own bounded file.
//
// The JSONL event log is far too chatty to read after the fact: it emits an
// llm_request line every few milliseconds, so the last two hundred lines cover
// about fifteen seconds. A ten-minute soak on a slow runner can therefore fail
// on protocol errors that the uploaded tail never contains, and the run page
// says only "25 protocol errors" with no way to tell a host bug from a starved
// runner. This sidecar is written for the whole run, capped so a pathological
// run cannot fill the disk, and is what the soak artifact uploads.
type protocolLog struct {
	mu      sync.Mutex
	file    *os.File
	enc     *json.Encoder
	entries int
}

// maxProtocolLogEntries bounds the sidecar. Protocol errors are zero-tolerance,
// so the first few dozen are the evidence; the rest only bloat the artifact.
const maxProtocolLogEntries = 200

// openProtocolLog creates the sidecar next to the event log.
func openProtocolLog(path string) (*protocolLog, error) {
	file, err := os.Create(path)
	if err != nil {
		return nil, err
	}
	return &protocolLog{file: file, enc: json.NewEncoder(file)}, nil
}

// record appends one violation, dropping entries past the cap.
func (l *protocolLog) record(kind string, err error) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.entries >= maxProtocolLogEntries {
		return
	}
	l.entries++
	entry := map[string]any{
		"time":  time.Now().UTC().Format(time.RFC3339Nano),
		"kind":  kind,
		"error": err.Error(),
	}
	if err := l.enc.Encode(entry); err != nil {
		println("longstay: protocol log:", err.Error())
	}
}

// Close flushes and closes the sidecar.
func (l *protocolLog) Close() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.file.Close()
}

// write appends one event. Errors are ignored only because the final summary
// checks file sync; a diagnostic is printed so an unavailable disk is visible.
func (l *eventLog) write(kind string, fields map[string]any) {
	if l == nil {
		return
	}
	entry := make(map[string]any, len(fields)+2)
	entry["time"] = time.Now().UTC().Format(time.RFC3339Nano)
	entry["kind"] = kind
	for key, value := range fields {
		entry[key] = value
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.enc.Encode(entry); err != nil {
		// Keep the runner alive long enough to produce its final failure report.
		println("longstay: event log:", err.Error())
	}
}

// Close flushes and closes the artifact.
func (l *eventLog) Close() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.file.Sync(); err != nil {
		_ = l.file.Close()
		return err
	}
	return l.file.Close()
}

// countPeak updates a maximum without a separate mutex.
func countPeak(counter *atomic.Int64, value int64) {
	for {
		old := counter.Load()
		if value <= old || counter.CompareAndSwap(old, value) {
			return
		}
	}
}
