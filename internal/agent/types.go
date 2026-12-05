package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/alyraffauf/thimble/internal/config"
)

const (
	RoleUser      = "user"
	RoleAssistant = "assistant"

	BlockText             = "text"
	BlockToolUse          = "tool_use"
	BlockToolResult       = "tool_result"
	BlockThinking         = "thinking"
	BlockRedactedThinking = "redacted_thinking"

	StopEndTurn   = "end_turn"
	StopToolUse   = "tool_use"
	StopMaxTokens = "max_tokens"
	StopMaxTurns  = "max_turns"

	defaultHTTPTimeout = 2 * time.Minute
	maxResponseBody    = 8 * 1024 * 1024
	maxRetryAttempts   = 3
	maxRetryAfter      = 30 * time.Second
)

// ContentBlock represents a provider-neutral message content part persisted in
// SQLite across multi-turn PR review sessions.
type ContentBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text,omitempty"`
	Phase     string          `json:"phase,omitempty"`
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
	ToolUseID string          `json:"tool_use_id,omitempty"`
	Content   string          `json:"content,omitempty"`
	IsError   bool            `json:"is_error,omitempty"`
	Thinking  string          `json:"thinking,omitempty"`
	Signature string          `json:"signature,omitempty"`
	Data      string          `json:"data,omitempty"`
}

// Message is a single user or assistant turn in a conversation.
type Message struct {
	Role    string         `json:"role"`
	Content []ContentBlock `json:"content"`
}

// ToolDef describes a callable tool using JSON Schema for its input object.
type ToolDef struct {
	Name        string
	Description string
	InputSchema map[string]any
}

// ChatRequest is a single model completion request.
type ChatRequest struct {
	Model           string
	System          string
	Messages        []Message
	Tools           []ToolDef
	MaxTokens       int
	SessionID       string
	ReasoningEffort string
}

// Usage reports token consumption for a single model completion.
type Usage struct {
	InputTokens       int
	OutputTokens      int
	CacheReadTokens   int
	CacheCreateTokens int
}

// ChatResponse is the normalized response from an LLM provider.
type ChatResponse struct {
	Content    []ContentBlock
	StopReason string
	Model      string
	Usage      Usage
}

// Provider executes chat completion turns against an LLM API.
type Provider interface {
	Name() string
	Chat(ctx context.Context, req ChatRequest) (ChatResponse, error)
}

// ToolHandler executes a named tool call and returns text output for the model.
type ToolHandler func(ctx context.Context, input json.RawMessage) (string, error)

// Tool binds a ToolDef to its execution handler.
type Tool struct {
	Def     ToolDef
	Handler ToolHandler
}

// ProviderOptions carries optional transport and OAuth dependencies for NewProvider.
type ProviderOptions struct {
	HTTPClient  *http.Client
	CodexTokens CodexTokenSource
}

// NewProvider builds an LLM Provider from AgentConfig, provider API key
// environment variables (ANTHROPIC_API_KEY, OPENAI_API_KEY, OPENROUTER_API_KEY),
// or Codex OAuth credentials for provider = "codex".
func NewProvider(cfg config.AgentConfig, opts ProviderOptions) (Provider, error) {
	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: defaultHTTPTimeout}
	}

	provider := strings.ToLower(strings.TrimSpace(cfg.Provider))
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")

	switch provider {
	case config.ProviderAnthropic:
		apiKey := strings.TrimSpace(os.Getenv("ANTHROPIC_API_KEY"))
		if apiKey == "" && baseURL == "" {
			return nil, errors.New("ANTHROPIC_API_KEY is required for agent.provider = \"anthropic\"")
		}
		return NewAnthropicProvider(apiKey, baseURL, httpClient), nil

	case config.ProviderOpenAI:
		apiKey := strings.TrimSpace(os.Getenv("OPENAI_API_KEY"))
		if apiKey == "" && baseURL == "" {
			return nil, errors.New("OPENAI_API_KEY is required for agent.provider = \"openai\" (or set agent.base_url for a local OpenAI-compatible server)")
		}
		return NewOpenAIProvider(config.ProviderOpenAI, apiKey, baseURL, httpClient), nil

	case config.ProviderOpenRouter:
		apiKey := strings.TrimSpace(os.Getenv("OPENROUTER_API_KEY"))
		if apiKey == "" && baseURL == "" {
			return nil, errors.New("OPENROUTER_API_KEY is required for agent.provider = \"openrouter\"")
		}
		if baseURL == "" {
			baseURL = defaultOpenRouterBaseURL
		}
		return NewOpenAIProvider(config.ProviderOpenRouter, apiKey, baseURL, httpClient), nil

	case config.ProviderCodex:
		return NewCodexProvider(opts.CodexTokens, baseURL, httpClient)

	default:
		return nil, fmt.Errorf("unsupported agent provider %q", cfg.Provider)
	}
}

