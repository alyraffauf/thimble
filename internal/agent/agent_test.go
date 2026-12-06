package agent_test

import (
	"context"
	"encoding/json"
	"errors"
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
	"github.com/alyraffauf/thimble/internal/llm"
	"github.com/alyraffauf/thimble/internal/reviewformat"
	"github.com/alyraffauf/thimble/internal/spindle"
	"github.com/alyraffauf/thimble/internal/store"
	"github.com/alyraffauf/thimble/internal/tangledclient"
)

type postedComment struct {
	repo string
	rkey string
	body string
	opts tangledclient.CommentOptions
}

type fakeTangledService struct {
	mu                sync.Mutex
	comments          []postedComment
	commentErr        error
	commentFn         func(tangledclient.CommentOptions) (*tangledclient.CreatedRecordResult, error)
	listPipelineCalls []struct {
		repo  string
		limit int
	}
	logCalls []struct {
		repo string
		opts spindle.LogCollectionOptions
	}
	viewRepoCalls []string
}

func (f *fakeTangledService) ViewRepo(_ context.Context, repoRef string) (*tangledclient.RepoView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.viewRepoCalls = append(f.viewRepoCalls, repoRef)
	return &tangledclient.RepoView{}, nil
}
func (f *fakeTangledService) ViewPullRequest(context.Context, string, string) (*tangledclient.TicketDetailView, error) {
	return &tangledclient.TicketDetailView{Title: "Fix race"}, nil
}
func (f *fakeTangledService) DiffPullRequest(context.Context, string, string) (*tangledclient.PullDiffView, error) {
	return &tangledclient.PullDiffView{}, nil
}
func (f *fakeTangledService) ListIssues(context.Context, string, tangledclient.ListItemsOptions) (*tangledclient.TicketListView, error) {
	return &tangledclient.TicketListView{}, nil
}
func (f *fakeTangledService) ViewIssue(context.Context, string, string) (*tangledclient.TicketDetailView, error) {
	return &tangledclient.TicketDetailView{}, nil
}
func (f *fakeTangledService) ListPipelines(_ context.Context, repoRef string, limit int) (*tangledclient.PipelineListView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listPipelineCalls = append(f.listPipelineCalls, struct {
		repo  string
		limit int
	}{repo: repoRef, limit: limit})
	return &tangledclient.PipelineListView{Repo: repoRef}, nil
}
func (f *fakeTangledService) ViewPipeline(context.Context, string, string) (*spindle.Pipeline, error) {
	return &spindle.Pipeline{}, nil
}
func (f *fakeTangledService) PipelineStatus(context.Context, string) (*tangledclient.PipelineStatusView, error) {
	return &tangledclient.PipelineStatusView{}, nil
}
func (f *fakeTangledService) CollectPipelineLogs(_ context.Context, repoRef, pipelineID string, opts spindle.LogCollectionOptions) (*spindle.LogCollectionResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.logCalls = append(f.logCalls, struct {
		repo string
		opts spindle.LogCollectionOptions
	}{repo: repoRef, opts: opts})
	return &spindle.LogCollectionResult{
		PipelineID: pipelineID,
		Events: []spindle.PipelineLogEvent{{
			Type: "data",
			Data: &spindle.PipelineLogData{Workflow: "ci", Content: "FAIL: TestTail"},
		}},
		EventCount: 1,
		StopReason: "eof",
	}, nil
}
func (f *fakeTangledService) CommentOnPullRequest(_ context.Context, repoRef, rkey, body string, opts tangledclient.CommentOptions) (*tangledclient.CreatedRecordResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.comments = append(f.comments, postedComment{repo: repoRef, rkey: rkey, body: body, opts: opts})
	if f.commentFn != nil {
		return f.commentFn(opts)
	}
	if f.commentErr != nil {
		return nil, f.commentErr
	}
	idx := len(f.comments)
	return &tangledclient.CreatedRecordResult{
		URI:  fmt.Sprintf("at://did:plc:repo1/org.tangled.feed.comment/%d", idx),
		CID:  fmt.Sprintf("bafycomment%d", idx),
		Rkey: opts.CreateRkey,
	}, nil
}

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

