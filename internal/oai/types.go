package oai

import (
	"encoding/json"
	"strings"
	"time"
)

// ChatCompletionRequest represents the OpenAI chat completion request body.
type ChatCompletionRequest struct {
	Model            string         `json:"model"`
	Messages         []Message      `json:"messages"`
	Temperature      *float64       `json:"temperature,omitempty"`
	ReasoningEffort  *string        `json:"reasoning_effort,omitempty"`
	TopP             *float64       `json:"top_p,omitempty"`
	N                *int           `json:"n,omitempty"`
	Stream           bool           `json:"stream,omitempty"`
	Stop             any            `json:"stop,omitempty"`
	MaxTokens        *int           `json:"max_tokens,omitempty"`
	PresencePenalty  *float64       `json:"presence_penalty,omitempty"`
	FrequencyPenalty *float64       `json:"frequency_penalty,omitempty"`
	User             string         `json:"user,omitempty"`
	StreamOptions    *StreamOptions `json:"stream_options,omitempty"`
	Tools            []Tool         `json:"tools,omitempty"`
	ToolChoice       any            `json:"tool_choice,omitempty"`
	// ContextTier selects a context window tier ("default" | "long_context")
	// for models that offer one. Open WebUI forwards it via custom_params.
	ContextTier string `json:"context_tier,omitempty"`
}

// Tool represents a tool the model may call (OpenAI function-calling schema).
// Only type "function" is supported.
type Tool struct {
	Type     string      `json:"type"`
	Function FunctionDef `json:"function"`
}

// FunctionDef describes a callable function exposed to the model.
type FunctionDef struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	// Parameters is a JSON Schema object describing the function arguments.
	Parameters map[string]any `json:"parameters,omitempty"`
}

// ToolCall represents a tool invocation emitted by the model.
type ToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function FunctionCall `json:"function"`
}

// FunctionCall carries the called function name and its arguments as a JSON
// string (matching the OpenAI wire format).
type FunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// StreamOptions controls streaming behavior.
type StreamOptions struct {
	IncludeUsage bool `json:"include_usage,omitempty"`
}

// ImageURL represents an image URL reference in a content part.
type ImageURL struct {
	URL    string `json:"url"`
	Detail string `json:"detail,omitempty"`
}

// FilePart represents a file attachment in a content part, matching the
// official OpenAI Chat Completions `file` content part schema as exposed by
// `openai/openai-go` (ChatCompletionContentPartFileFileParam).
//
// Exactly one of FileData or FileID should be provided. This server only
// supports inline FileData (a `data:<mime>;base64,...` URI); FileID is not
// proxied and returns a 400.
type FilePart struct {
	// FileData is an inline `data:<mime>;base64,...` URI carrying the file bytes.
	FileData string `json:"file_data,omitempty"`
	// Filename is the original file name; surfaced as the attachment display name.
	Filename string `json:"filename,omitempty"`
	// FileID references a file previously uploaded via the OpenAI Files API.
	// Not supported by this server.
	FileID string `json:"file_id,omitempty"`
}

// ContentPart represents a single part of multimodal content.
type ContentPart struct {
	Type     string    `json:"type"`
	Text     string    `json:"text,omitempty"`
	ImageURL *ImageURL `json:"image_url,omitempty"`
	File     *FilePart `json:"file,omitempty"`
}

// MessageContent handles the polymorphic "content" field in OpenAI messages.
// It can be either a plain string or an array of ContentPart objects.
type MessageContent struct {
	Text  string        // set when content is a plain string
	Parts []ContentPart // set when content is an array of parts
}

// NewTextContent creates a MessageContent from a plain string.
func NewTextContent(s string) MessageContent {
	return MessageContent{Text: s}
}

