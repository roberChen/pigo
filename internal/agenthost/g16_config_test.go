package agenthost

// Tests for G16 (spec-tui-host-split §4.7, §9): configuration takes effect at a
// *run* boundary, and the tools that read the configuration follow it.
//
// The four tests here cover the four faces of that contract:
//
//   - TestG16_ConfigApply: SetModel/SetThinking write `desired` and publish
//     Snapshot.Pending; the run in flight keeps the generation it started with,
//     `Done` leaves Snapshot.Model at the old value, and only the NEXT Submit
//     switches it. Plus the image-capability black box: the real read/view_image
//     tools, executed inside a run, answer from the applied generation — checked
//     in both directions (a refusal and an image) because a probe stuck at false
//     would pass a refusal-only assertion.
//   - TestG16_ComposePrompt: the composed prompt reports what expanded and what
//     matched nothing.
//   - TestG16_SessionView: the replayed view agrees with the snapshot it carries.
//   - TestG16_FetchModels: the fetched catalog lands in `desired.Fetched` with a
//     provider and a label, and a fetched id switches on the gateway that served
//     it.

import (
	"bytes"
	"context"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenttool"
	"github.com/roberChen/pigo/internal/cli/run"
	"github.com/roberChen/pigo/internal/runtime"
)

// g16TinyPNG writes a 1x1 PNG under dir and returns its file name. The tools
// sniff the file, so the bytes have to be a real image, not a placeholder.
func g16TinyPNG(t *testing.T, dir string) string {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	const name = "p4-pic.png"
	if err := os.WriteFile(filepath.Join(dir, name), buf.Bytes(), 0o600); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	return name
}

// g16ImageTools builds the two real tools that hand a picture to the model,
// rooted at dir, plus the arguments a scripted tool call carries. Every tool call
// must name what it is for (agentcore.WithCallDescription), so the arguments
// carry the shared `description` field the registry validates.
func g16ImageTools(dir, pic string) (view *agenttool.ViewImageTool, read *agenttool.ReadTool, args string) {
	view = &agenttool.ViewImageTool{Root: dir}
	read = &agenttool.ReadTool{Root: dir}
	return view, read, `{"path":"` + pic + `","description":"look at the picture"}`
}

// g16CallScript is the chat script the endpoints of this file use: the first
// request of a turn calls the named tool, and every request whose conversation
// already carries the tool result answers with text, so each turn executes the
// tool once and then ends.
func g16CallScript(toolName, args string) func(n int, req p4ChatRequest) p4Reply {
	return func(n int, req p4ChatRequest) p4Reply {
		if req.endedWithToolResult() {
			return p4Reply{Text: "ok"}
		}
		return p4Reply{ToolName: toolName, ToolArgs: args}
	}
}

// g16SubmitAndWaitTool submits one prompt, waits for the run to finish, and
// returns the tool result the run produced. Waiting on the run slot (not just on
// the Done frame) is what makes reading the context race-free: the pump clears
// the slot after its last append.
func g16SubmitAndWaitTool(t *testing.T, hh *agentHost, log *eventLog, prompt string) agentcore.ToolResultMessage {
	t.Helper()
	before := log.count(func(ev Event) bool { _, ok := ev.(Done); return ok })
	res, err := hh.Submit(context.Background(), SubmitRequest{Raw: prompt})
	if err != nil {
		t.Fatalf("Submit(%q): %v", prompt, err)
	}
	if res.State != SubmitStarted {
		t.Fatalf("Submit(%q) state = %v, want SubmitStarted", prompt, res.State)
	}
	waitFor(t, "the run to finish", func() bool {
		return log.count(func(ev Event) bool { _, ok := ev.(Done); return ok }) > before && hh.activeRunID() == ""
	})
	frames := log.snapshot()
	for _, ev := range frames {
		if d, ok := ev.(Done); ok && d.Err != nil {
			t.Fatalf("Submit(%q): the run failed: %v", prompt, d.Err)
		}
	}

	hh.stateMu.Lock()
	b := hh.binding
	var result agentcore.ToolResultMessage
	found := false
	if b != nil && b.agentCtx != nil {
		msgs := b.agentCtx.Messages
		for i := len(msgs) - 1; i >= 0; i-- {
			if tr, ok := msgs[i].(agentcore.ToolResultMessage); ok {
				result, found = tr, true
				break
			}
		}
	}
	hh.stateMu.Unlock()
	if !found {
		t.Fatalf("the run for %q produced no tool result", prompt)
	}
	return result
}

