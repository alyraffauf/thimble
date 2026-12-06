package llm_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alyraffauf/thimble/internal/config"
	"github.com/alyraffauf/thimble/internal/llm"
)

type fakeCodexTokens struct {
	mu           sync.Mutex
	token        string
	accountID    string
	refreshToken string
	refreshCalls int
}

func (f *fakeCodexTokens) AccessToken(context.Context) (string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.token, f.accountID, nil
}

func (f *fakeCodexTokens) ForceRefresh(_ context.Context, _, _ string) (string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refreshCalls++
	f.token = f.refreshToken
	return f.token, f.accountID, nil
}

func sseEvent(payload any) string {
	raw, _ := json.Marshal(payload)
	return "data: " + string(raw) + "\n\n"
}

func TestNewProviderRequiresExplicitCredentials(t *testing.T) {
	// Even if env vars are set, llm.NewProvider must not read os.Getenv.
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-env")
	t.Setenv("OPENAI_API_KEY", "sk-openai-env")
	t.Setenv("OPENROUTER_API_KEY", "sk-or-env")

	for _, prov := range []string{
		config.ProviderAnthropic,
		config.ProviderOpenAI,
		config.ProviderOpenRouter,
		config.ProviderCodex,
	} {
		if _, err := llm.NewProvider(config.AgentConfig{Provider: prov, Model: "test"}, llm.ProviderOptions{}); err == nil {
			t.Fatalf("NewProvider(%q) succeeded without explicit ProviderOptions credentials, want error", prov)
		}
	}

	if p, err := llm.NewProvider(
		config.AgentConfig{Provider: config.ProviderAnthropic, Model: "claude-sonnet-4-5"},
		llm.ProviderOptions{APIKey: "sk-ant-explicit"},
	); err != nil || p.Name() != config.ProviderAnthropic {
		t.Fatalf("NewProvider(anthropic) = (%v, %v), want valid provider", p, err)
	}

	// Custom base_url allows empty APIKey for local OpenAI-compatible servers.
	if p, err := llm.NewProvider(
		config.AgentConfig{Provider: config.ProviderOpenAI, Model: "local", BaseURL: "http://127.0.0.1:11434/v1"},
		llm.ProviderOptions{},
	); err != nil || p.Name() != config.ProviderOpenAI {
		t.Fatalf("NewProvider(openai local) = (%v, %v), want valid provider", p, err)
	}
}

func TestOpenAIProviderLengthTakesPrecedenceAndMarksInvalidToolArgs(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		if calls == 1 {
			// finish_reason="length" with a truncated tool call must return StopMaxTokens
			// and mark InputError without injecting a fake JSON object key.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model": "gpt-4o",
				"choices": []map[string]any{{
					"finish_reason": "length",
					"message": map[string]any{
						"role": "assistant",
						"tool_calls": []map[string]any{{
							"id":   "call_trunc",
							"type": "function",
							"function": map[string]any{
								"name":      "read_file",
								"arguments": `{"path":"main.go`,
							},
						}},
					},
				}},
			})
			return
		}
		// Non-object JSON argument (array) must also set InputError.
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "gpt-4o",
			"choices": []map[string]any{{
				"finish_reason": "tool_calls",
				"message": map[string]any{
					"role": "assistant",
					"tool_calls": []map[string]any{{
						"id":   "call_arr",
						"type": "function",
						"function": map[string]any{
							"name":      "list_files",
							"arguments": `["not","an","object"]`,
						},
					}},
				},
			}},
		})
	}))
	defer srv.Close()

	provider := llm.NewOpenAIProvider(config.ProviderOpenAI, "", srv.URL+"/v1", srv.Client())

	resp1, err := provider.Chat(context.Background(), llm.ChatRequest{
		Model:    "gpt-4o",
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{{Type: llm.BlockText, Text: "hi"}}}},
	})
	if err != nil {
		t.Fatalf("first Chat() error = %v", err)
	}
	if resp1.StopReason != llm.StopMaxTokens {
		t.Fatalf("StopReason = %q, want %q", resp1.StopReason, llm.StopMaxTokens)
	}
	if len(resp1.Content) != 1 || resp1.Content[0].InputError == "" {
		t.Fatalf("expected InputError on truncated tool call, got %+v", resp1.Content)
	}
	if string(resp1.Content[0].Input) != "{}" {
		t.Fatalf("Input = %s, want {}", string(resp1.Content[0].Input))
	}

	resp2, err := provider.Chat(context.Background(), llm.ChatRequest{
		Model:    "gpt-4o",
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{{Type: llm.BlockText, Text: "hi"}}}},
	})
	if err != nil {
		t.Fatalf("second Chat() error = %v", err)
	}
	if len(resp2.Content) != 1 || resp2.Content[0].InputError == "" {
		t.Fatalf("expected InputError on array tool args, got %+v", resp2.Content)
	}
}