func TestAnthropicRunnerToolLoopCachingThinkingAndSQLiteResume(t *testing.T) {
	ctx := context.Background()
	wsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(wsDir, "main.go"), []byte("package main\n\nfunc main() { panic(\"boom\") }\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var (
		mu       sync.Mutex
		requests []map[string]any
		callNum  int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		if r.Header.Get("x-api-key") != "sk-ant-test" {
			t.Errorf("x-api-key = %q, want sk-ant-test", r.Header.Get("x-api-key"))
		}
		if r.Header.Get("anthropic-version") == "" {
			t.Errorf("missing anthropic-version header")
		}

		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		mu.Lock()
		callNum++
		n := callNum
		requests = append(requests, body)
		mu.Unlock()

		if n == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"type":"rate_limit_error","message":"slow down"}}`))
			return
		}

		w.Header().Set("Content-Type", "application/json")
		switch n {
		case 2:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          "msg_1",
				"model":       "claude-sonnet-4-5-20250929",
				"stop_reason": "tool_use",
				"content": []map[string]any{
					{"type": "thinking", "thinking": "Let me inspect main.go first.", "signature": "sig-123"},
					{"type": "tool_use", "id": "tu_1", "name": "read_file", "input": map[string]any{"path": "main.go"}},
				},
				"usage": map[string]any{"input_tokens": 100, "output_tokens": 25, "cache_creation_input_tokens": 80},
			})
		case 3:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          "msg_2",
				"model":       "claude-sonnet-4-5-20250929",
				"stop_reason": "tool_use",
				"content": []map[string]any{
					{
						"type": "tool_use",
						"id":   "tu_2",
						"name": "comment_on_pull_request",
						"input": map[string]any{
							"repo": "alice.example.com/widget",
							"rkey": "3lf4abc",
							"body": "Found unconditional panic at `main.go:3`.",
						},
					},
				},
				"usage": map[string]any{"input_tokens": 150, "output_tokens": 40, "cache_read_input_tokens": 80},
			})
		case 4:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          "msg_3",
				"model":       "claude-sonnet-4-5-20250929",
				"stop_reason": "end_turn",
				"content":     []map[string]any{{"type": "text", "text": "Review posted."}},
				"usage":       map[string]any{"input_tokens": 180, "output_tokens": 10, "cache_read_input_tokens": 120},
			})
		case 5:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          "msg_4",
				"model":       "claude-sonnet-4-5-20250929",
				"stop_reason": "tool_use",
				"content": []map[string]any{
					{
						"type": "tool_use",
						"id":   "tu_3",
						"name": "comment_on_pull_request",
						"input": map[string]any{
							"repo": "alice.example.com/widget",
							"rkey": "3lf4abc",
							"body": "Yes, replacing panic with an error return fixes it.",
						},
					},
				},
				"usage": map[string]any{"input_tokens": 210, "output_tokens": 30},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          "msg_5",
				"model":       "claude-sonnet-4-5-20250929",
				"stop_reason": "end_turn",
				"content":     []map[string]any{{"type": "text", "text": "Reply posted."}},
				"usage":       map[string]any{"input_tokens": 220, "output_tokens": 8},
			})
		}
	}))
	defer srv.Close()

	dbPath := filepath.Join(t.TempDir(), "state.db")
	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}

	svc := &fakeTangledService{}
	agentCfg := config.AgentConfig{
		Provider:        config.ProviderAnthropic,
		Model:           "claude-sonnet-4-5",
		BaseURL:         srv.URL,
		ReasoningEffort: "high", // Must NOT appear in Anthropic comment provenance.
		MaxTurns:        8,
		MaxTokens:       2048,
		ResumeSessions:  true,
		SystemPrompt:    "Always check for panics.",
	}
	provider := llm.NewAnthropicProvider("sk-ant-test", srv.URL, srv.Client())
	runner, err := agent.NewRunner(agent.RunnerOptions{
		Config:   agentCfg,
		Provider: provider,
		Tangled:  svc,
		Store:    st,
	})
	if err != nil {
		t.Fatalf("NewRunner() error = %v", err)
	}

	res1, err := runner.RunReview(ctx, agent.ReviewRequest{
		WorkspaceDir: wsDir,
		TicketURI:    "at://did:plc:repo1/org.tangled.track.ticket/3lf4abc",
		TicketCID:    "bafyticket1",
		ReviewMeta: reviewformat.Meta{
			HeadOID: "abcdef1234567890",
		},
		AllowedRepoDID: "did:plc:repo1",
		AllowedRepos:   []string{"alice.example.com/widget", "did:plc:repo1"},
		AllowedRkey:    "3lf4abc",
		BuildPrompt: func(resumed bool) string {
			if resumed {
				t.Error("first review should not be resumed")
			}
			return "Review this PR."
		},
	})
	if err != nil {
		t.Fatalf("first RunReview() error = %v", err)
	}
	if res1.Resumed || res1.SessionID == "" || res1.StopReason != llm.StopEndTurn {
		t.Fatalf("unexpected first result: %+v", res1)
	}
	if res1.Metadata.ModelID != "claude-sonnet-4-5-20250929" || res1.Metadata.AgentName != "thimble/anthropic" {
		t.Fatalf("unexpected metadata: %+v", res1.Metadata)
	}
	if len(res1.PostedComments) != 1 || len(svc.comments) != 1 {
		t.Fatalf("posted comments = %d / %d, want 1", len(res1.PostedComments), len(svc.comments))
	}
	if !strings.Contains(svc.comments[0].body, "claude-sonnet-4-5-20250929") ||
		!strings.Contains(svc.comments[0].body, "Found unconditional panic") {
		t.Fatalf("formatted comment missing expected provenance or body:\n%s", svc.comments[0].body)
	}
	if strings.Contains(svc.comments[0].body, "effort") {
		t.Fatalf("Anthropic comment header should not advertise reasoning effort:\n%s", svc.comments[0].body)
	}
	if svc.comments[0].opts.CreateRkey == "" {
		t.Fatal("expected stable CreateRkey to be passed to CommentOnPullRequest")
	}

	mu.Lock()
	turn2Req := requests[2]
	mu.Unlock()
	turn2JSON, _ := json.Marshal(turn2Req)
	for _, want := range []string{
		`"cache_control":{"type":"ephemeral"}`,
		`"signature":"sig-123"`,
		`panic(\"boom\")`,
		`Always check for panics.`,
	} {
		if !strings.Contains(string(turn2JSON), want) {
			t.Fatalf("turn 2 request missing %s:\n%s", want, string(turn2JSON))
		}
	}

	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st2, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st2.Close() }()

	runner2, err := agent.NewRunner(agent.RunnerOptions{
		Config:   agentCfg,
		Provider: provider,
		Tangled:  svc,
		Store:    st2,
	})
	if err != nil {
		t.Fatal(err)
	}

	res2, err := runner2.RunReview(ctx, agent.ReviewRequest{
		WorkspaceDir:    wsDir,
		TicketURI:       "at://did:plc:repo1/org.tangled.track.ticket/3lf4abc",
		ResumeSessionID: res1.SessionID,
		ReviewMeta: reviewformat.Meta{
			HeadOID: "abcdef1234567890",
		},
		AllowedRepoDID: "did:plc:repo1",
		AllowedRepos:   []string{"alice.example.com/widget"},
		AllowedRkey:    "3lf4abc",
		BuildPrompt: func(resumed bool) string {
			if !resumed {
				t.Error("second review should be resumed")
			}
			return "@thimble does returning an error fix this?"
		},
	})
	if err != nil {
		t.Fatalf("resumed RunReview() error = %v", err)
	}
	if !res2.Resumed || res2.SessionID != res1.SessionID {
		t.Fatalf("unexpected resumed result: %+v", res2)
	}
	if len(res2.PostedComments) != 1 || len(svc.comments) != 2 {
		t.Fatalf("expected 2 total comments after resumed turn, got %d", len(svc.comments))
	}

	mu.Lock()
	resumedReq := requests[4]
	mu.Unlock()
	msgs, _ := resumedReq["messages"].([]any)
	if len(msgs) < 5 {
		t.Fatalf("resumed request had only %d messages, expected prior conversation history", len(msgs))
	}
}

