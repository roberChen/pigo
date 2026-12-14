package agenthost

// Tests for G19's host half (spec-tui-host-split §9): the skill projection and
// the trust projection are *equivalent* projections, not approximations of the
// runtime values they replace.
//
// Two things are pinned. First, a SkillRef carries exactly what the runtime's
// own skill would answer — its name, description, built-in flag and, above all,
// the parameter hint a picker advertises — so a front-end that reads the
// projection cannot show something the /skill <name> form would contradict.
// Second, SkillDetail (the on-demand body + argument slots) agrees with the
// runtime's parser, because the argument form's fields are built from it.
//
// The trust half is the pair of fixtures the spec requires: a malformed store
// disables trust (nil manager) while a missing file is a usable empty manager.
// Enabled is NOT the negation of Found — the two answer different questions —
// which is why both fixtures are asserted: one alone would pass with `Enabled =
// !Found`.

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/builtinskills"
	"github.com/roberChen/pigo/internal/cli/run"
	"github.com/roberChen/pigo/internal/runtime"
	"github.com/roberChen/pigo/internal/trust"
)

// g19Skills is the fixture catalog: a disk skill with two argument slots (one
// defaulted), a skill with no slots, a manual-only skill and a built-in one.
func g19Skills() []*runtime.Skill {
	return []*runtime.Skill{
		{
			Frontmatter: runtime.SkillFrontmatter{Name: "review", Description: "review a change"},
			Body:        "Review $1 against ${2:-main} and then $@.",
			Path:        "/tmp/skills/review/SKILL.md",
		},
		{
			Frontmatter: runtime.SkillFrontmatter{Name: "note", Description: "write a note\nsecond line"},
			Body:        "NOTE BODY",
			Path:        "/tmp/skills/note/SKILL.md",
		},
		{
			Frontmatter: runtime.SkillFrontmatter{Name: "manual-only", Description: "only when asked", DisableModelInvocation: true},
			Body:        "MANUAL BODY",
			Path:        "/tmp/skills/manual/SKILL.md",
		},
		{
			Frontmatter: runtime.SkillFrontmatter{Name: "pigorc", Description: "configure pigo"},
			Body:        "PIGORC BODY",
			Path:        builtinskills.VirtualPath("pigorc", "SKILL.md"),
		},
	}
}

