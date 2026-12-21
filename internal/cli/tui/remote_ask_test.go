package tui

// This file pins TC-TUI-008 (spec-host-standard-interface §10.10 "Ask 面板",
// §7.2, P7 exit criterion "权限弹层/Ask 远程往返"): a question tool call over the
// remote stack must reach the TUI through the ask.request reverse request, the
// TUI must show the question, the operator's answer must travel back to the
// blocked tool call, and the tool's result must reach the provider's next model
// request. The run then has to finish cleanly and show the final answer.
//
// Both remote transports (socket and HTTP + SSE) are exercised, mirroring
// TestTUIRemotePermissionPrompt. Everything here is production code except the
// provider script and the tool set: the host (hostserver + hostmanager +
// hosthttp), its reverse-request routing into the owner's control stream, the
// hostclient transport, the hostremote adapter (Prompter wired from
// OperatorChannels.Prompter), the model's own ask reader/panel and the real
// question tool (internal/agenttool.QuestionTool).

import (
	"context"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/agenttool"
	"github.com/roberChen/pigo/internal/hostremote"
)

// remoteAskScript is the two-turn script: the model calls the real question tool
// with one menu question, then answers with the chosen database.
func remoteAskScript() []tuiTurn {
	return []tuiTurn{
		tuiToolTurn("q1", "question", map[string]any{
			"questions": []map[string]any{{
				"question": "Which database?",
				"options":  []string{"postgres", "sqlite"},
			}},
		}),
		tuiTextTurn("using ", "postgres"),
	}
}

