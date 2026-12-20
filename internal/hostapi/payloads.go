// This file defines the v2 wire DTOs for content blocks, messages, ask and
// permission reverse requests/responses, and tool interaction
// (spec-host-standard-interface §4.7, §4.8, §4.9.3).
//
// Every exported field carries an explicit JSON tag. No field uses `any`,
// `error`, `func`, `chan` or an interface; opaque JSON is json.RawMessage and
// pointer fields mark genuinely optional (nullable/omitted) members.
package hostapi

import (
	"bytes"
	"encoding/json"
)

// WireContent is one content block. It is a value struct (no interface): the
// concrete block kind is the Type discriminant. Arguments follows the same
// invalid-JSON quoting contract as agentcore.ToolCallContent.MarshalJSON so a
// malformed tool call never aborts serialization (§4.9.3).
type WireContent struct {
	Type       string          `json:"type"`
	Text       string          `json:"text,omitempty"`
	Thinking   string          `json:"thinking,omitempty"`
	ToolCallID string          `json:"toolCallId,omitempty"`
	Name       string          `json:"name,omitempty"`
	Arguments  json.RawMessage `json:"arguments,omitempty"`
	ImageData  string          `json:"imageData,omitempty"`
	MimeType   string          `json:"mimeType,omitempty"`
}

// MarshalJSON tolerates malformed tool-call arguments the same way
// agentcore.ToolCallContent does: empty arguments encode as "{}"; invalid JSON
// bytes encode as a JSON string of the raw bytes so one truncated tool call
// cannot abort the whole frame.
func (c WireContent) MarshalJSON() ([]byte, error) {
	args := c.Arguments
	if c.Type == "toolCall" {
		trimmed := bytes.TrimSpace(args)
		switch {
		case len(trimmed) == 0:
			args = json.RawMessage("{}")
		case !json.Valid(trimmed):
			s, err := json.Marshal(string(args))
			if err != nil {
				return nil, err
			}
			args = s
		}
	}
	type wire struct {
		Type       string          `json:"type"`
		Text       string          `json:"text,omitempty"`
		Thinking   string          `json:"thinking,omitempty"`
		ToolCallID string          `json:"toolCallId,omitempty"`
		Name       string          `json:"name,omitempty"`
		Arguments  json.RawMessage `json:"arguments,omitempty"`
		ImageData  string          `json:"imageData,omitempty"`
		MimeType   string          `json:"mimeType,omitempty"`
	}
	return json.Marshal(wire{
		Type: c.Type, Text: c.Text, Thinking: c.Thinking, ToolCallID: c.ToolCallID,
		Name: c.Name, Arguments: args, ImageData: c.ImageData, MimeType: c.MimeType,
	})
}

// UnmarshalJSON restores quoted-invalid tool arguments back to raw bytes,
// mirroring agentcore.ToolCallContent.UnmarshalJSON.
func (c *WireContent) UnmarshalJSON(data []byte) error {
	type wire struct {
		Type       string          `json:"type"`
		Text       string          `json:"text,omitempty"`
		Thinking   string          `json:"thinking,omitempty"`
		ToolCallID string          `json:"toolCallId,omitempty"`
		Name       string          `json:"name,omitempty"`
		Arguments  json.RawMessage `json:"arguments,omitempty"`
		ImageData  string          `json:"imageData,omitempty"`
		MimeType   string          `json:"mimeType,omitempty"`
	}
	var w wire
	if err := json.Unmarshal(data, &w); err != nil {
		return err
	}
	args := bytes.TrimSpace(w.Arguments)
	if len(args) > 0 && args[0] == '"' {
		var s string
		if err := json.Unmarshal(args, &s); err == nil {
			args = json.RawMessage(s)
		}
	}
	c.Type = w.Type
	c.Text = w.Text
	c.Thinking = w.Thinking
	c.ToolCallID = w.ToolCallID
	c.Name = w.Name
	c.Arguments = args
	c.ImageData = w.ImageData
	c.MimeType = w.MimeType
	return nil
}

// WireContentList is the static-typed content block list used on the wire.
type WireContentList []WireContent

// WireTokenUsage is assistant token accounting.
type WireTokenUsage struct {
	InputTokens  int `json:"inputTokens"`
	OutputTokens int `json:"outputTokens"`
}

// WireUserInstructionBlock is the compaction checkpoint's user-instruction
// section (§4.9.3).
type WireUserInstructionBlock struct {
	Summary  string   `json:"summary,omitempty"`
	Verbatim []string `json:"verbatim,omitempty"`
}

// WireMessage is the independent wire representation of a conversation
// message (§4.9.3). Role is one of user/assistant/toolResult/compaction; the
// role-specific fields are populated for the matching role and omitted
// otherwise. Timestamp is Unix milliseconds (the one exception to the
// RFC3339Nano rule).
type WireMessage struct {
	Role           string          `json:"role"`
	Content        WireContentList `json:"content"`
	Timestamp      int64           `json:"timestamp"`
	Origin         string          `json:"origin,omitempty"`
	ContentOmitted bool            `json:"contentOmitted,omitempty"`

	// Assistant-only fields.
	API           string          `json:"api,omitempty"`
	Provider      string          `json:"provider,omitempty"`
	Model         string          `json:"model,omitempty"`
	Usage         *WireTokenUsage `json:"usage,omitempty"`
	StopReason    string          `json:"stopReason,omitempty"`
	ErrorMessage  string          `json:"errorMessage,omitempty"`
	ResponseModel string          `json:"responseModel,omitempty"`
	ResponseID    string          `json:"responseId,omitempty"`

	// Tool-result-only fields.
	ToolCallID     string          `json:"toolCallId,omitempty"`
	ToolName       string          `json:"toolName,omitempty"`
	IsError        bool            `json:"isError,omitempty"`
	Details        json.RawMessage `json:"details,omitempty"`
	DetailsOmitted bool            `json:"detailsOmitted,omitempty"`

	// Compaction-only fields. CompactionDetails shares the "details" JSON key
	// with a tool result; the two shapes never appear on the same role.
	Summary           string                    `json:"summary,omitempty"`
	TokensBefore      int                       `json:"tokensBefore,omitempty"`
	CoveredMessages   int                       `json:"coveredMessages,omitempty"`
	UserInstructions  *WireUserInstructionBlock `json:"userInstructions,omitempty"`
	CompactionDetails json.RawMessage           `json:"-"`
}