// newG19Host builds a host over g19Skills in a private PIGO_HOME.
func newG19Host(t *testing.T) *agentHost {
	t.Helper()
	t.Setenv("PIGO_HOME", t.TempDir())
	h, err := New(Spec{
		Model:        "test-model",
		ProviderName: "test-provider",
		Skills:       g19Skills(),
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	return h.(*agentHost)
}

// TestG19_Host pins the two projections a front-end reads: the skill list with
// its frozen hints, and the directory-trust triple.
func TestG19_Host(t *testing.T) {
	t.Run("SkillRef carries the runtime skill's hint", func(t *testing.T) {
		h := newG19Host(t)
		refs := h.ListSkills()
		raw := g19Skills()
		if len(refs) != len(raw) {
			t.Fatalf("ListSkills returned %d refs, want %d", len(refs), len(raw))
		}
		for i, want := range raw {
			got := refs[i]
			if got.Name != want.Frontmatter.Name {
				t.Errorf("refs[%d].Name = %q, want %q", i, got.Name, want.Frontmatter.Name)
			}
			if got.Description != want.Frontmatter.Description {
				t.Errorf("refs[%d].Description = %q, want %q", i, got.Description, want.Frontmatter.Description)
			}
			// The hint is the runtime's own answer, not a re-derivation: the
			// picker row and the argument form must advertise the same slots.
			if hint := want.ParamHint(); got.Hint != hint {
				t.Errorf("refs[%d] (%s).Hint = %q, want (*runtime.Skill).ParamHint() = %q",
					i, got.Name, got.Hint, hint)
			}
			if wantBuiltin := builtinskills.IsVirtual(want.Path); got.Builtin != wantBuiltin {
				t.Errorf("refs[%d] (%s).Builtin = %v, want IsVirtual(%q) = %v",
					i, got.Name, got.Builtin, want.Path, wantBuiltin)
			}
			if got.DisableModelInvocation != want.Frontmatter.DisableModelInvocation {
				t.Errorf("refs[%d] (%s).DisableModelInvocation = %v, want %v",
					i, got.Name, got.DisableModelInvocation, want.Frontmatter.DisableModelInvocation)
			}
		}
		// Snapshot.Skills is the same projection: one source, never two.
		if snap := h.Snapshot().Skills; !reflect.DeepEqual(snap, refs) {
			t.Errorf("Snapshot.Skills = %+v\nwant ListSkills() = %+v", snap, refs)
		}
		// The hint is not empty for a skill that declares slots — otherwise the
		// assertion above would pass on a projection that dropped it.
		if refs[0].Hint == "" {
			t.Error("the fixture skill with $1/${2:-main} has an empty Hint")
		}
	})

	t.Run("trust: a malformed store disables trust", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("PIGO_HOME", home)
		// A present-but-broken store is a hard error for the manager, which the
		// host turns into "no manager" rather than a failed launch.
		if err := os.WriteFile(filepath.Join(home, "trust.json"), []byte("{not a map"), 0o600); err != nil {
			t.Fatalf("write trust.json: %v", err)
		}
		h, err := New(Spec{Model: "test-model", ProviderName: "test-provider"}, nil)
		if err != nil {
			t.Fatalf("New with a broken trust store = %v, want a host with trust disabled", err)
		}
		t.Cleanup(func() { _ = h.Close(context.Background()) })
		hh := h.(*agentHost)
		if hh.trust != nil {
			t.Fatal("the host kept a trust manager after NewManager failed")
		}
		want := TrustInfo{Enabled: false, Found: false, Decision: trust.Undecided}
		if got := h.Snapshot().Trust; got != want {
			t.Fatalf("Snapshot.Trust with a malformed store = %+v, want %+v", got, want)
		}
	})

	t.Run("trust: a missing store is an empty enabled manager", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("PIGO_HOME", home)
		// No trust.json at all: the manager starts empty (a missing file is not an
		// error) and simply knows no decision for this directory.
		h, err := New(Spec{Model: "test-model", ProviderName: "test-provider"}, nil)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() { _ = h.Close(context.Background()) })
		hh := h.(*agentHost)
		if hh.trust == nil {
			t.Fatal("the host disabled trust although no store file existed")
		}
		// Enabled and Found answer different questions: trust is on, and it has no
		// decision to report for this directory yet.
		want := TrustInfo{Enabled: true, Found: false, Decision: trust.Undecided}
		if got := h.Snapshot().Trust; got != want {
			t.Fatalf("Snapshot.Trust with no store = %+v, want %+v", got, want)
		}
	})

	t.Run("trust: a saved decision is projected with Found", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("PIGO_HOME", home)
		cwd, err := os.Getwd()
		if err != nil {
			t.Fatalf("Getwd: %v", err)
		}
		mgr, err := trust.NewManager(filepath.Join(home, "trust.json"))
		if err != nil {
			t.Fatalf("trust.NewManager: %v", err)
		}
		if err := mgr.SetDecision(cwd, trust.Untrusted); err != nil {
			t.Fatalf("SetDecision: %v", err)
		}
		h, err := New(Spec{Model: "test-model", ProviderName: "test-provider"}, nil)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() { _ = h.Close(context.Background()) })
		got := h.Snapshot().Trust
		if !got.Enabled || !got.Found || got.Decision != trust.Untrusted {
			t.Fatalf("Snapshot.Trust for an untrusted directory = %+v, want {true true untrusted}", got)
		}
	})
}

