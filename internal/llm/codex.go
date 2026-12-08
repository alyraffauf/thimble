package llm

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/alyraffauf/thimble/internal/config"
)

const (
	defaultCodexBaseURL = "https://chatgpt.com/backend-api"
	maxCodexSSEBytes    = 32 * 1024 * 1024
)

// CodexTokenSource provides ChatGPT OAuth access tokens and account IDs for
// the Codex backend. *codexauth.TokenManager implements this interface.
type CodexTokenSource interface {
	AccessToken(ctx context.Context) (accessToken, accountID string, err error)
	ForceRefresh(ctx context.Context, rejectedAccessToken, rejectedAccountID string) (accessToken, accountID string, err error)
}

type codexAPIError struct {
	Retryable  bool
	RetryAfter time.Duration
	Message    string
	cause      error
}

func (e *codexAPIError) Error() string {
	return e.Message
}

func (e *codexAPIError) Unwrap() error {
	return e.cause
}

// capReader passes through at most remaining bytes and then reports
// errSSETooLarge if the underlying reader has more data, distinguishing cap
// exhaustion from a clean EOF.
type capReader struct {
	r         io.Reader
	remaining int64
}

func (c *capReader) Read(p []byte) (int, error) {
	if c.remaining <= 0 {
		var probe [1]byte
		for {
			n, err := c.r.Read(probe[:])
			if n > 0 {
				return 0, errSSETooLarge
			}
			if err != nil {
				return 0, err
			}
		}
	}
	if int64(len(p)) > c.remaining {
		p = p[:c.remaining]
	}
	n, err := c.r.Read(p)
	c.remaining -= int64(n)
	return n, err
}

// sseLineReader splits an SSE stream into lines terminated by "\n", "\r\n",
// or a bare "\r", including a "\r\n" pair split across reads.
type sseLineReader struct {
	br     *bufio.Reader
	buf    []byte
	skipLF bool
}

// next returns the next complete line without its terminator. At EOF (or on
// a read error) it returns the error; any unterminated partial line is dropped.
func (l *sseLineReader) next() ([]byte, error) {
	l.buf = l.buf[:0]
	for {
		b, err := l.br.ReadByte()
		if err != nil {
			return nil, err
		}
		if l.skipLF {
			l.skipLF = false
			if b == '\n' {
				continue
			}
		}
		switch b {
		case '\n':
			return l.buf, nil
		case '\r':
			l.skipLF = true
			return l.buf, nil
		default:
			l.buf = append(l.buf, b)
		}
	}
}

// CodexProvider implements Provider against ChatGPT's Codex Responses SSE
// endpoint using OAuth bearer credentials.
type CodexProvider struct {
	tokens     CodexTokenSource
	baseURL    string
	httpClient *http.Client
}

// NewCodexProvider constructs a CodexProvider using tokens for OAuth auth.
func NewCodexProvider(tokens CodexTokenSource, baseURL string, httpClient *http.Client) (*CodexProvider, error) {
	if tokens == nil {
		return nil, errors.New("codex provider requires a CodexTokenSource")
	}
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		baseURL = defaultCodexBaseURL
	}
	httpClient = guardProviderClient(httpClient, 0)
	return &CodexProvider{
		tokens:     tokens,
		baseURL:    baseURL,
		httpClient: httpClient,
	}, nil
}

func (p *CodexProvider) Name() string {
	return config.ProviderCodex
}

func (p *CodexProvider) endpointURL() string {
	if strings.HasSuffix(p.baseURL, "/codex/responses") {
		return p.baseURL
	}
	return p.baseURL + "/codex/responses"
}

