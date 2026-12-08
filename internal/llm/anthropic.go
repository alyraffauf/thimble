package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/alyraffauf/thimble/internal/config"
)

const (
	defaultAnthropicBaseURL = "https://api.anthropic.com"
	anthropicAPIVersion     = "2023-06-01"
)

// AnthropicProvider calls the Anthropic Messages API directly over HTTP with
// prompt caching enabled for system instructions, tool schemas, and multi-turn
// conversation prefixes.
type AnthropicProvider struct {
	apiKey  string
	baseURL string
	client  *http.Client
}

// NewAnthropicProvider constructs an Anthropic Messages API provider.
func NewAnthropicProvider(apiKey, baseURL string, client *http.Client) *AnthropicProvider {
	client = guardProviderClient(client, defaultHTTPTimeout)
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		baseURL = defaultAnthropicBaseURL
	}
	return &AnthropicProvider{
		apiKey:  strings.TrimSpace(apiKey),
		baseURL: baseURL,
		client:  client,
	}
}

// Name returns the provider identifier.
func (p *AnthropicProvider) Name() string {
	return config.ProviderAnthropic
}

type anthropicCacheControl struct {
	Type string `json:"type"`
}

type anthropicSystemBlock struct {
	Type         string                 `json:"type"`
	Text         string                 `json:"text"`
	CacheControl *anthropicCacheControl `json:"cache_control,omitempty"`
}

type anthropicTool struct {
	Name         string                 `json:"name"`
	Description  string                 `json:"description,omitempty"`
	InputSchema  map[string]any         `json:"input_schema"`
	CacheControl *anthropicCacheControl `json:"cache_control,omitempty"`
}

type anthropicContentBlock struct {
	Type         string                 `json:"type"`
	Text         string                 `json:"text,omitempty"`
	ID           string                 `json:"id,omitempty"`
	Name         string                 `json:"name,omitempty"`
	Input        json.RawMessage        `json:"input,omitempty"`
	ToolUseID    string                 `json:"tool_use_id,omitempty"`
	Content      string                 `json:"content,omitempty"`
	IsError      bool                   `json:"is_error,omitempty"`
	Thinking     string                 `json:"thinking,omitempty"`
	Signature    string                 `json:"signature,omitempty"`
	Data         string                 `json:"data,omitempty"`
	CacheControl *anthropicCacheControl `json:"cache_control,omitempty"`
}

type anthropicMessage struct {
	Role    string                  `json:"role"`
	Content []anthropicContentBlock `json:"content"`
}

type anthropicRequest struct {
	Model     string                 `json:"model"`
	MaxTokens int                    `json:"max_tokens"`
	System    []anthropicSystemBlock `json:"system,omitempty"`
	Messages  []anthropicMessage     `json:"messages"`
	Tools     []anthropicTool        `json:"tools,omitempty"`
}

type anthropicResponse struct {
	Type       string                  `json:"type"`
	ID         string                  `json:"id"`
	Role       string                  `json:"role"`
	Model      string                  `json:"model"`
	Content    []anthropicContentBlock `json:"content"`
	StopReason string                  `json:"stop_reason"`
	Usage      struct {
		InputTokens              int `json:"input_tokens"`
		OutputTokens             int `json:"output_tokens"`
		CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
		CacheReadInputTokens     int `json:"cache_read_input_tokens"`
	} `json:"usage"`
}

// Chat sends a Messages API turn and returns the normalized ChatResponse.
func (p *AnthropicProvider) Chat(ctx context.Context, req ChatRequest) (ChatResponse, error) {
	body := buildAnthropicRequest(req)

	payload, err := json.Marshal(body)
	if err != nil {
		return ChatResponse{}, fmt.Errorf("marshal anthropic request: %w", err)
	}

	endpoint := p.endpoint()
	headers := map[string]string{
		"anthropic-version": anthropicAPIVersion,
	}
	if p.apiKey != "" {
		headers["x-api-key"] = p.apiKey
	}

	status, raw, err := doJSONRequest(ctx, p.client, endpoint, headers, payload)
	if err != nil {
		return ChatResponse{}, fmt.Errorf("anthropic request: %w", err)
	}
	if status < 200 || status >= 300 {
		return ChatResponse{}, formatProviderAPIError("anthropic", status, raw)
	}

	return parseAnthropicResponse(status, raw)
}

