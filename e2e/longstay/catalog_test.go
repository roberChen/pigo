package main

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
)

func TestSequenceAndStagesPreserveDependencies(t *testing.T) {
	old := currentProfile
	t.Cleanup(func() { currentProfile = old })
	currentProfile = profile{
		AvgToolCalls:  12,
		CallsPerStage: 3,
		Enabled: map[string]bool{
			"bash": true, "read": true,
			"schedule_create": true, "schedule_list": true, "schedule_delete": true,
		},
	}

	for n := 0; n < 40; n++ {
		token := "plan-token-" + string(rune(n+1))
		calls := sequence(token)
		if len(calls) != 12 {
			t.Fatalf("sequence(%q) has %d calls, want 12", token, len(calls))
		}
		for i, call := range calls {
			switch {
			case call.Name == "schedule_create":
				if i+2 >= len(calls) || calls[i+1].Name != "schedule_list" || calls[i+2].Name != "schedule_delete" {
					t.Fatalf("schedule group at %d is not atomic: %+v", i, calls)
				}
			case call.Name == "bash" && strings.Contains(call.Arguments, `"run_in_background":true`):
				if i+2 >= len(calls) || calls[i+1].Name != "kill_bash" || calls[i+2].Name != "bash_output" {
					t.Fatalf("background group at %d is not atomic: %+v", i, calls)
				}
			}
		}

		stages := planStages(token)
		if planRounds(token) != len(stages) {
			t.Fatalf("planRounds = %d, stages = %d", planRounds(token), len(stages))
		}
		var flattened []plannedCall
		for stageIndex, stage := range stages {
			if len(stage) == 0 || len(stage) > 3 {
				t.Fatalf("stage %d has %d calls", stageIndex, len(stage))
			}
			serial := false
			for _, call := range stage {
				if call.StageBreak {
					serial = true
				}
			}
			if serial && len(stage) != 1 {
				t.Fatalf("serial stage %d contains %d calls", stageIndex, len(stage))
			}
			planned := planFor(token, stageIndex, true)
			if len(planned.Calls) != len(stage) {
				t.Fatalf("planFor stage %d has %d calls, want %d", stageIndex, len(planned.Calls), len(stage))
			}
			for i := range stage {
				if planned.Calls[i].Name != stage[i].Name || planned.Calls[i].Arguments != stage[i].Arguments {
					t.Fatalf("planFor stage %d call %d differs from sequence", stageIndex, i)
				}
			}
			flattened = append(flattened, stage...)
		}
		if len(flattened) != len(calls) {
			t.Fatalf("flattened stages have %d calls, want %d", len(flattened), len(calls))
		}
		final := planFor(token, len(stages), true)
		if len(final.Calls) != 0 || final.Text != expectedFinalText(token, true) {
			t.Fatalf("unexpected final plan: %+v", final)
		}
	}
}

func TestConfigureProfileExpandsDependencyCompanions(t *testing.T) {
	old := currentProfile
	t.Cleanup(func() { currentProfile = old })
	cfg := Config{Tools: "kill_bash,bash_output,schedule_delete", AvgToolCalls: 6, CallsPerStage: 1}
	if err := configureProfile(cfg); err != nil {
		t.Fatalf("configureProfile: %v", err)
	}
	calls := sequence("companions")
	if len(calls) != 6 {
		t.Fatalf("sequence has %d calls, want 6", len(calls))
	}
	want := map[string]bool{
		"bash": false, "kill_bash": false, "bash_output": false,
		"schedule_create": false, "schedule_list": false, "schedule_delete": false,
	}
	for _, call := range calls {
		if _, ok := want[call.Name]; ok {
			want[call.Name] = true
		}
	}
	for name, found := range want {
		if !found {
			t.Errorf("dependency companion %q was not planned", name)
		}
	}
}