func (p *CodexProvider) Chat(ctx context.Context, req ChatRequest) (ChatResponse, error) {
	sessionID := strings.TrimSpace(req.SessionID)
	if sessionID == "" {
		sessionID = newRandomHex(16)
	}

	payload, err := encodeCodexRequest(sessionID, req)
	if err != nil {
		return ChatResponse{}, err
	}

	token, accountID, err := p.tokens.AccessToken(ctx)
	if err != nil {
		return ChatResponse{}, err
	}

	endpoint := p.endpointURL()
	refreshed := false

	return retryLoop(ctx, maxRetryAttempts, func(ctx context.Context, attempt int) (ChatResponse, retryDecision, error) {
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
		if err != nil {
			return ChatResponse{}, retryDecision{}, fmt.Errorf("build codex request: %w", err)
		}
		httpReq.Header.Set("Authorization", "Bearer "+token)
		httpReq.Header.Set("Chatgpt-Account-Id", accountID)
		httpReq.Header.Set("Originator", "thimble")
		httpReq.Header.Set("User-Agent", "thimble")
		httpReq.Header.Set("Openai-Beta", "responses=experimental")
		httpReq.Header.Set("X-Codex-Routing-Hint", "model="+req.Model)
		httpReq.Header.Set("Session_id", sessionID)
		httpReq.Header.Set("X-Client-Request-Id", newRandomHex(16))
		httpReq.Header.Set("Content-Type", "application/json")
		httpReq.Header.Set("Accept", "text/event-stream")

		resp, err := p.httpClient.Do(httpReq)
		if err != nil {
			return ChatResponse{}, retryDecision{
				Retryable:      true,
				Delay:          retryDelay(attempt, nil),
				ConsumeAttempt: true,
			}, err
		}

		if resp.StatusCode == http.StatusUnauthorized && !refreshed {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			refreshed = true
			newTok, newAcct, rerr := p.tokens.ForceRefresh(ctx, token, accountID)
			if rerr != nil {
				return ChatResponse{}, retryDecision{}, fmt.Errorf("codex 401 refresh failed: %w", rerr)
			}
			token, accountID = newTok, newAcct
			return ChatResponse{}, retryDecision{
				Retryable:      true,
				Delay:          0,
				ConsumeAttempt: false,
			}, errors.New("codex 401 unauthorized; refreshed credentials")
		}

		if resp.StatusCode != http.StatusOK {
			errBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseBody))
			_ = resp.Body.Close()

			apiErr := classifyCodexHTTPError(resp.StatusCode, errBody, resp.Header, attempt)
			return ChatResponse{}, retryDecision{
				Retryable:      apiErr.Retryable,
				Delay:          apiErr.RetryAfter,
				ConsumeAttempt: true,
			}, apiErr
		}

		chatResp, parseErr := parseCodexSSE(resp.Body)
		_ = resp.Body.Close()
		if parseErr != nil {
			var apiErr *codexAPIError
			if errors.As(parseErr, &apiErr) && apiErr.Retryable {
				delay := apiErr.RetryAfter
				if delay <= 0 {
					delay = retryDelay(attempt, nil)
				}
				return ChatResponse{}, retryDecision{
					Retryable:      true,
					Delay:          delay,
					ConsumeAttempt: true,
				}, apiErr
			}
			return ChatResponse{}, retryDecision{}, parseErr
		}
		if strings.TrimSpace(chatResp.Model) == "" {
			chatResp.Model = req.Model
		}
		return chatResp, retryDecision{}, nil
	})
}

// encodeCodexRequest serializes ChatRequest into the Codex Responses wire
// payload. Note: ChatGPT's Codex backend rejects max_output_tokens, so
// req.MaxTokens is intentionally omitted.
func encodeCodexRequest(sessionID string, req ChatRequest) ([]byte, error) {
	input := make([]any, 0, len(req.Messages)+1)
	if strings.TrimSpace(req.System) != "" {
		input = append(input, map[string]any{
			"role":    "developer",
			"content": req.System,
		})
	}

	for _, msg := range req.Messages {
		switch msg.Role {
		case RoleUser:
			for _, b := range msg.Content {
				switch b.Type {
				case BlockText:
					if b.Text != "" {
						input = append(input, map[string]any{
							"role":    "user",
							"content": b.Text,
						})
					}
				case BlockToolResult:
					out := b.Content
					if out == "" {
						out = "(empty)"
					}
					input = append(input, map[string]any{
						"type":    "function_call_output",
						"call_id": b.ToolUseID,
						"output":  out,
					})
				}
			}

		case RoleAssistant:
			for _, b := range msg.Content {
				switch b.Type {
				case BlockThinking:
					if b.Data != "" && json.Valid([]byte(b.Data)) {
						input = append(input, json.RawMessage(b.Data))
					}
				case BlockText:
					if b.Text != "" {
						item := map[string]any{
							"type": "message",
							"role": "assistant",
							"content": []map[string]any{{
								"type": "output_text",
								"text": b.Text,
							}},
						}
						if phase := strings.TrimSpace(b.Phase); phase != "" {
							item["phase"] = phase
						}
						input = append(input, item)
					}
				case BlockToolUse:
					args := strings.TrimSpace(string(b.Input))
					if args == "" {
						args = "{}"
					}
					input = append(input, map[string]any{
						"type":      "function_call",
						"call_id":   b.ID,
						"name":      b.Name,
						"arguments": args,
					})
				}
			}
		}
	}

	reasoning := map[string]any{"summary": "auto"}
	if effort := strings.TrimSpace(req.ReasoningEffort); effort != "" {
		reasoning["effort"] = effort
	}

	body := map[string]any{
		"model":               req.Model,
		"stream":              true,
		"store":               false,
		"include":             []string{"reasoning.encrypted_content"},
		"input":               input,
		"tool_choice":         "auto",
		"parallel_tool_calls": true,
		"text":                map[string]any{"verbosity": "low"},
		"reasoning":           reasoning,
		"prompt_cache_key":    sessionID,
	}

	if len(req.Tools) > 0 {
		tools := make([]map[string]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			tools = append(tools, map[string]any{
				"type":        "function",
				"name":        t.Name,
				"description": t.Description,
				"parameters":  t.InputSchema,
				"strict":      nil,
			})
		}
		body["tools"] = tools
	}

	return json.Marshal(body)
}

