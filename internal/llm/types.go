package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/alyraffauf/thimble/internal/config"
	"github.com/alyraffauf/thimble/internal/gitcmd"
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
	Type       string          `json:"type"`
	Text       string          `json:"text,omitempty"`
	Phase      string          `json:"phase,omitempty"`
	ID         string          `json:"id,omitempty"`
	Name       string          `json:"name,omitempty"`
	Input      json.RawMessage `json:"input,omitempty"`
	InputError string          `json:"-"`
	ToolUseID  string          `json:"tool_use_id,omitempty"`
	Content    string          `json:"content,omitempty"`
	IsError    bool            `json:"is_error,omitempty"`
	Thinking   string          `json:"thinking,omitempty"`
	Signature  string          `json:"signature,omitempty"`
	Data       string          `json:"data,omitempty"`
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

// ProviderOptions carries explicit credentials, transport, and OAuth
// dependencies for NewProvider. Callers (such as CLI wiring) read environment
// variables and pass the resolved APIKey here.
type ProviderOptions struct {
	HTTPClient  *http.Client
	APIKey      string
	CodexTokens CodexTokenSource
}

func newProviderClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout:       timeout,
		CheckRedirect: refuseRedirect,
	}
}

// refuseRedirect stops every provider redirect at the 3xx response so API
// keys, OAuth/account headers, and request bodies never reach another host.
func refuseRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

// guardProviderClient returns a shallow copy of client (or a new client with
// timeout when nil) that refuses redirects, preserving the caller's Transport
// and Timeout without mutating the caller's client.
func guardProviderClient(client *http.Client, timeout time.Duration) *http.Client {
	if client == nil {
		return newProviderClient(timeout)
	}
	guarded := *client
	guarded.CheckRedirect = refuseRedirect
	return &guarded
}