func TestCodexProviderUsageLimitNotRetried(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"type":"usage_limit_reached","message":"ChatGPT usage limit reached","resets_in_seconds":900}}`))
	}))
	defer srv.Close()

	provider, err := llm.NewCodexProvider(&fakeCodexTokens{token: "tok", accountID: "acct"}, srv.URL, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	_, err = provider.Chat(context.Background(), llm.ChatRequest{
		Model:    "gpt-6.2-sol",
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{{Type: llm.BlockText, Text: "hi"}}}},
	})
	if err == nil || !strings.Contains(err.Error(), "usage limit reached") {
		t.Fatalf("expected usage limit error, got %v", err)
	}
	if calls != 1 {
		t.Fatalf("usage_limit_reached should not be retried, got %d calls", calls)
	}
}

func TestCodexProviderSSEReturnsWithoutEOFAndPreservesPhase(t *testing.T) {
	releaseStream := make(chan struct{})
	defer close(releaseStream)

	var (
		mu       sync.Mutex
		requests []map[string]any
		step     int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		step++
		cur := step
		requests = append(requests, body)
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Error("expected http.Flusher")
			return
		}
		if cur == 1 {
			_, _ = fmt.Fprint(w, ": keepalive comment\n\n")
			_, _ = fmt.Fprint(w, sseEvent(map[string]any{
				"type": "response.completed",
				"response": map[string]any{
					"model":  "gpt-6.2-sol",
					"status": "completed",
					"output": []map[string]any{{
						"type":    "message",
						"role":    "assistant",
						"phase":   "commentary",
						"content": []map[string]any{{"type": "output_text", "text": "Checking files..."}},
					}},
				},
			}))
			flusher.Flush()
			select {
			case <-releaseStream:
			case <-r.Context().Done():
			}
			return
		}
		_, _ = fmt.Fprint(w, sseEvent(map[string]any{
			"type": "response.completed",
			"response": map[string]any{
				"model":  "gpt-6.2-sol",
				"status": "completed",
				"output": []map[string]any{{
					"type":    "message",
					"role":    "assistant",
					"phase":   "final_answer",
					"content": []map[string]any{{"type": "output_text", "text": "Done."}},
				}},
			},
		}))
	}))
	defer srv.Close()

	provider, err := llm.NewCodexProvider(&fakeCodexTokens{token: "tok", accountID: "acct"}, srv.URL, srv.Client())
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	resp1, err := provider.Chat(ctx, llm.ChatRequest{
		Model:    "gpt-6.2-sol",
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{{Type: llm.BlockText, Text: "hi"}}}},
	})
	if err != nil {
		t.Fatalf("first Chat() error = %v", err)
	}
	if len(resp1.Content) != 1 || resp1.Content[0].Phase != "commentary" {
		t.Fatalf("expected commentary phase on assistant block, got %+v", resp1.Content)
	}

	_, err = provider.Chat(context.Background(), llm.ChatRequest{
		Model: "gpt-6.2-sol",
		Messages: []llm.Message{
			{Role: llm.RoleUser, Content: []llm.ContentBlock{{Type: llm.BlockText, Text: "hi"}}},
			{Role: llm.RoleAssistant, Content: resp1.Content},
			{Role: llm.RoleUser, Content: []llm.ContentBlock{{Type: llm.BlockText, Text: "continue"}}},
		},
	})
	if err != nil {
		t.Fatalf("second Chat() error = %v", err)
	}

	mu.Lock()
	rawTurn2, _ := json.Marshal(requests[1])
	mu.Unlock()
	if !strings.Contains(string(rawTurn2), `"phase":"commentary"`) {
		t.Fatalf("turn 2 codex input did not preserve assistant phase:\n%s", string(rawTurn2))
	}
}

func TestCodexProviderRejectsProtocolAndMalformedOutputErrors(t *testing.T) {
	cases := []struct {
		name    string
		rawSSE  string
		wantErr string
	}{
		{
			name: "response.incomplete",
			rawSSE: sseEvent(map[string]any{
				"type": "response.incomplete",
				"response": map[string]any{
					"status":             "incomplete",
					"incomplete_details": map[string]any{"reason": "max_output_tokens"},
				},
			}),
			wantErr: "incomplete",
		},
		{
			name: "malformed function_call arguments",
			rawSSE: sseEvent(map[string]any{
				"type": "response.completed",
				"response": map[string]any{
					"model":  "gpt-6.2-sol",
					"status": "completed",
					"output": []map[string]any{{
						"type":      "function_call",
						"call_id":   "call_bad",
						"name":      "read_file",
						"arguments": `{"path":`,
					}},
				},
			}),
			wantErr: "invalid JSON object arguments",
		},
		{
			name: "incomplete function_call status",
			rawSSE: sseEvent(map[string]any{
				"type": "response.completed",
				"response": map[string]any{
					"model":  "gpt-6.2-sol",
					"status": "completed",
					"output": []map[string]any{{
						"type":      "function_call",
						"status":    "incomplete",
						"call_id":   "call_inc",
						"name":      "read_file",
						"arguments": `{"path":"a.go"}`,
					}},
				},
			}),
			wantErr: "incomplete function_call",
		},
		{
			name:    "malformed SSE JSON event",
			rawSSE:  "data: {not-valid-json\n\n",
			wantErr: "invalid JSON event",
		},
		{
			name:    "malformed output item in response.completed",
			rawSSE:  `data: {"type":"response.completed","response":{"model":"gpt-6.2-sol","status":"completed","output":["not-an-object"]}}` + "\n\n",
			wantErr: "malformed JSON",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls++
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprint(w, tc.rawSSE)
			}))
			defer srv.Close()

			provider, err := llm.NewCodexProvider(&fakeCodexTokens{token: "tok", accountID: "acct"}, srv.URL, srv.Client())
			if err != nil {
				t.Fatal(err)
			}
			_, err = provider.Chat(context.Background(), llm.ChatRequest{
				Model:    "gpt-6.2-sol",
				Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{{Type: llm.BlockText, Text: "hi"}}}},
			})
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Chat() error = %v, want substring %q", err, tc.wantErr)
			}
			if calls != 1 {
				t.Fatalf("protocol error should not be retried, got %d calls", calls)
			}
		})
	}
}

func TestCodexProviderRetriesTransientSSEErrorAndDroppedStream(t *testing.T) {
	t.Run("transient response.failed", func(t *testing.T) {
		calls := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls++
			w.Header().Set("Content-Type", "text/event-stream")
			if calls == 1 {
				_, _ = fmt.Fprint(w, sseEvent(map[string]any{
					"type": "response.failed",
					"response": map[string]any{
						"error": map[string]any{
							"code":    "rate_limit_exceeded",
							"message": "temporary throttle",
						},
					},
				}))
				return
			}
			_, _ = fmt.Fprint(w, sseEvent(map[string]any{
				"type": "response.completed",
				"response": map[string]any{
					"model":  "gpt-6.2-sol",
					"status": "completed",
					"output": []map[string]any{{
						"type":    "message",
						"role":    "assistant",
						"content": []map[string]any{{"type": "output_text", "text": "Recovered."}},
					}},
				},
			}))
		}))
		defer srv.Close()

		provider, err := llm.NewCodexProvider(&fakeCodexTokens{token: "tok", accountID: "acct"}, srv.URL, srv.Client())
		if err != nil {
			t.Fatal(err)
		}
		resp, err := provider.Chat(context.Background(), llm.ChatRequest{
			Model:    "gpt-6.2-sol",
			Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{{Type: llm.BlockText, Text: "hi"}}}},
		})
		if err != nil {
			t.Fatalf("Chat() error = %v", err)
		}
		if calls != 2 || len(resp.Content) != 1 || resp.Content[0].Text != "Recovered." {
			t.Fatalf("unexpected retry outcome: calls=%d content=%+v", calls, resp.Content)
		}
	})

	t.Run("dropped stream without response.completed", func(t *testing.T) {
		calls := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls++
			w.Header().Set("Content-Type", "text/event-stream")
			if calls == 1 {
				// Stream ends abruptly before response.completed.
				_, _ = fmt.Fprint(w, sseEvent(map[string]any{
					"type": "response.output_item.done",
					"item": map[string]any{
						"type":    "message",
						"role":    "assistant",
						"content": []map[string]any{{"type": "output_text", "text": "partial"}},
					},
				}))
				return
			}
			_, _ = fmt.Fprint(w, sseEvent(map[string]any{
				"type": "response.completed",
				"response": map[string]any{
					"model":  "gpt-6.2-sol",
					"status": "completed",
					"output": []map[string]any{{
						"type":    "message",
						"role":    "assistant",
						"content": []map[string]any{{"type": "output_text", "text": "Completed after retry."}},
					}},
				},
			}))
		}))
		defer srv.Close()

		provider, err := llm.NewCodexProvider(&fakeCodexTokens{token: "tok", accountID: "acct"}, srv.URL, srv.Client())
		if err != nil {
			t.Fatal(err)
		}
		resp, err := provider.Chat(context.Background(), llm.ChatRequest{
			Model:    "gpt-6.2-sol",
			Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{{Type: llm.BlockText, Text: "hi"}}}},
		})
		if err != nil {
			t.Fatalf("Chat() error = %v", err)
		}
		if calls != 2 || len(resp.Content) != 1 || resp.Content[0].Text != "Completed after retry." {
			t.Fatalf("unexpected retry outcome: calls=%d content=%+v", calls, resp.Content)
		}
	})
}
