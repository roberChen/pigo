// This file implements the ACP question adapter (spec-acp-osc §3.10, §4.3): the
// Prompter that turns one question-tool batch into a single form-mode
// elicitation/create round trip and rebuilds the answers from the client's
// response.
//
// It is gated by the client capability negotiated in initialize: form
// elicitation is available only when clientCapabilities.elicitation exists and
// its `form` member is present and non-null ({} counts). Without it Ask returns
// the documented tool error — the question tool reports it to the model and the
// run continues, nothing blocks and the connection is untouched.
//
// The form is a flat object of q<i> string / array fields plus an optional
// q<i>_text free-text field, one answer per question in order, accept /
// decline / cancel, the protocol length caps on the message and every field,
// and an error for every malformed value shape (spec §3.10). The wire types are
// frozen in protocol.go.
package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/diag"
)

// errElicitationUnsupported is the exact error the question tool surfaces when
// the client did not declare form elicitation (spec §3.10, D7).
var errElicitationUnsupported = errors.New("this client does not support interactive questions (elicitation.form)")

// Elicitation form limits. The question tool already caps the batch at 10
// questions and each question at 8000 runes; these bound what a single form
// field/message carries.
const (
	maxElicitationFieldRunes = 4000
	maxElicitationMessage    = 16000
	maxElicitationOptions    = 20
)

// acpPrompter implements agenthost.Prompter for one ACP session.
type acpPrompter struct {
	sess *session
}