// NewProvider builds an LLM Provider from AgentConfig and explicit ProviderOptions.
func NewProvider(cfg config.AgentConfig, opts ProviderOptions) (Provider, error) {
	provider := strings.ToLower(strings.TrimSpace(cfg.Provider))
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	apiKey := strings.TrimSpace(opts.APIKey)

	httpClient := opts.HTTPClient
	if httpClient == nil {
		if provider == config.ProviderCodex {
			httpClient = newProviderClient(0)
		} else {
			httpClient = newProviderClient(defaultHTTPTimeout)
		}
	}

	switch provider {
	case config.ProviderAnthropic:
		if apiKey == "" && baseURL == "" {
			return nil, errors.New("ANTHROPIC_API_KEY is required for agent.provider = \"anthropic\"")
		}
		return NewAnthropicProvider(apiKey, baseURL, httpClient), nil

	case config.ProviderOpenAI:
		if apiKey == "" && baseURL == "" {
			return nil, errors.New("OPENAI_API_KEY is required for agent.provider = \"openai\" (or set agent.base_url for a local OpenAI-compatible server)")
		}
		return NewOpenAIProvider(config.ProviderOpenAI, apiKey, baseURL, httpClient), nil

	case config.ProviderOpenRouter:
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

type retryDecision struct {
	Retryable      bool
	Delay          time.Duration
	ConsumeAttempt bool
}

// retryLoop runs fn with bounded retry attempts, backoff delays, and context
// cancellation checks shared across all provider adapters.
func retryLoop[T any](
	ctx context.Context,
	maxAttempts int,
	fn func(ctx context.Context, attempt int) (T, retryDecision, error),
) (T, error) {
	var (
		zero      T
		lastErr   error
		nextDelay time.Duration
	)
	if maxAttempts < 1 {
		maxAttempts = 1
	}

	for attempt := 0; attempt < maxAttempts; attempt++ {
		if nextDelay > 0 {
			if err := sleepCtx(ctx, nextDelay); err != nil {
				return zero, err
			}
			nextDelay = 0
		}

		res, decision, err := fn(ctx, attempt+1)
		if err == nil {
			return res, nil
		}
		if ctx.Err() != nil {
			return zero, ctx.Err()
		}
		if !decision.Retryable {
			return zero, err
		}
		lastErr = err
		nextDelay = decision.Delay
		if !decision.ConsumeAttempt {
			attempt--
		}
	}
	return zero, lastErr
}

type jsonResponse struct {
	Status int
	Body   []byte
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
	)
	res, err := retryLoop(ctx, maxRetryAttempts, func(ctx context.Context, attempt int) (jsonResponse, retryDecision, error) {
		lastStatus = 0
		lastBody = nil
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
		if err != nil {
			return jsonResponse{}, retryDecision{}, fmt.Errorf("build request %q: %w", endpoint, err)
		}
		req.Header.Set("Content-Type", "application/json")
		for k, v := range headers {
			req.Header.Set(k, v)
		}

		resp, err := client.Do(req)
		if err != nil {
			return jsonResponse{}, retryDecision{
				Retryable:      true,
				Delay:          retryDelay(attempt, nil),
				ConsumeAttempt: true,
			}, err
		}

		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBody+1))
		_ = resp.Body.Close()
		if readErr != nil {
			return jsonResponse{}, retryDecision{
				Retryable:      true,
				Delay:          retryDelay(attempt, nil),
				ConsumeAttempt: true,
			}, readErr
		}
		if len(body) > maxResponseBody {
			return jsonResponse{}, retryDecision{}, fmt.Errorf("provider response exceeded %d bytes", maxResponseBody)
		}

		if !isRetryableStatus(resp.StatusCode) {
			return jsonResponse{Status: resp.StatusCode, Body: body}, retryDecision{}, nil
		}

		lastStatus = resp.StatusCode
		lastBody = body
		return jsonResponse{}, retryDecision{
			Retryable:      true,
			Delay:          retryDelay(attempt, resp.Header),
			ConsumeAttempt: true,
		}, fmt.Errorf("HTTP %d", resp.StatusCode)
	})
	if err != nil {
		// Cancellation (including during retry backoff) must surface as an
		// error, never as the previous attempt's retryable HTTP response.
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
			return 0, nil, err
		}
		if lastStatus != 0 {
			return lastStatus, lastBody, nil
		}
		return 0, nil, err
	}
	return res.Status, res.Body, nil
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
				// Clamp before multiplying so huge values cannot overflow
				// into a negative time.Duration.
				if secs >= int(maxRetryAfter/time.Second) {
					return maxRetryAfter
				}
				return time.Duration(secs) * time.Second
			}
		}
	}
	if attempt < 1 {
		attempt = 1
	}
	if attempt > 6 { // 1<<5 s = 32 s already exceeds maxRetryAfter
		return maxRetryAfter
	}
	d := time.Duration(1<<uint(attempt-1)) * time.Second
	if d > maxRetryAfter {
		return maxRetryAfter
	}
	return d
}

// retryAfterSeconds converts a provider-supplied delay in seconds to a
// duration in [0, maxRetryAfter]. NaN, infinities, and non-positive values
// report ok=false; values at or above the cap clamp before conversion so they
// cannot overflow time.Duration.
func retryAfterSeconds(secs float64) (time.Duration, bool) {
	if math.IsNaN(secs) || math.IsInf(secs, 0) || secs <= 0 {
		return 0, false
	}
	if secs >= maxRetryAfter.Seconds() {
		return maxRetryAfter, true
	}
	return time.Duration(secs * float64(time.Second)), true
}

var sleepCtx = defaultSleepCtx

func defaultSleepCtx(ctx context.Context, d time.Duration) error {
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
	out, _ := gitcmd.ClipUTF8WithNotice(s, maxBytes, "\n... (truncated)")
	return out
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

func normalizeToolObjectInput(raw string) (json.RawMessage, string) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return json.RawMessage(`{}`), ""
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(trimmed), &obj); err != nil || obj == nil {
		return json.RawMessage(`{}`), fmt.Sprintf("tool call arguments must be a valid JSON object: %s", truncateText(trimmed, 200))
	}
	return json.RawMessage(trimmed), ""
}