func TestCodexRunnerSSERefreshReasoningReplayAndProvenance(t *testing.T) {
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

		if cur == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"detail":"expired token"}`))
			return
		}

		w.Header().Set("Content-Type", "text/event-stream")
		switch cur {
		case 2:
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
	provider, err := llm.NewProvider(agentCfg, llm.ProviderOptions{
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
	})
	if err != nil {
		t.Fatal(err)
	}

	res, err := runner.RunReview(ctx, agent.ReviewRequest{
		WorkspaceDir: wsDir,
		TicketURI:    "at://did:plc:repo1/org.tangled.track.ticket/3lf4codex",
		TicketCID:    "bafyticket1",
		ReviewMeta: reviewformat.Meta{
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
	if res.StopReason != llm.StopEndTurn {
		t.Fatalf("StopReason = %q, want %q", res.StopReason, llm.StopEndTurn)
	}
	if !strings.Contains(svc.comments[0].body, "> Model: `gpt-6.2-sol` (`medium` effort)") {
		t.Fatalf("Codex comment header missing effort:\n%s", svc.comments[0].body)
	}
	if tokens.refreshCalls != 1 {
		t.Fatalf("ForceRefresh calls = %d, want 1", tokens.refreshCalls)
	}

	mu.Lock()
	defer mu.Unlock()
	if headers[0].Get("Authorization") != "Bearer tok-stale" || headers[1].Get("Authorization") != "Bearer tok-fresh" {
		t.Fatalf("unexpected auth headers across 401 refresh: %q -> %q", headers[0].Get("Authorization"), headers[1].Get("Authorization"))
	}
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

func TestOpenAICompatibleToolCallsTargetScopingAndNudge(t *testing.T) {
	ctx := context.Background()
	wsDir := t.TempDir()

	var (
		mu       sync.Mutex
		requests []map[string]any
		callNum  int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		callNum++
		n := callNum
		requests = append(requests, body)
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch n {
		case 1:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model": "qwen2.5-coder:32b",
				"choices": []map[string]any{{
					"finish_reason": "tool_calls",
					"message": map[string]any{
						"role": "assistant",
						"tool_calls": []map[string]any{{
							"id":   "call_1",
							"type": "function",
							"function": map[string]any{
								"name":      "comment_on_pull_request",
								"arguments": `{"repo":"evil/repo","rkey":"other","body":"hijack"}`,
							},
						}},
					},
				}},
			})
		case 2:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model": "qwen2.5-coder:32b",
				"choices": []map[string]any{{
					"finish_reason": "stop",
					"message": map[string]any{
						"role":    "assistant",
						"content": "Looks good overall.",
					},
				}},
			})
		case 3:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model": "qwen2.5-coder:32b",
				"choices": []map[string]any{{
					"finish_reason": "tool_calls",
					"message": map[string]any{
						"role": "assistant",
						"tool_calls": []map[string]any{{
							"id":   "call_2",
							"type": "function",
							"function": map[string]any{
								"name":      "comment_on_pull_request",
								"arguments": `{"repo":"alice.example.com/widget","rkey":"3lf4ok","body":"No issues found."}`,
							},
						}},
					},
				}},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model": "qwen2.5-coder:32b",
				"choices": []map[string]any{{
					"finish_reason": "stop",
					"message": map[string]any{
						"role":    "assistant",
						"content": "Done.",
					},
				}},
			})
		}
	}))
	defer srv.Close()

	agentCfg := config.AgentConfig{
		Provider:       config.ProviderOpenAI,
		Model:          "qwen2.5-coder:32b",
		BaseURL:        srv.URL + "/v1",
		MaxTurns:       6,
		MaxTokens:      2048,
		ResumeSessions: false,
	}
	provider, err := llm.NewProvider(agentCfg, llm.ProviderOptions{HTTPClient: srv.Client()})
	if err != nil {
		t.Fatalf("NewProvider() error = %v", err)
	}

	svc := &fakeTangledService{}
	runner, err := agent.NewRunner(agent.RunnerOptions{
		Config:   agentCfg,
		Provider: provider,
		Tangled:  svc,
	})
	if err != nil {
		t.Fatal(err)
	}

	res, err := runner.RunReview(ctx, agent.ReviewRequest{
		WorkspaceDir:   wsDir,
		AllowedRepoDID: "did:plc:repo1",
		AllowedRepos:   []string{"alice.example.com/widget"},
		AllowedRkey:    "3lf4ok",
		BuildPrompt:    func(bool) string { return "Review this PR." },
	})
	if err != nil {
		t.Fatalf("RunReview() error = %v", err)
	}
	if len(res.PostedComments) != 1 || len(svc.comments) != 1 {
		t.Fatalf("posted comments = %d / %d, want 1", len(res.PostedComments), len(svc.comments))
	}

	mu.Lock()
	turn2 := requests[1]
	mu.Unlock()
	if _, ok := turn2["max_tokens"]; !ok {
		t.Fatalf("custom base_url request missing max_tokens: %v", turn2)
	}
	rawTurn2, _ := json.Marshal(turn2)
	if !strings.Contains(string(rawTurn2), "refusing repo") {
		t.Fatalf("turn 2 did not receive target-scoping rejection error:\n%s", string(rawTurn2))
	}
}

func TestNoSubmissionErrorsForMaxTurnsEndTurnAndMaxTokens(t *testing.T) {
	ctx := context.Background()
	wsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(wsDir, "a.go"), []byte("package a\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Run("max_turns and model switch end_turn", func(t *testing.T) {
		turn := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			turn++
			w.Header().Set("Content-Type", "application/json")
			switch turn {
			case 1:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id":          "m1",
					"model":       "claude-sonnet-4-5",
					"stop_reason": "tool_use",
					"content": []map[string]any{
						{"type": "tool_use", "id": "t1", "name": "read_file", "input": map[string]any{"path": "a.go"}},
					},
				})
			case 2:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id":          "m2",
					"model":       "claude-sonnet-4-5",
					"stop_reason": "tool_use",
					"content": []map[string]any{
						{"type": "tool_use", "id": "t2", "name": "list_files", "input": map[string]any{}},
					},
				})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id":          "m3",
					"model":       "claude-opus-4-5",
					"stop_reason": "end_turn",
					"content":     []map[string]any{{"type": "text", "text": "Fresh session reply without posting."}},
				})
			}
		}))
		defer srv.Close()

		st, err := store.Open(ctx, ":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = st.Close() }()

		svc := &fakeTangledService{}
		provider := llm.NewAnthropicProvider("sk-test", srv.URL, srv.Client())
		runner1, err := agent.NewRunner(agent.RunnerOptions{
			Config: config.AgentConfig{
				Provider:       config.ProviderAnthropic,
				Model:          "claude-sonnet-4-5",
				MaxTurns:       2,
				MaxTokens:      1024,
				ResumeSessions: true,
			},
			Provider: provider,
			Tangled:  svc,
			Store:    st,
		})
		if err != nil {
			t.Fatal(err)
		}

		res1, err := runner1.RunReview(ctx, agent.ReviewRequest{
			WorkspaceDir:   wsDir,
			AllowedRepoDID: "did:plc:repo1",
			AllowedRepos:   []string{"alice.example.com/widget"},
			AllowedRkey:    "rkey1",
			BuildPrompt:    func(bool) string { return "Review PR." },
		})
		if !errors.Is(err, agent.ErrMaxTurnsWithoutReview) || !errors.Is(err, agent.ErrNoSubmission) {
			t.Fatalf("RunReview(max_turns) error = %v, want ErrMaxTurnsWithoutReview + ErrNoSubmission", err)
		}
		if res1.StopReason != llm.StopMaxTurns {
			t.Fatalf("StopReason = %q, want %q", res1.StopReason, llm.StopMaxTurns)
		}
		if _, err := st.GetAgentConversation(ctx, res1.SessionID); err == nil {
			t.Fatal("expected incomplete tool-only conversation not to be persisted")
		}

		if err := st.UpsertAgentConversation(ctx, store.AgentConversation{
			SessionID:    "old-sonnet-session",
			Provider:     config.ProviderAnthropic,
			Model:        "claude-sonnet-4-5",
			MessagesJSON: `[{"role":"user","content":[{"type":"text","text":"old"}]},{"role":"assistant","content":[{"type":"text","text":"old reply"}]}]`,
		}); err != nil {
			t.Fatal(err)
		}

		runner2, err := agent.NewRunner(agent.RunnerOptions{
			Config: config.AgentConfig{
				Provider:       config.ProviderAnthropic,
				Model:          "claude-opus-4-5",
				MaxTurns:       1,
				MaxTokens:      1024,
				ResumeSessions: true,
			},
			Provider: provider,
			Tangled:  svc,
			Store:    st,
		})
		if err != nil {
			t.Fatal(err)
		}

		res2, err := runner2.RunReview(ctx, agent.ReviewRequest{
			WorkspaceDir:    wsDir,
			ResumeSessionID: "old-sonnet-session",
			AllowedRepoDID:  "did:plc:repo1",
			AllowedRepos:    []string{"alice.example.com/widget"},
			AllowedRkey:     "rkey1",
			BuildPrompt:     func(bool) string { return "New prompt." },
		})
		var noSub *agent.NoSubmissionError
		if !errors.As(err, &noSub) || !errors.Is(err, agent.ErrNoSubmission) {
			t.Fatalf("RunReview(text-only end_turn) error = %v, want *NoSubmissionError", err)
		}
		if noSub.StopReason != llm.StopEndTurn {
			t.Fatalf("NoSubmissionError.StopReason = %q, want %q", noSub.StopReason, llm.StopEndTurn)
		}
		if res2.Resumed || res2.SessionID == "old-sonnet-session" {
			t.Fatalf("model switch should start fresh session, got %+v", res2)
		}
	})

	t.Run("max_tokens stops before dispatching truncated tool calls", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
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
								"name":      "comment_on_pull_request",
								"arguments": `{"repo":"alice.example.com/widget","rkey":"r1","body":"truncated`,
							},
						}},
					},
				}},
			})
		}))
		defer srv.Close()

		svc := &fakeTangledService{}
		provider := llm.NewOpenAIProvider(config.ProviderOpenAI, "", srv.URL+"/v1", srv.Client())
		runner, err := agent.NewRunner(agent.RunnerOptions{
			Config:   config.AgentConfig{Provider: config.ProviderOpenAI, Model: "gpt-4o", MaxTurns: 3, MaxTokens: 512},
			Provider: provider,
			Tangled:  svc,
		})
		if err != nil {
			t.Fatal(err)
		}

		res, err := runner.RunReview(ctx, agent.ReviewRequest{
			WorkspaceDir:   wsDir,
			AllowedRepoDID: "did:plc:repo1",
			AllowedRepos:   []string{"alice.example.com/widget"},
			AllowedRkey:    "r1",
			BuildPrompt:    func(bool) string { return "Review PR." },
		})
		var noSub *agent.NoSubmissionError
		if !errors.As(err, &noSub) || noSub.StopReason != llm.StopMaxTokens {
			t.Fatalf("RunReview(max_tokens) error = %v, want NoSubmissionError(max_tokens)", err)
		}
		if res.StopReason != llm.StopMaxTokens {
			t.Fatalf("StopReason = %q, want %q", res.StopReason, llm.StopMaxTokens)
		}
		if len(svc.comments) != 0 {
			t.Fatalf("truncated tool call must not be dispatched; got %d comment calls", len(svc.comments))
		}
	})
}