// doJSONRequest executes a JSON POST with bounded retry on transient 429/5xx
// responses, respecting Retry-After headers and context cancellation.
func doJSONRequest(
	ctx context.Context,
	client *http.Client,
	endpoint string,
	headers map[string]string,
	payload []byte,
) (int, []byte, error) {
	var (
		lastStatus int
		lastBody   []byte
		lastErr    error
		nextDelay  time.Duration
	)

	for attempt := 0; attempt < maxRetryAttempts; attempt++ {
		if attempt > 0 {
			if err := sleepCtx(ctx, nextDelay); err != nil {
				return 0, nil, err
			}
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
		if err != nil {
			return 0, nil, fmt.Errorf("build request %q: %w", endpoint, err)
		}
		req.Header.Set("Content-Type", "application/json")
		for k, v := range headers {
			req.Header.Set(k, v)
		}

		resp, err := client.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return 0, nil, ctx.Err()
			}
			lastErr = err
			nextDelay = retryDelay(attempt+1, nil)
			continue
		}

		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBody))
		_ = resp.Body.Close()
		if readErr != nil {
			lastErr = readErr
			nextDelay = retryDelay(attempt+1, nil)
			continue
		}

		if !isRetryableStatus(resp.StatusCode) {
			return resp.StatusCode, body, nil
		}

		lastStatus = resp.StatusCode
		lastBody = body
		lastErr = nil
		nextDelay = retryDelay(attempt+1, resp.Header)
	}

	if lastErr != nil {
		return 0, nil, lastErr
	}
	return lastStatus, lastBody, nil
}

func isRetryableStatus(code int) bool {
	switch code {
	case http.StatusTooManyRequests,
		http.StatusInternalServerError,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout,
		529: // Anthropic overloaded
		return true
	default:
		return false
	}
}

func retryDelay(attempt int, hdr http.Header) time.Duration {
	if hdr != nil {
		if raw := strings.TrimSpace(hdr.Get("Retry-After")); raw != "" {
			if secs, err := strconv.Atoi(raw); err == nil && secs > 0 {
				d := time.Duration(secs) * time.Second
				if d > maxRetryAfter {
					return maxRetryAfter
				}
				return d
			}
		}
	}
	d := time.Duration(1<<uint(attempt-1)) * time.Second
	if d > maxRetryAfter {
		return maxRetryAfter
	}
	return d
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func truncateText(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	const notice = "\n... (truncated)"
	cut := maxBytes - len(notice)
	if cut < 0 {
		cut = 0
	}
	// Avoid splitting a multi-byte UTF-8 rune.
	for cut > 0 && (s[cut]&0xC0) == 0x80 {
		cut--
	}
	return s[:cut] + notice
}

func formatProviderAPIError(provider string, status int, raw []byte) error {
	var apiErr struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &apiErr); err == nil && apiErr.Error.Message != "" {
		return fmt.Errorf("%s API %d (%s): %s", provider, status, apiErr.Error.Type, apiErr.Error.Message)
	}
	return fmt.Errorf("%s API %d: %s", provider, status, truncateText(strings.TrimSpace(string(raw)), 512))
}