// Ask turns one question batch into an elicitation/create form (spec §3.10).
// Without client form support it fails immediately with the documented error
// without taking the interaction slot or touching the connection.
func (p *acpPrompter) Ask(ctx context.Context, req agentcore.AskRequest) (agentcore.AskResponse, error) {
	s := p.sess
	if s == nil || s.conn == nil {
		return agentcore.AskResponse{}, errors.New("acp: session is not connected")
	}
	if len(req.Questions) == 0 {
		return agentcore.AskResponse{}, nil
	}
	if !s.supportsElicitation() {
		return agentcore.AskResponse{}, errElicitationUnsupported
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := s.requireActiveRun(); err != nil {
		return agentcore.AskResponse{}, err
	}

	params := buildElicitationRequest(s.id, req)

	release, err := s.interaction.Acquire(ctx)
	if err != nil {
		return agentcore.AskResponse{}, fmt.Errorf("acp: question cancelled before it was sent: %w", err)
	}
	defer release()

	pctx, cancel := context.WithCancel(ctx)
	defer cancel()

	outID, wait, err := s.conn.BeginCall(MethodElicitationCreate, params)
	if err != nil {
		return agentcore.AskResponse{}, fmt.Errorf("acp: send elicitation/create: %w", err)
	}
	unregister := s.registerInteraction(outID, cancel)
	defer unregister()

	var resp CreateElicitationResponse
	if err := wait(pctx, &resp); err != nil {
		return agentcore.AskResponse{}, fmt.Errorf("acp: elicitation/create: %w", err)
	}
	switch resp.Action {
	case ElicitationActionAccept:
		answers, err := answersFromElicitation(req, resp)
		if err != nil {
			diag.Diagf("acp: session %s: malformed elicitation response: %v", s.id, err)
			return agentcore.AskResponse{}, fmt.Errorf("acp: elicitation response: %w", err)
		}
		return agentcore.AskResponse{Answers: answers}, nil
	case ElicitationActionDecline:
		return agentcore.AskResponse{}, errors.New("question: the user declined to answer")
	case ElicitationActionCancel:
		return agentcore.AskResponse{}, errors.New("question: the user cancelled the question")
	default:
		diag.Diagf("acp: session %s: elicitation response has unknown action %q", s.id, resp.Action)
		return agentcore.AskResponse{}, fmt.Errorf("acp: elicitation response has unknown action %q", resp.Action)
	}
}

// buildElicitationRequest renders one AskRequest into a single form-mode
// elicitation/create (spec §3.10): the numbered questions as the message and a
// flat schema of q<i> (string, enum or string array) plus q<i>_text fields.
func buildElicitationRequest(sessionID string, req agentcore.AskRequest) CreateElicitationRequest {
	var msg strings.Builder
	props := make(map[string]ElicitationProperty, len(req.Questions)*2)
	for i, q := range req.Questions {
		qid := fmt.Sprintf("q%d", i+1)
		title := truncateRunes(collapseInline(q.Question), maxElicitationFieldRunes)
		options := q.Options
		if len(options) > maxElicitationOptions {
			options = options[:maxElicitationOptions]
		}
		// "No options" is a length question, not a nil question: an empty but
		// non-nil []string{} must be a free-text field, never a single-select
		// whose enum is an empty array (spec §3.10).
		if len(options) == 0 {
			props[qid] = ElicitationProperty{Type: SchemaTypeString, Title: title}
		} else if !q.Multi {
			desc := "Choose one of: " + strings.Join(options, " | ") + " (or type another answer)"
			props[qid] = ElicitationProperty{
				Type:        SchemaTypeString,
				Title:       title,
				Description: truncateRunes(desc, maxElicitationFieldRunes),
				Enum:        append([]string(nil), options...),
			}
		} else {
			desc := "Choose any that apply: " + strings.Join(options, " | ")
			props[qid] = ElicitationProperty{
				Type:        SchemaTypeArray,
				Title:       title,
				Description: truncateRunes(desc, maxElicitationFieldRunes),
				Items:       &ElicitationProperty{Type: SchemaTypeString, Enum: append([]string(nil), options...)},
			}
		}
		if len(options) > 0 {
			props[qid+"_text"] = ElicitationProperty{
				Type:  SchemaTypeString,
				Title: "Other answer (optional)",
			}
		}
		if i > 0 {
			msg.WriteString("\n")
		}
		fmt.Fprintf(&msg, "%d. %s", i+1, q.Question)
	}
	message := msg.String()
	if runes := []rune(message); len(runes) > maxElicitationMessage {
		message = string(runes[:maxElicitationMessage]) + "\n… [truncated]"
	}
	return CreateElicitationRequest{
		SessionID: sessionID,
		Mode:      ElicitationModeForm,
		Message:   message,
		RequestedSchema: ElicitationSchema{
			Type:       SchemaTypeObject,
			Properties: props,
		},
	}
}

// answersFromElicitation rebuilds one answer per question from an accept
// response (spec §3.10): a value matching an offered option becomes Selected,
// anything else becomes free Text (never a fabricated selection), and q<i>_text
// joins or supplies the free text.
func answersFromElicitation(req agentcore.AskRequest, resp CreateElicitationResponse) ([]agentcore.AskAnswer, error) {
	answers := make([]agentcore.AskAnswer, len(req.Questions))
	for i, q := range req.Questions {
		qid := fmt.Sprintf("q%d", i+1)
		var ans agentcore.AskAnswer
		// The answer side must agree with the schema side: a question with no
		// options (nil or an empty slice) is a free-text field, so its value is
		// never matched against an option list.
		if len(q.Options) == 0 {
			s, present, err := elicitationString(resp.Content, qid)
			if err != nil {
				return nil, err
			}
			if present {
				ans.Text = strings.TrimSpace(s)
			}
			answers[i] = ans
			continue
		}
		if q.Multi {
			list, present, err := elicitationStringList(resp.Content, qid)
			if err != nil {
				return nil, err
			}
			if present {
				applyMultiAnswer(&ans, list, q.Options)
			}
		} else {
			s, present, err := elicitationString(resp.Content, qid)
			if err != nil {
				return nil, err
			}
			if present {
				applySingleAnswer(&ans, s, q.Options)
			}
		}
		other, present, err := elicitationString(resp.Content, qid+"_text")
		if err != nil {
			return nil, err
		}
		if present {
			if t := strings.TrimSpace(other); t != "" {
				if ans.Text == "" {
					ans.Text = t
				} else {
					ans.Text = ans.Text + "  " + t
				}
			}
		}
		answers[i] = ans
	}
	return answers, nil
}

// applySingleAnswer files one single-select value: an exact option match is a
// selection, anything else non-empty is free text.
func applySingleAnswer(ans *agentcore.AskAnswer, value string, options []string) {
	v := strings.TrimSpace(value)
	if v == "" {
		return
	}
	for _, opt := range options {
		if v == opt {
			ans.Selected = []string{opt}
			return
		}
	}
	ans.Text = v
}

// elicitMultiList is one multi-select answer as the client sent it: either the
// schema's array of strings or a single comma-separated string from a simple
// client that did not implement arrays (spec §3.10).
type elicitMultiList struct {
	values     []string
	commaSplit bool
}

// applyMultiAnswer files one multi-select value: exact option matches (in the
// offered order, deduplicated) become Selected; anything else becomes free
// Text. Only the single-string form is split on commas — an array entry is one
// answer verbatim, so an option that itself contains a comma still matches.
func applyMultiAnswer(ans *agentcore.AskAnswer, list elicitMultiList, options []string) {
	chosen := map[string]bool{}
	var extra []string
	for _, raw := range list.values {
		parts := []string{raw}
		if list.commaSplit {
			parts = strings.Split(raw, ",")
		}
		for _, part := range parts {
			v := strings.TrimSpace(part)
			if v == "" {
				continue
			}
			matched := false
			for _, opt := range options {
				if v == opt {
					chosen[opt] = true
					matched = true
					break
				}
			}
			if !matched {
				extra = append(extra, v)
			}
		}
	}
	for _, opt := range options {
		if chosen[opt] {
			ans.Selected = append(ans.Selected, opt)
		}
	}
	if len(extra) > 0 {
		ans.Text = strings.Join(extra, ", ")
	}
}

// elicitationString reads one string-valued form field. An absent key is not an
// error; a non-string value for a string field is.
func elicitationString(content map[string]json.RawMessage, key string) (string, bool, error) {
	raw, ok := content[key]
	if !ok {
		return "", false, nil
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return "", false, nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false, fmt.Errorf("field %q must be a string", key)
	}
	return s, true, nil
}

// elicitationStringList reads a multi-select field: a JSON array of strings (the
// schema's form) or a single string (comma-separated, for a simple client that
// did not implement arrays). The commaSplit flag records which of the two it
// was, so only the string form is split on commas.
func elicitationStringList(content map[string]json.RawMessage, key string) (elicitMultiList, bool, error) {
	raw, ok := content[key]
	if !ok {
		return elicitMultiList{}, false, nil
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return elicitMultiList{}, false, nil
	}
	switch trimmed[0] {
	case '[':
		var list []string
		if err := json.Unmarshal(raw, &list); err != nil {
			return elicitMultiList{}, false, fmt.Errorf("field %q must be an array of strings", key)
		}
		return elicitMultiList{values: list}, true, nil
	case '"':
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return elicitMultiList{}, false, fmt.Errorf("field %q must be a string or an array of strings", key)
		}
		return elicitMultiList{values: []string{s}, commaSplit: true}, true, nil
	default:
		return elicitMultiList{}, false, fmt.Errorf("field %q must be a string or an array of strings", key)
	}
}
