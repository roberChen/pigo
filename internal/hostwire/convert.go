// This file implements the agentcore → hostapi wire converters
// (spec-host-standard-interface §4.9.3): content blocks, messages, assistant
// messages, tool results, ask requests and trust decisions.
package hostwire

import (
	"encoding/json"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/trustdecision"
)

// DefaultMaxDetailsBytes is the default per-field Details budget (256 KiB).
const DefaultMaxDetailsBytes = hostapi.MaxDetailsBytes

// WireContentType discriminants mirroring agentcore.ContentType*.
const (
	ContentTypeText     = "text"
	ContentTypeThinking = "thinking"
	ContentTypeToolCall = "toolCall"
	ContentTypeImage    = "image"
)

// ToWireContentList converts agentcore content blocks into the independent
// wire DTO list. The result is always non-nil so an empty list serializes as
// [] rather than null (§4.9.10). Unknown concrete content types are skipped,
// which can only happen if agentcore's sealed interface grows a new block.
func ToWireContentList(list agentcore.ContentList) hostapi.WireContentList {
	out := make(hostapi.WireContentList, 0, len(list))
	for _, c := range list {
		if wc, ok := toWireContent(c); ok {
			out = append(out, wc)
		}
	}
	return out
}

// toWireContent converts one concrete content block.
func toWireContent(c agentcore.Content) (hostapi.WireContent, bool) {
	switch v := c.(type) {
	case agentcore.TextContent:
		return hostapi.WireContent{Type: ContentTypeText, Text: v.Text}, true
	case *agentcore.TextContent:
		if v == nil {
			return hostapi.WireContent{}, false
		}
		return hostapi.WireContent{Type: ContentTypeText, Text: v.Text}, true
	case agentcore.ThinkingContent:
		return hostapi.WireContent{Type: ContentTypeThinking, Thinking: v.Thinking}, true
	case *agentcore.ThinkingContent:
		if v == nil {
			return hostapi.WireContent{}, false
		}
		return hostapi.WireContent{Type: ContentTypeThinking, Thinking: v.Thinking}, true
	case agentcore.ToolCallContent:
		return hostapi.WireContent{
			Type:       ContentTypeToolCall,
			ToolCallID: v.ID,
			Name:       v.Name,
			Arguments:  cloneBytes(v.Arguments),
		}, true
	case *agentcore.ToolCallContent:
		if v == nil {
			return hostapi.WireContent{}, false
		}
		return hostapi.WireContent{
			Type:       ContentTypeToolCall,
			ToolCallID: v.ID,
			Name:       v.Name,
			Arguments:  cloneBytes(v.Arguments),
		}, true
	case agentcore.ImageContent:
		return hostapi.WireContent{Type: ContentTypeImage, ImageData: v.Data, MimeType: v.MimeType}, true
	case *agentcore.ImageContent:
		if v == nil {
			return hostapi.WireContent{}, false
		}
		return hostapi.WireContent{Type: ContentTypeImage, ImageData: v.Data, MimeType: v.MimeType}, true
	default:
		return hostapi.WireContent{}, false
	}
}

// ToAgentContentList converts wire content blocks back into agentcore content.
// An unknown block type or a malformed image/toolCall block returns an error
// rather than silently dropping data. Arguments that were quoted on the wire
// are restored by WireContent.UnmarshalJSON; a hand-built WireContent with a
// JSON-string argument is accepted verbatim so the round trip is lossless.
func ToAgentContentList(list hostapi.WireContentList) (agentcore.ContentList, error) {
	out := make(agentcore.ContentList, 0, len(list))
	for _, wc := range list {
		switch wc.Type {
		case ContentTypeText:
			out = append(out, agentcore.NewTextContent(wc.Text))
		case ContentTypeThinking:
			out = append(out, agentcore.NewThinkingContent(wc.Thinking))
		case ContentTypeToolCall:
			args := cloneBytes(wc.Arguments)
			if len(bytesTrimSpace(args)) == 0 {
				args = json.RawMessage("{}")
			}
			out = append(out, agentcore.NewToolCallContent(wc.ToolCallID, wc.Name, args))
		case ContentTypeImage:
			out = append(out, agentcore.NewImageContent(wc.ImageData, wc.MimeType))
		default:
			return nil, &hostapi.WireError{
				Code:    hostapi.CodeInvalidParams,
				Message: "unsupported wire content type: " + wc.Type,
			}
		}
	}
	return out, nil
}

