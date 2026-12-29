// This file implements process-isolation v2 result merging, bounded stderr
// capture and tentative outcome helpers for subagent dispatch reliability §3.7.
package runtime

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"github.com/roberChen/pigo/internal/logging"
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
	parentOwnedStatus := o.Status == OutcomeStatusTimeout || o.Status == OutcomeStatusCancelled ||
		o.ErrorClass == "shutdown" || o.ErrorClass == "process" || o.ErrorClass == "rpc" || o.ErrorClass == "panic"
	if res.Status != "" && !parentOwnedStatus {
		o.Status = res.Status
	}
	if res.StopReason != "" {
		o.StopReason = res.StopReason
	}
	if res.ErrorMessage != "" {
		o.ErrorMessage = res.ErrorMessage
	}
	// Child causes first, then parent process/transport causes; never drop the
	// inner chain when the parent also contributes a cause.
	o.ErrorCauses = mergeErrorCauses(res.ErrorCauses, o.ErrorCauses)
	if res.ErrorClass != "" && !parentOwnedErrorClass(o.ErrorClass) {
		o.ErrorClass = res.ErrorClass
	}
	// Parent process metadata wins: child JSON cannot forge command, pid, exit
	// code, signal, stderr tail, rpc error code or the parent log directory.
	if command != "" {
		o.Command = command
	} else if res.Command != "" {
		o.Command = res.Command
	}
	if childPID != 0 {
		o.ChildPID = childPID
	} else if res.ChildPID != 0 {
		o.ChildPID = res.ChildPID
	}
	if exitErr != nil {
		if code, sig := processExitInfo(exitErr); code != nil {
			o.ExitCode = code
		} else if sig != "" {
			o.Signal = sig
		}
	} else {
		if res.ExitCode != nil {
			code := *res.ExitCode
			o.ExitCode = &code
		}
		if res.Signal != "" {
			o.Signal = res.Signal
		}
	}
	if stderrTail != "" {
		o.StderrTail = stderrTail
	} else if res.StderrTail != "" {
		o.StderrTail = res.StderrTail
	}
	if rpcCode != 0 {
		o.RPCErrorCode = rpcCode
	} else if res.RPCErrorCode != 0 {
		o.RPCErrorCode = res.RPCErrorCode
	}
	if o.LogDir == "" && res.LogDir != "" {
		o.LogDir = res.LogDir
	}
	if o.LogPath == "" && res.LogPath != "" {
		o.LogPath = res.LogPath
	}
	if res.SessionPath != "" && o.SessionPath == "" {
		o.SessionPath = res.SessionPath
	}
	if res.ReportBytes > 0 {
		o.ReportBytes = res.ReportBytes
		o.ReportTruncated = res.ReportTruncated
	} else if o.Report != "" {
		o.ReportBytes = int64(len(o.Report))
		o.ReportTruncated = res.ReportTruncated
	}
	if o.Report == "" && o.ReportTruncated != res.ReportTruncated {
		o.ReportTruncated = res.ReportTruncated
	}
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
	if strings.TrimSpace(dir) == "" && strings.TrimSpace(outcomeID) == "" {
		return nil
	}
	if strings.TrimSpace(dir) == "" || !validOutcomeID(outcomeID) {
		return fmt.Errorf("tentative outcome: invalid dir or outcome id")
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
	if len(raw) > MaxOutcomeJSONBytes {
		return fmt.Errorf("tentative outcome: record exceeds %d bytes", MaxOutcomeJSONBytes)
	}
	path := filepath.Join(dir, outcomeID+".json")
	if err := writeFileNoReplace(path, raw, 0o600); err != nil && !os.IsExist(err) {
		return err
	}
	return syncDir(dir)
}

// RemoveTentativeOutcome deletes a tentative record after the parent merged it
// (or after a successful run). It is best-effort and refuses unsafe IDs.
func RemoveTentativeOutcome(dir, outcomeID string) {
	if strings.TrimSpace(dir) == "" || !validOutcomeID(outcomeID) {
		return
	}
	_ = os.Remove(filepath.Join(dir, outcomeID+".json"))
}

// subAgentAllowedRoots returns the parent's controlled roots for a process
// child: its session store root and its log root. The child rejects path
// parameters outside this whitelist.
func subAgentAllowedRoots() []string {
	return subAgentAllowedRootsFor(subAgentSessionDir())
}

func subAgentAllowedRootsFor(storeDir string) []string {
	var roots []string
	add := func(p string) {
		if strings.TrimSpace(p) == "" {
			return
		}
		abs, err := filepath.Abs(p)
		if err != nil {
			return
		}
		abs = filepath.Clean(abs)
		for _, r := range roots {
			if r == abs {
				return
			}
		}
		roots = append(roots, abs)
	}
	add(storeDir)
	add(logging.RootDir())
	return roots
}

// subAgentProcessDirs returns the parent-resolved tentative/inbox directories
// for a process child. Empty parent session yields empty paths.
func subAgentProcessDirs(parentSession string) (tentative, inbox string) {
	return subAgentProcessDirsIn(subAgentSessionDir(), parentSession)
}

// subAgentProcessDirsIn resolves tentative/inbox dirs under an explicit session
// store root (custom host stores included).
func subAgentProcessDirsIn(dir, parentSession string) (tentative, inbox string) {
	if parentSession == "" || dir == "" {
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
	if dir == "" || !validOutcomeID(outcomeID) {
		return SubAgentRunResult{}, false
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return SubAgentRunResult{}, false
	}
	defer root.Close()
	name := outcomeID + ".json"
	info, err := root.Lstat(name)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Size() > MaxOutcomeJSONBytes {
		return SubAgentRunResult{}, false
	}
	f, err := root.Open(name)
	if err != nil {
		return SubAgentRunResult{}, false
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > MaxOutcomeJSONBytes {
		return SubAgentRunResult{}, false
	}
	raw, err := io.ReadAll(io.LimitReader(f, MaxOutcomeJSONBytes+1))
	if err != nil || len(raw) > MaxOutcomeJSONBytes {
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