// g16HasImage reports whether a tool result carried an image block, and returns
// the concatenated text beside it. The distinction is on the content and never
// on IsError: both outcomes are ordinary results, which is why the cells assert
// on the blocks (and never on the error flag) in both directions.
func g16HasImage(res agentcore.ToolResultMessage) (bool, string) {
	hasImage := false
	var text strings.Builder
	for _, c := range res.Content {
		switch v := c.(type) {
		case agentcore.ImageContent:
			// A picture with no payload is not a picture: check the bytes too.
			if v.Data != "" && v.MimeType == "image/png" {
				hasImage = true
			}
		case agentcore.TextContent:
			text.WriteString(v.Text)
		}
	}
	return hasImage, text.String()
}

// TestG16_ConfigApply pins the generation boundary and the image capability the
// tools read through it.
func TestG16_ConfigApply(t *testing.T) {
	const (
		providerName = "p4-gw"
		textModel    = "p4-text"
		visionModel  = "p4-vision"
	)

	t.Run("desired switches at the next run, not mid-run", func(t *testing.T) {
		t.Setenv("PIGO_HOME", t.TempDir())
		srv := newP4Server(t)
		p4Gateway(t, providerName, srv.baseURL(), []p4Model{
			{id: textModel, vision: false},
			{id: visionModel, vision: true},
		})
		h, err := New(Spec{
			Model:         textModel,
			ProviderName:  providerName,
			APIKey:        "test-key",
			ThinkingLevel: agentcore.ThinkingMedium,
			BaseURL:       srv.baseURL(),
			Provider:      p4Driver(srv.baseURL()),
		}, nil)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() { _ = h.Close(context.Background()) })
		hh := h.(*agentHost)
		log := newEventLog(hh)
		ctx := context.Background()

		// Hold the first request open so it is genuinely in flight while the
		// operator retargets the next turn.
		hold := make(chan struct{})
		srv.setChat(func(n int, req p4ChatRequest) p4Reply {
			if n == 1 {
				<-hold
			}
			return p4Reply{Text: "answer"}
		})

		if res, err := h.Submit(ctx, SubmitRequest{Raw: "first"}); err != nil || res.State != SubmitStarted {
			t.Fatalf("Submit = (%+v, %v), want SubmitStarted", res, err)
		}
		waitFor(t, "the first request to reach the endpoint", func() bool { return srv.chatCount() == 1 })

		// Mid-run: both setters write desired and publish Pending; the applied
		// generation and the running request stay where they were.
		setRes, err := h.SetModel(ctx, visionModel)
		if err != nil {
			t.Fatalf("SetModel(%q): %v", visionModel, err)
		}
		if !strings.Contains(setRes.Text, "model switched to") || !strings.Contains(setRes.Text, visionModel) {
			t.Errorf("SetModel SetResult.Text = %q, want the switch confirmation naming %q", setRes.Text, visionModel)
		}
		thinkRes, err := h.SetThinking(ctx, agentcore.ThinkingHigh)
		if err != nil {
			t.Fatalf("SetThinking(high): %v", err)
		}
		if !strings.Contains(thinkRes.Text, string(agentcore.ThinkingHigh)) {
			t.Errorf("SetThinking SetResult.Text = %q, want it to name %q", thinkRes.Text, agentcore.ThinkingHigh)
		}
		snap := h.Snapshot()
		if snap.Pending == nil {
			t.Fatal("Snapshot.Pending = nil after the two setters, want the desired generation")
		}
		if snap.Pending.ID != visionModel || snap.Pending.Thinking != agentcore.ThinkingHigh {
			t.Errorf("Snapshot.Pending = %+v, want %s/%s", snap.Pending, visionModel, agentcore.ThinkingHigh)
		}
		if snap.Model.ID != textModel || snap.Model.Thinking != agentcore.ThinkingMedium {
			t.Errorf("Snapshot.Model = %+v while the run is in flight, want the applied %s/%s",
				snap.Model, textModel, agentcore.ThinkingMedium)
		}
		if got := srv.requestModels(); len(got) != 1 || got[0] != textModel {
			t.Errorf("requests so far = %v, want the running one on %q", got, textModel)
		}

		// Let the run finish: `Done` does not switch the applied generation.
		close(hold)
		waitFor(t, "the first run to end", func() bool {
			return log.count(func(ev Event) bool { _, ok := ev.(Done); return ok }) == 1
		})
		if got := h.Snapshot().Model.ID; got != textModel {
			t.Fatalf("Snapshot.Model.ID = %q after Done, want the old %q: the switch belongs to the next run", got, textModel)
		}
		if got := h.Snapshot().Model.Thinking; got != agentcore.ThinkingMedium {
			t.Fatalf("Snapshot.Model.Thinking = %q after Done, want the old %q", got, agentcore.ThinkingMedium)
		}
		if got := srv.requestModels(); len(got) != 1 {
			t.Fatalf("requests after Done = %v, want only the finished run", got)
		}

		// The NEXT Submit picks the new generation up.
		if res, err := h.Submit(ctx, SubmitRequest{Raw: "second"}); err != nil || res.State != SubmitStarted {
			t.Fatalf("second Submit = (%+v, %v), want SubmitStarted", res, err)
		}
		waitFor(t, "the applied generation to switch", func() bool {
			s := h.Snapshot()
			return s.Model.ID == visionModel && s.Model.Thinking == agentcore.ThinkingHigh
		})
		waitFor(t, "the second run to end", func() bool {
			return log.count(func(ev Event) bool { _, ok := ev.(Done); return ok }) == 2
		})
		models := srv.requestModels()
		if len(models) != 2 || models[1] != visionModel {
			t.Fatalf("requests = %v, want the second run on %q", models, visionModel)
		}
		if p := h.Snapshot().Pending; p != nil {
			t.Errorf("Snapshot.Pending = %+v after the run applied it, want nil", p)
		}
	})

	t.Run("ListModels fills the provider and the label", func(t *testing.T) {
		t.Setenv("PIGO_HOME", t.TempDir())
		srv := newP4Server(t)
		p4Gateway(t, providerName, srv.baseURL(), []p4Model{{id: textModel}, {id: visionModel}})
		h, err := New(Spec{
			Model:        textModel,
			ProviderName: providerName,
			APIKey:       "test-key",
			BaseURL:      srv.baseURL(),
			Provider:     p4Driver(srv.baseURL()),
		}, nil)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() { _ = h.Close(context.Background()) })

		choices, err := h.ListModels(context.Background())
		if err != nil {
			t.Fatalf("ListModels: %v", err)
		}
		if len(choices) == 0 {
			t.Fatal("ListModels returned no choices")
		}
		seen := map[string]bool{}
		for _, c := range choices {
			if c.ID == "" {
				t.Errorf("choice with an empty id: %+v", c)
			}
			if c.Provider == "" {
				t.Errorf("choice %q has no Provider: a fetched-id check could not tell which gateway served it", c.ID)
			}
			if c.Label == "" {
				t.Errorf("choice %q has no Label: a picker row would be blank", c.ID)
			}
			seen[c.ID] = true
		}
		// The gateway's own models are in the catalog, with the provider filled:
		// the picker can switch to them by id.
		for _, want := range []string{textModel, visionModel} {
			if !seen[want] {
				t.Errorf("ListModels is missing the fixture model %q", want)
			}
		}
	})

	// The image-capability cells. Each one executes the real tool inside a run
	// started by the next Submit, because the probe reads the *applied*
	// generation: running a tool from the test goroutine would read whatever was
	// applied last and pass for the wrong reason.
	t.Run("the tools follow the model switch", func(t *testing.T) {
		t.Setenv("PIGO_HOME", t.TempDir())
		dir := t.TempDir()
		pic := g16TinyPNG(t, dir)
		view, read, args := g16ImageTools(dir, pic)

		srv := newP4Server(t)
		p4Gateway(t, providerName, srv.baseURL(), []p4Model{
			{id: textModel, vision: false},
			{id: visionModel, vision: true},
		})
		h, err := New(Spec{
			Model:        textModel,
			ProviderName: providerName,
			APIKey:       "test-key",
			BaseURL:      srv.baseURL(),
			Provider:     p4Driver(srv.baseURL()),
			Tools:        []agentcore.AgentTool{view, read},
			Approve:      true,
		}, nil)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() { _ = h.Close(context.Background()) })
		hh := h.(*agentHost)
		log := newEventLog(hh)
		ctx := context.Background()

		// Phase 1 — a text-only model: the picture is refused, with the reason.
		srv.setChat(g16CallScript("view_image", args))
		refused := g16SubmitAndWaitTool(t, hh, log, "look at the picture")
		if gotImage, text := g16HasImage(refused); gotImage {
			t.Fatalf("view_image on a text-only model returned an image block: %q", text)
		} else if !strings.Contains(text, "vision") {
			t.Errorf("the refusal does not explain itself: %q", text)
		}
		if refused.IsError {
			t.Error("the refusal is an ordinary result, not an error result: G16 discriminates on Content")
		}
		if got := len(refused.Content); got != 1 {
			t.Errorf("the refusal carries %d content blocks, want a single text", got)
		}

		// Phase 2 — the operator switches to the vision model, and the SAME tool
		// pointers answer differently in the run the next Submit starts.
		if _, err := h.SetModel(ctx, visionModel); err != nil {
			t.Fatalf("SetModel(%q): %v", visionModel, err)
		}
		allowed := g16SubmitAndWaitTool(t, hh, log, "look again")
		if gotImage, text := g16HasImage(allowed); !gotImage {
			t.Fatalf("view_image after the switch returned no image block: %q", text)
		} else if !strings.Contains(text, "viewed") {
			t.Errorf("the image result lost its descriptor: %q", text)
		}

		// The read tool answers from the same gate: text-only refuses the picture
		// and keeps the descriptor, the vision model hands it over.
		if _, err := h.SetModel(ctx, textModel); err != nil {
			t.Fatalf("SetModel(%q): %v", textModel, err)
		}
		srv.setChat(g16CallScript("read", args))
		readRefused := g16SubmitAndWaitTool(t, hh, log, "read the picture")
		if gotImage, text := g16HasImage(readRefused); gotImage {
			t.Fatalf("read on a text-only model returned an image block: %q", text)
		} else if !strings.Contains(text, "image not shown") {
			t.Errorf("read's refusal does not say the image was withheld: %q", text)
		}
		if _, err := h.SetModel(ctx, visionModel); err != nil {
			t.Fatalf("SetModel(%q): %v", visionModel, err)
		}
		readAllowed := g16SubmitAndWaitTool(t, hh, log, "read it again")
		if gotImage, text := g16HasImage(readAllowed); !gotImage {
			t.Fatalf("read after the switch returned no image block: %q", text)
		} else if !strings.Contains(text, "read image") {
			t.Errorf("the read result lost its descriptor: %q", text)
		}
	})

	t.Run("the reloaded tools follow the model", func(t *testing.T) {
		t.Setenv("PIGO_HOME", t.TempDir())
		dir := t.TempDir()
		pic := g16TinyPNG(t, dir)
		view1, read1, args := g16ImageTools(dir, pic)
		// The reload builds a fresh tool set; a gate that was only attached to the
		// old tools would leave these at their permissive default.
		view2, read2, _ := g16ImageTools(dir, pic)

		srv := newP4Server(t)
		p4Gateway(t, providerName, srv.baseURL(), []p4Model{
			{id: textModel, vision: false},
			{id: visionModel, vision: true},
		})
		r := newFakeReloader()
		r.setOutcome(ReloadOutcome{
			Env: run.Env{
				Tools:        []agentcore.AgentTool{view2, read2},
				Provider:     p4Driver(srv.baseURL()),
				ProviderName: providerName,
				SysPrompt:    "reloaded prompt",
			},
			Settings: run.ReloadSettings{Model: textModel},
			Summary:  []string{"reloaded"},
		}, nil)
		h, err := New(Spec{
			Model:        textModel,
			ProviderName: providerName,
			APIKey:       "test-key",
			BaseURL:      srv.baseURL(),
			Provider:     p4Driver(srv.baseURL()),
			Tools:        []agentcore.AgentTool{view1, read1},
			Reloader:     r,
			Approve:      true,
		}, nil)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() { _ = h.Close(context.Background()) })
		hh := h.(*agentHost)
		log := newEventLog(hh)
		ctx := context.Background()

		if _, err := h.Reload(ctx); err != nil {
			t.Fatalf("Reload: %v", err)
		}
		// The tool set really was replaced.
		hh.stateMu.Lock()
		tools := append([]agentcore.AgentTool(nil), hh.binding.tools...)
		hh.stateMu.Unlock()
		if len(tools) != 2 || tools[0] != agentcore.AgentTool(view2) || tools[1] != agentcore.AgentTool(read2) {
			t.Fatalf("the binding kept the old tool pointers after the reload: %v", tools)
		}

		// The reloaded tools are text-only for the reloaded model.
		srv.setChat(g16CallScript("view_image", args))
		refused := g16SubmitAndWaitTool(t, hh, log, "look at the picture")
		if gotImage, text := g16HasImage(refused); gotImage {
			t.Fatalf("the reloaded view_image returned an image block on a text-only model: %q", text)
		} else if !strings.Contains(text, "vision") {
			t.Errorf("the reloaded refusal does not explain itself: %q", text)
		}

		// …and they follow the next switch, without another reload.
		if _, err := h.SetModel(ctx, visionModel); err != nil {
			t.Fatalf("SetModel(%q): %v", visionModel, err)
		}
		allowed := g16SubmitAndWaitTool(t, hh, log, "look again")
		if gotImage, text := g16HasImage(allowed); !gotImage {
			t.Fatalf("the reloaded view_image after the switch returned no image block: %q", text)
		}

		// The read tool from the same reload obeys the same gate.
		if _, err := h.SetModel(ctx, textModel); err != nil {
			t.Fatalf("SetModel(%q): %v", textModel, err)
		}
		srv.setChat(g16CallScript("read", args))
		readRefused := g16SubmitAndWaitTool(t, hh, log, "read the picture")
		if gotImage, text := g16HasImage(readRefused); gotImage {
			t.Fatalf("the reloaded read returned an image block on a text-only model: %q", text)
		}
		if _, err := h.SetModel(ctx, visionModel); err != nil {
			t.Fatalf("SetModel(%q): %v", visionModel, err)
		}
		readAllowed := g16SubmitAndWaitTool(t, hh, log, "read it again")
		if gotImage, text := g16HasImage(readAllowed); !gotImage {
			t.Fatalf("the reloaded read after the switch returned no image block: %q", text)
		}
	})

	t.Run("the tools of a new or resumed session follow the model", func(t *testing.T) {
		t.Setenv("PIGO_HOME", t.TempDir())
		dir := t.TempDir()
		pic := g16TinyPNG(t, dir)
		view, read, args := g16ImageTools(dir, pic)

		srv := newP4Server(t)
		p4Gateway(t, providerName, srv.baseURL(), []p4Model{
			{id: textModel, vision: false},
			{id: visionModel, vision: true},
		})
		h, err := New(Spec{
			Model:        textModel,
			ProviderName: providerName,
			APIKey:       "test-key",
			BaseURL:      srv.baseURL(),
			Provider:     p4Driver(srv.baseURL()),
			Tools:        []agentcore.AgentTool{view, read},
			Approve:      true,
		}, nil)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() { _ = h.Close(context.Background()) })
		hh := h.(*agentHost)
		log := newEventLog(hh)
		ctx := context.Background()
		srv.setChat(g16CallScript("view_image", args))

		// Warm the session so it has an id to resume, and prove the gate is off
		// before the switch.
		first := g16SubmitAndWaitTool(t, hh, log, "look at the picture")
		if gotImage, text := g16HasImage(first); gotImage {
			t.Fatalf("view_image returned an image block on a text-only model: %q", text)
		}
		sessionID := h.Snapshot().Session.ID
		if sessionID == "" {
			t.Fatal("the session has no id")
		}

		// /new: the carried-over tool pointers are re-attached to the new binding,
		// so they keep reading the applied generation.
		if _, err := h.NewSession(ctx); err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		if got := h.Snapshot().Session.ID; got == sessionID {
			t.Fatalf("NewSession left the host on %q", got)
		}
		newRefused := g16SubmitAndWaitTool(t, hh, log, "look at the picture")
		if gotImage, text := g16HasImage(newRefused); gotImage {
			t.Fatalf("view_image in the new session returned an image block on a text-only model: %q", text)
		}
		if _, err := h.SetModel(ctx, visionModel); err != nil {
			t.Fatalf("SetModel(%q) after /new: %v", visionModel, err)
		}
		newAllowed := g16SubmitAndWaitTool(t, hh, log, "look again")
		if gotImage, text := g16HasImage(newAllowed); !gotImage {
			t.Fatalf("view_image in the new session after the switch returned no image block: %q", text)
		}

		// /resume: same contract on the resumed binding. Go back to the text-only
		// model first so the round trip starts from a refusal.
		if _, err := h.SetModel(ctx, textModel); err != nil {
			t.Fatalf("SetModel(%q): %v", textModel, err)
		}
		if _, err := h.Resume(ctx, sessionID); err != nil {
			t.Fatalf("Resume(%q): %v", sessionID, err)
		}
		if got := h.Snapshot().Session.ID; got != sessionID {
			t.Fatalf("Resume left the host on %q, want %q", got, sessionID)
		}
		resumedRefused := g16SubmitAndWaitTool(t, hh, log, "look at the picture")
		if gotImage, text := g16HasImage(resumedRefused); gotImage {
			t.Fatalf("view_image in the resumed session returned an image block on a text-only model: %q", text)
		}
		if _, err := h.SetModel(ctx, visionModel); err != nil {
			t.Fatalf("SetModel(%q) after /resume: %v", visionModel, err)
		}
		resumedAllowed := g16SubmitAndWaitTool(t, hh, log, "look again")
		if gotImage, text := g16HasImage(resumedAllowed); !gotImage {
			t.Fatalf("view_image in the resumed session after the switch returned no image block: %q", text)
		}
	})
}