// ToWireMessages converts a conversation history into independent wire
// messages (§4.9.3). Details degrade to detailsOmitted=true when they cannot be
// serialized or exceed DefaultMaxDetailsBytes. The result is non-nil.
func ToWireMessages(msgs agentcore.MessageList) []hostapi.WireMessage {
	return ToWireMessagesLimit(msgs, DefaultMaxDetailsBytes)
}

// ToWireMessagesLimit is ToWireMessages with an explicit Details budget in
// bytes (<=0 uses DefaultMaxDetailsBytes).
func ToWireMessagesLimit(msgs agentcore.MessageList, maxDetailsBytes int) []hostapi.WireMessage {
	limit := detailsBudget(maxDetailsBytes)
	out := make([]hostapi.WireMessage, 0, len(msgs))
	for _, m := range msgs {
		if wm, ok := toWireMessage(m, limit); ok {
			out = append(out, wm)
		}
	}
	return out
}

// toWireMessage converts one agentcore message. Zero-value messages still
// produce a wire message so history indexes stay aligned; only a nil entry is
// skipped.
func toWireMessage(m agentcore.Message, limit int) (hostapi.WireMessage, bool) {
	switch v := m.(type) {
	case agentcore.UserMessage:
		return hostapi.WireMessage{
			Role:      agentcore.RoleUser,
			Content:   ToWireContentList(v.Content),
			Timestamp: v.Timestamp,
			Origin:    v.Origin,
		}, true
	case *agentcore.UserMessage:
		if v == nil {
			return hostapi.WireMessage{}, false
		}
		return toWireMessage(*v, limit)
	case agentcore.AssistantMessage:
		return hostapi.WireMessage{
			Role:          agentcore.RoleAssistant,
			Content:       ToWireContentList(v.Content),
			Timestamp:     v.Timestamp,
			API:           v.API,
			Provider:      v.Provider,
			Model:         v.Model,
			Usage:         toWireUsage(v.Usage),
			StopReason:    v.StopReason,
			ErrorMessage:  v.ErrorMessage,
			ResponseModel: v.ResponseModel,
			ResponseID:    v.ResponseID,
		}, true
	case *agentcore.AssistantMessage:
		if v == nil {
			return hostapi.WireMessage{}, false
		}
		return toWireMessage(*v, limit)
	case agentcore.ToolResultMessage:
		details, omitted := ToWireDetails(v.Details, limit)
		return hostapi.WireMessage{
			Role:           agentcore.RoleToolResult,
			Content:        ToWireContentList(v.Content),
			Timestamp:      v.Timestamp,
			ToolCallID:     v.ToolCallID,
			ToolName:       v.ToolName,
			IsError:        v.IsError,
			Details:        details,
			DetailsOmitted: omitted,
		}, true
	case *agentcore.ToolResultMessage:
		if v == nil {
			return hostapi.WireMessage{}, false
		}
		return toWireMessage(*v, limit)
	case agentcore.CompactionMessage:
		var details json.RawMessage
		var omitted bool
		if len(v.Details) > 0 {
			details, omitted = ToWireDetails(json.RawMessage(v.Details), limit)
		}
		return hostapi.WireMessage{
			Role:              agentcore.RoleCompaction,
			Content:           hostapi.WireContentList{},
			Timestamp:         v.Timestamp,
			Summary:           v.Summary,
			TokensBefore:      v.TokensBefore,
			CoveredMessages:   v.CoveredMessages,
			UserInstructions:  toWireUserInstructions(v.UserInstructions),
			CompactionDetails: details,
			DetailsOmitted:    omitted,
		}, true
	case *agentcore.CompactionMessage:
		if v == nil {
			return hostapi.WireMessage{}, false
		}
		return toWireMessage(*v, limit)
	default:
		return hostapi.WireMessage{}, false
	}
}