// errSSETooLarge reports that a Codex SSE stream exceeded its byte cap. It is
// not retryable: a retry would request the same oversized response.
var errSSETooLarge = errors.New("codex SSE stream exceeded size limit")

func parseCodexSSE(r io.Reader) (ChatResponse, error) {
	return parseCodexSSELimited(r, maxCodexSSEBytes)
}

type codexSSEParser struct {
	dataLines   []string
	fallbackOut []json.RawMessage
	completed   *codexResponsePayload
	terminal    bool
}

func (p *codexSSEParser) flush() error {
	if len(p.dataLines) == 0 {
		return nil
	}
	raw := strings.TrimSpace(strings.Join(p.dataLines, "\n"))
	p.dataLines = p.dataLines[:0]
	if raw == "" || raw == "[DONE]" {
		return nil
	}

	var ev struct {
		Type     string                `json:"type"`
		Response *codexResponsePayload `json:"response"`
		Item     json.RawMessage       `json:"item"`
		Error    *codexStreamError     `json:"error"`
		Code     string                `json:"code"`
		Message  string                `json:"message"`
	}
	if err := json.Unmarshal([]byte(raw), &ev); err != nil {
		return fmt.Errorf("codex SSE protocol error: invalid JSON event: %w", err)
	}

	switch ev.Type {
	case "response.output_item.done":
		if len(bytes.TrimSpace(ev.Item)) == 0 {
			return errors.New("codex SSE protocol error: response.output_item.done missing item")
		}
		p.fallbackOut = append(p.fallbackOut, ev.Item)
	case "response.completed":
		if ev.Response == nil {
			return errors.New("codex SSE protocol error: response.completed missing response payload")
		}
		p.completed = ev.Response
		p.terminal = true
	case "response.incomplete":
		reason := "unknown"
		if ev.Response != nil && ev.Response.IncompleteDetails != nil && strings.TrimSpace(ev.Response.IncompleteDetails.Reason) != "" {
			reason = strings.TrimSpace(ev.Response.IncompleteDetails.Reason)
		}
		return &codexAPIError{
			Retryable: false,
			Message:   fmt.Sprintf("codex response incomplete (%s)", reason),
		}
	case "response.failed":
		if ev.Response != nil && ev.Response.Error != nil {
			return classifyCodexStreamError(ev.Response.Error)
		}
		return &codexAPIError{Retryable: false, Message: "codex response failed"}
	case "error":
		if ev.Error != nil {
			return classifyCodexStreamError(ev.Error)
		}
		return classifyCodexStreamError(&codexStreamError{
			Code:    ev.Code,
			Message: ev.Message,
		})
	}
	return nil
}

