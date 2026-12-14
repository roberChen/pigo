package tui

// This file is the shared fixture of the rendering tests. It builds a Model the
// way Run does — over a real host — so the tests exercise the projection path
// (Snapshot, Commands, Skills) instead of a hand-built struct, and it keeps the
// construction input shaped like the old Options so a rendering test still says
// only what it cares about.

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/runtime"
	"github.com/roberChen/pigo/internal/session"
)

// testOptions is the test construction input: the UI's own options plus the
// harness fields a test wants the host to be assembled from.
type testOptions struct {
	Options
	Model             string
	ProviderName      string
	BaseURL           string
	Protocol          string
	ThinkingLevel     agentcore.ThinkingLevel
	Tools             []agentcore.AgentTool
	SysPrompt         string
	ResumeID          string
	Approve           bool
	Skills            []*runtime.Skill
	NoPromptTemplates bool
	ContextWindow     int
	// UserCommands writes prompt templates into $PIGO_HOME/commands before the
	// host is assembled, so a test can exercise the dynamic half of the command
	// catalog: a markdown template is a SourceUser command the registry loads
	// from disk. Keys are command names, values are file bodies.
	UserCommands map[string]string
}

// newModel builds a Model over a host assembled from o, in a private PIGO_HOME so
// no test ever reads or writes the operator's own ~/.pigo.
func newModel(tb testing.TB, o testOptions) Model {
	tb.Helper()
	home := tb.TempDir()
	tb.Setenv("PIGO_HOME", home)
	for name, body := range o.UserCommands {
		dir := filepath.Join(home, "commands")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			tb.Fatalf("mkdir %s: %v", dir, err)
		}
		if err := os.WriteFile(filepath.Join(dir, name+".md"), []byte(body), 0o644); err != nil {
			tb.Fatalf("write %s.md: %v", name, err)
		}
	}
	h, err := agenthost.New(agenthost.Spec{
		Model:             o.Model,
		ProviderName:      o.ProviderName,
		BaseURL:           o.BaseURL,
		Protocol:          o.Protocol,
		ThinkingLevel:     o.ThinkingLevel,
		Tools:             o.Tools,
		SysPrompt:         o.SysPrompt,
		ResumeID:          o.ResumeID,
		Approve:           o.Approve,
		Skills:            o.Skills,
		NoPromptTemplates: o.NoPromptTemplates,
		ContextWindow:     o.ContextWindow,
	}, nil)
	if err != nil {
		tb.Fatalf("agenthost.New: %v", err)
	}
	m := NewModel(o.Options, h, nil, nil)
	// Drop the startup splash: it is a fixed 13-row block that would otherwise eat
	// most of a small test screen and shift every row a click test counts on.
	// banner_test.go covers the splash on its own.
	kept := m.transcript.blocks[:0]
	for _, b := range m.transcript.blocks {
		if b.role != roleBanner {
			kept = append(kept, b)
		}
	}
	m.transcript.blocks = kept
	return m
}

// newTestStore opens a session store under a temp dir, so a test never touches
// the operator's own ~/.pigo/sessions.
func newTestStore(tb testing.TB) *session.Store {
	tb.Helper()
	store, err := session.NewStore(tb.TempDir())
	if err != nil {
		tb.Fatalf("NewStore: %v", err)
	}
	return store
}

// saveSession writes one linear session and returns its id, so a test can resume
// a conversation it just fabricated.
func saveSession(t *testing.T, store *session.Store, msgs agentcore.MessageList) string {
	t.Helper()
	now := time.Now().UTC()
	header := session.SessionHeader{
		ID:        session.NewID(now),
		CreatedAt: now,
		UpdatedAt: now,
		Model:     "test-model",
		Provider:  "test-provider",
	}
	if err := store.Save(header, msgs); err != nil {
		t.Fatalf("Save: %v", err)
	}
	return header.ID
}

// newBareModel builds the pure-rendering model: no host at all. Every host read
// degrades to a zero value, so a test that only paints a component can use it.
func newBareModel(o Options) Model {
	return NewModel(o, nil, nil, nil)
}

// submitSpy wraps a real host and intercepts only Submit, so a test can hold a
// genuinely assembled host (skills, commands, snapshot) and still observe the
// exact prompt the UI hands over.
type submitSpy struct {
	agenthost.Host
	onSubmit func(agenthost.SubmitRequest) (agenthost.SubmitResult, error)
}

func (s *submitSpy) Submit(_ context.Context, req agenthost.SubmitRequest) (agenthost.SubmitResult, error) {
	return s.onSubmit(req)
}