// TestG19_SkillDetail pins the on-demand skill value: the body and the argument
// slots a snapshot deliberately does not carry. It is what the /skill argument
// form builds its fields from, so it must agree with the runtime's own parser
// slot for slot.
func TestG19_SkillDetail(t *testing.T) {
	h := newG19Host(t)
	raw := g19Skills()
	refs := h.ListSkills()

	for i, want := range raw {
		t.Run(want.Frontmatter.Name, func(t *testing.T) {
			got, ok := h.SkillDetail(want.Frontmatter.Name)
			if !ok {
				t.Fatalf("SkillDetail(%q) = false, want the skill", want.Frontmatter.Name)
			}
			if got.Body != want.Body {
				t.Errorf("Body = %q, want %q", got.Body, want.Body)
			}
			// The embedded projection is the same value ListSkills returns: a
			// detail view and a picker row can never disagree.
			if got.SkillRef != refs[i] {
				t.Errorf("SkillDetail.SkillRef = %+v, want the ListSkills entry %+v", got.SkillRef, refs[i])
			}
			// The slots are the runtime's parse of the same body.
			wantParams := runtime.SkillParams(want.Body)
			if len(got.Params) != len(wantParams) {
				t.Fatalf("Params = %+v, want %d slots from runtime.SkillParams", got.Params, len(wantParams))
			}
			for j, wp := range wantParams {
				gp := got.Params[j]
				if gp.Index != wp.Index || gp.Rest != wp.Rest || gp.Default != wp.Default {
					t.Errorf("Params[%d] = %+v, want %+v", j, gp, wp)
				}
				if gp.Syntax() != wp.Syntax() {
					t.Errorf("Params[%d].Syntax() = %q, want %q", j, gp.Syntax(), wp.Syntax())
				}
			}
		})
	}

	// The fixture's two-slot skill really does expose both slots, so the loop
	// above cannot pass on an empty parameter list.
	review, ok := h.SkillDetail("review")
	if !ok {
		t.Fatal("SkillDetail(review) = false")
	}
	if len(review.Params) != 3 {
		t.Fatalf("SkillDetail(review).Params = %+v, want three slots ($1, ${2:-main}, $@)", review.Params)
	}
	if review.Params[0].Index != 1 || review.Params[0].Rest || review.Params[1].Default != "main" {
		t.Errorf("review slots = %+v, want $1 then ${2:-main}", review.Params)
	}
	if !review.Params[2].Rest {
		t.Errorf("review slots = %+v, want the last one to be the rest slot", review.Params)
	}

	// A built-in skill is marked as one, so the argument form renders it the way
	// the picker does.
	pigorc, ok := h.SkillDetail("pigorc")
	if !ok {
		t.Fatal("SkillDetail(pigorc) = false")
	}
	if !pigorc.Builtin {
		t.Error("SkillDetail(pigorc).Builtin = false, want true for a pigo:// skill")
	}

	// The lookup is case-insensitive, like the shared registry's /skill <name>.
	if _, ok := h.SkillDetail("REVIEW"); !ok {
		t.Error("SkillDetail(REVIEW) = false, want the case-insensitive match")
	}
	// An unknown name is a miss, not an empty value with ok=true.
	if _, ok := h.SkillDetail("no-such-skill"); ok {
		t.Error("SkillDetail(no-such-skill) = true, want false")
	}

	// The composed prompt is the other consumer of the same skills: a known
	// selection expands and an unknown one is reported, so a chip that outlived a
	// reload is visible instead of silently dropped.
	composed, err := h.ComposePrompt("do it", []SkillSelection{{Name: "review", Args: []string{"diff"}}})
	if err != nil {
		t.Fatalf("ComposePrompt: %v", err)
	}
	if len(composed.Used) != 1 || composed.Used[0] != "review" {
		t.Errorf("ComposedPrompt.Used = %v, want [review]", composed.Used)
	}
	if !strings.Contains(composed.Prompt, `name="review"`) || !strings.Contains(composed.Prompt, "Review diff against main") {
		t.Errorf("ComposedPrompt.Prompt did not expand the skill with its arguments:\n%s", composed.Prompt)
	}

	// A reload reports the skills it installed as the same full value: a body and
	// the argument slots, matching SkillDetail lookup for lookup. A summary that
	// carried only the projection would reopen an argument form with no fields.
	t.Run("a reload reports the same full skill value", func(t *testing.T) {
		t.Setenv("PIGO_HOME", t.TempDir())
		r := newFakeReloader()
		r.setOutcome(ReloadOutcome{
			Env:     run.Env{Skills: g19Skills()},
			Summary: []string{"reloaded"},
		}, nil)
		h2, err := New(Spec{
			Model:        "test-model",
			ProviderName: "test-provider",
			Skills:       g19Skills(),
			Reloader:     r,
		}, nil)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() { _ = h2.Close(context.Background()) })

		res, err := h2.Reload(context.Background())
		if err != nil {
			t.Fatalf("Reload: %v", err)
		}
		want := g19Skills()
		if len(res.Skills) != len(want) {
			t.Fatalf("ReloadResult.Skills has %d entries, want %d", len(res.Skills), len(want))
		}
		for i, raw := range want {
			got := res.Skills[i]
			detail, ok := h2.SkillDetail(raw.Frontmatter.Name)
			if !ok {
				t.Fatalf("SkillDetail(%q) = false after the reload", raw.Frontmatter.Name)
			}
			if got.SkillRef != detail.SkillRef {
				t.Errorf("ReloadResult.Skills[%d].SkillRef = %+v, want %+v", i, got.SkillRef, detail.SkillRef)
			}
			if got.Body != detail.Body {
				t.Errorf("ReloadResult.Skills[%d].Body = %q, want %q", i, got.Body, detail.Body)
			}
			if !reflect.DeepEqual(got.Params, detail.Params) {
				t.Errorf("ReloadResult.Skills[%d].Params = %+v, want %+v", i, got.Params, detail.Params)
			}
			if got.Params == nil && len(runtime.SkillParams(raw.Body)) > 0 {
				t.Errorf("ReloadResult.Skills[%d] (%s) carries no Params although its body declares slots", i, got.Name)
			}
		}
		// The fixture's two-slot skill really does carry its slots through the
		// reload: without this the loop above could pass on nil == nil.
		if len(res.Skills[0].Params) != 3 {
			t.Errorf("ReloadResult.Skills[0] (review).Params = %+v, want the three slots", res.Skills[0].Params)
		}
	})
}

