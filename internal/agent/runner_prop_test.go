package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alyraffauf/thimble/internal/config"
	"github.com/alyraffauf/thimble/internal/llm"
	"github.com/alyraffauf/thimble/internal/metrics"
	"github.com/alyraffauf/thimble/internal/spindle"
	"github.com/alyraffauf/thimble/internal/store"
	"github.com/alyraffauf/thimble/internal/tangledclient"
	"pgregory.net/rapid"
)

type scriptedProvider struct {
	name      string
	turns     []llm.ChatResponse
	callCount int
	seenReqs  []llm.ChatRequest
}

func (p *scriptedProvider) Name() string { return p.name }

func (p *scriptedProvider) Chat(_ context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
	p.seenReqs = append(p.seenReqs, req)
	idx := p.callCount
	p.callCount++
	if idx < len(p.turns) {
		return p.turns[idx], nil
	}
	return llm.ChatResponse{
		Model:      req.Model,
		StopReason: llm.StopEndTurn,
		Content:    []llm.ContentBlock{{Type: llm.BlockText, Text: "done"}},
		Usage:      llm.Usage{InputTokens: 10, OutputTokens: 5},
	}, nil
}

type recordedCommentCall struct {
	repo string
	rkey string
	body string
	opts tangledclient.CommentOptions
}

type fakeTangledService struct {
	calls             []recordedCommentCall
	failUpdateUnavail bool
	failAmbiguous     bool
	failSubsequent    bool
	createdCounter    int
}

func (f *fakeTangledService) ViewRepo(context.Context, string) (*tangledclient.RepoView, error) {
	return &tangledclient.RepoView{RepoDID: "did:plc:repo"}, nil
}
func (f *fakeTangledService) ViewPullRequest(context.Context, string, string) (*tangledclient.TicketDetailView, error) {
	return &tangledclient.TicketDetailView{Rkey: "pr1"}, nil
}
func (f *fakeTangledService) DiffPullRequest(context.Context, string, string) (*tangledclient.PullDiffView, error) {
	return &tangledclient.PullDiffView{Rkey: "pr1", Patch: "+hello"}, nil
}
func (f *fakeTangledService) ListIssues(context.Context, string, tangledclient.ListItemsOptions) (*tangledclient.TicketListView, error) {
	return &tangledclient.TicketListView{}, nil
}
func (f *fakeTangledService) ViewIssue(context.Context, string, string) (*tangledclient.TicketDetailView, error) {
	return &tangledclient.TicketDetailView{}, nil
}
func (f *fakeTangledService) ListPipelines(context.Context, string, int) (*tangledclient.PipelineListView, error) {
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
	f.calls = append(f.calls, recordedCommentCall{repo: repoRef, rkey: rkey, body: body, opts: opts})
	if f.failAmbiguous {
		return nil, fmt.Errorf("timeout: %w", tangledclient.ErrWriteOutcomeAmbiguous)
	}
	if opts.UpdateRkey != "" && f.failUpdateUnavail {
		return nil, fmt.Errorf("deleted summary: %w", tangledclient.ErrSummaryUpdateUnavailable)
	}
	if f.failSubsequent {
		return nil, errors.New("write refused")
	}
	f.createdCounter++
	rk := opts.UpdateRkey
	updated := true
	if rk == "" {
		rk = opts.CreateRkey
		if rk == "" {
			rk = fmt.Sprintf("rkey%d", f.createdCounter)
		}
		updated = false
	}
	return &tangledclient.CreatedRecordResult{
		URI:     "at://did:plc:repo/org.tangled.feed.comment/" + rk,
		CID:     "bafyreihdwdcefgh4dqkjv67uzcmw7ojee6xedzdetojuzjevtenxquvyku",
		Rkey:    rk,
		Updated: updated,
	}, nil
}

func scrapeMetricsText(m *metrics.Metrics) string {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	m.Handler().ServeHTTP(rec, req)
	return rec.Body.String()
}

