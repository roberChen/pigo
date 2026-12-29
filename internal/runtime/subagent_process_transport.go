// This file implements process-isolation v2 result merging, bounded stderr
// capture and tentative outcome helpers for subagent dispatch reliability §3.7.
package runtime

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"github.com/roberChen/pigo/internal/redact"
	"github.com/roberChen/pigo/internal/session"
)

// stderrRing is a bounded tail buffer for child stderr. The final tail is
// redacted before it enters an outcome.
type stderrRing struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func newStderrRing(max int) *stderrRing {
	if max <= 0 {
		max = MaxOutcomeStderrBytes
	}
	return &stderrRing{max: max}
}

func (r *stderrRing) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.buf = append(r.buf, p...)
	if len(r.buf) > r.max {
		r.buf = append([]byte(nil), r.buf[len(r.buf)-r.max:]...)
	}
	return len(p), nil
}

func (r *stderrRing) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := string(r.buf)
	if len(s) > r.max {
		s = s[len(s)-r.max:]
	}
	return trimUTF8(redact.Redact(s), r.max)
}

// applyProcessResult merges child result fields with parent process metadata
// into a terminal outcome. Frozen precedence: parent owns command/pid/exit/
// signal/rpc error/stderr/log path/durable; child owns session/report/stop/
// error fields.
func applyProcessResult(o *SubAgentOutcome, res SubAgentRunResult, command string, childPID int, exitErr error, stderrTail string, rpcCode int) *SubAgentOutcome {
	if o == nil {
		return nil
	}
	if res.SessionID != "" {
		o.ChildSessionID = res.SessionID
	}
	if res.Text != "" {
		o.Report = res.Text
	} else if res.PartialText != "" {
		o.Report = res.PartialText
	}
	if res.Status != "" {
		o.Status = res.Status
	}
	if res.StopReason != "" {
		o.StopReason = res.StopReason
	}
	if res.ErrorMessage != "" {
		o.ErrorMessage = res.ErrorMessage
	}
	if len(res.ErrorCauses) > 0 && len(o.ErrorCauses) == 0 {
		o.ErrorCauses = res.ErrorCauses
	}
	if res.ErrorClass != "" {
		o.ErrorClass = res.ErrorClass
	}
	if res.Command != "" {
		command = res.Command
	}
	if res.ChildPID != 0 {
		childPID = res.ChildPID
	}
	if res.ExitCode != nil {
		o.ExitCode = res.ExitCode
	}
	if res.Signal != "" {
		o.Signal = res.Signal
	}
	if res.StderrTail != "" {
		stderrTail = res.StderrTail
	}
	if res.RPCErrorCode != 0 {
		rpcCode = res.RPCErrorCode
	}
	if command != "" {
		o.Command = command
	}
	if childPID != 0 {
		o.ChildPID = childPID
	}
	if exitErr != nil && o.ExitCode == nil && o.Signal == "" {
		if code, sig := processExitInfo(exitErr); code != nil {
			o.ExitCode = code
		} else if sig != "" {
			o.Signal = sig
		}
	}
	if stderrTail != "" {
		o.StderrTail = stderrTail
	}
	if rpcCode != 0 {
		o.RPCErrorCode = rpcCode
	}
	if res.LogDir != "" {
		o.LogDir = res.LogDir
	}
	if res.LogPath != "" {
		o.LogPath = res.LogPath
	}
	if res.SessionPath != "" {
		o.SessionPath = res.SessionPath
	}
	if res.ReportBytes > 0 {
		o.ReportBytes = res.ReportBytes
	}
	o.ReportTruncated = o.ReportTruncated || res.ReportTruncated
	return normalizeOutcome(o)
}

func processExitInfo(err error) (*int, string) {
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ProcessState == nil {
		return nil, ""
	}
	code := ee.ProcessState.ExitCode()
	if code >= 0 {
		return &code, ""
	}
	return nil, processSignalName(ee.ProcessState)
}

// WriteTentativeOutcome writes a child-only tentative result inside the
// request's TentativeDir, used by the parent as a crash insurance record.
func WriteTentativeOutcome(dir, outcomeID string, res SubAgentRunResult) error {
	if strings.TrimSpace(dir) == "" || strings.TrimSpace(outcomeID) == "" {
		return nil
	}
	if strings.ContainsAny(outcomeID, `/\`) || strings.Contains(outcomeID, "..") {
		return fmt.Errorf("tentative outcome: invalid outcome id")
	}
	if err := ensureOutcomeDir(dir); err != nil {
		return err
	}
	rec := struct {
		Version int               `json:"version"`
		Outcome SubAgentRunResult `json:"outcome"`
	}{Version: outcomeStoreVersion, Outcome: res}
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	path := filepath.Join(dir, outcomeID+".json")
	if err := writeFileNoReplace(path, raw, 0o600); err != nil && !os.IsExist(err) {
		return err
	}
	return syncDir(dir)
}

// subAgentProcessDirs returns the parent-resolved tentative/inbox directories
// for a process child. Empty parent session yields empty paths.
func subAgentProcessDirs(parentSession string) (tentative, inbox string) {
	if parentSession == "" {
		return "", ""
	}
	dir := subAgentSessionDir()
	if dir == "" {
		return "", ""
	}
	base := session.SessionStateBase(dir, parentSession)
	return filepath.Join(base, "tentative"), base
}

func resolveProcessCommand(cfg SubAgentProcessConfig) string {
	if cfg.Command != "" {
		return cfg.Command
	}
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	return exe
}

// ReadTentativeOutcome reads a child-written tentative result as crash insurance.
func ReadTentativeOutcome(dir, outcomeID string) (SubAgentRunResult, bool) {
	if dir == "" || outcomeID == "" || strings.ContainsAny(outcomeID, `/\`) {
		return SubAgentRunResult{}, false
	}
	path := filepath.Join(dir, outcomeID+".json")
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return SubAgentRunResult{}, false
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return SubAgentRunResult{}, false
	}
	var rec struct {
		Version int               `json:"version"`
		Outcome SubAgentRunResult `json:"outcome"`
	}
	if err := json.Unmarshal(raw, &rec); err != nil {
		return SubAgentRunResult{}, false
	}
	return rec.Outcome, true
}

// mergeTentativeResult fills gaps in a parent-observed result from the child's
// tentative outcome file (crash insurance). Parent process metadata wins.
func mergeTentativeResult(dst *SubAgentRunResult, src SubAgentRunResult) {
	if dst.Text == "" {
		dst.Text = src.Text
	}
	if dst.PartialText == "" {
		dst.PartialText = src.PartialText
	}
	if dst.SessionID == "" {
		dst.SessionID = src.SessionID
	}
	if dst.Status == "" {
		dst.Status = src.Status
	}
	if dst.ErrorClass == "" {
		dst.ErrorClass = src.ErrorClass
	}
	if dst.StopReason == "" {
		dst.StopReason = src.StopReason
	}
	if dst.ErrorMessage == "" {
		dst.ErrorMessage = src.ErrorMessage
	}
	if len(dst.ErrorCauses) == 0 {
		dst.ErrorCauses = src.ErrorCauses
	}
	if dst.ReportBytes == 0 {
		dst.ReportBytes = src.ReportBytes
	}
	if dst.SessionPath == "" {
		dst.SessionPath = src.SessionPath
	}
	if dst.LogDir == "" {
		dst.LogDir = src.LogDir
	}
	if dst.LogPath == "" {
		dst.LogPath = src.LogPath
	}
	if dst.PartialText == "" && dst.Text != "" {
		dst.PartialText = dst.Text
	}
}