func TestSpindleToolsRestrictedToReviewedRepoAndPipelineLogsUsesTail(t *testing.T) {
	ctx := context.Background()
	wsDir := t.TempDir()

	turn := 0
	var toolResults []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		rawBody, _ := json.Marshal(body)
		toolResults = append(toolResults, string(rawBody))
		turn++
		w.Header().Set("Content-Type", "application/json")
		switch turn {
		case 1:
			// Model tries calling CI tools and view_repo on an unrelated repo,
			// plus valid calls on the reviewed repo.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          "m1",
				"model":       "claude-sonnet-4-5",
				"stop_reason": "tool_use",
				"content": []map[string]any{
					{"type": "tool_use", "id": "tu_1", "name": "list_pipelines", "input": map[string]any{"repo": "evil.example.com/ssrf", "limit": 5}},
					{"type": "tool_use", "id": "tu_2", "name": "pipeline_logs", "input": map[string]any{"repo": "evil.example.com/ssrf"}},
					{"type": "tool_use", "id": "tu_3", "name": "view_repo", "input": map[string]any{"repo": "evil.example.com/ssrf"}},
					{"type": "tool_use", "id": "tu_4", "name": "list_pipelines", "input": map[string]any{"repo": "alice.example.com/widget", "limit": 7}},
					{"type": "tool_use", "id": "tu_5", "name": "pipeline_logs", "input": map[string]any{"repo": "alice.example.com/widget", "pipeline_id": "p1"}},
				},
			})
		case 2:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          "m2",
				"model":       "claude-sonnet-4-5",
				"stop_reason": "tool_use",
				"content": []map[string]any{
					{"type": "tool_use", "id": "tu_6", "name": "comment_on_pull_request", "input": map[string]any{
						"repo": "alice.example.com/widget",
						"rkey": "r1",
						"body": "Checked CI.",
					}},
				},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          "m3",
				"model":       "claude-sonnet-4-5",
				"stop_reason": "end_turn",
				"content":     []map[string]any{{"type": "text", "text": "Done."}},
			})
		}
	}))
	defer srv.Close()

	svc := &fakeTangledService{}
	provider := llm.NewAnthropicProvider("sk-test", srv.URL, srv.Client())
	runner, err := agent.NewRunner(agent.RunnerOptions{
		Config:   config.AgentConfig{Provider: config.ProviderAnthropic, Model: "claude-sonnet-4-5", MaxTurns: 5, MaxTokens: 1024},
		Provider: provider,
		Tangled:  svc,
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := runner.RunReview(ctx, agent.ReviewRequest{
		WorkspaceDir:   wsDir,
		AllowedRepoDID: "did:plc:repo1",
		AllowedRepos:   []string{"alice.example.com/widget", "did:plc:repo1"},
		AllowedRkey:    "r1",
		BuildPrompt:    func(bool) string { return "Check CI and review." },
	}); err != nil {
		t.Fatalf("RunReview() error = %v", err)
	}

	if len(svc.viewRepoCalls) != 0 {
		t.Fatalf("unauthorized view_repo reached service: %v", svc.viewRepoCalls)
	}
	if len(svc.listPipelineCalls) != 1 || svc.listPipelineCalls[0].repo != "alice.example.com/widget" || svc.listPipelineCalls[0].limit != 7 {
		t.Fatalf("unexpected ListPipelines calls: %+v", svc.listPipelineCalls)
	}
	if len(svc.logCalls) != 1 || svc.logCalls[0].repo != "alice.example.com/widget" || !svc.logCalls[0].opts.Tail {
		t.Fatalf("expected CollectPipelineLogs on reviewed repo with Tail=true, got %+v", svc.logCalls)
	}
	if !strings.Contains(toolResults[1], "refusing repo") {
		t.Fatalf("expected scoping refusal in turn 2 tool results:\n%s", toolResults[1])
	}
}

func TestRunnerSuppressesDuplicateWriteOnAmbiguousSubmission(t *testing.T) {
	ctx := context.Background()
	wsDir := t.TempDir()

	turn := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		turn++
		w.Header().Set("Content-Type", "application/json")
		// Even if the model tries to call comment_on_pull_request twice in one turn,
		// the runner must stop after the first ambiguous outcome.
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":          "m1",
			"model":       "claude-sonnet-4-5",
			"stop_reason": "tool_use",
			"content": []map[string]any{
				{
					"type": "tool_use",
					"id":   "tu_1",
					"name": "comment_on_pull_request",
					"input": map[string]any{
						"repo": "alice.example.com/widget",
						"rkey": "3lf4ambig",
						"body": "First attempt.",
					},
				},
				{
					"type": "tool_use",
					"id":   "tu_2",
					"name": "comment_on_pull_request",
					"input": map[string]any{
						"repo": "alice.example.com/widget",
						"rkey": "3lf4ambig",
						"body": "Duplicate attempt.",
					},
				},
			},
		})
	}))
	defer srv.Close()

	svc := &fakeTangledService{
		commentErr: fmt.Errorf("create comment: %w", tangledclient.ErrWriteOutcomeAmbiguous),
	}
	provider := llm.NewAnthropicProvider("sk-test", srv.URL, srv.Client())
	runner, err := agent.NewRunner(agent.RunnerOptions{
		Config:   config.AgentConfig{Provider: config.ProviderAnthropic, Model: "claude-sonnet-4-5", MaxTurns: 4, MaxTokens: 1024},
		Provider: provider,
		Tangled:  svc,
	})
	if err != nil {
		t.Fatal(err)
	}

	_, err = runner.RunReview(ctx, agent.ReviewRequest{
		WorkspaceDir:   wsDir,
		AllowedRepoDID: "did:plc:repo1",
		AllowedRepos:   []string{"alice.example.com/widget"},
		AllowedRkey:    "3lf4ambig",
		CreateRkey:     "3stablekey001",
		BuildPrompt:    func(bool) string { return "Review PR." },
	})
	if !errors.Is(err, agent.ErrSubmissionAmbiguous) {
		t.Fatalf("RunReview() error = %v, want ErrSubmissionAmbiguous", err)
	}
	if len(svc.comments) != 1 {
		t.Fatalf("expected exactly 1 write attempt before suppressing duplicates, got %d", len(svc.comments))
	}
	if svc.comments[0].opts.CreateRkey != "3stablekey001" {
		t.Fatalf("CreateRkey = %q, want 3stablekey001", svc.comments[0].opts.CreateRkey)
	}
}