// TestG16_ComposePrompt pins the composed prompt's report: a selection that
// resolved is listed in Used and expanded inline, one that matched nothing (a
// skill removed by a reload) is listed in Missing and skipped.
func TestG16_ComposePrompt(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	skills := []*runtime.Skill{
		{Frontmatter: runtime.SkillFrontmatter{Name: "review", Description: "review a change"}, Body: "Review $1 against ${2:-main}."},
		{Frontmatter: runtime.SkillFrontmatter{Name: "note", Description: "write a note"}, Body: "NOTE BODY"},
	}
	h, err := New(Spec{Model: "test-model", ProviderName: "test-provider", Skills: skills}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })

	t.Run("a known selection expands inline", func(t *testing.T) {
		out, err := h.ComposePrompt("please review", []SkillSelection{{Name: "review", Args: []string{"diff", "dev"}}})
		if err != nil {
			t.Fatalf("ComposePrompt: %v", err)
		}
		if len(out.Used) != 1 || out.Used[0] != "review" {
			t.Errorf("Used = %v, want [review]", out.Used)
		}
		if len(out.Missing) != 0 {
			t.Errorf("Missing = %v, want none", out.Missing)
		}
		if !strings.Contains(out.Prompt, `<skill name="review" args="diff dev">`) {
			t.Errorf("the skill block lost its name or arguments:\n%s", out.Prompt)
		}
		if !strings.Contains(out.Prompt, "Review diff against dev.") {
			t.Errorf("the body was not expanded with the arguments:\n%s", out.Prompt)
		}
		if !strings.HasSuffix(out.Prompt, "please review") {
			t.Errorf("the operator's prompt is not at the end:\n%s", out.Prompt)
		}
	})

	t.Run("an unknown selection is reported and skipped", func(t *testing.T) {
		out, err := h.ComposePrompt("say hi", []SkillSelection{{Name: "gone"}})
		if err != nil {
			t.Fatalf("ComposePrompt: %v", err)
		}
		if len(out.Used) != 0 {
			t.Errorf("Used = %v, want none", out.Used)
		}
		if len(out.Missing) != 1 || out.Missing[0] != "gone" {
			t.Errorf("Missing = %v, want [gone]", out.Missing)
		}
		// Nothing usable: the prompt comes back untouched, with no skill preamble.
		if out.Prompt != "say hi" {
			t.Errorf("Prompt = %q, want the raw prompt unchanged", out.Prompt)
		}
	})

	t.Run("a mixed selection reports both", func(t *testing.T) {
		out, err := h.ComposePrompt("go", []SkillSelection{{Name: "note"}, {Name: "gone"}})
		if err != nil {
			t.Fatalf("ComposePrompt: %v", err)
		}
		if len(out.Used) != 1 || out.Used[0] != "note" {
			t.Errorf("Used = %v, want [note]", out.Used)
		}
		if len(out.Missing) != 1 || out.Missing[0] != "gone" {
			t.Errorf("Missing = %v, want [gone]", out.Missing)
		}
		if !strings.Contains(out.Prompt, "NOTE BODY") {
			t.Errorf("the usable skill was not expanded:\n%s", out.Prompt)
		}
	})

	t.Run("no selection leaves the prompt alone", func(t *testing.T) {
		out, err := h.ComposePrompt("plain", nil)
		if err != nil {
			t.Fatalf("ComposePrompt: %v", err)
		}
		if out.Prompt != "plain" || len(out.Used) != 0 || len(out.Missing) != 0 {
			t.Errorf("ComposePrompt(nil) = %+v, want the prompt unchanged and no report", out)
		}
	})

	// The lookup is case-insensitive, like /skill <name>.
	if out, err := h.ComposePrompt("x", []SkillSelection{{Name: "REVIEW"}}); err != nil {
		t.Fatalf("ComposePrompt: %v", err)
	} else if len(out.Used) != 1 {
		t.Errorf("Used = %v for a differently-cased name, want [review]", out.Used)
	}
}