// ToAgentMessages converts wire history messages back to agentcore messages.
// It is the inverse used by remote clients that reconstruct a transcript.
func ToAgentMessages(msgs []hostapi.WireMessage) (agentcore.MessageList, error) {
	out := make(agentcore.MessageList, 0, len(msgs))
	for _, wm := range msgs {
		m, err := toAgentMessage(wm)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

func toAgentMessage(wm hostapi.WireMessage) (agentcore.Message, error) {
	content, err := ToAgentContentList(wm.Content)
	if err != nil {
		return nil, err
	}
	switch wm.Role {
	case agentcore.RoleUser:
		return agentcore.UserMessage{
			RoleField: agentcore.RoleUser,
			Content:   content,
			Timestamp: wm.Timestamp,
			Origin:    wm.Origin,
		}, nil
	case agentcore.RoleAssistant:
		var usage *agentcore.Usage
		if wm.Usage != nil {
			u := agentcore.Usage{InputTokens: wm.Usage.InputTokens, OutputTokens: wm.Usage.OutputTokens}
			usage = &u
		}
		return agentcore.AssistantMessage{
			RoleField:     agentcore.RoleAssistant,
			Content:       content,
			API:           wm.API,
			Provider:      wm.Provider,
			Model:         wm.Model,
			Usage:         usage,
			StopReason:    wm.StopReason,
			ErrorMessage:  wm.ErrorMessage,
			Timestamp:     wm.Timestamp,
			ResponseModel: wm.ResponseModel,
			ResponseID:    wm.ResponseID,
		}, nil
	case agentcore.RoleToolResult:
		var details any
		if len(wm.Details) > 0 && !wm.DetailsOmitted {
			_ = json.Unmarshal(wm.Details, &details)
		}
		return agentcore.ToolResultMessage{
			RoleField:  agentcore.RoleToolResult,
			ToolCallID: wm.ToolCallID,
			ToolName:   wm.ToolName,
			Content:    content,
			Details:    details,
			IsError:    wm.IsError,
			Timestamp:  wm.Timestamp,
		}, nil
	case agentcore.RoleCompaction:
		cm := agentcore.CompactionMessage{
			RoleField:       agentcore.RoleCompaction,
			Summary:         wm.Summary,
			TokensBefore:    wm.TokensBefore,
			CoveredMessages: wm.CoveredMessages,
			Timestamp:       wm.Timestamp,
		}
		if len(wm.CompactionDetails) > 0 {
			cm.Details = cloneBytes(wm.CompactionDetails)
		}
		if wm.UserInstructions != nil {
			cm.UserInstructions = &agentcore.UserInstructionBlock{
				Summary:  wm.UserInstructions.Summary,
				Verbatim: append([]string(nil), wm.UserInstructions.Verbatim...),
			}
		}
		return cm, nil
	default:
		return nil, &hostapi.WireError{
			Code:    hostapi.CodeInvalidParams,
			Message: "unsupported wire message role: " + wm.Role,
		}
	}
}

// ToWireAssistantMessage converts an assistant message for turn.end.
func ToWireAssistantMessage(msg agentcore.AssistantMessage) hostapi.WireAssistantMessage {
	return hostapi.WireAssistantMessage{
		Role:          agentcore.RoleAssistant,
		Content:       ToWireContentList(msg.Content),
		API:           msg.API,
		Provider:      msg.Provider,
		Model:         msg.Model,
		Usage:         toWireUsage(msg.Usage),
		StopReason:    msg.StopReason,
		ErrorMessage:  msg.ErrorMessage,
		Timestamp:     msg.Timestamp,
		ResponseModel: msg.ResponseModel,
		ResponseID:    msg.ResponseID,
	}
}

// ToWireToolResults converts tool results for turn.end.
func ToWireToolResults(results []agentcore.ToolResultMessage) []hostapi.WireToolResult {
	return ToWireToolResultsLimit(results, DefaultMaxDetailsBytes)
}

// ToWireToolResultsLimit is ToWireToolResults with an explicit Details budget.
func ToWireToolResultsLimit(results []agentcore.ToolResultMessage, maxDetailsBytes int) []hostapi.WireToolResult {
	limit := detailsBudget(maxDetailsBytes)
	out := make([]hostapi.WireToolResult, 0, len(results))
	for _, r := range results {
		details, omitted := ToWireDetails(r.Details, limit)
		out = append(out, hostapi.WireToolResult{
			Role:           agentcore.RoleToolResult,
			ToolCallID:     r.ToolCallID,
			ToolName:       r.ToolName,
			Content:        ToWireContentList(r.Content),
			Details:        details,
			DetailsOmitted: omitted,
			IsError:        r.IsError,
			Timestamp:      r.Timestamp,
		})
	}
	return out
}

// ToWireAskRequest converts a question-tool request into the wire shape. The
// caller fills SessionID/RequestID/TimeoutMs (the manager owns the identity
// fields); this helper maps the questions and guarantees non-nil slices.
func ToWireAskRequest(req agentcore.AskRequest) hostapi.WireAskRequest {
	questions := make([]hostapi.WireAskQuestion, 0, len(req.Questions))
	for _, q := range req.Questions {
		opts := make([]string, 0, len(q.Options))
		opts = append(opts, q.Options...)
		questions = append(questions, hostapi.WireAskQuestion{
			Question: q.Question,
			Options:  opts,
			Multi:    q.Multi,
		})
	}
	return hostapi.WireAskRequest{Questions: questions}
}

// FromWireAskResponse converts a wire ask response into agentcore answers,
// aligned by index. An empty selected slice stays an empty non-nil slice so
// JSON re-encoding is deterministic.
func FromWireAskResponse(resp hostapi.WireAskResponse) agentcore.AskResponse {
	answers := make([]agentcore.AskAnswer, 0, len(resp.Answers))
	for _, a := range resp.Answers {
		sel := make([]string, 0, len(a.Selected))
		sel = append(sel, a.Selected...)
		answers = append(answers, agentcore.AskAnswer{Selected: sel, Text: a.Text})
	}
	return agentcore.AskResponse{Answers: answers}
}

// FromWireAskRequest converts a wire ask.request back into the agentcore batch
// a front-end's Prompter answers (§4.7). It is the decode side of the pair the
// remote TUI adapter (internal/hostremote) uses: the host encodes with
// ToWireAskRequest, the client decodes here. The identity fields
// (SessionID/RequestID/TimeoutMs) stay on the wire event and are not part of
// agentcore.AskRequest. Options are copied, never aliased, and stay non-nil so a
// re-encode produces the same JSON.
func FromWireAskRequest(req hostapi.WireAskRequest) agentcore.AskRequest {
	questions := make([]agentcore.AskQuestion, 0, len(req.Questions))
	for _, q := range req.Questions {
		opts := make([]string, 0, len(q.Options))
		opts = append(opts, q.Options...)
		questions = append(questions, agentcore.AskQuestion{
			Question: q.Question,
			Options:  opts,
			Multi:    q.Multi,
		})
	}
	return agentcore.AskRequest{Questions: questions}
}

// ToWireAskResponse converts the operator's answers into the wire reply for an
// ask.request (§4.7). Answers stay aligned by index and the list is always
// non-nil, so an empty batch serializes as [] rather than null.
func ToWireAskResponse(resp agentcore.AskResponse) hostapi.WireAskResponse {
	answers := make([]hostapi.WireAskAnswer, 0, len(resp.Answers))
	for _, a := range resp.Answers {
		sel := make([]string, 0, len(a.Selected))
		sel = append(sel, a.Selected...)
		answers = append(answers, hostapi.WireAskAnswer{Selected: sel, Text: a.Text})
	}
	return hostapi.WireAskResponse{Answers: answers}
}

// ToWireTrustDecision maps the stdlib trustdecision enum onto the wire string
// enum (§4.9.6). Unknown input normalizes to "undecided".
func ToWireTrustDecision(d trustdecision.Decision) hostapi.WireTrustDecision {
	switch d {
	case trustdecision.Trusted:
		return hostapi.TrustDecisionTrusted
	case trustdecision.Untrusted:
		return hostapi.TrustDecisionUntrusted
	default:
		return hostapi.TrustDecisionUndecided
	}
}

// FromWireTrustDecision maps a wire decision back to the trustdecision enum.
// Unknown or empty strings normalize to Undecided (never grants trust).
func FromWireTrustDecision(raw hostapi.WireTrustDecision) trustdecision.Decision {
	switch raw {
	case hostapi.TrustDecisionTrusted:
		return trustdecision.Trusted
	case hostapi.TrustDecisionUntrusted:
		return trustdecision.Untrusted
	default:
		return trustdecision.Undecided
	}
}

// toWireUsage converts optional usage to the wire struct.
func toWireUsage(u *agentcore.Usage) *hostapi.WireTokenUsage {
	if u == nil {
		return nil
	}
	return &hostapi.WireTokenUsage{InputTokens: u.InputTokens, OutputTokens: u.OutputTokens}
}

// toWireUserInstructions converts the compaction instruction block.
func toWireUserInstructions(b *agentcore.UserInstructionBlock) *hostapi.WireUserInstructionBlock {
	if b == nil {
		return nil
	}
	verbatim := make([]string, 0, len(b.Verbatim))
	verbatim = append(verbatim, b.Verbatim...)
	return &hostapi.WireUserInstructionBlock{Summary: b.Summary, Verbatim: verbatim}
}

// cloneBytes returns an independent copy of a raw JSON payload.
func cloneBytes(raw []byte) json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	out := make(json.RawMessage, len(raw))
	copy(out, raw)
	return out
}

// bytesTrimSpace trims JSON whitespace without importing bytes at each call.
func bytesTrimSpace(b []byte) []byte {
	start, end := 0, len(b)
	for start < end && (b[start] == ' ' || b[start] == '\t' || b[start] == '\n' || b[start] == '\r') {
		start++
	}
	for end > start && (b[end-1] == ' ' || b[end-1] == '\t' || b[end-1] == '\n' || b[end-1] == '\r') {
		end--
	}
	return b[start:end]
}