// fakeHost is a minimal Host for the tests that need the model to see a specific
// projection: it embeds the interface so every method a test does not override
// panics on use (which is the point — it shows the model reached for something
// the test did not script).
type fakeHost struct {
	agenthost.Host
	snapshot  agenthost.Snapshot
	commands  []agenthost.CommandInfo
	skills    []*runtime.Skill
	subAgents []agenthost.SubAgentSnapshot

	// Recorded calls, for the tests that assert what the model asked for.
	submitted []agenthost.SubmitRequest
	submitRes agenthost.SubmitResult
	submitErr error
	// onSubmit, when set, answers Submit instead of submitRes/submitErr.
	onSubmit   func(agenthost.SubmitRequest) (agenthost.SubmitResult, error)
	invoked    []string
	invokeOut  agenthost.Outcome
	invokeErr  error
	setMCP     []string
	mcpRes     agenthost.SetResult
	mcpErr     error
	cancelled  int
	newSession int
	resumed    []string
	reports    []string
	reportText string
	// sessionResult is what NewSession/Resume answer with.
	newRes      agenthost.SessionResult
	newErr      error
	resumeRes   agenthost.SessionResult
	resumeErr   error
	compactRes  agenthost.CompactResult
	compactErr  error
	rebuildRes  agenthost.RebuildResult
	rebuildErr  error
	reloadRes   agenthost.ReloadResult
	reloadErr   error
	sessions    []agenthost.SessionSummary
	sessionErr  error
	models      []agenthost.ModelChoice
	setModel    []string
	setModelRes agenthost.SetResult
	composed    string
	// hint is what ResumeHint answers with.
	hint string
	// details answers SkillDetail; a lookup a test did not script reads as
	// "unknown skill" instead of panicking on the embedded interface, and the
	// recorded names let a test assert the UI never even asked.
	details      map[string]agenthost.SkillInfo
	skillLookups []string
}

func (f *fakeHost) Snapshot() agenthost.Snapshot {
	s := f.snapshot
	// A fake host with no scripted operation is idle and accepts input; a test
	// that wants a different admission predicate scripts the Operation itself.
	if s.Operation == "" {
		s.Operation = agenthost.OpIdle
		s.InputQueueable = true
	}
	return s
}

func (f *fakeHost) Commands() []agenthost.CommandInfo { return f.commands }

func (f *fakeHost) Skills() []*runtime.Skill { return f.skills }

func (f *fakeHost) ListSkills() []agenthost.SkillRef { return f.snapshot.Skills }

func (f *fakeHost) SkillDetail(name string) (agenthost.SkillInfo, bool) {
	f.skillLookups = append(f.skillLookups, name)
	info, ok := f.details[name]
	return info, ok
}

func (f *fakeHost) SubAgentsSnapshot() ([]agenthost.SubAgentSnapshot, uint64) {
	return f.subAgents, 0
}

func (f *fakeHost) ResumeHint() string { return f.hint }

func (f *fakeHost) Events() <-chan agenthost.Event { return nil }

func (f *fakeHost) Submit(_ context.Context, req agenthost.SubmitRequest) (agenthost.SubmitResult, error) {
	f.submitted = append(f.submitted, req)
	if f.onSubmit != nil {
		return f.onSubmit(req)
	}
	return f.submitRes, f.submitErr
}

func (f *fakeHost) Cancel() bool { f.cancelled++; return true }

func (f *fakeHost) Invoke(_ context.Context, line string) (agenthost.Outcome, error) {
	f.invoked = append(f.invoked, line)
	return f.invokeOut, f.invokeErr
}

func (f *fakeHost) SetMCP(_ context.Context, name string, on bool) (agenthost.SetResult, error) {
	f.setMCP = append(f.setMCP, name)
	return f.mcpRes, f.mcpErr
}

func (f *fakeHost) SetModel(_ context.Context, id string) (agenthost.SetResult, error) {
	f.setModel = append(f.setModel, id)
	return f.setModelRes, nil
}

func (f *fakeHost) ListModels(_ context.Context) ([]agenthost.ModelChoice, error) {
	return f.models, nil
}

func (f *fakeHost) ListSessions(_ context.Context, _ int) ([]agenthost.SessionSummary, error) {
	return f.sessions, f.sessionErr
}

func (f *fakeHost) NewSession(_ context.Context) (agenthost.SessionResult, error) {
	f.newSession++
	return f.newRes, f.newErr
}

func (f *fakeHost) Resume(_ context.Context, id string) (agenthost.SessionResult, error) {
	f.resumed = append(f.resumed, id)
	return f.resumeRes, f.resumeErr
}

func (f *fakeHost) StatusReport() (string, error) {
	f.reports = append(f.reports, "status")
	return f.reportText, nil
}
func (f *fakeHost) SessionReport() (string, error) {
	f.reports = append(f.reports, "session")
	return f.reportText, nil
}
func (f *fakeHost) MemoryReport() (string, error) {
	f.reports = append(f.reports, "memory")
	return f.reportText, nil
}
func (f *fakeHost) PerfReport(bool) (string, error) {
	f.reports = append(f.reports, "perf")
	return f.reportText, nil
}

func (f *fakeHost) Compact(_ context.Context) (agenthost.CompactResult, error) {
	return f.compactRes, f.compactErr
}

func (f *fakeHost) Rebuild(_ context.Context) (agenthost.RebuildResult, error) {
	return f.rebuildRes, f.rebuildErr
}

func (f *fakeHost) Reload(_ context.Context) (agenthost.ReloadResult, error) {
	return f.reloadRes, f.reloadErr
}

// AttachTool answers "no such call" unless a test scripts an attachment: the
// model attaches to every call whose start frame it folds in, and a host with
// no live calls has nothing to hand over. Leaving it to the embedded interface
// would panic on that routine path instead of degrading the way the real host
// does.
func (f *fakeHost) AttachTool(string) (agenthost.ToolAttachment, error) {
	return agenthost.ToolAttachment{}, agenthost.ErrNoSuchCall
}
