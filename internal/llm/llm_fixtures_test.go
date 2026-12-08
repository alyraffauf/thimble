package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

// fixtureClient answers every request with status and body, recording the
// last request for wire-level assertions.
func fixtureClient(status int, body string, lastReq **http.Request, lastBody *[]byte) *http.Client {
	return &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		raw, _ := io.ReadAll(req.Body)
		if lastReq != nil {
			*lastReq = req
		}
		if lastBody != nil {
			*lastBody = raw
		}
		return &http.Response{
			StatusCode: status,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
		}, nil
	})}
}

// TestAnthropicLiteralWireFixtures decodes literal Messages API payloads (as
// documented on the wire, not produced by this package's own structs).
func TestAnthropicLiteralWireFixtures(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		body    string
		want    ChatResponse
		wantErr []string
	}{
		{
			name: "tool_use turn with thinking and cache usage",
			body: `{"id":"msg_01XFDUDYJgAACzvnptvVoYEL","type":"message","role":"assistant","model":"claude-sonnet-5-5",
				"content":[
					{"type":"thinking","thinking":"I should read main.go first.","signature":"EqQBCgIYAhIM1gbcDa9GJwZA2b3h"},
					{"type":"redacted_thinking","data":"EmwKAhgBEgy3va3pzix/LafPsn4a"},
					{"type":"text","text":"Let me read the file."},
					{"type":"tool_use","id":"toolu_01A09q90qw90lq917835lq9","name":"read_file","input":{"path":"main.go","limit":20}}
				],
				"stop_reason":"tool_use","stop_sequence":null,
				"usage":{"input_tokens":2095,"output_tokens":503,"cache_creation_input_tokens":2051,"cache_read_input_tokens":12}}`,
			want: ChatResponse{
				Content: []ContentBlock{
					{Type: BlockThinking, Thinking: "I should read main.go first.", Signature: "EqQBCgIYAhIM1gbcDa9GJwZA2b3h"},
					{Type: BlockRedactedThinking, Data: "EmwKAhgBEgy3va3pzix/LafPsn4a"},
					{Type: BlockText, Text: "Let me read the file."},
					{Type: BlockToolUse, ID: "toolu_01A09q90qw90lq917835lq9", Name: "read_file", Input: json.RawMessage(`{"path":"main.go","limit":20}`)},
				},
				StopReason: StopToolUse,
				Model:      "claude-sonnet-5-5",
				Usage:      Usage{InputTokens: 2095, OutputTokens: 503, CacheReadTokens: 12, CacheCreateTokens: 2051},
			},
		},
		{
			name: "plain end_turn text",
			body: `{"id":"msg_02","type":"message","role":"assistant","model":"claude-haiku-5-5","content":[{"type":"text","text":"LGTM."}],"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":3}}`,
			want: ChatResponse{
				Content:    []ContentBlock{{Type: BlockText, Text: "LGTM."}},
				StopReason: StopEndTurn,
				Model:      "claude-haiku-5-5",
				Usage:      Usage{InputTokens: 10, OutputTokens: 3},
			},
		},
		{
			name: "max_tokens",
			body: `{"id":"msg_03","type":"message","role":"assistant","model":"m","content":[{"type":"text","text":"partial"}],"stop_reason":"max_tokens","usage":{"input_tokens":1,"output_tokens":8192}}`,
			want: ChatResponse{
				Content:    []ContentBlock{{Type: BlockText, Text: "partial"}},
				StopReason: StopMaxTokens,
				Model:      "m",
				Usage:      Usage{InputTokens: 1, OutputTokens: 8192},
			},
		},
		{
			name:    "HTTP 200 error envelope",
			body:    `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`,
			wantErr: []string{"overloaded_error", "Overloaded"},
		},
		{
			name:    "missing type",
			body:    `{"id":"msg_04","role":"assistant","model":"m","content":[{"type":"text","text":"x"}],"stop_reason":"end_turn"}`,
			wantErr: []string{"not a message"},
		},
		{
			name:    "missing id",
			body:    `{"type":"message","role":"assistant","model":"m","content":[],"stop_reason":"end_turn"}`,
			wantErr: []string{"not a message"},
		},
		{
			name:    "missing role",
			body:    `{"type":"message","id":"msg_05","model":"m","content":[],"stop_reason":"end_turn"}`,
			wantErr: []string{"not a message"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := NewAnthropicProvider("k", "https://api.anthropic.example", fixtureClient(http.StatusOK, tc.body, nil, nil))
			got, err := p.Chat(context.Background(), ChatRequest{Model: "m"})
			if tc.wantErr != nil {
				if err == nil {
					t.Fatalf("want error, got %+v", got)
				}
				for _, frag := range tc.wantErr {
					if !strings.Contains(err.Error(), frag) {
						t.Fatalf("error %q missing %q", err, frag)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("Chat: %v", err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("ChatResponse mismatch:\n got: %+v\nwant: %+v", got, tc.want)
			}
		})
	}
}

// TestAnthropicRequestLiteralKeys asserts the outgoing wire keys Anthropic
// documents for prompt caching and tool results.
func TestAnthropicRequestLiteralKeys(t *testing.T) {
	t.Parallel()
	var req *http.Request
	var body []byte
	ok := `{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[],"stop_reason":"end_turn"}`
	p := NewAnthropicProvider("sk-ant-test", "https://api.anthropic.example", fixtureClient(http.StatusOK, ok, &req, &body))
	_, err := p.Chat(context.Background(), ChatRequest{
		Model:  "claude-sonnet-5-5",
		System: "review carefully",
		Tools: []ToolDef{
			{Name: "read_file", Description: "read", InputSchema: map[string]any{"type": "object"}},
			{Name: "grep", Description: "search"},
		},
		Messages: []Message{
			{Role: RoleUser, Content: []ContentBlock{{Type: BlockText, Text: "review"}}},
			{Role: RoleAssistant, Content: []ContentBlock{{Type: BlockToolUse, ID: "toolu_1", Name: "read_file", Input: json.RawMessage(`{"path":"a.go"}`)}}},
			{Role: RoleUser, Content: []ContentBlock{{Type: BlockToolResult, ToolUseID: "toolu_1", Content: "no such file", IsError: true}}},
		},
	})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if req.URL.Path != "/v1/messages" || req.Header.Get("X-Api-Key") != "sk-ant-test" || req.Header.Get("Anthropic-Version") != "2023-06-01" {
		t.Fatalf("unexpected request line/headers: %s %v", req.URL, req.Header)
	}

	var wire map[string]any
	if err := json.Unmarshal(body, &wire); err != nil {
		t.Fatalf("request body is not JSON: %v", err)
	}
	ephemeral := map[string]any{"type": "ephemeral"}
	system := mustJSONSlice(t, wire["system"])
	if len(system) != 1 || !reflect.DeepEqual(system[0], map[string]any{"type": "text", "text": "review carefully", "cache_control": ephemeral}) {
		t.Fatalf("system = %v", system)
	}
	tools := mustJSONSlice(t, wire["tools"])
	if _, has := mustJSONMap(t, tools[0])["cache_control"]; has {
		t.Fatalf("only the last tool carries cache_control: %v", tools)
	}
	if !reflect.DeepEqual(mustJSONMap(t, tools[1])["cache_control"], ephemeral) {
		t.Fatalf("last tool missing cache_control: %v", tools)
	}
	msgs := mustJSONSlice(t, wire["messages"])
	toolUse := mustJSONMap(t, mustJSONSlice(t, mustJSONMap(t, msgs[1])["content"])[0])
	if !reflect.DeepEqual(toolUse, map[string]any{"type": "tool_use", "id": "toolu_1", "name": "read_file", "input": map[string]any{"path": "a.go"}}) {
		t.Fatalf("tool_use block = %v", toolUse)
	}
	result := mustJSONMap(t, mustJSONSlice(t, mustJSONMap(t, msgs[2])["content"])[0])
	want := map[string]any{"type": "tool_result", "tool_use_id": "toolu_1", "content": "no such file", "is_error": true, "cache_control": ephemeral}
	if !reflect.DeepEqual(result, want) {
		t.Fatalf("tool_result block = %v, want %v", result, want)
	}
	first := mustJSONMap(t, mustJSONSlice(t, mustJSONMap(t, msgs[0])["content"])[0])
	if _, has := first["cache_control"]; has {
		t.Fatalf("only the last user block carries cache_control: %v", first)
	}
}

func mustJSONSlice(tb testing.TB, v any) []any {
	tb.Helper()
	out, ok := v.([]any)
	if !ok {
		tb.Fatalf("expected []any, got %T (%v)", v, v)
	}
	return out
}

func mustJSONMap(tb testing.TB, v any) map[string]any {
	tb.Helper()
	out, ok := v.(map[string]any)
	if !ok {
		tb.Fatalf("expected map[string]any, got %T (%v)", v, v)
	}
	return out
}

// TestCodexSSECapBoundary checks that hitting the byte cap is reported as a
// non-retryable error, distinct from a clean EOF, even when the cap falls
// right after a complete data line whose closing blank line is cut off.
func TestCodexSSECapBoundary(t *testing.T) {
	t.Parallel()
	line := `data: {"type":"response.completed","response":{"model":"gpt-5-codex","output":[{"type":"message","content":[{"type":"output_text","text":"hi"}]}]}}`
	for _, eol := range []string{"\n", "\r\n", "\r"} {
		stream := line + eol + eol
		if resp, err := parseCodexSSELimited(strings.NewReader(stream), int64(len(stream))); err != nil || len(resp.Content) != 1 {
			t.Fatalf("eol=%q: stream at exact cap failed: %+v %v", eol, resp, err)
		}
		// Cut right after the data line (the closing blank line is lost) or
		// mid-JSON. (For "\r\n", dropping only the final "\n" still leaves a
		// bare "\r", which legitimately terminates the blank line.)
		for _, limit := range []int{len(line) + len(eol), len(line) / 2} {
			_, err := parseCodexSSELimited(strings.NewReader(stream), int64(limit))
			var apiErr *codexAPIError
			if !errors.As(err, &apiErr) || apiErr.Retryable || !errors.Is(err, errSSETooLarge) {
				t.Fatalf("eol=%q limit=%d/%d: want non-retryable errSSETooLarge, got %v", eol, limit, len(stream), err)
			}
		}
		// The same truncation by a clean EOF is retryable and never a completed turn.
		_, err := parseCodexSSELimited(strings.NewReader(line+eol), int64(len(stream)))
		var apiErr *codexAPIError
		if !errors.As(err, &apiErr) || !apiErr.Retryable || errors.Is(err, errSSETooLarge) {
			t.Fatalf("eol=%q: EOF before blank line: want retryable error, got %v", eol, err)
		}
	}
	// A "\r\n" pair split across reads is one terminator, not two.
	stream := []byte(line + "\r\n\r\n")
	splits := []int{len(line) + 1, 1, 1, 1}
	if _, err := parseCodexSSELimited(&chunkedReader{data: stream, splits: splits}, int64(len(stream))); err != nil {
		t.Fatalf("split CRLF: %v", err)
	}
	if _, err := parseCodexSSELimited(bytes.NewReader([]byte(line+"\r\n")), int64(len(stream))); err == nil {
		t.Fatalf("a single CRLF must not end the event")
	}
}

// TestPropRetryDelayNumericExtremes asserts every provider-supplied delay,
// however extreme, lands in [0, maxRetryAfter].
func TestPropRetryDelayNumericExtremes(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(t *rapid.T) {
		attempt := rapid.SampledFrom([]int{math.MinInt, -1, 0, 1, 2, 5, 6, 7, 64, 65, math.MaxInt}).Draw(t, "attempt")
		hdr := http.Header{}
		if rapid.Bool().Draw(t, "has_retry_after") {
			secs := rapid.OneOf(
				rapid.SampledFrom([]int{math.MaxInt, math.MinInt, math.MaxInt / 1_000_000_000, math.MaxInt/1_000_000_000 + 1, 0, 1, 29, 30, 31}),
				rapid.Int(),
			).Draw(t, "retry_after")
			hdr.Set("Retry-After", strconv.Itoa(secs))
		}
		d := retryDelay(attempt, hdr)
		if d < 0 || d > maxRetryAfter {
			t.Fatalf("retryDelay(%d, %v) = %v outside [0, %v]", attempt, hdr, d, maxRetryAfter)
		}

		f := rapid.OneOf(
			rapid.SampledFrom([]float64{1e300, -1e300, math.NaN(), math.Inf(1), math.Inf(-1), math.SmallestNonzeroFloat64, 1e-12, 0, -1, 0.5, 29.999, 30, 30.001, math.MaxFloat64}),
			rapid.Float64(),
		).Draw(t, "resets_in_seconds")
		rd, ok := retryAfterSeconds(f)
		if rd < 0 || rd > maxRetryAfter {
			t.Fatalf("retryAfterSeconds(%v) = %v outside [0, %v]", f, rd, maxRetryAfter)
		}
		if ok == (math.IsNaN(f) || math.IsInf(f, 0) || f <= 0) {
			t.Fatalf("retryAfterSeconds(%v) ok=%v", f, ok)
		}
		apiErr := classifyCodexRateLimit("rate_limit_exceeded", "", "slow", f, 1, nil)
		if !apiErr.Retryable || apiErr.RetryAfter < 0 || apiErr.RetryAfter > maxRetryAfter {
			t.Fatalf("classifyCodexRateLimit(resets=%v) = %+v", f, apiErr)
		}
		if f >= 30 && !math.IsInf(f, 0) && apiErr.RetryAfter != maxRetryAfter {
			t.Fatalf("resets=%v must clamp to %v, got %v", f, maxRetryAfter, apiErr.RetryAfter)
		}
	})
}
