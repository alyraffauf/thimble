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
	defaultOpenAIBaseURL     = "https://api.openai.com/v1"
	defaultOpenRouterBaseURL = "https://openrouter.ai/api/v1"
)

// OpenAIProvider calls OpenAI-compatible Chat Completions endpoints (OpenAI,
// OpenRouter, Gemini OpenAI compatibility, Ollama, vLLM, LiteLLM).
type OpenAIProvider struct {
	name    string
	apiKey  string
	baseURL string
	client  *http.Client
}

// NewOpenAIProvider constructs an OpenAI-compatible Chat Completions provider.
func NewOpenAIProvider(name, apiKey, baseURL string, client *http.Client) *OpenAIProvider {
	if client == nil {
		client = newProviderClient(defaultHTTPTimeout)
	}
	name = strings.TrimSpace(name)
	if name == "" {
		name = config.ProviderOpenAI
	}
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		if name == config.ProviderOpenRouter {
			baseURL = defaultOpenRouterBaseURL
		} else {
			baseURL = defaultOpenAIBaseURL
		}
	}
	return &OpenAIProvider{
		name:    name,
		apiKey:  strings.TrimSpace(apiKey),
		baseURL: baseURL,
		client:  client,
	}
}

// Name returns the provider identifier.
func (p *OpenAIProvider) Name() string {
	return p.name
}

type openAIFunction struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters,omitempty"`
}

type openAITool struct {
	Type     string         `json:"type"`
	Function openAIFunction `json:"function"`
}

type openAIToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type openAIMessage struct {
	Role       string           `json:"role"`
	Content    any              `json:"content,omitempty"`
	ToolCalls  []openAIToolCall `json:"tool_calls,omitempty"`
	ToolCallID string           `json:"tool_call_id,omitempty"`
}

type openAIRequest struct {
	Model               string          `json:"model"`
	Messages            []openAIMessage `json:"messages"`
	Tools               []openAITool    `json:"tools,omitempty"`
	MaxTokens           int             `json:"max_tokens,omitempty"`
	MaxCompletionTokens int             `json:"max_completion_tokens,omitempty"`
}

type openAIError struct {
	Code    any    `json:"code"`
	Type    string `json:"type"`
	Message string `json:"message"`
}

func (e *openAIError) format(provider string) error {
	msg := strings.TrimSpace(e.Message)
	if msg == "" {
		msg = "provider returned an error payload"
	}
	if strings.TrimSpace(e.Type) != "" {
		return fmt.Errorf("%s error (%s): %s", provider, strings.TrimSpace(e.Type), msg)
	}
	if e.Code != nil {
		return fmt.Errorf("%s error (%v): %s", provider, e.Code, msg)
	}
	return fmt.Errorf("%s error: %s", provider, msg)
}