// MarshalJSON flattens CompactionDetails onto the shared "details" key so a
// compaction checkpoint keeps the frozen field name.
func (m WireMessage) MarshalJSON() ([]byte, error) {
	type wire WireMessage
	aux := wire(m)
	aux.CompactionDetails = nil
	base, err := json.Marshal(aux)
	if err != nil {
		return nil, err
	}
	if len(m.CompactionDetails) == 0 {
		return base, nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(base, &obj); err != nil {
		return nil, err
	}
	obj["details"] = cloneRaw(m.CompactionDetails)
	return json.Marshal(obj)
}

// UnmarshalJSON reads the shared "details" key into either Details (tool
// result) or CompactionDetails (compaction) by role.
func (m *WireMessage) UnmarshalJSON(data []byte) error {
	type wire WireMessage
	var w wire
	if err := json.Unmarshal(data, &w); err != nil {
		return err
	}
	*m = WireMessage(w)
	if w.Role == "compaction" {
		m.CompactionDetails = cloneRaw(w.Details)
		m.Details = nil
	}
	return nil
}

// WireAssistantMessage is the assistant-role wire message used by turn.end and
// history (§4.4/§4.9).
type WireAssistantMessage struct {
	Role          string          `json:"role"`
	Content       WireContentList `json:"content"`
	API           string          `json:"api,omitempty"`
	Provider      string          `json:"provider,omitempty"`
	Model         string          `json:"model,omitempty"`
	Usage         *WireTokenUsage `json:"usage,omitempty"`
	StopReason    string          `json:"stopReason,omitempty"`
	ErrorMessage  string          `json:"errorMessage,omitempty"`
	Timestamp     int64           `json:"timestamp"`
	ResponseModel string          `json:"responseModel,omitempty"`
	ResponseID    string          `json:"responseId,omitempty"`
}

// WireToolResult is the toolResult-role wire message used by turn.end and
// history.
type WireToolResult struct {
	Role           string          `json:"role"`
	ToolCallID     string          `json:"toolCallId"`
	ToolName       string          `json:"toolName"`
	Content        WireContentList `json:"content"`
	Details        json.RawMessage `json:"details,omitempty"`
	DetailsOmitted bool            `json:"detailsOmitted,omitempty"`
	IsError        bool            `json:"isError"`
	Timestamp      int64           `json:"timestamp"`
	ContentOmitted bool            `json:"contentOmitted,omitempty"`
}

// WireAskQuestion is one question in an ask.request (§4.7). There is no
// header field; agentcore.AskQuestion has none.
type WireAskQuestion struct {
	Question string   `json:"question"`
	Options  []string `json:"options"`
	Multi    bool     `json:"multi"`
}

// WireAskAnswer is the operator's answer to one question, aligned by index.
type WireAskAnswer struct {
	Selected []string `json:"selected"`
	Text     string   `json:"text"`
}

// WireAskRequest is the reverse request sent for the question tool (§4.7).
type WireAskRequest struct {
	SessionID string            `json:"sessionId"`
	RequestID string            `json:"requestId"`
	Questions []WireAskQuestion `json:"questions"`
	TimeoutMs int               `json:"timeoutMs"`
}

// WireAskResponse is the result returned for an ask.request.
type WireAskResponse struct {
	Answers []WireAskAnswer `json:"answers"`
}

// WirePermissionRequest is the reverse request sent for side-effect tool
// approval (§4.7). Summary comes from the final call arguments; cwd is the
// session's effective cwd.
type WirePermissionRequest struct {
	SessionID string `json:"sessionId"`
	RequestID string `json:"requestId"`
	CallID    string `json:"callId"`
	ToolName  string `json:"toolName"`
	Summary   string `json:"summary"`
	Cwd       string `json:"cwd"`
	TimeoutMs int    `json:"timeoutMs"`
}

// WirePermissionResponse is the result returned for a permission.request.
type WirePermissionResponse struct {
	Allow  bool `json:"allow"`
	Always bool `json:"always"`
}

// WireToolAttachment is the result of tool.attach (§4.8).
type WireToolAttachment struct {
	AttachmentID string `json:"attachmentId"`
	CallID       string `json:"callId"`
	Closed       bool   `json:"closed"`
}

// WireToolView is a tool attachment's rendered view payload (§4.8).
type WireToolView struct {
	Kind        string          `json:"kind"`
	Text        string          `json:"text"`
	Data        json.RawMessage `json:"data,omitempty"`
	DataOmitted bool            `json:"dataOmitted,omitempty"`
}

// WireToolInput is the tool.input payload (§4.8). Input is opaque JSON.
type WireToolInput struct {
	AttachmentID string          `json:"attachmentId"`
	InputSeq     uint64          `json:"inputSeq"`
	Input        json.RawMessage `json:"input"`
}

// WireToolInputResult is the result of tool.input and tool.detach.
type WireToolInputResult struct {
	OK        bool `json:"ok"`
	Duplicate bool `json:"duplicate,omitempty"`
}
