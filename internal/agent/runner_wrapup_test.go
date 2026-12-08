package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alyraffauf/thimble/internal/config"
	"github.com/alyraffauf/thimble/internal/llm"
	"github.com/alyraffauf/thimble/internal/reviewformat"
)

// explorerProvider keeps reading a file every turn, like a model that never
// finishes exploring. Once only comment_on_pull_request is offered it either
// posts (postWhenCornered) or keeps trying to read.
type explorerProvider struct {
	postWhenCornered bool
	reqs             []llm.ChatRequest
}

func (p *explorerProvider) Name() string { return config.ProviderAnthropic }

func (p *explorerProvider) Chat(_ context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
	p.reqs = append(p.reqs, req)
	id := fmt.Sprintf("tc_%d", len(p.reqs))
	call := llm.ContentBlock{Type: llm.BlockToolUse, ID: id, Name: "read_file", Input: json.RawMessage(`{"path":"secret.txt"}`)}
	if p.postWhenCornered && len(req.Tools) == 1 {
		call = llm.ContentBlock{
			Type: llm.BlockToolUse, ID: id, Name: "comment_on_pull_request",
			Input: json.RawMessage(`{"repo":"alice/demo","rkey":"pr1","body":"Partial review."}`),
		}
	}
	return llm.ChatResponse{StopReason: llm.StopToolUse, Content: []llm.ContentBlock{call}}, nil
}

func runExplorer(t *testing.T, prov *explorerProvider, maxTurns int) (*fakeTangledService, error) {
	t.Helper()
	wsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(wsDir, "secret.txt"), []byte("file-contents-marker\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tangled := &fakeTangledService{}
	runner, err := NewRunner(RunnerOptions{
		Config:   config.AgentConfig{Provider: config.ProviderAnthropic, Model: "claude-test", MaxTurns: maxTurns, MaxTokens: 1024},
		Provider: prov,
		Tangled:  tangled,
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = runner.RunReview(context.Background(), testReviewRequest(wsDir, "Please review PR pr1", true))
	return tangled, err
}

func TestRunReviewPostsWhenTurnBudgetRunsOut(t *testing.T) {
	const maxTurns = 3
	prov := &explorerProvider{postWhenCornered: true}
	tangled, err := runExplorer(t, prov, maxTurns)
	if err != nil {
		t.Fatalf("RunReview: %v", err)
	}
	if len(tangled.calls) != 1 || !strings.HasSuffix(tangled.calls[0].body, "Partial review.") {
		t.Fatalf("posted %+v, want the one partial review", tangled.calls)
	}
	if len(prov.reqs) != maxTurns+1 {
		t.Fatalf("provider called %d times, want %d (budget plus one wrap-up turn)", len(prov.reqs), maxTurns+1)
	}
	for i, req := range prov.reqs[:maxTurns] {
		if len(req.Tools) < 2 || lastText(req) == wrapUpText {
			t.Fatalf("request %d was restricted before the budget ran out", i)
		}
	}
	wrap := prov.reqs[maxTurns]
	if len(wrap.Tools) != 1 || wrap.Tools[0].Name != "comment_on_pull_request" {
		t.Fatalf("wrap-up tools = %+v, want only comment_on_pull_request", wrap.Tools)
	}
	if lastText(wrap) != wrapUpText {
		t.Fatalf("wrap-up request does not end with the wrap-up note")
	}
	assertStrictToolPairs(t, "wrap-up request", wrap.Messages)
}

func TestRunReviewWrapUpRefusesOtherTools(t *testing.T) {
	const maxTurns = 2
	prov := &explorerProvider{}
	tangled, err := runExplorer(t, prov, maxTurns)
	if !errors.Is(err, ErrMaxTurnsWithoutReview) {
		t.Fatalf("err = %v, want ErrMaxTurnsWithoutReview", err)
	}
	if len(tangled.calls) != 0 {
		t.Fatalf("posted %+v without a submit call", tangled.calls)
	}
	if len(prov.reqs) != maxTurns+wrapUpTurns {
		t.Fatalf("provider called %d times, want %d", len(prov.reqs), maxTurns+wrapUpTurns)
	}
	// Reads during the budget succeed; reads during wrap-up are refused even
	// though read_file exists, because only the submit tool is offered.
	final := prov.reqs[len(prov.reqs)-1].Messages
	for i, msg := range final {
		for _, b := range msg.Content {
			if b.Type != llm.BlockToolResult {
				continue
			}
			wrapUp := toolResultTurn(final, i) >= maxTurns
			if read := strings.Contains(b.Content, "file-contents-marker"); read == wrapUp {
				t.Fatalf("message %d (wrap-up=%v): read result %q", i, wrapUp, b.Content)
			}
		}
	}
}

// toolResultTurn returns the zero-based turn whose tool calls message idx
// answers, counting assistant messages before it.
func toolResultTurn(msgs []llm.Message, idx int) int {
	n := -1
	for _, m := range msgs[:idx] {
		if m.Role == llm.RoleAssistant {
			n++
		}
	}
	return n
}

func lastText(req llm.ChatRequest) string {
	last := req.Messages[len(req.Messages)-1]
	b := last.Content[len(last.Content)-1]
	if b.Type != llm.BlockText {
		return ""
	}
	return b.Text
}

// TestRunReviewReturnsPostedFindings checks that a full review's structured
// findings come back to the caller, which compares them with the static
// analysis the prompt showed.
func TestRunReviewReturnsPostedFindings(t *testing.T) {
	args := map[string]any{
		"repo": "alice/demo", "rkey": "pr1",
		"review_summary": "One bug.",
		"findings": []map[string]any{{
			"category": reviewformat.ValidFindingCategories()[0], "file": "app/main.py",
			"line": 4, "end_line": 6, "headline": "Undefined name.", "details": "`x` is never defined.",
		}},
		"verdict": reviewformat.ValidVerdicts()[0],
	}
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	prov := &scriptedProvider{name: config.ProviderAnthropic, turns: []llm.ChatResponse{{
		StopReason: llm.StopToolUse,
		Content:    []llm.ContentBlock{{Type: llm.BlockToolUse, ID: "tc_1", Name: "comment_on_pull_request", Input: raw}},
	}}}
	req := testReviewRequest(t.TempDir(), "Please review PR pr1", true)
	req.ReviewMode = ReviewModeFull
	req.SkipWalkthrough = true
	res, err := newTestRunner(t, prov, nil, false, 4).RunReview(context.Background(), req)
	if err != nil {
		t.Fatalf("RunReview: %v", err)
	}
	if len(res.PostedFindings) != 1 || res.PostedFindings[0].File != "app/main.py" ||
		res.PostedFindings[0].Line != 4 || res.PostedFindings[0].EndLine != 6 {
		t.Fatalf("PostedFindings = %+v, want the one posted finding", res.PostedFindings)
	}
}