// TestG16_SessionView pins the replayed view against the snapshot it carries:
// both are value copies of the same instant, the history is the front-end's own
// copy, and the strict admission refuses the states where the message list is
// not the host's to hand out.
func TestG16_SessionView(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	prov := &blockingProvider{started: make(chan struct{})}
	h, err := New(Spec{
		Model:        "test-model",
		ProviderName: "test-provider",
		Provider:     prov,
		Reloader:     newFakeReloader(),
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	hh := h.(*agentHost)
	ctx := context.Background()

	t.Run("the view agrees with the snapshot", func(t *testing.T) {
		view, err := h.SessionView()
		if err != nil {
			t.Fatalf("SessionView: %v", err)
		}
		snap := h.Snapshot()
		if view.Snapshot.Operation != snap.Operation {
			t.Errorf("view.Snapshot.Operation = %q, want %q", view.Snapshot.Operation, snap.Operation)
		}
		if view.Snapshot.Model != snap.Model {
			t.Errorf("view.Snapshot.Model = %+v, want %+v", view.Snapshot.Model, snap.Model)
		}
		if view.Snapshot.Session != snap.Session {
			t.Errorf("view.Snapshot.Session = %+v, want %+v", view.Snapshot.Session, snap.Session)
		}
		if view.Snapshot.Session.ID == "" {
			t.Error("the view's snapshot carries no session id")
		}
		// A value copy: mutating the view cannot move the host's published state.
		view.Snapshot.Operation = OpPrompt
		view.Snapshot.Model.ID = "tampered"
		if again, _ := h.SessionView(); again.Snapshot.Operation != snap.Operation || again.Snapshot.Model.ID != snap.Model.ID {
			t.Error("mutating a returned SessionView changed the host's snapshot")
		}
	})

	t.Run("the history is the front-end's own copy", func(t *testing.T) {
		if _, err := h.Submit(ctx, SubmitRequest{Raw: "hello"}); err != nil {
			t.Fatalf("Submit: %v", err)
		}
		select {
		case <-prov.started:
		case <-time.After(10 * time.Second):
			t.Fatal("the run never reached the provider")
		}
		// Mid-run the message list belongs to the pump: the strict admission
		// refuses rather than handing out a list that is being appended to.
		if _, err := h.SessionView(); !isErr(err, ErrBusy) {
			t.Fatalf("SessionView during a run = %v, want ErrBusy", err)
		}
		if !h.Cancel() {
			t.Fatal("Cancel() = false with a run in flight")
		}
		waitFor(t, "the run to settle", func() bool { return hh.activeRunID() == "" })

		view, err := h.SessionView()
		if err != nil {
			t.Fatalf("SessionView after the run: %v", err)
		}
		if len(view.History) == 0 {
			t.Fatal("SessionView returned an empty history after a run")
		}
		hh.stateMu.Lock()
		wantLen := len(hh.binding.agentCtx.Messages)
		hh.stateMu.Unlock()
		if len(view.History) != wantLen {
			t.Fatalf("view.History has %d messages, want the %d in the context", len(view.History), wantLen)
		}
		// The replay is a deep copy: a front-end that keeps it while later runs
		// append must not see its copy change under it.
		first := view.History[0]
		switch v := first.(type) {
		case agentcore.UserMessage:
			if len(v.Content) > 0 {
				v.Content[0] = agentcore.NewTextContent("tampered")
			}
		case agentcore.AssistantMessage:
			if len(v.Content) > 0 {
				v.Content[0] = agentcore.NewTextContent("tampered")
			}
		}
		view.History[0] = agentcore.UserMessage{RoleField: agentcore.RoleUser}
		again, err := h.SessionView()
		if err != nil {
			t.Fatalf("SessionView again: %v", err)
		}
		if text := agentcore.ContentToText(again.History[0].(agentcore.UserMessage).Content); text == "tampered" {
			t.Error("SessionView.History aliases the host's message list")
		}
	})
}

// TestG16_FetchModels pins the fetched catalog: it lands in the desired
// generation as []ModelChoice with the provider and the label filled at write
// time, it leads the picker's catalog, and a fetched id switches on the gateway
// that served it.
func TestG16_FetchModels(t *testing.T) {
	const providerName = "p4-gw"

	t.Setenv("PIGO_HOME", t.TempDir())
	srv := newP4Server(t)
	srv.setFetched([]string{"p4-fetched-a", "p4-fetched-b"})
	p4Gateway(t, providerName, srv.baseURL(), []p4Model{{id: "p4-local"}})
	h, err := New(Spec{
		Model:        "p4-local",
		ProviderName: providerName,
		APIKey:       "test-key",
		BaseURL:      srv.baseURL(),
		Provider:     p4Driver(srv.baseURL()),
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	hh := h.(*agentHost)
	ctx := context.Background()

	if got := hh.desired.Load().Fetched; len(got) != 0 {
		t.Fatalf("desired.Fetched = %+v before a fetch, want none", got)
	}

	res, err := h.FetchModels(ctx)
	if err != nil {
		t.Fatalf("FetchModels: %v", err)
	}
	if !strings.Contains(res.Text, "fetched 2 models") {
		t.Errorf("FetchResult.Text = %q, want it to report the two ids", res.Text)
	}
	if len(res.Models) != 2 {
		t.Errorf("FetchResult.Models = %+v, want the two fetched choices", res.Models)
	}

	// The catalog is written to the desired generation with the provider and the
	// label already filled in, so a later /models read and the fetched-id check
	// cannot disagree.
	fetched := hh.desired.Load().Fetched
	if len(fetched) != 2 {
		t.Fatalf("desired.Fetched = %+v, want 2 choices", fetched)
	}
	if fetched[0].ID != "p4-fetched-a" || fetched[1].ID != "p4-fetched-b" {
		t.Errorf("desired.Fetched ids = %+v, want the endpoint's catalog in order", fetched)
	}
	for _, c := range fetched {
		if c.Provider != providerName {
			t.Errorf("desired.Fetched[%q].Provider = %q, want %q", c.ID, c.Provider, providerName)
		}
		if c.Label != c.ID+"  (fetched)" {
			t.Errorf("desired.Fetched[%q].Label = %q, want the fetched label", c.ID, c.Label)
		}
	}

	// The picker's catalog leads with the fetched ids.
	choices, err := h.ListModels(ctx)
	if err != nil {
		t.Fatalf("ListModels: %v", err)
	}
	if len(choices) < 2 || choices[0].ID != "p4-fetched-a" || choices[1].ID != "p4-fetched-b" {
		t.Fatalf("ListModels = %+v, want the fetched ids first", choices[:min(len(choices), 3)])
	}

	// A fetched id stays on the gateway that served it rather than being routed by
	// the model-name heuristics.
	switched, err := h.SetModel(ctx, "p4-fetched-b")
	if err != nil {
		t.Fatalf("SetModel(fetched): %v", err)
	}
	if !strings.Contains(switched.Text, "from fetched catalog") {
		t.Errorf("SetModel text = %q, want it to name the fetched catalog", switched.Text)
	}
	if !strings.Contains(switched.Text, providerName) {
		t.Errorf("SetModel text = %q, want it to stay on %q", switched.Text, providerName)
	}
	pending := switched.Snapshot.Pending
	if pending == nil || pending.ID != "p4-fetched-b" {
		t.Fatalf("Snapshot.Pending = %+v, want the fetched id", pending)
	}
	if pending.Provider != providerName {
		t.Errorf("Pending.Provider = %q, want %q", pending.Provider, providerName)
	}

	// A fetch needs the session to itself: in a run it is refused and changes
	// nothing (the refusal is also the G10 cell, asserted here for the setter).
	prov := &blockingProvider{started: make(chan struct{})}
	h2, err := New(Spec{
		Model:        "p4-local",
		ProviderName: providerName,
		APIKey:       "test-key",
		BaseURL:      srv.baseURL(),
		Provider:     prov,
	}, nil)
	if err != nil {
		t.Fatalf("New (second host): %v", err)
	}
	t.Cleanup(func() { _ = h2.Close(context.Background()) })
	hh2 := h2.(*agentHost)
	if _, err := h2.Submit(ctx, SubmitRequest{Raw: "go"}); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	select {
	case <-prov.started:
	case <-time.After(10 * time.Second):
		t.Fatal("the run never reached the provider")
	}
	if _, err := h2.FetchModels(ctx); !isErr(err, ErrBusy) {
		t.Fatalf("FetchModels during a run = %v, want ErrBusy", err)
	}
	if got := hh2.desired.Load().Fetched; len(got) != 0 {
		t.Errorf("desired.Fetched = %+v after a refused fetch, want it unchanged", got)
	}
}