// TestTUIRemoteAskRoundTrip is TC-TUI-008 over both remote transports: the
// question tool blocks on the host, the ask.request reverse request travels to
// the operator's TUI, the panel shows the question, the operator picks option 1
// and confirms the review, the tool receives the answer and the model's next
// request carries it as a tool result.
func TestTUIRemoteAskRoundTrip(t *testing.T) {
	for _, transport := range []tuiTransport{tuiSocketTransport, tuiHTTPTransport} {
		t.Run(string(transport), func(t *testing.T) {
			cwd := t.TempDir()
			home := t.TempDir()
			t.Setenv("PIGO_HOME", home)

			factory := &tuiHostFactory{
				newProvider: func() *tuiScriptProvider { return &tuiScriptProvider{turns: remoteAskScript()} },
				tools: func(string) []agentcore.AgentTool {
					return []agentcore.AgentTool{&agenttool.QuestionTool{}}
				},
			}
			fixture := startTUIHost(t, factory, cwd, home, transport == tuiHTTPTransport)

			// The operator channels are the ones `pigo attach --tui` builds: the
			// adapter answers ask.request through channels.Prompter() and the model
			// reads the same channels, so the question reaches the panel on the
			// production path rather than through a fake.
			channels := NewOperatorChannels()
			client := fixture.connect(t, transport)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			h, err := hostremote.Open(ctx, hostremote.Options{
				Client:   client,
				Cwd:      cwd,
				Prompter: channels.Prompter(),
				Approver: channels.Approver(),
			})
			if err != nil {
				t.Fatalf("hostremote.Open (%s): %v", transport, err)
			}
			t.Cleanup(func() {
				cctx, ccancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer ccancel()
				_ = h.Close(cctx)
			})

			m := newRemoteTUIModel(t, h, channels)
			prov := factory.provider()
			if m.askCh == nil || m.permCh == nil {
				t.Fatal("the model was not bound to the operator channels the adapter answers through")
			}

			m = submitPrompt(t, m, "set up the database")
			askCh := armAsk(m)
			deadline := time.After(tuiRemotePromptTimeout)

			var asked []agentcore.AskQuestion
			sawPanel := false
			var sawReview bool
			sawCleanDone := false
			var events []agenthost.Event

		run:
			for {
				select {
				case ev, ok := <-m.h.Events():
					if !ok {
						t.Fatalf("host event channel closed before Done (frames: %v)", describeHostEvents(events))
					}
					events = append(events, ev)
					next, _ := updateModel(t, m, hostEventMsg{ev: ev})
					m = next
					if done, isDone := ev.(agenthost.Done); isDone {
						// "The run ended cleanly" is asserted here rather than
						// inferred from a Done arriving at all: a Done that carries
						// an error is the host reporting a failed turn, and every
						// check below would still pass over it.
						if done.Err != nil {
							t.Fatalf("the run ended with an error Done: %v (frames: %v)", done.Err, describeHostEvents(events))
						}
						sawCleanDone = true
						break run
					}

				case msg := <-askCh:
					askCh = nil
					qm, ok := msg.(questionAskedMsg)
					if !ok {
						t.Fatalf("the operator channel delivered %T, want a question request", msg)
					}
					if len(qm.questions) != 1 {
						t.Fatalf("ask batch = %+v, want the one question the tool asked", qm.questions)
					}
					asked = append(asked, qm.questions...)
					next, _ := updateModel(t, m, msg)
					m = next
					if m.ask == nil {
						t.Fatalf("the ask panel did not open for %+v", qm.questions)
					}
					panel := screenTextOf(m)
					for _, want := range []string{"Which database?", "1) postgres", "2) sqlite", "Enter review"} {
						if !hasText(panel, want) {
							t.Fatalf("the ask panel does not show %q:\n%s", want, panel)
						}
					}

					// Pick option 1 and go to the review screen. Nothing is released to
					// the blocked tool yet, so the run still has made one provider call.
					m = apply(t, m, tea.KeyPressMsg{Code: '1', Text: "1"})
					m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
					if m.ask == nil || m.ask.stage != askStageReviewing {
						t.Fatalf("Enter should reach the review stage, ask=%+v", m.ask)
					}
					review := screenTextOf(m)
					if !hasText(review, "→ postgres") {
						t.Fatalf("the review screen does not show the chosen answer:\n%s", review)
					}
					if n := prov.requestCount(); n != 1 {
						t.Fatalf("provider calls while the ask is pending = %d, want 1 (the question tool must block)", n)
					}
					sawReview = true

					// Confirm the review: this submits the answers to the blocked tool.
					m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
					if m.ask != nil {
						t.Fatal("the ask panel should close once the review is submitted")
					}
					sawPanel = true
					// submitAnswers re-arms waitAsk through the returned Cmd, which the
					// manual driver discards; mirror the Bubble Tea loop by arming it here.
					askCh = armAsk(m)

				case <-deadline:
					t.Fatalf("the remote ask run did not finish within %s (frames: %v)",
						tuiRemotePromptTimeout, describeHostEvents(events))
				}
			}

			if !sawCleanDone {
				t.Fatalf("the run never reported a clean Done (frames: %v)", describeHostEvents(events))
			}
			if !sawPanel || !sawReview {
				t.Fatalf("the ask panel/review never appeared (panel=%v review=%v, frames: %v)",
					sawPanel, sawReview, describeHostEvents(events))
			}
			if len(asked) != 1 || asked[0].Question != "Which database?" {
				t.Fatalf("asked questions = %+v, want the one the question tool sent", asked)
			}
			if got := strings.Join(asked[0].Options, ","); got != "postgres,sqlite" {
				t.Fatalf("asked options = %q, want postgres,sqlite", got)
			}

			// The tool received the operator's answer and the model's next request
			// carried it back as a tool result.
			if n := prov.requestCount(); n != 2 {
				t.Fatalf("provider calls = %d, want 2 (question tool turn + final answer)", n)
			}
			results := prov.toolResultTexts()
			if len(results) != 1 {
				t.Fatalf("tool results shown to the model = %d, want 1 (the answered question): %q", len(results), results)
			}
			for _, want := range []string{"The user answered: postgres", "Which database?"} {
				if !strings.Contains(results[0], want) {
					t.Fatalf("the question tool's result = %q, want it to contain %q", results[0], want)
				}
			}

			// The run ended cleanly and the transcript shows the final answer and
			// the finished question tool card.
			if m.running {
				t.Error("model still running after Done")
			}
			if m.ask != nil {
				t.Errorf("the ask panel outlived the run: %+v", m.ask)
			}
			if m.permission != nil {
				t.Errorf("a permission panel outlived the run: %+v", m.permission)
			}
			requireTranscriptContains(t, m, "using postgres")
			card, ok := m.toolCards["q1"]
			if !ok {
				t.Fatal("the question tool card is missing from the model")
			}
			if card.name != "question" {
				t.Errorf("question tool card name = %q, want question", card.name)
			}
			if card.state != cardSuccess {
				t.Errorf("question tool card state = %v, want success", card.state)
			}
		})
	}
}
