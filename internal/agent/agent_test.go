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
	"github.com/alyraffauf/thimble/internal/reviewformat"
	"github.com/alyraffauf/thimble/internal/scope"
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
	mu       sync.Mutex
	comments []postedComment
}

func (f *fakeTangledService) ViewRepo(context.Context, string) (*tangledclient.RepoView, error) {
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
func (f *fakeTangledService) ListPipelines(context.Context, string) (*tangledclient.PipelineListView, error) {
	return &tangledclient.PipelineListView{}, nil
}
func (f *fakeTangledService) ViewPipeline(context.Context, string, string) (*spindle.Pipeline, error) {
	return &spindle.Pipeline{}, nil
}
func (f *fakeTangledService) PipelineStatus(context.Context, string) (*tangledclient.PipelineStatusView, error) {
	return &tangledclient.PipelineStatusView{}, nil
}
func (f *fakeTangledService) CollectPipelineLogs(context.Context, string, string, spindle.LogCollectionOptions) (*spindle.LogCollectionResult, error) {
	return &spindle.LogCollectionResult{}, nil
}
func (f *fakeTangledService) CommentOnPullRequest(_ context.Context, repoRef, rkey, body string, opts tangledclient.CommentOptions) (*tangledclient.CreatedRecordResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.comments = append(f.comments, postedComment{repo: repoRef, rkey: rkey, body: body, opts: opts})
	idx := len(f.comments)
	return &tangledclient.CreatedRecordResult{
		URI: fmt.Sprintf("at://did:plc:repo1/org.tangled.feed.comment/%d", idx),
		CID: fmt.Sprintf("bafycomment%d", idx),
	}, nil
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

		// Simulate transient 429 on very first HTTP attempt to exercise retry.
		if n == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"type":"rate_limit_error","message":"slow down"}}`))
			return
		}

		w.Header().Set("Content-Type", "application/json")
		switch n {
		case 2:
			// Turn 1: thinking block + read_file tool call.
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
			// Turn 2: post review via comment_on_pull_request.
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
			// Turn 3: final summary text.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          "msg_3",
				"model":       "claude-sonnet-4-5-20250929",
				"stop_reason": "end_turn",
				"content":     []map[string]any{{"type": "text", "text": "Review posted."}},
				"usage":       map[string]any{"input_tokens": 180, "output_tokens": 10, "cache_read_input_tokens": 120},
			})
		case 5:
			// Resumed @mention review turn: post reply directly.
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
		Provider:       config.ProviderAnthropic,
		Model:          "claude-sonnet-4-5",
		BaseURL:        srv.URL,
		MaxTurns:       8,
		MaxTokens:      2048,
		ResumeSessions: true,
		SystemPrompt:   "Always check for panics.",
	}
	provider := agent.NewAnthropicProvider("sk-ant-test", srv.URL, srv.Client())
	runner, err := agent.NewRunner(agent.RunnerOptions{
		Config:   agentCfg,
		Provider: provider,
		Tangled:  svc,
		Store:    st,
		Version:  "0.2.0",
	})
	if err != nil {
		t.Fatalf("NewRunner() error = %v", err)
	}

	res1, err := runner.RunReview(ctx, agent.ReviewRequest{
		WorkspaceDir: wsDir,
		TicketURI:    "at://did:plc:repo1/org.tangled.track.ticket/3lf4abc",
		TicketCID:    "bafyticket1",
		ReviewMeta: reviewformat.Meta{
			Trigger: scope.TriggerNewPR,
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
	if res1.Resumed || res1.SessionID == "" || res1.StopReason != agent.StopEndTurn {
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

	// Verify thinking block with signature and prompt caching markers were sent on turn 2.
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

	// Simulate container restart by closing and reopening SQLite, then resume session.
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
		Version:  "0.2.0",
	})
	if err != nil {
		t.Fatal(err)
	}

	res2, err := runner2.RunReview(ctx, agent.ReviewRequest{
		WorkspaceDir:    wsDir,
		TicketURI:       "at://did:plc:repo1/org.tangled.track.ticket/3lf4abc",
		ResumeSessionID: res1.SessionID,
		ReviewMeta: reviewformat.Meta{
			Trigger:      scope.TriggerMention,
			TriggerActor: "alice.example.com",
			HeadOID:      "abcdef1234567890",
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

	// Verify resumed request included prior history plus new mention message.
	mu.Lock()
	resumedReq := requests[4]
	mu.Unlock()
	msgs, _ := resumedReq["messages"].([]any)
	if len(msgs) < 5 {
		t.Fatalf("resumed request had only %d messages, expected prior conversation history", len(msgs))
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
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "" {
			t.Errorf("expected empty Authorization header for local custom base_url without key, got %q", r.Header.Get("Authorization"))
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

		w.Header().Set("Content-Type", "application/json")
		switch n {
		case 1:
			// Model attempts to comment on an unauthorized repo first.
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
			// Model responds with plain text without posting yet -> runner nudges once.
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
			// After nudge, model posts to the allowed PR.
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

	// Empty OPENAI_API_KEY is allowed when base_url is configured (local Ollama/vLLM).
	t.Setenv("OPENAI_API_KEY", "")
	agentCfg := config.AgentConfig{
		Provider:       config.ProviderOpenAI,
		Model:          "qwen2.5-coder:32b",
		BaseURL:        srv.URL + "/v1",
		MaxTurns:       6,
		MaxTokens:      2048,
		ResumeSessions: false,
	}
	provider, err := agent.NewProvider(agentCfg, agent.ProviderOptions{HTTPClient: srv.Client()})
	if err != nil {
		t.Fatalf("NewProvider() error = %v", err)
	}

	svc := &fakeTangledService{}
	runner, err := agent.NewRunner(agent.RunnerOptions{
		Config:   agentCfg,
		Provider: provider,
		Tangled:  svc,
		Version:  "0.2.0",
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
	if svc.comments[0].repo != "alice.example.com/widget" || svc.comments[0].rkey != "3lf4ok" {
		t.Fatalf("unexpected comment target: %+v", svc.comments[0])
	}

	// Verify turn 2 received the scoping rejection as a tool message and used max_tokens (not max_completion_tokens) for custom base_url.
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

func TestNewProviderRequiresEnvKeyForHostedEndpoints(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("OPENROUTER_API_KEY", "")

	for _, prov := range []string{config.ProviderAnthropic, config.ProviderOpenAI, config.ProviderOpenRouter, config.ProviderCodex} {
		_, err := agent.NewProvider(config.AgentConfig{Provider: prov, Model: "test"}, agent.ProviderOptions{})
		if err == nil {
			t.Fatalf("NewProvider(%q) succeeded with missing credentials, want error", prov)
		}
	}
}

func TestMaxTurnsSanitizesHistoryAndModelSwitchStartsFresh(t *testing.T) {
	ctx := context.Background()
	wsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(wsDir, "a.go"), []byte("package a\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var (
		mu       sync.Mutex
		requests []map[string]any
		turn     int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		turn++
		cur := turn
		requests = append(requests, body)
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch cur {
		case 1:
			// Turn 1: complete turn with plain text (will be nudged on turn 2? No, max_turns=2 with tool_use on turn 2).
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          "m1",
				"model":       "claude-sonnet-4-5",
				"stop_reason": "tool_use",
				"content": []map[string]any{
					{"type": "tool_use", "id": "t1", "name": "read_file", "input": map[string]any{"path": "a.go"}},
				},
			})
		case 2:
			// Turn 2 (hits max_turns=2): another tool_use, leaving trailing tool_result user message.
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
				"content":     []map[string]any{{"type": "text", "text": "Fresh session reply."}},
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
	provider := agent.NewAnthropicProvider("sk-test", srv.URL, srv.Client())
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
	if !errors.Is(err, agent.ErrMaxTurnsWithoutReview) {
		t.Fatalf("RunReview(max_turns) error = %v, want %v", err, agent.ErrMaxTurnsWithoutReview)
	}
	if res1.StopReason != agent.StopMaxTurns {
		t.Fatalf("StopReason = %q, want %q", res1.StopReason, agent.StopMaxTurns)
	}
	// Since every assistant message had tool_use and ended on a user tool_result,
	// nothing incomplete should have been saved.
	if _, err := st.GetAgentConversation(ctx, res1.SessionID); err == nil {
		t.Fatal("expected incomplete tool-only conversation not to be persisted")
	}

	// Seed a saved conversation for claude-sonnet-4-5, then run with claude-opus-4-5:
	// model mismatch must start a fresh session rather than reusing old history.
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
	if err != nil {
		t.Fatalf("RunReview(model switch) error = %v", err)
	}
	if res2.Resumed || res2.SessionID == "old-sonnet-session" {
		t.Fatalf("model switch should start fresh session, got %+v", res2)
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
		// Non-retryable 400 on trailing turn after comment was already posted.
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"type":"invalid_request_error","message":"trailing failure"}}`))
	}))
	defer srv.Close()

	svc := &fakeTangledService{}
	provider := agent.NewAnthropicProvider("sk-test", srv.URL, srv.Client())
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
			// Invalid call: verdict includes extra description text instead of an enum choice.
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
			// Valid structured recovery call.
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
	provider := agent.NewAnthropicProvider("sk-test", srv.URL, srv.Client())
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