type openAIResponse struct {
	Model   string       `json:"model"`
	Error   *openAIError `json:"error,omitempty"`
	Choices []struct {
		FinishReason string       `json:"finish_reason"`
		Error        *openAIError `json:"error,omitempty"`
		Message      struct {
			Role      string           `json:"role"`
			Content   string           `json:"content"`
			ToolCalls []openAIToolCall `json:"tool_calls"`
		} `json:"message"`
	} `json:"choices"`
	Usage struct {
		PromptTokens        int `json:"prompt_tokens"`
		CompletionTokens    int `json:"completion_tokens"`
		PromptTokensDetails struct {
			CachedTokens int `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
	} `json:"usage"`
}

// Chat sends a Chat Completions turn and returns the normalized ChatResponse.
func (p *OpenAIProvider) Chat(ctx context.Context, req ChatRequest) (ChatResponse, error) {
	msgs := make([]openAIMessage, 0, len(req.Messages)+1)
	if strings.TrimSpace(req.System) != "" {
		msgs = append(msgs, openAIMessage{
			Role:    "system",
			Content: req.System,
		})
	}
	msgs = append(msgs, toOpenAIMessages(req.Messages)...)

	body := openAIRequest{
		Model:    req.Model,
		Messages: msgs,
	}
	maxTok := req.MaxTokens
	if maxTok <= 0 {
		maxTok = 8192
	}
	if p.useMaxCompletionTokens() {
		body.MaxCompletionTokens = maxTok
	} else {
		body.MaxTokens = maxTok
	}

	if len(req.Tools) > 0 {
		body.Tools = make([]openAITool, len(req.Tools))
		for i, t := range req.Tools {
			params := t.InputSchema
			if params == nil {
				params = map[string]any{"type": "object", "properties": map[string]any{}}
			}
			body.Tools[i] = openAITool{
				Type: "function",
				Function: openAIFunction{
					Name:        t.Name,
					Description: t.Description,
					Parameters:  params,
				},
			}
		}
	}

	payload, err := json.Marshal(body)
	if err != nil {
		return ChatResponse{}, fmt.Errorf("marshal %s request: %w", p.name, err)
	}

	headers := map[string]string{}
	if p.apiKey != "" {
		headers["Authorization"] = "Bearer " + p.apiKey
	}
	if p.name == config.ProviderOpenRouter {
		headers["HTTP-Referer"] = "https://tangled.org/aly.codes/thimble"
		headers["X-Title"] = "thimble"
	}

	endpoint := p.baseURL + "/chat/completions"
	status, raw, err := doJSONRequest(ctx, p.client, endpoint, headers, payload)
	if err != nil {
		return ChatResponse{}, fmt.Errorf("%s request: %w", p.name, err)
	}
	if status < 200 || status >= 300 {
		return ChatResponse{}, formatProviderAPIError(p.name, status, raw)
	}

	var parsed openAIResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return ChatResponse{}, fmt.Errorf("decode %s response: %w", p.name, err)
	}
	if parsed.Error != nil {
		return ChatResponse{}, parsed.Error.format(p.name)
	}
	if len(parsed.Choices) == 0 {
		return ChatResponse{}, fmt.Errorf("%s response returned no choices", p.name)
	}

	choice := parsed.Choices[0]
	if choice.Error != nil {
		return ChatResponse{}, choice.Error.format(p.name)
	}
	if choice.FinishReason == "error" {
		return ChatResponse{}, fmt.Errorf("%s response choice finished with error", p.name)
	}
	blocks := make([]ContentBlock, 0, 1+len(choice.Message.ToolCalls))
	if choice.Message.Content != "" {
		blocks = append(blocks, ContentBlock{
			Type: BlockText,
			Text: choice.Message.Content,
		})
	}
	for _, tc := range choice.Message.ToolCalls {
		in, inErr := normalizeToolObjectInput(tc.Function.Arguments)
		blocks = append(blocks, ContentBlock{
			Type:       BlockToolUse,
			ID:         strings.TrimSpace(tc.ID),
			Name:       strings.TrimSpace(tc.Function.Name),
			Input:      in,
			InputError: inErr,
		})
	}

	// Preserve StopMaxTokens when the model hit the output token limit even if
	// partial tool_calls were emitted, so callers never execute truncated calls.
	stop := StopEndTurn
	switch {
	case choice.FinishReason == "length":
		stop = StopMaxTokens
	case len(choice.Message.ToolCalls) > 0 || choice.FinishReason == "tool_calls":
		stop = StopToolUse
	}

	return ChatResponse{
		Content:    blocks,
		StopReason: stop,
		Model:      parsed.Model,
		Usage: Usage{
			InputTokens:     parsed.Usage.PromptTokens,
			OutputTokens:    parsed.Usage.CompletionTokens,
			CacheReadTokens: parsed.Usage.PromptTokensDetails.CachedTokens,
		},
	}, nil
}

func (p *OpenAIProvider) useMaxCompletionTokens() bool {
	return p.name == config.ProviderOpenAI && strings.Contains(strings.ToLower(p.baseURL), "api.openai.com")
}

func toOpenAIMessages(messages []Message) []openAIMessage {
	out := make([]openAIMessage, 0, len(messages))
	for _, m := range messages {
		switch m.Role {
		case RoleAssistant:
			var textParts []string
			var calls []openAIToolCall
			for _, b := range m.Content {
				switch b.Type {
				case BlockText:
					if b.Text != "" {
						textParts = append(textParts, b.Text)
					}
				case BlockToolUse:
					args := strings.TrimSpace(string(b.Input))
					if args == "" {
						args = "{}"
					}
					var tc openAIToolCall
					tc.ID = b.ID
					tc.Type = "function"
					tc.Function.Name = b.Name
					tc.Function.Arguments = args
					calls = append(calls, tc)
				}
			}
			if len(textParts) == 0 && len(calls) == 0 {
				continue
			}
			msg := openAIMessage{
				Role:      "assistant",
				ToolCalls: calls,
			}
			if len(textParts) > 0 {
				msg.Content = strings.Join(textParts, "\n")
			}
			out = append(out, msg)

		case RoleUser:
			var textParts []string
			for _, b := range m.Content {
				switch b.Type {
				case BlockToolResult:
					out = append(out, openAIMessage{
						Role:       "tool",
						ToolCallID: b.ToolUseID,
						Content:    b.Content,
					})
				case BlockText:
					if b.Text != "" {
						textParts = append(textParts, b.Text)
					}
				}
			}
			if len(textParts) > 0 {
				out = append(out, openAIMessage{
					Role:    "user",
					Content: strings.Join(textParts, "\n"),
				})
			}
		}
	}
	return out
}