// TestRunnerRunReviewPropertySuite tests Runner.RunReview across randomized
// multi-turn LLM tool-call schedules, verifying:
// - local reads execute properly
// - unknown tool names are always bucketed under Prometheus label tool="unknown"
// - per-turn byte-budget overflow records tool error while still allowing comment_on_pull_request
// - ErrNoSubmission when zero comments are posted (with single review nudge)
// - CreateRkey is preserved on UpdateSummaryRkey fallback
// - SkipConversationSave controls SQLite agent_conversations persistence
func TestRunnerRunReviewPropertySuite(t *testing.T) {
	wsDir := t.TempDir()
	// Create a small readable file and a large ~30KB file so 4 reads in one turn overflow the 96KB per-turn budget.
	if err := os.WriteFile(filepath.Join(wsDir, "small.go"), []byte("package demo\nfunc Foo() {}\n"), 0o644); err != nil {
		t.Fatalf("write small.go: %v", err)
	}
	var bigBuf strings.Builder
	for i := 0; i < 290; i++ {
		fmt.Fprintf(&bigBuf, "// line %03d %s\n", i+1, strings.Repeat("a", 95))
	}
	if err := os.WriteFile(filepath.Join(wsDir, "big.go"), []byte(bigBuf.String()), 0o644); err != nil {
		t.Fatalf("write big.go: %v", err)
	}

	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	rapid.Check(t, func(rt *rapid.T) {
		m := metrics.New("test")
		fakeTangled := &fakeTangledService{}

		skipSave := rapid.Bool().Draw(rt, "skip_conv_save")
		useUpdateFallback := rapid.Bool().Draw(rt, "update_fallback")
		ambiguousSubmit := rapid.Bool().Draw(rt, "ambiguous_submit")
		willSubmit := rapid.Bool().Draw(rt, "will_submit")
		triggerBudgetOverflow := rapid.Bool().Draw(rt, "budget_overflow")
		callUnknownTool := rapid.Bool().Draw(rt, "call_unknown_tool")
		duplicateSubmit := willSubmit && !ambiguousSubmit && rapid.Bool().Draw(rt, "duplicate_submit")
		nudgeBeforeSubmit := willSubmit && !ambiguousSubmit && rapid.Bool().Draw(rt, "nudge_before_submit")
		unknownName := "evil_untrusted_" + rapid.StringMatching(`[a-z0-9]{4,10}`).Draw(rt, "unknown_name")

		fakeTangled.failUpdateUnavail = useUpdateFallback
		fakeTangled.failAmbiguous = ambiguousSubmit

		createRkey := "3lf4createkey1"
		updateSummaryRkey := ""
		if useUpdateFallback {
			updateSummaryRkey = "3lf4oldsumkey"
		}

		// Build generated multi-turn LLM schedule.
		var turns []llm.ChatResponse
		callSeq := 0
		nextID := func() string {
			callSeq++
			return fmt.Sprintf("tc_%d", callSeq)
		}

		// Turn 1: mix of local read, unknown tool, and/or byte-budget overflow.
		var turn1Blocks []llm.ContentBlock
		turn1Blocks = append(turn1Blocks, llm.ContentBlock{
			Type:  llm.BlockToolUse,
			ID:    nextID(),
			Name:  "read_file",
			Input: json.RawMessage(`{"path":"small.go","start_line":1,"end_line":5}`),
		})
		if callUnknownTool {
			turn1Blocks = append(turn1Blocks, llm.ContentBlock{
				Type:  llm.BlockToolUse,
				ID:    nextID(),
				Name:  unknownName,
				Input: json.RawMessage(`{"x":1}`),
			})
		}
		if triggerBudgetOverflow {
			// 5 reads of ~30KB big.go => exceeds maxTurnToolResultBytes (96KB).
			for i := 0; i < 5; i++ {
				turn1Blocks = append(turn1Blocks, llm.ContentBlock{
					Type:  llm.BlockToolUse,
					ID:    nextID(),
					Name:  "read_file",
					Input: json.RawMessage(`{"path":"big.go","start_line":1,"end_line":290}`),
				})
			}
		}
		turns = append(turns, llm.ChatResponse{
			Model:      "claude-test-resolved",
			StopReason: llm.StopToolUse,
			Content:    turn1Blocks,
			Usage:      llm.Usage{InputTokens: 100, OutputTokens: 20},
		})

		// Optional end-turn before submission to exercise reviewNudgeText injection.
		if nudgeBeforeSubmit || !willSubmit {
			turns = append(turns, llm.ChatResponse{
				Model:      "claude-test-resolved",
				StopReason: llm.StopEndTurn,
				Content:    []llm.ContentBlock{{Type: llm.BlockText, Text: "Still thinking..."}},
				Usage:      llm.Usage{InputTokens: 50, OutputTokens: 10},
			})
		}

		submitInput := json.RawMessage(`{"repo":"alice/demo","rkey":"pr1","body":"Clean change."}`)
		if willSubmit {
			submitBlocks := []llm.ContentBlock{{
				Type:  llm.BlockToolUse,
				ID:    nextID(),
				Name:  "comment_on_pull_request",
				Input: submitInput,
			}}
			if duplicateSubmit {
				submitBlocks = append(submitBlocks, llm.ContentBlock{
					Type:  llm.BlockToolUse,
					ID:    nextID(),
					Name:  "comment_on_pull_request",
					Input: submitInput,
				})
			}
			turns = append(turns, llm.ChatResponse{
				Model:      "claude-test-resolved",
				StopReason: llm.StopToolUse,
				Content:    submitBlocks,
				Usage:      llm.Usage{InputTokens: 60, OutputTokens: 30},
			})
			turns = append(turns, llm.ChatResponse{
				Model:      "claude-test-resolved",
				StopReason: llm.StopEndTurn,
				Content:    []llm.ContentBlock{{Type: llm.BlockText, Text: "Posted review."}},
				Usage:      llm.Usage{InputTokens: 20, OutputTokens: 5},
			})
		}

		prov := &scriptedProvider{name: config.ProviderAnthropic, turns: turns}
		runner, err := NewRunner(RunnerOptions{
			Config: config.AgentConfig{
				Provider:       config.ProviderAnthropic,
				Model:          "claude-test",
				MaxTurns:       8,
				MaxTokens:      1024,
				ResumeSessions: true,
			},
			Provider: prov,
			Tangled:  fakeTangled,
			Store:    st,
			Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
			Metrics:  m,
		})
		if err != nil {
			rt.Fatalf("NewRunner: %v", err)
		}

		res, runErr := runner.RunReview(ctx, ReviewRequest{
			WorkspaceDir:         wsDir,
			TicketURI:            "at://did:plc:repo/org.tangled.track.ticket/pr1",
			TicketCID:            "bafyreihdwdcefgh4dqkjv67uzcmw7ojee6xedzdetojuzjevtenxquvyku",
			SkipConversationSave: skipSave,
			ReviewMode:           ReviewModeRaw,
			CreateRkey:           createRkey,
			UpdateSummaryRkey:    updateSummaryRkey,
			AllowedRepoDID:       "did:plc:repo",
			AllowedRepos:         []string{"alice/demo", "did:plc:repo"},
			AllowedRkey:          "pr1",
			BuildPrompt:          func(resumed bool) string { return "Please review PR pr1" },
		})

		// 1. Check submission outcome invariant against oracle.
		switch {
		case !willSubmit:
			if !errors.Is(runErr, ErrNoSubmission) {
				rt.Fatalf("expected ErrNoSubmission when zero comments posted, got err=%v", runErr)
			}
			if len(res.PostedComments) != 0 {
				rt.Fatalf("expected 0 posted comments, got %d", len(res.PostedComments))
			}
			// Verify reviewNudgeText was injected on turn 3 (after turn 2 end_turn).
			if len(prov.seenReqs) < 3 {
				rt.Fatalf("expected nudge turn to be sent, got only %d provider calls", len(prov.seenReqs))
			}
			lastMsgs := prov.seenReqs[len(prov.seenReqs)-1].Messages
			foundNudge := false
			for _, msg := range lastMsgs {
				if refIsNudge(msg) {
					foundNudge = true
				}
			}
			if !foundNudge {
				rt.Fatalf("expected reviewNudgeText to be injected when model stopped without posting")
			}

		case ambiguousSubmit:
			if !errors.Is(runErr, ErrSubmissionAmbiguous) {
				rt.Fatalf("expected ErrSubmissionAmbiguous, got %v", runErr)
			}
			// Writer must have been called only once (no duplicate fallback on ambiguous error).
			if len(fakeTangled.calls) != 1 {
				rt.Fatalf("expected exactly 1 writer call on ambiguous error, got %d", len(fakeTangled.calls))
			}

		default:
			if runErr != nil {
				rt.Fatalf("unexpected RunReview error: %v", runErr)
			}
			if len(res.PostedComments) != 1 {
				rt.Fatalf("expected exactly 1 receipt (single-submission semantics), got %d", len(res.PostedComments))
			}
			if useUpdateFallback {
				// First call tried UpdateRkey; fallback call MUST preserve CreateRkey with empty UpdateRkey.
				if len(fakeTangled.calls) != 2 {
					rt.Fatalf("expected 2 writer calls (update + fallback create), got %d", len(fakeTangled.calls))
				}
				if fakeTangled.calls[0].opts.UpdateRkey != updateSummaryRkey || fakeTangled.calls[0].opts.CreateRkey != "" {
					rt.Fatalf("first call opts mismatch: %+v", fakeTangled.calls[0].opts)
				}
				if fakeTangled.calls[1].opts.UpdateRkey != "" || fakeTangled.calls[1].opts.CreateRkey != createRkey {
					rt.Fatalf("fallback call must preserve CreateRkey=%q with empty UpdateRkey, got %+v", createRkey, fakeTangled.calls[1].opts)
				}
				if res.PostedComments[0].CommentRkey != createRkey {
					rt.Fatalf("receipt rkey=%q want %q", res.PostedComments[0].CommentRkey, createRkey)
				}
			} else {
				if len(fakeTangled.calls) != 1 {
					rt.Fatalf("expected 1 writer call (duplicate submit suppressed), got %d", len(fakeTangled.calls))
				}
				if fakeTangled.calls[0].opts.CreateRkey != createRkey {
					rt.Fatalf("expected CreateRkey=%q, got %q", createRkey, fakeTangled.calls[0].opts.CreateRkey)
				}
			}
		}

		// 2. Check unknown tool metric label invariant & never leaking raw unknown tool name.
		metricsText := scrapeMetricsText(m)
		if strings.Contains(metricsText, unknownName) {
			rt.Fatalf("untrusted unknown tool name %q leaked into Prometheus metrics:\n%s", unknownName, metricsText)
		}
		if callUnknownTool {
			if !strings.Contains(metricsText, `thimble_agent_tool_calls_total{status="error",tool="unknown"} 1`) {
				rt.Fatalf("expected unknown tool error metric, got:\n%s", metricsText)
			}
		}

		// 3. Check per-turn byte-budget overflow recorded as tool error in next turn's messages.
		if triggerBudgetOverflow && len(prov.seenReqs) >= 2 {
			turn2Msgs := prov.seenReqs[1].Messages
			foundBudgetErr := false
			for _, msg := range turn2Msgs {
				for _, b := range msg.Content {
					if b.Type == llm.BlockToolResult && b.IsError && strings.Contains(b.Content, "byte budget exceeded") {
						foundBudgetErr = true
					}
				}
			}
			if !foundBudgetErr {
				rt.Fatalf("expected per-turn byte-budget overflow to record IsError tool_result")
			}
			if !strings.Contains(metricsText, `thimble_agent_tool_calls_total{status="error",tool="read_file"}`) {
				rt.Fatalf("expected read_file error metric on byte-budget overflow, got:\n%s", metricsText)
			}
		}

		// 4. Check SkipConversationSave invariant against SQLite store.
		_, convErr := st.GetAgentConversation(ctx, res.SessionID)
		if skipSave {
			if !errors.Is(convErr, store.ErrNotFound) {
				rt.Fatalf("SkipConversationSave=true must not persist conversation, got err=%v", convErr)
			}
		} else if !ambiguousSubmit {
			// Both successful and NoSubmission runs end with a complete assistant turn, so conversation should be saved.
			if convErr != nil {
				rt.Fatalf("SkipConversationSave=false expected persisted conversation, got err=%v", convErr)
			}
		}
	})
}
