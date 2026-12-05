package agent_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/alyraffauf/thimble/internal/agent"
	"github.com/alyraffauf/thimble/internal/config"
	"github.com/alyraffauf/thimble/internal/reviewformat"
	"github.com/alyraffauf/thimble/internal/scope"
	"github.com/alyraffauf/thimble/internal/store"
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

func (f *fakeCodexTokens) ForceRefresh(context.Context) (string, string, error) {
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

func TestCodexProviderSSERefreshReasoningReplayAndReviewLoop(t *testing.T) {
	ctx := context.Background()
	wsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(wsDir, "calc.go"), []byte("package calc\n\nfunc Div(a, b int) int { return a / b }\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var (
		mu       sync.Mutex
		requests []map[string]any
		headers  []http.Header
		step     int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/codex/responses" {
			t.Errorf("unexpected path %q, want /codex/responses", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode body: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		mu.Lock()
		step++
		cur := step
		requests = append(requests, body)
		headers = append(headers, r.Header.Clone())
		mu.Unlock()

		// First attempt returns 401 to verify single-retry ForceRefresh.
		if cur == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"detail":"expired token"}`))
			return
		}

		w.Header().Set("Content-Type", "text/event-stream")
		switch cur {
		case 2:
			// Turn 1: encrypted reasoning + read_file tool call.
			_, _ = fmt.Fprint(w, sseEvent(map[string]any{
				"type": "response.completed",
				"response": map[string]any{
					"model":  "gpt-6.2-sol",
					"status": "completed",
					"output": []map[string]any{
						{
							"type":              "reasoning",
							"id":                "rs_1",
							"encrypted_content": "enc_blob_abc",
							"summary":           []map[string]any{{"type": "summary_text", "text": "Inspect calc.go"}},
						},
						{
							"type":      "function_call",
							"call_id":   "call_read_1",
							"name":      "read_file",
							"arguments": `{"path":"calc.go"}`,
						},
					},
					"usage": map[string]any{
						"input_tokens":         120,
						"output_tokens":        30,
						"input_tokens_details": map[string]any{"cached_tokens": 0},
					},
				},
			}))
		case 3:
			// Turn 2: call comment_on_pull_request.
			_, _ = fmt.Fprint(w, sseEvent(map[string]any{
				"type": "response.completed",
				"response": map[string]any{
					"model":  "gpt-6.2-sol",
					"status": "completed",
					"output": []map[string]any{
						{
							"type":      "function_call",
							"call_id":   "call_comment_1",
							"name":      "comment_on_pull_request",
							"arguments": `{"repo":"alice.example.com/widget","rkey":"3lf4codex","body":"Division by zero in calc.go:3."}`,
						},
					},
					"usage": map[string]any{
						"input_tokens":         200,
						"output_tokens":        40,
						"input_tokens_details": map[string]any{"cached_tokens": 110},
					},
				},
			}))
		default:
			// Turn 3: final assistant text.
			_, _ = fmt.Fprint(w, sseEvent(map[string]any{
				"type": "response.completed",
				"response": map[string]any{
					"model":  "gpt-6.2-sol",
					"status": "completed",
					"output": []map[string]any{
						{
							"type": "message",
							"role": "assistant",
							"content": []map[string]any{
								{"type": "output_text", "text": "Posted review comment."},
							},
						},
					},
					"usage": map[string]any{
						"input_tokens":         240,
						"output_tokens":        10,
						"input_tokens_details": map[string]any{"cached_tokens": 190},
					},
				},
			}))
		}
	}))
	defer srv.Close()

	tokens := &fakeCodexTokens{
		token:        "tok-stale",
		refreshToken: "tok-fresh",
		accountID:    "acct-codex-1",
	}
	agentCfg := config.AgentConfig{
		Provider:        config.ProviderCodex,
		Model:           "gpt-6.2-sol",
		BaseURL:         srv.URL,
		ReasoningEffort: "medium",
		MaxTurns:        6,
		MaxTokens:       4096,
		ResumeSessions:  true,
	}
	provider, err := agent.NewProvider(agentCfg, agent.ProviderOptions{
		HTTPClient:  srv.Client(),
		CodexTokens: tokens,
	})
	if err != nil {
		t.Fatalf("NewProvider(codex) error = %v", err)
	}

	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	svc := &fakeTangledService{}
	runner, err := agent.NewRunner(agent.RunnerOptions{
		Config:   agentCfg,
		Provider: provider,
		Tangled:  svc,
		Store:    st,
		Version:  "0.3.0",
	})
	if err != nil {
		t.Fatal(err)
	}

	res, err := runner.RunReview(ctx, agent.ReviewRequest{
		WorkspaceDir: wsDir,
		TicketURI:    "at://did:plc:repo1/org.tangled.track.ticket/3lf4codex",
		TicketCID:    "bafyticket1",
		ReviewMeta: reviewformat.Meta{
			Trigger: scope.TriggerNewPR,
			HeadOID: "abcdef1234567890",
		},
		AllowedRepoDID: "did:plc:repo1",
		AllowedRepos:   []string{"alice.example.com/widget", "did:plc:repo1"},
		AllowedRkey:    "3lf4codex",
		BuildPrompt:    func(bool) string { return "Review calc.go." },
	})
	if err != nil {
		t.Fatalf("RunReview() error = %v", err)
	}
	if res.StopReason != agent.StopEndTurn {
		t.Fatalf("StopReason = %q, want %q", res.StopReason, agent.StopEndTurn)
	}
	if res.Metadata.AgentName != "thimble/codex" || res.Metadata.ModelID != "gpt-6.2-sol" {
		t.Fatalf("unexpected metadata: %+v", res.Metadata)
	}
	if len(res.PostedComments) != 1 || len(svc.comments) != 1 {
		t.Fatalf("posted comments = %d / %d, want 1", len(res.PostedComments), len(svc.comments))
	}
	if !strings.Contains(svc.comments[0].body, "Division by zero") ||
		!strings.Contains(svc.comments[0].body, "Automated review by [thimble](https://tangled.org/aly.codes/thimble)") ||
		!strings.Contains(svc.comments[0].body, "> Model: `gpt-6.2-sol` (`medium` effort)") {
		t.Fatalf("unexpected formatted comment:\n%s", svc.comments[0].body)
	}
	if tokens.refreshCalls != 1 {
		t.Fatalf("ForceRefresh calls = %d, want 1", tokens.refreshCalls)
	}

	// Verify Codex wire headers & body invariants.
	mu.Lock()
	defer mu.Unlock()
	if headers[0].Get("Authorization") != "Bearer tok-stale" || headers[1].Get("Authorization") != "Bearer tok-fresh" {
		t.Fatalf("unexpected auth headers across 401 refresh: %q -> %q", headers[0].Get("Authorization"), headers[1].Get("Authorization"))
	}
	if headers[1].Get("chatgpt-account-id") != "acct-codex-1" ||
		headers[1].Get("originator") != "thimble" ||
		headers[1].Get("openai-beta") != "responses=experimental" ||
		headers[1].Get("session_id") != res.SessionID {
		t.Fatalf("missing required codex headers: %+v", headers[1])
	}

	// Codex backend rejects max_output_tokens/temperature/top_p/instructions.
	for _, forbidden := range []string{"max_output_tokens", "temperature", "top_p", "instructions"} {
		if _, present := requests[1][forbidden]; present {
			t.Fatalf("codex request must not include %q: %v", forbidden, requests[1])
		}
	}
	// Turn 2 (index 2) must replay the encrypted reasoning blob and include read_file output.
	turn2JSON, _ := json.Marshal(requests[2])
	for _, want := range []string{
		`"encrypted_content":"enc_blob_abc"`,
		`"type":"function_call_output"`,
		`"call_id":"call_read_1"`,
		`return a / b`,
		`"effort":"medium"`,
		`"prompt_cache_key":"` + res.SessionID + `"`,
	} {
		if !strings.Contains(string(turn2JSON), want) {
			t.Fatalf("turn 2 codex request missing %s:\n%s", want, string(turn2JSON))
		}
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

	provider, err := agent.NewCodexProvider(&fakeCodexTokens{token: "tok", accountID: "acct"}, srv.URL, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	_, err = provider.Chat(context.Background(), agent.ChatRequest{
		Model:    "gpt-6.2-sol",
		Messages: []agent.Message{{Role: agent.RoleUser, Content: []agent.ContentBlock{{Type: agent.BlockText, Text: "hi"}}}},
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
			// Hold connection open until test ends to verify client stops reading at response.completed.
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

	provider, err := agent.NewCodexProvider(&fakeCodexTokens{token: "tok", accountID: "acct"}, srv.URL, srv.Client())
	if err != nil {
		t.Fatal(err)
	}

	resp1, err := provider.Chat(context.Background(), agent.ChatRequest{
		Model:    "gpt-6.2-sol",
		Messages: []agent.Message{{Role: agent.RoleUser, Content: []agent.ContentBlock{{Type: agent.BlockText, Text: "hi"}}}},
	})
	if err != nil {
		t.Fatalf("first Chat() error = %v", err)
	}
	if len(resp1.Content) != 1 || resp1.Content[0].Phase != "commentary" {
		t.Fatalf("expected commentary phase on assistant block, got %+v", resp1.Content)
	}

	// Send turn 2 with assistant message carrying Phase and confirm Codex input preserves it.
	_, err = provider.Chat(context.Background(), agent.ChatRequest{
		Model: "gpt-6.2-sol",
		Messages: []agent.Message{
			{Role: agent.RoleUser, Content: []agent.ContentBlock{{Type: agent.BlockText, Text: "hi"}}},
			{Role: agent.RoleAssistant, Content: resp1.Content},
			{Role: agent.RoleUser, Content: []agent.ContentBlock{{Type: agent.BlockText, Text: "continue"}}},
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

func TestCodexProviderRejectsIncompleteResponseAndMalformedFunctionCall(t *testing.T) {
	cases := []struct {
		name    string
		payload map[string]any
		wantErr string
	}{
		{
			name: "response.incomplete",
			payload: map[string]any{
				"type": "response.incomplete",
				"response": map[string]any{
					"status":             "incomplete",
					"incomplete_details": map[string]any{"reason": "max_output_tokens"},
				},
			},
			wantErr: "incomplete",
		},
		{
			name: "malformed function_call arguments",
			payload: map[string]any{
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
			},
			wantErr: "invalid JSON object arguments",
		},
		{
			name: "incomplete function_call status",
			payload: map[string]any{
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
			},
			wantErr: "incomplete function_call",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprint(w, sseEvent(tc.payload))
			}))
			defer srv.Close()

			provider, err := agent.NewCodexProvider(&fakeCodexTokens{token: "tok", accountID: "acct"}, srv.URL, srv.Client())
			if err != nil {
				t.Fatal(err)
			}
			_, err = provider.Chat(context.Background(), agent.ChatRequest{
				Model:    "gpt-6.2-sol",
				Messages: []agent.Message{{Role: agent.RoleUser, Content: []agent.ContentBlock{{Type: agent.BlockText, Text: "hi"}}}},
			})
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Chat() error = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func TestCodexProviderRetriesTransientSSEError(t *testing.T) {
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

	provider, err := agent.NewCodexProvider(&fakeCodexTokens{token: "tok", accountID: "acct"}, srv.URL, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	resp, err := provider.Chat(context.Background(), agent.ChatRequest{
		Model:    "gpt-6.2-sol",
		Messages: []agent.Message{{Role: agent.RoleUser, Content: []agent.ContentBlock{{Type: agent.BlockText, Text: "hi"}}}},
	})
	if err != nil {
		t.Fatalf("Chat() error = %v", err)
	}
	if calls != 2 {
		t.Fatalf("calls = %d, want 2", calls)
	}
	if len(resp.Content) != 1 || resp.Content[0].Text != "Recovered." {
		t.Fatalf("unexpected response after SSE retry: %+v", resp.Content)
	}
}