func buildAnthropicRequest(req ChatRequest) anthropicRequest {
	ephemeral := &anthropicCacheControl{Type: "ephemeral"}

	body := anthropicRequest{
		Model:     req.Model,
		MaxTokens: req.MaxTokens,
		Messages:  make([]anthropicMessage, 0, len(req.Messages)),
	}
	if body.MaxTokens <= 0 {
		body.MaxTokens = 8192
	}
	if strings.TrimSpace(req.System) != "" {
		body.System = []anthropicSystemBlock{{
			Type:         "text",
			Text:         req.System,
			CacheControl: ephemeral,
		}}
	}
	if len(req.Tools) > 0 {
		body.Tools = make([]anthropicTool, len(req.Tools))
		for i, t := range req.Tools {
			schema := t.InputSchema
			if schema == nil {
				schema = map[string]any{"type": "object", "properties": map[string]any{}}
			}
			body.Tools[i] = anthropicTool{
				Name:        t.Name,
				Description: t.Description,
				InputSchema: schema,
			}
		}
		body.Tools[len(body.Tools)-1].CacheControl = ephemeral
	}

	lastUserIdx := -1
	for i, m := range req.Messages {
		if m.Role == RoleUser {
			lastUserIdx = i
		}
	}

	for i, m := range req.Messages {
		blocks := make([]anthropicContentBlock, 0, len(m.Content))
		for _, b := range m.Content {
			ab := toAnthropicBlock(b)
			if ab.Type != "" {
				blocks = append(blocks, ab)
			}
		}
		if len(blocks) == 0 {
			continue
		}
		if i == lastUserIdx {
			last := &blocks[len(blocks)-1]
			if last.Type == BlockText || last.Type == BlockToolResult {
				last.CacheControl = ephemeral
			}
		}
		body.Messages = append(body.Messages, anthropicMessage{
			Role:    m.Role,
			Content: blocks,
		})
	}
	return body
}

func parseAnthropicResponse(status int, raw []byte) (ChatResponse, error) {
	var parsed anthropicResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return ChatResponse{}, fmt.Errorf("decode anthropic response: %w", err)
	}
	if parsed.Type == "error" {
		// Anthropic can deliver an error envelope with HTTP 200 (for example
		// when a proxy or overload path rewrites the status).
		return ChatResponse{}, formatProviderAPIError("anthropic", status, raw)
	}
	if parsed.Type != "message" || strings.TrimSpace(parsed.ID) == "" || strings.TrimSpace(parsed.Role) == "" {
		return ChatResponse{}, fmt.Errorf("anthropic response is not a message (type=%q id=%q role=%q)", parsed.Type, parsed.ID, parsed.Role)
	}

	outBlocks := make([]ContentBlock, 0, len(parsed.Content))
	for _, b := range parsed.Content {
		outBlocks = append(outBlocks, fromAnthropicBlock(b))
	}

	stop := StopEndTurn
	switch parsed.StopReason {
	case "max_tokens", "model_context_window_exceeded":
		stop = StopMaxTokens
	case "tool_use":
		stop = StopToolUse
	}

	return ChatResponse{
		Content:    outBlocks,
		StopReason: stop,
		Model:      parsed.Model,
		Usage: Usage{
			InputTokens:       parsed.Usage.InputTokens,
			OutputTokens:      parsed.Usage.OutputTokens,
			CacheReadTokens:   parsed.Usage.CacheReadInputTokens,
			CacheCreateTokens: parsed.Usage.CacheCreationInputTokens,
		},
	}, nil
}

func (p *AnthropicProvider) endpoint() string {
	if strings.HasSuffix(p.baseURL, "/v1") {
		return p.baseURL + "/messages"
	}
	return p.baseURL + "/v1/messages"
}

func toAnthropicBlock(b ContentBlock) anthropicContentBlock {
	switch b.Type {
	case BlockText:
		return anthropicContentBlock{Type: BlockText, Text: b.Text}
	case BlockToolUse:
		in := b.Input
		if len(in) == 0 {
			in = json.RawMessage(`{}`)
		}
		return anthropicContentBlock{
			Type:  BlockToolUse,
			ID:    b.ID,
			Name:  b.Name,
			Input: in,
		}
	case BlockToolResult:
		return anthropicContentBlock{
			Type:      BlockToolResult,
			ToolUseID: b.ToolUseID,
			Content:   b.Content,
			IsError:   b.IsError,
		}
	case BlockThinking:
		return anthropicContentBlock{
			Type:      BlockThinking,
			Thinking:  b.Thinking,
			Signature: b.Signature,
		}
	case BlockRedactedThinking:
		return anthropicContentBlock{
			Type: BlockRedactedThinking,
			Data: b.Data,
		}
	default:
		return anthropicContentBlock{}
	}
}

func fromAnthropicBlock(b anthropicContentBlock) ContentBlock {
	switch b.Type {
	case BlockText:
		return ContentBlock{Type: BlockText, Text: b.Text}
	case BlockToolUse:
		in, inErr := normalizeToolObjectInput(string(b.Input))
		return ContentBlock{
			Type:       BlockToolUse,
			ID:         strings.TrimSpace(b.ID),
			Name:       strings.TrimSpace(b.Name),
			Input:      in,
			InputError: inErr,
		}
	case BlockThinking:
		return ContentBlock{
			Type:      BlockThinking,
			Thinking:  b.Thinking,
			Signature: b.Signature,
		}
	case BlockRedactedThinking:
		return ContentBlock{
			Type: BlockRedactedThinking,
			Data: b.Data,
		}
	default:
		return ContentBlock{Type: b.Type, Text: b.Text}
	}
}