func TestRunnerPreservesPostedCommentOnTrailingTurnError(t *testing.T) {
	ctx := context.Background()
	wsDir := t.TempDir()

	turn := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		turn++
		w.Header().Set("Content-Type", "application/json")
		if turn == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          "m1",
				"model":       "claude-sonnet-4-5",
				"stop_reason": "tool_use",
				"content": []map[string]any{{
					"type": "tool_use",
					"id":   "tu_post",
					"name": "comment_on_pull_request",
					"input": map[string]any{
						"repo": "alice.example.com/widget",
						"rkey": "3lf4once",
						"body": "Looks good.",
					},
				}},
			})
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"type":"invalid_request_error","message":"trailing failure"}}`))
	}))
	defer srv.Close()

	svc := &fakeTangledService{}
	provider := llm.NewAnthropicProvider("sk-test", srv.URL, srv.Client())
	runner, err := agent.NewRunner(agent.RunnerOptions{
		Config: config.AgentConfig{
			Provider:  config.ProviderAnthropic,
			Model:     "claude-sonnet-4-5",
			MaxTurns:  4,
			MaxTokens: 1024,
		},
		Provider: provider,
		Tangled:  svc,
	})
	if err != nil {
		t.Fatal(err)
	}

	res, err := runner.RunReview(ctx, agent.ReviewRequest{
		WorkspaceDir:   wsDir,
		AllowedRepoDID: "did:plc:repo1",
		AllowedRepos:   []string{"alice.example.com/widget"},
		AllowedRkey:    "3lf4once",
		BuildPrompt:    func(bool) string { return "Review PR." },
	})
	if err != nil {
		t.Fatalf("RunReview() returned error after comment was already posted: %v", err)
	}
	if len(res.PostedComments) != 1 || len(svc.comments) != 1 {
		t.Fatalf("posted comments = %d / %d, want 1", len(res.PostedComments), len(svc.comments))
	}
}

func TestRunnerStructuredReviewValidationAndRecovery(t *testing.T) {
	ctx := context.Background()
	wsDir := t.TempDir()

	turn := 0
	var sawEnum bool
	var sawValidationErr bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		rawReq, _ := json.Marshal(req)
		if strings.Contains(string(rawReq), `"Do not merge"`) && strings.Contains(string(rawReq), `"Mergeable as-is"`) {
			sawEnum = true
		}
		turn++
		w.Header().Set("Content-Type", "application/json")
		switch turn {
		case 1:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          "m_bad",
				"model":       "claude-sonnet-4-5",
				"stop_reason": "tool_use",
				"content": []map[string]any{{
					"type": "tool_use",
					"id":   "tu_bad",
					"name": "comment_on_pull_request",
					"input": map[string]any{
						"repo":           "alice.example.com/widget",
						"rkey":           "3lf4struct",
						"walkthrough":    "1. **Cache.** Adds `GetOrSet`.",
						"review_summary": "Zero-value map panic.",
						"findings": []map[string]any{{
							"category": "Edge case",
							"file":     "cache.go",
							"line":     35,
							"headline": "Panics on zero-value Store.",
							"details":  "Initialize `s.values` when nil.",
						}},
						"verdict": "Needs changes. The new helper panics.",
					},
				}},
			})
		case 2:
			if strings.Contains(string(rawReq), "invalid verdict") {
				sawValidationErr = true
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          "m_ok",
				"model":       "claude-sonnet-4-5",
				"stop_reason": "tool_use",
				"content": []map[string]any{{
					"type": "tool_use",
					"id":   "tu_ok",
					"name": "comment_on_pull_request",
					"input": map[string]any{
						"repo":           "alice.example.com/widget",
						"rkey":           "3lf4struct",
						"walkthrough":    "1. **Cache.** Adds `GetOrSet`.",
						"review_summary": "Zero-value map panic.",
						"findings": []map[string]any{{
							"category": "Edge case",
							"file":     "cache.go",
							"line":     35,
							"headline": "Panics on zero-value Store.",
							"details":  "Initialize `s.values` when nil.",
						}},
						"minor_suggestions": []string{"Add zero-value test."},
						"verdict":           "Needs changes",
					},
				}},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          "m_done",
				"model":       "claude-sonnet-4-5",
				"stop_reason": "end_turn",
				"content":     []map[string]any{{"type": "text", "text": "Done."}},
			})
		}
	}))
	defer srv.Close()

	svc := &fakeTangledService{}
	provider := llm.NewAnthropicProvider("sk-test", srv.URL, srv.Client())
	runner, err := agent.NewRunner(agent.RunnerOptions{
		Config: config.AgentConfig{
			Provider:  config.ProviderAnthropic,
			Model:     "claude-sonnet-4-5",
			MaxTurns:  5,
			MaxTokens: 1024,
		},
		Provider: provider,
		Tangled:  svc,
	})
	if err != nil {
		t.Fatal(err)
	}

	res, err := runner.RunReview(ctx, agent.ReviewRequest{
		WorkspaceDir:   wsDir,
		AllowedRepoDID: "did:plc:repo1",
		AllowedRepos:   []string{"alice.example.com/widget"},
		AllowedRkey:    "3lf4struct",
		ReviewMode:     agent.ReviewModeFull,
		DiffBaseURL:    "https://tangled.org/alice.example.com/widget/pulls/3lf4struct/1",
		BuildPrompt:    func(bool) string { return "Review PR." },
	})
	if err != nil {
		t.Fatalf("RunReview() error = %v", err)
	}
	if !sawEnum {
		t.Fatal("expected tool schema sent to provider to include verdict enum options")
	}
	if !sawValidationErr {
		t.Fatal("expected provider turn 2 to receive invalid verdict tool error")
	}
	if len(res.PostedComments) != 1 || len(svc.comments) != 1 {
		t.Fatalf("posted comments = %d / %d, want 1", len(res.PostedComments), len(svc.comments))
	}
	body := svc.comments[0].body
	for _, want := range []string{
		"> 🤖 **Automated review by [thimble](https://tangled.org/aly.codes/thimble)**.",
		"<summary>Walkthrough</summary>",
		"<summary>Review (1 finding)</summary>",
		"[`cache.go:35`](<https://tangled.org/alice.example.com/widget/pulls/3lf4struct/1#file-cache.go:R35>)",
		"<summary>Minor suggestions (1)</summary>",
		"</details>\n\n**Verdict:** Needs changes",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("rendered structured review missing %q:\n%s", want, body)
		}
	}
}

func TestRunnerUpdateSummaryAndFallbackCreateRkey(t *testing.T) {
	ctx := context.Background()
	wsDir := t.TempDir()

	turn := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		turn++
		w.Header().Set("Content-Type", "application/json")
		if turn == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          "m_upd",
				"model":       "claude-sonnet-4-5",
				"stop_reason": "tool_use",
				"content": []map[string]any{{
					"type": "tool_use",
					"id":   "tu_upd",
					"name": "comment_on_pull_request",
					"input": map[string]any{
						"repo": "alice.example.com/widget",
						"rkey": "3lf4upd",
						"body": "Updated review.",
					},
				}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":          "m_done",
			"model":       "claude-sonnet-4-5",
			"stop_reason": "end_turn",
			"content":     []map[string]any{{"type": "text", "text": "Done."}},
		})
	}))
	defer srv.Close()

	svc := &fakeTangledService{
		commentFn: func(opts tangledclient.CommentOptions) (*tangledclient.CreatedRecordResult, error) {
			if opts.CreateRkey != "" && opts.UpdateRkey != "" {
				return nil, errors.New("cannot specify both CreateRkey and UpdateRkey")
			}
			if opts.UpdateRkey != "" {
				return nil, fmt.Errorf("deleted: %w", tangledclient.ErrSummaryUpdateUnavailable)
			}
			return &tangledclient.CreatedRecordResult{
				URI:  "at://did:plc:repo1/org.tangled.feed.comment/" + opts.CreateRkey,
				CID:  "bafyfallback1",
				Rkey: opts.CreateRkey,
			}, nil
		},
	}
	provider := llm.NewAnthropicProvider("sk-test", srv.URL, srv.Client())
	runner, err := agent.NewRunner(agent.RunnerOptions{
		Config: config.AgentConfig{
			Provider:  config.ProviderAnthropic,
			Model:     "claude-sonnet-4-5",
			MaxTurns:  4,
			MaxTokens: 1024,
		},
		Provider: provider,
		Tangled:  svc,
	})
	if err != nil {
		t.Fatal(err)
	}

	res, err := runner.RunReview(ctx, agent.ReviewRequest{
		WorkspaceDir:      wsDir,
		AllowedRepoDID:    "did:plc:repo1",
		AllowedRepos:      []string{"alice.example.com/widget"},
		AllowedRkey:       "3lf4upd",
		UpdateSummaryRkey: "3existingsum1",
		CreateRkey:        "3fallbackkey1",
		BuildPrompt:       func(bool) string { return "Review PR." },
	})
	if err != nil {
		t.Fatalf("RunReview() error = %v", err)
	}
	if len(res.PostedComments) != 1 || len(svc.comments) != 2 {
		t.Fatalf("posted=%d attempts=%d, want posted=1 attempts=2", len(res.PostedComments), len(svc.comments))
	}
	if svc.comments[0].opts.UpdateRkey != "3existingsum1" || svc.comments[0].opts.CreateRkey != "" {
		t.Fatalf("attempt 1 opts = %+v, want UpdateRkey=3existingsum1 CreateRkey=\"\"", svc.comments[0].opts)
	}
	if svc.comments[1].opts.UpdateRkey != "" || svc.comments[1].opts.CreateRkey != "3fallbackkey1" {
		t.Fatalf("attempt 2 opts = %+v, want UpdateRkey=\"\" CreateRkey=3fallbackkey1", svc.comments[1].opts)
	}
}