// TextContent returns all text from this content, concatenating text parts if multimodal.
func (mc MessageContent) TextContent() string {
	if len(mc.Parts) == 0 {
		return mc.Text
	}
	var parts []string
	for _, p := range mc.Parts {
		if p.Type == "text" && p.Text != "" {
			parts = append(parts, p.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// ImageParts returns only the image_url content parts.
func (mc MessageContent) ImageParts() []ContentPart {
	var imgs []ContentPart
	for _, p := range mc.Parts {
		if p.Type == "image_url" && p.ImageURL != nil {
			imgs = append(imgs, p)
		}
	}
	return imgs
}

// FileParts returns only the file content parts.
func (mc MessageContent) FileParts() []ContentPart {
	var files []ContentPart
	for _, p := range mc.Parts {
		if p.Type == "file" && p.File != nil {
			files = append(files, p)
		}
	}
	return files
}

// IsMultimodal returns true if the content contains non-text parts.
func (mc MessageContent) IsMultimodal() bool {
	return len(mc.ImageParts()) > 0 || len(mc.FileParts()) > 0
}

func (mc MessageContent) MarshalJSON() ([]byte, error) {
	if len(mc.Parts) > 0 {
		return json.Marshal(mc.Parts)
	}
	return json.Marshal(mc.Text)
}

func (mc *MessageContent) UnmarshalJSON(data []byte) error {
	// Try string first (most common case).
	var s string
	if err := json.Unmarshal(data, &s); err == nil {
		mc.Text = s
		mc.Parts = nil
		return nil
	}

	// Try array of content parts.
	var parts []ContentPart
	if err := json.Unmarshal(data, &parts); err != nil {
		return err
	}
	mc.Parts = parts
	mc.Text = ""
	return nil
}

// Message represents a chat message in OpenAI format.
type Message struct {
	Role    string         `json:"role"`
	Content MessageContent `json:"content"`
	Name    string         `json:"name,omitempty"`
	// ToolCalls is set on assistant messages that invoke tools.
	ToolCalls []ToolCall `json:"tool_calls,omitempty"`
	// ToolCallID links a role:"tool" message back to the originating tool call.
	ToolCallID string `json:"tool_call_id,omitempty"`
}

// DeltaMessage represents a streaming delta with correct omitempty semantics.
// Unlike Message, fields are omitted when not set (matching the OpenAI SSE format).
type DeltaMessage struct {
	Role      string          `json:"role,omitempty"`
	Content   *string         `json:"content,omitempty"`
	ToolCalls []ToolCallDelta `json:"tool_calls,omitempty"`
}

// ToolCallDelta is a streaming fragment of a tool call. Index identifies which
// tool call in the array the fragment belongs to.
type ToolCallDelta struct {
	Index    int                `json:"index"`
	ID       string             `json:"id,omitempty"`
	Type     string             `json:"type,omitempty"`
	Function *FunctionCallDelta `json:"function,omitempty"`
}

// FunctionCallDelta is a streaming fragment of a function call.
type FunctionCallDelta struct {
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
}

// ChatCompletionResponse represents the OpenAI non-streaming response.
type ChatCompletionResponse struct {
	ID                string   `json:"id"`
	Object            string   `json:"object"`
	Created           int64    `json:"created"`
	Model             string   `json:"model"`
	Choices           []Choice `json:"choices"`
	Usage             *Usage   `json:"usage,omitempty"`
	SystemFingerprint string   `json:"system_fingerprint,omitempty"`
}

// Choice represents a single completion choice.
type Choice struct {
	Index        int           `json:"index"`
	Message      *Message      `json:"message,omitempty"`
	Delta        *DeltaMessage `json:"delta,omitempty"`
	FinishReason *string       `json:"finish_reason"`
}

// Usage tracks token usage.
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

// ChatCompletionChunk represents a single SSE chunk in streaming mode.
type ChatCompletionChunk struct {
	ID                string   `json:"id"`
	Object            string   `json:"object"`
	Created           int64    `json:"created"`
	Model             string   `json:"model"`
	Choices           []Choice `json:"choices"`
	Usage             *Usage   `json:"usage,omitempty"`
	SystemFingerprint string   `json:"system_fingerprint,omitempty"`
}

// ModelObject represents a model in the OpenAI models list response.
type ModelObject struct {
	ID                        string   `json:"id"`
	Object                    string   `json:"object"`
	Created                   int64    `json:"created"`
	OwnedBy                   string   `json:"owned_by"`
	Name                      string   `json:"name,omitempty"`
	ContextWindow             *int     `json:"context_window,omitempty"`
	SupportsVision            bool     `json:"supports_vision"`
	SupportsReasoningEffort   bool     `json:"supports_reasoning_effort"`
	SupportedReasoningEfforts []string `json:"supported_reasoning_efforts,omitempty"`
	DefaultReasoningEffort    string   `json:"default_reasoning_effort,omitempty"`
}

// ModelListResponse represents the GET /v1/models response.
type ModelListResponse struct {
	Object string        `json:"object"`
	Data   []ModelObject `json:"data"`
}

// ErrorResponse represents an OpenAI API error.
type ErrorResponse struct {
	Error ErrorDetail `json:"error"`
}

// ErrorDetail contains error information.
type ErrorDetail struct {
	Message string  `json:"message"`
	Type    string  `json:"type"`
	Param   *string `json:"param"`
	Code    *string `json:"code"`
}

// NewCompletionID generates a chat completion ID.
func NewCompletionID() string {
	return "chatcmpl-" + randomID()
}

// NowUnix returns the current Unix timestamp.
func NowUnix() int64 {
	return time.Now().Unix()
}

// StringPtr returns a pointer to a string.
func StringPtr(s string) *string {
	return &s
}

// randomID produces a simple unique ID suffix.
func randomID() string {
	return time.Now().Format("20060102150405.000000000")
}