func TestBackgroundCommandForShell(t *testing.T) {
	lookPath := func(available ...string) func(string) (string, error) {
		return func(name string) (string, error) {
			for _, candidate := range available {
				if name == candidate {
					return name, nil
				}
			}
			return "", errors.New("not found")
		}
	}
	tests := []struct {
		name      string
		goos      string
		available []string
		want      string
	}{
		{name: "windows bash", goos: "windows", available: []string{"bash", "powershell"}, want: "echo JOB-MARKER && sleep 5"},
		{name: "windows powershell", goos: "windows", available: []string{"powershell"}, want: "Write-Output JOB-MARKER; Start-Sleep -Seconds 5"},
		{name: "windows cmd", goos: "windows", want: "echo JOB-MARKER && ping -n 6 127.0.0.1 >NUL"},
		{name: "linux", goos: "linux", want: "echo JOB-MARKER && sleep 5"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := backgroundCommandFor(test.goos, lookPath(test.available...)); got != test.want {
				t.Fatalf("backgroundCommandFor = %q, want %q", got, test.want)
			}
		})
	}
}

// TestWithCallDescriptionCoversPlannedCalls pins the description contract the
// host enforces at schema validation: every planned call for a tool that is not
// self-describing carries a non-empty `description`, while a self-describing
// tool's arguments are left untouched. A missing field makes the host reject the
// whole plan with "missing property 'description'", which longstay must never
// mistake for a host defect.
//
// The exemption list is agentcore's (agentcore.SelfDescribingTool), not a copy:
// TestWithCallDescriptionFollowsAgentcoreExemptions below pins that the harness
// asks production instead of keeping its own list.
func TestWithCallDescriptionCoversPlannedCalls(t *testing.T) {
	for name, spec := range catalog {
		args := spec.Arguments("desc-token")
		got := withCallDescription(spec.Name, args)
		var obj map[string]any
		if err := json.Unmarshal([]byte(got), &obj); err != nil {
			t.Fatalf("%s: wrapped arguments are not a JSON object: %v (%s)", name, err, got)
		}
		desc, hasDesc := obj["description"].(string)
		if agentcore.SelfDescribingTool(spec.Name) {
			if got != args {
				t.Errorf("%s: self-describing tool arguments were rewritten: %s -> %s", name, args, got)
			}
			continue
		}
		if !hasDesc || strings.TrimSpace(desc) == "" {
			t.Errorf("%s: wrapped arguments lack a description: %s", name, got)
		}
	}
}

// TestWithCallDescriptionEdgeCases covers the two shapes the injection must NOT
// touch: a task call that already carries its own `description`, and malformed
// or non-object arguments, which must fail loudly on the host rather than be
// silently rewritten.
func TestWithCallDescriptionEdgeCases(t *testing.T) {
	keep := `{"description":"mine","path":"notes.txt"}`
	if got := withCallDescription("read", keep); got != keep {
		t.Errorf("existing description overwritten: %s -> %s", keep, got)
	}
	for _, raw := range []string{`[]`, `not-json`} {
		if got := withCallDescription("read", raw); got != raw {
			t.Errorf("malformed arguments rewritten: %q -> %q", raw, got)
		}
	}
	if got := withCallDescription("read", `{}`); !strings.Contains(got, `"description"`) {
		t.Errorf("empty object not given a description: %s", got)
	}
}

// TestWithCallDescriptionFollowsAgentcoreExemptions pins the single source of
// truth for the exemption: for every tool name — in the catalog or not — the
// injection decision is agentcore.SelfDescribingTool's. A harness-private copy
// of the list that drifts from production makes the host reject the whole plan
// for a property its own schema never required, which is the false failure the
// injection exists to remove.
func TestWithCallDescriptionFollowsAgentcoreExemptions(t *testing.T) {
	const probe = `{"x":"1"}`
	names := []string{"read", "bash", "todo", "question", "bash_output", "task_output", "mcp__srv__query", "a_tool_added_next_year"}
	for _, spec := range catalog {
		names = append(names, spec.Name)
	}
	for _, name := range names {
		injected := withCallDescription(name, probe) != probe
		if injected == agentcore.SelfDescribingTool(name) {
			t.Errorf("%s: description injected=%v but agentcore.SelfDescribingTool=%v — the harness must ask production, not keep its own list",
				name, injected, agentcore.SelfDescribingTool(name))
		}
	}
}