// parseCodexSSELimited parses a Codex Responses SSE stream, reading at most
// limit bytes. Lines may end in "\n", "\r\n", or a bare "\r" (WHATWG SSE).
// An event that is not terminated by a blank line before EOF is discarded,
// so a truncated stream never reports a completed turn.
func parseCodexSSELimited(r io.Reader, limit int64) (ChatResponse, error) {
	lines := sseLineReader{br: bufio.NewReaderSize(&capReader{r: r, remaining: limit}, 64*1024)}
	var parser codexSSEParser

	for {
		line, err := lines.next()
		if err != nil {
			if errors.Is(err, io.EOF) {
				// WHATWG SSE: pending data at EOF is discarded, never dispatched.
				break
			}
			if errors.Is(err, errSSETooLarge) {
				return ChatResponse{}, &codexAPIError{
					Retryable: false,
					Message:   fmt.Sprintf("read codex SSE stream: %v (limit %d bytes)", err, limit),
					cause:     err,
				}
			}
			return ChatResponse{}, &codexAPIError{
				Retryable: true,
				Message:   fmt.Sprintf("read codex SSE stream: %v", err),
				cause:     err,
			}
		}
		if len(line) == 0 {
			if ferr := parser.flush(); ferr != nil {
				return ChatResponse{}, ferr
			}
			if parser.terminal {
				break
			}
			continue
		}
		if line[0] == ':' {
			continue // comment / keepalive
		}
		field, value, hasColon := strings.Cut(string(line), ":")
		if hasColon {
			value = strings.TrimPrefix(value, " ")
		}
		if field == "data" {
			parser.dataLines = append(parser.dataLines, value)
		}
	}

	if !parser.terminal || parser.completed == nil {
		return ChatResponse{}, &codexAPIError{
			Retryable: true,
			Message:   "codex stream ended without response.completed event",
		}
	}

	outputItems := parser.completed.Output
	if len(outputItems) == 0 && len(parser.fallbackOut) > 0 {
		outputItems = parser.fallbackOut
	}

	blocks, hasToolCall, err := decodeCodexOutputItems(outputItems)
	if err != nil {
		return ChatResponse{}, err
	}

	stopReason := StopEndTurn
	if hasToolCall {
		stopReason = StopToolUse
	}

	return ChatResponse{
		Content:    blocks,
		StopReason: stopReason,
		Model:      parser.completed.Model,
		Usage: Usage{
			InputTokens:     parser.completed.Usage.InputTokens,
			OutputTokens:    parser.completed.Usage.OutputTokens,
			CacheReadTokens: parser.completed.Usage.InputTokensDetails.CachedTokens,
		},
	}, nil
}

type codexStreamError struct {
	Type            string  `json:"type"`
	Code            string  `json:"code"`
	Message         string  `json:"message"`
	ResetsInSeconds float64 `json:"resets_in_seconds"`
}

type codexResponsePayload struct {
	Model             string            `json:"model"`
	Status            string            `json:"status"`
	Output            []json.RawMessage `json:"output"`
	IncompleteDetails *struct {
		Reason string `json:"reason"`
	} `json:"incomplete_details"`
	Usage struct {
		InputTokens        int `json:"input_tokens"`
		OutputTokens       int `json:"output_tokens"`
		InputTokensDetails struct {
			CachedTokens int `json:"cached_tokens"`
		} `json:"input_tokens_details"`
	} `json:"usage"`
	Error *codexStreamError `json:"error"`
}

func decodeCodexOutputItems(items []json.RawMessage) ([]ContentBlock, bool, error) {
	var (
		blocks      []ContentBlock
		hasToolCall bool
	)
	for i, raw := range items {
		var head struct {
			Type             string `json:"type"`
			Status           string `json:"status"`
			Phase            string `json:"phase"`
			EncryptedContent string `json:"encrypted_content"`
			CallID           string `json:"call_id"`
			Name             string `json:"name"`
			Arguments        string `json:"arguments"`
			Content          []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		}
		if err := json.Unmarshal(raw, &head); err != nil {
			return nil, false, fmt.Errorf("codex output item %d is malformed JSON: %w", i, err)
		}

		switch head.Type {
		case "reasoning":
			if strings.TrimSpace(head.EncryptedContent) != "" {
				blocks = append(blocks, ContentBlock{
					Type: BlockThinking,
					Data: string(raw),
				})
			}
		case "message":
			for _, part := range head.Content {
				if (part.Type == "output_text" || part.Type == "text") && part.Text != "" {
					blocks = append(blocks, ContentBlock{
						Type:  BlockText,
						Text:  part.Text,
						Phase: strings.TrimSpace(head.Phase),
					})
				}
			}
		case "function_call":
			if strings.EqualFold(strings.TrimSpace(head.Status), "incomplete") {
				return nil, false, fmt.Errorf("codex returned incomplete function_call %q", head.Name)
			}
			callID := strings.TrimSpace(head.CallID)
			name := strings.TrimSpace(head.Name)
			if callID == "" || name == "" {
				return nil, false, fmt.Errorf("codex returned malformed function_call (call_id=%q name=%q)", callID, name)
			}
			args := strings.TrimSpace(head.Arguments)
			if args == "" {
				args = "{}"
			}
			var obj map[string]any
			if err := json.Unmarshal([]byte(args), &obj); err != nil || obj == nil {
				return nil, false, fmt.Errorf("codex function_call %q returned invalid JSON object arguments: %s", name, truncateText(args, 200))
			}
			hasToolCall = true
			blocks = append(blocks, ContentBlock{
				Type:  BlockToolUse,
				ID:    callID,
				Name:  name,
				Input: json.RawMessage(args),
			})
		}
	}
	return blocks, hasToolCall, nil
}