// TestG19_SkillListingEquivalence pins the one thing the two skill listings must
// share: their text. The exported SkillListing renders the []SkillRef projection a
// front-end holds, while the shared registry's /skill command still renders the
// raw []*runtime.Skill through the private skillListingRuntime — two functions
// because Go has no overloading, and two functions would be free to drift.
//
// Feeding the same catalog through both is what makes the drift a test failure
// instead of a report the operator reads differently in the REPL and the TUI.
// Colour is fixed off so the comparison is about the text and not about whether
// the test's stdout happens to be a terminal.
func TestG19_SkillListingEquivalence(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	// ui.Enabled() reads the environment and the terminal at call time, so the
	// setting above applies to both renderers within this test.

	raw := g19Skills()
	refs := projectSkills(raw)

	for _, tc := range []struct {
		name string
		raw  []*runtime.Skill
		refs []SkillRef
	}{
		{"the fixture catalog", raw, refs},
		{"an empty catalog", nil, nil},
		// One skill with no description and no slots: the "name only" row, where a
		// dropped field shows up as a trailing separator.
		{
			"a bare skill",
			[]*runtime.Skill{{Frontmatter: runtime.SkillFrontmatter{Name: "bare"}, Body: "BODY"}},
			[]SkillRef{{Name: "bare"}},
		},
		// The manual-only marker, which is appended to the name in both renderers.
		{
			"a manual-only skill",
			[]*runtime.Skill{{
				Frontmatter: runtime.SkillFrontmatter{Name: "manual", Description: "only when asked", DisableModelInvocation: true},
				Body:        "BODY",
			}},
			[]SkillRef{{Name: "manual", Description: "only when asked", DisableModelInvocation: true}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := skillListingRuntime(tc.raw)
			got := SkillListing(tc.refs)
			if got != want {
				t.Errorf("SkillListing and skillListingRuntime disagree\n--- SkillListing(SkillRef) ---\n%s\n--- skillListingRuntime([]*runtime.Skill) ---\n%s",
					got, want)
			}
			if got == "" {
				t.Error("both listings are empty: the comparison would pass on nothing")
			}
		})
	}

	// The fixture's own projection really does carry the fields the listing reads,
	// so the comparison above is not two empty renderings agreeing.
	if len(refs) != len(raw) || refs[0].Hint == "" || refs[3].Builtin != true {
		t.Fatalf("the fixture projection is not the catalog the listing renders: %+v", refs)
	}
	if !strings.Contains(SkillListing(refs), "review a change") {
		t.Errorf("SkillListing dropped the description:\n%s", SkillListing(refs))
	}
}