func classifyCodexHTTPError(status int, body []byte, hdr http.Header, attempt int) *codexAPIError {
	message := strings.TrimSpace(string(body))
	var parsed struct {
		Detail          string           `json:"detail"`
		ResetsInSeconds float64          `json:"resets_in_seconds"`
		Error           codexStreamError `json:"error"`
	}
	if err := json.Unmarshal(body, &parsed); err == nil {
		if parsed.Error.Message != "" {
			message = parsed.Error.Message
		} else if parsed.Detail != "" {
			message = parsed.Detail
		}
		if parsed.Error.ResetsInSeconds <= 0 {
			parsed.Error.ResetsInSeconds = parsed.ResetsInSeconds
		}
		if status == http.StatusTooManyRequests {
			return classifyCodexRateLimit(parsed.Error.Type, parsed.Error.Code, message, parsed.Error.ResetsInSeconds, attempt, hdr)
		}
	}
	if status == http.StatusTooManyRequests {
		return classifyCodexRateLimit("", "", message, 0, attempt, hdr)
	}
	return &codexAPIError{
		Retryable:  isRetryableStatus(status),
		RetryAfter: retryDelay(attempt, hdr),
		Message:    fmt.Sprintf("codex API error (%d): %s", status, message),
	}
}

func classifyCodexStreamError(e *codexStreamError) *codexAPIError {
	if e == nil {
		return &codexAPIError{Retryable: false, Message: "codex stream error"}
	}
	errType := strings.TrimSpace(e.Type)
	code := strings.TrimSpace(e.Code)
	msg := strings.TrimSpace(e.Message)
	if msg == "" {
		msg = code
	}
	if msg == "" {
		msg = "codex stream error"
	}

	switch {
	case errType == "usage_limit_reached" || code == "usage_limit_reached":
		return &codexAPIError{
			Retryable: false,
			Message:   fmt.Sprintf("codex usage limit reached: %s", msg),
		}
	case errType == "rate_limit_exceeded" || code == "rate_limit_exceeded":
		return classifyCodexRateLimit(errType, code, msg, e.ResetsInSeconds, 1, nil)
	case code == "server_error" || code == "overloaded" || code == "server_is_overloaded" || code == "slow_down" ||
		errType == "server_is_overloaded" || errType == "slow_down":
		label := code
		if label == "" {
			label = errType
		}
		return &codexAPIError{
			Retryable: true,
			Message:   fmt.Sprintf("codex transient stream error (%s): %s", label, msg),
		}
	default:
		if code != "" {
			return &codexAPIError{Retryable: false, Message: fmt.Sprintf("codex stream error (%s): %s", code, msg)}
		}
		return &codexAPIError{Retryable: false, Message: fmt.Sprintf("codex stream error: %s", msg)}
	}
}

func classifyCodexRateLimit(errType, code, message string, resetsInSeconds float64, attempt int, hdr http.Header) *codexAPIError {
	if errType == "usage_limit_reached" || code == "usage_limit_reached" {
		return &codexAPIError{
			Retryable: false,
			Message:   fmt.Sprintf("codex usage limit reached (429): %s", message),
		}
	}
	delay := retryDelay(attempt, hdr)
	if d, ok := retryAfterSeconds(resetsInSeconds); ok && d > 0 {
		delay = d
	}
	return &codexAPIError{
		Retryable:  true,
		RetryAfter: delay,
		Message:    fmt.Sprintf("codex rate limit exceeded: %s", message),
	}
}

func newRandomHex(nBytes int) string {
	buf := make([]byte, nBytes)
	_, _ = rand.Read(buf)
	return hex.EncodeToString(buf)
}
