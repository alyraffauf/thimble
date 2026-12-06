package e2e_test

import (
	"bytes"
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

	"github.com/alyraffauf/thimble/internal/atpauth"
	"github.com/alyraffauf/thimble/internal/cli"
	"github.com/alyraffauf/thimble/internal/config"
	"github.com/alyraffauf/thimble/internal/lex"
	"github.com/alyraffauf/thimble/internal/llm"
)

func TestEndToEndPRLifecycleNewPRPatchUpdateRestartAndMention(t *testing.T) {
	ctx := context.Background()
	env := newTangledEnv(t)

	dataDir := t.TempDir()

	// Scripted Anthropic Messages API server exercising real local + Tangled tools
	// across initial PR review, round-2 patch re-review, and post-restart @mention.
	var (
		mu             sync.Mutex
		llmCall        int
		receivedToolOK = make(map[string]string)
		resumedHistory int
		resumedRaw     string
	)
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model    string `json:"model"`
			Messages []struct {
				Role    string `json:"role"`
				Content []struct {
					Type      string `json:"type"`
					Text      string `json:"text"`
					ToolUseID string `json:"tool_use_id"`
					Content   string `json:"content"`
					IsError   bool   `json:"is_error"`
				} `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		mu.Lock()
		llmCall++
		step := llmCall
		// Capture tool results sent back by thimble's native agent loop.
		for _, msg := range req.Messages {
			for _, blk := range msg.Content {
				if blk.Type == "tool_result" {
					if blk.IsError {
						t.Errorf("unexpected tool error on %s: %s", blk.ToolUseID, blk.Content)
					}
					receivedToolOK[blk.ToolUseID] = blk.Content
				}
			}
		}
		if step == 6 {
			// Step 6 is the first turn of the post-restart @mention review.
			resumedHistory = len(req.Messages)
			raw, _ := json.Marshal(req.Messages)
			resumedRaw = string(raw)
		}
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch step {
		case 1:
			// Round 1, turn 1: inspect workspace and Tangled metadata with multiple tools.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          "msg_r1_t1",
				"model":       "claude-sonnet-4-5-20250929",
				"stop_reason": "tool_use",
				"content": []map[string]any{
					{"type": "tool_use", "id": "tu_list", "name": "list_files", "input": map[string]any{}},
					{"type": "tool_use", "id": "tu_read", "name": "read_file", "input": map[string]any{"path": "calc.go"}},
					{"type": "tool_use", "id": "tu_search", "name": "search_files", "input": map[string]any{"pattern": "func Ratio"}},
					{"type": "tool_use", "id": "tu_diff", "name": "git_diff", "input": map[string]any{}},
					{"type": "tool_use", "id": "tu_log", "name": "git_log", "input": map[string]any{"limit": 5}},
					{"type": "tool_use", "id": "tu_show", "name": "git_show", "input": map[string]any{"rev": env.baseOID, "path": "calc.go"}},
					{"type": "tool_use", "id": "tu_pr", "name": "view_pull_request", "input": map[string]any{"repo": ownerHandle + "/" + repoSlug, "rkey": ticketRkey}},
				},
			})
		case 2:
			// Round 1, turn 2: post review finding via in-process Tangled tool.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          "msg_r1_t2",
				"model":       "claude-sonnet-4-5-20250929",
				"stop_reason": "tool_use",
				"content": []map[string]any{
					{
						"type": "tool_use",
						"id":   "tu_comm1",
						"name": "comment_on_pull_request",
						"input": map[string]any{
							"repo":           ownerHandle + "/" + repoSlug,
							"rkey":           ticketRkey,
							"review_summary": "Bug at `calc.go:8`: `Ratio` divides by `b` without checking `b == 0`.",
							"findings": []map[string]any{{
								"category": "Bug",
								"file":     "calc.go",
								"line":     8,
								"headline": "`Ratio` divides by `b` without checking `b == 0`.",
								"details":  "Return an error or zero when `b == 0`.",
							}},
							"verdict": "Needs changes",
						},
					},
				},
			})
		case 3:
			// Round 1, turn 3: end turn.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          "msg_r1_t3",
				"model":       "claude-sonnet-4-5-20250929",
				"stop_reason": "end_turn",
				"content":     []map[string]any{{"type": "text", "text": "Posted initial review."}},
			})
		case 4:
			// Round 2 (new patch), turn 1: read updated calc.go and post re-review.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          "msg_r2_t1",
				"model":       "claude-sonnet-4-5-20250929",
				"stop_reason": "tool_use",
				"content": []map[string]any{
					{"type": "tool_use", "id": "tu_read_r2", "name": "read_file", "input": map[string]any{"path": "calc.go"}},
					{
						"type": "tool_use",
						"id":   "tu_comm2",
						"name": "comment_on_pull_request",
						"input": map[string]any{
							"repo":           ownerHandle + "/" + repoSlug,
							"rkey":           ticketRkey,
							"review_summary": "Verified `b == 0` guard in `calc.go:8`; issue resolved.",
							"findings":       []map[string]any{},
							"verdict":        "Mergeable as-is",
						},
					},
				},
			})
		case 5:
			// Round 2, turn 2: end turn.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          "msg_r2_t2",
				"model":       "claude-sonnet-4-5-20250929",
				"stop_reason": "end_turn",
				"content":     []map[string]any{{"type": "text", "text": "Re-review posted."}},
			})
		case 6:
			// Post-restart collaborator @mention walkthrough, turn 1: post structured walkthrough.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          "msg_m1_t1",
				"model":       "claude-sonnet-4-5-20250929",
				"stop_reason": "tool_use",
				"content": []map[string]any{
					{
						"type": "tool_use",
						"id":   "tu_comm3",
						"name": "comment_on_pull_request",
						"input": map[string]any{
							"repo":        ownerHandle + "/" + repoSlug,
							"rkey":        ticketRkey,
							"walkthrough": "Yes, `Divide` at `calc.go:4` should also check `b == 0`.",
						},
					},
				},
			})
		case 7:
			// Post-restart collaborator @mention, turn 2: end turn.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          "msg_m1_t2",
				"model":       "claude-sonnet-4-5-20250929",
				"stop_reason": "end_turn",
				"content":     []map[string]any{{"type": "text", "text": "Mention reply posted."}},
			})
		case 8:
			// Attestation-outage @mention walkthrough, turn 1: post structured walkthrough while PDS putRecord fails.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          "msg_m2_t1",
				"model":       "claude-sonnet-4-5-20250929",
				"stop_reason": "tool_use",
				"content": []map[string]any{
					{
						"type": "tool_use",
						"id":   "tu_comm4",
						"name": "comment_on_pull_request",
						"input": map[string]any{
							"repo":        ownerHandle + "/" + repoSlug,
							"rkey":        ticketRkey,
							"walkthrough": "Confirmed: no other division sites remain.",
						},
					},
				},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          "msg_end",
				"model":       "claude-sonnet-4-5-20250929",
				"stop_reason": "end_turn",
				"content":     []map[string]any{{"type": "text", "text": "Done."}},
			})
		}
	}))
	t.Cleanup(llmSrv.Close)

	agentCfg := config.AgentConfig{
		Provider:       config.ProviderAnthropic,
		Model:          "claude-sonnet-4-5",
		BaseURL:        llmSrv.URL,
		MaxTurns:       8,
		MaxTokens:      2048,
		ResumeSessions: true,
	}
	provider := llm.NewAnthropicProvider("sk-ant-e2e", llmSrv.URL, llmSrv.Client())
	d, st, _ := env.buildStack(ctx, dataDir, agentCfg, provider)

	// --- Step 1: PR ticket created on Jetstream -> full fork checkout + review + Knot/PDS/Bobbin write ---
	d.HandleEvent(ctx, makeCommitEvent(lex.CollectionTicket, ticketRkey, cidTicket, map[string]any{
		"$type":        lex.CollectionTicket,
		"title":        map[string]any{"$type": "org.tangled.markup.markdown#inline", "text": "Add Ratio helper to calc"},
		"body":         map[string]any{"$type": "org.tangled.markup.markdown", "text": "Adds Ratio helper."},
		"state":        "open",
		"targetBranch": "main",
		"createdAt":    "2026-12-05T09:00:00Z",
	}))
	d.Wait()

	posted := env.snapshotPosted()
	if len(posted) != 1 {
		t.Fatalf("after PR open: posted %d comments, want 1", len(posted))
	}
	c1 := posted[0]
	if c1.Bearer != "Bearer svc-jwt-"+repoDID {
		t.Fatalf("comment 1 Bearer = %q, want Bearer svc-jwt-%s", c1.Bearer, repoDID)
	}
	if c1.SubjectURI != env.ticketURI() || c1.SubjectCID != cidTicket {
		t.Fatalf("comment 1 subject = (%q, %q), want (%q, %q)", c1.SubjectURI, c1.SubjectCID, env.ticketURI(), cidTicket)
	}
	for _, want := range []string{
		"> 🤖 **Automated review by [thimble](https://tangled.org/aly.codes/thimble)**.",
		"> Model: `claude-sonnet-4-5-20250929`.",
		"> Commit: `" + env.head1OID[:7] + "`.",
		"<summary>Review (1 finding)</summary>",
		"Bug at `calc.go:8`",
		"**Verdict:** Needs changes",
	} {
		if !strings.Contains(c1.Body, want) {
			t.Fatalf("comment 1 missing %q:\n%s", want, c1.Body)
		}
	}
	if strings.Contains(c1.Body, "Posted by thimble") {
		t.Fatalf("comment 1 unexpectedly contained legacy footer:\n%s", c1.Body)
	}

	// Verify real local & Tangled tool outputs were delivered to the model.
	mu.Lock()
	for id, substr := range map[string]string{
		"tu_list":   "calc.go",
		"tu_read":   "panics when b == 0",
		"tu_search": "calc.go:7: func Ratio",
		"tu_diff":   "+func Ratio(a, b int)",
		"tu_log":    "add Ratio helper",
		"tu_show":   "func Divide",
		"tu_pr":     "Add Ratio helper to calc",
	} {
		got := receivedToolOK[id]
		if !strings.Contains(got, substr) {
			t.Fatalf("tool %s output missing %q:\n%s", id, substr, got)
		}
	}
	mu.Unlock()

	if atts := env.snapshotAttestations(); len(atts) != 1 || atts[0] != c1.ReceiptURI {
		t.Fatalf("attestations = %v, want [%s]", atts, c1.ReceiptURI)
	}
	if awaited := env.snapshotAwaitedURIs(); len(awaited) != 1 || awaited[0] != c1.ReceiptURI {
		t.Fatalf("awaited URIs = %v, want [%s]", awaited, c1.ReceiptURI)
	}

	// --- Step 2: Companion round-1 patch event with same head1OID must be skipped ---
	d.HandleEvent(ctx, makeCommitEvent(lex.CollectionPatch, "3lf4patch1111", cidPatch1, map[string]any{
		"$type":     lex.CollectionPatch,
		"ticket":    ticketRkey,
		"base":      map[string]any{"oid": env.baseOID},
		"head":      map[string]any{"oid": env.head1OID},
		"source":    map[string]any{"repo": forkRepoDID, "branch": "add-safe-ratio"},
		"createdAt": "2026-12-05T09:00:01Z",
	}))
	d.Wait()
	if got := len(env.snapshotPosted()); got != 1 {
		t.Fatalf("after duplicate round-1 patch: posted = %d, want 1", got)
	}

	// --- Step 3: Real round-2 commit pushed to fork + Jetstream patch event ---
	head2OID := env.commitToFork(
		"calc.go",
		"package calc\n\nfunc Divide(a, b int) int {\n\treturn a / b\n}\n\nfunc Ratio(a, b int) int {\n\tif b == 0 {\n\t\treturn 0\n\t}\n\treturn (a * 100) / b\n}\n",
		"guard against zero denominator in Ratio",
	)
	patch2 := env.addPatchRound("3lf4patch2222", cidPatch2, head2OID)
	d.HandleEvent(ctx, makeCommitEvent(lex.CollectionPatch, "3lf4patch2222", cidPatch2, map[string]any{
		"$type":     lex.CollectionPatch,
		"ticket":    ticketRkey,
		"base":      map[string]any{"oid": env.baseOID},
		"head":      map[string]any{"oid": head2OID},
		"source":    map[string]any{"repo": forkRepoDID, "branch": "add-safe-ratio"},
		"createdAt": patch2.CreatedAt,
	}))
	d.Wait()

	posted = env.snapshotPosted()
	if len(posted) != 2 {
		t.Fatalf("after round-2 patch: posted = %d, want 2", len(posted))
	}
	c2 := posted[1]
	// Round-2 patch updates the canonical summary comment in place via putRecord
	// with swapRecord == c1.ReceiptCID, keeping the same URI and advancing the CID.
	if !c2.Updated {
		t.Fatalf("expected round-2 comment to update summary in place via putRecord")
	}
	if c2.ReceiptURI != c1.ReceiptURI {
		t.Fatalf("round-2 comment URI = %q, want stable summary URI %q", c2.ReceiptURI, c1.ReceiptURI)
	}
	if c2.ReceiptCID == c1.ReceiptCID {
		t.Fatalf("round-2 comment CID did not advance (%q)", c2.ReceiptCID)
	}
	if c2.SwapRecord != c1.ReceiptCID {
		t.Fatalf("round-2 swapRecord = %q, want %q", c2.SwapRecord, c1.ReceiptCID)
	}
	// PR comments on Tangled must target the ticket strongRef to render in the PR thread.
	if c2.SubjectURI != env.ticketURI() || c2.SubjectCID != cidTicket {
		t.Fatalf("round-2 comment subject = (%q, %q), want (%q, %q)", c2.SubjectURI, c2.SubjectCID, env.ticketURI(), cidTicket)
	}
	for _, want := range []string{
		"> 🤖 **Automated review by [thimble](https://tangled.org/aly.codes/thimble)**.",
		"<summary>Review (0 findings)</summary>",
		"Verified `b == 0` guard",
		"> Commit: `" + head2OID[:7] + "`.",
		"**Verdict:** Mergeable as-is",
	} {
		if !strings.Contains(c2.Body, want) {
			t.Fatalf("round-2 comment missing %q:\n%s", want, c2.Body)
		}
	}
	mu.Lock()
	if !strings.Contains(receivedToolOK["tu_read_r2"], "if b == 0") {
		t.Fatalf("round-2 read_file did not see updated fork commit:\n%s", receivedToolOK["tu_read_r2"])
	}
	mu.Unlock()

	// --- Step 4: Simulate full container restart (close SQLite, rebuild all components from disk) ---
	if err := st.Close(); err != nil {
		t.Fatalf("close store before restart: %v", err)
	}
	d2, _, tclient2 := env.buildStack(ctx, dataDir, agentCfg, provider)

	// 4a. Non-collaborator @mention command must be rejected before calling LLM.
	strangerRec := env.addMentionComment("3lf4strang001", cidMention, strangerDID, "@"+botHandle+" review", "2026-12-05T09:15:00Z")
	d2.HandleEvent(ctx, makeCommitEvent(lex.CollectionComment, "3lf4strang001", cidMention, strangerRec))
	d2.Wait()
	if got := len(env.snapshotPosted()); got != 2 {
		t.Fatalf("unauthorized @mention posted a comment: total=%d, want 2", got)
	}

	// 4b. Collaborator @mention walkthrough command resumes persisted SQLite conversation across the restart.
	collabRec1 := env.addMentionComment("3lf4collab001", cidMention, collabDID, "@"+botHandle+" walkthrough", "2026-12-05T09:20:00Z")
	d2.HandleEvent(ctx, makeCommitEvent(lex.CollectionComment, "3lf4collab001", cidMention, collabRec1))
	d2.Wait()

	posted = env.snapshotPosted()
	if len(posted) != 3 {
		t.Fatalf("after collaborator @mention: posted = %d, want 3", len(posted))
	}
	c3 := posted[2]
	for _, want := range []string{
		"> 🤖 **Automated review by [thimble](https://tangled.org/aly.codes/thimble)**.",
		"<summary>Walkthrough</summary>",
		"`Divide` at `calc.go:4`",
	} {
		if !strings.Contains(c3.Body, want) {
			t.Fatalf("mention reply missing %q:\n%s", want, c3.Body)
		}
	}
	if strings.Contains(c3.Body, "Verdict") {
		t.Fatalf("walkthrough reply should not include a Verdict:\n%s", c3.Body)
	}
	mu.Lock()
	if resumedHistory < 7 {
		t.Fatalf("resumed conversation across restart only carried %d messages, want >= 7", resumedHistory)
	}
	for _, want := range []string{"Posted initial review.", "Re-review posted.", "Command: `@thimble walkthrough`"} {
		if !strings.Contains(resumedRaw, want) {
			t.Fatalf("resumed conversation missing %q:\n%s", want, resumedRaw)
		}
	}
	mu.Unlock()

	// --- Step 5: PDS attestation outage queues to disk; recovery retries and drains queue ---
	env.failAttest.Store(true)
	collabRec2 := env.addMentionComment("3lf4collab002", cidComm4, collabDID, "@"+botHandle+" walkthrough", "2026-12-05T09:25:00Z")
	d2.HandleEvent(ctx, makeCommitEvent(lex.CollectionComment, "3lf4collab002", cidComm4, collabRec2))
	d2.Wait()

	posted = env.snapshotPosted()
	if len(posted) != 4 {
		t.Fatalf("after outage mention: posted = %d, want 4", len(posted))
	}
	pending, _, err := tclient2.ListPendingAttestations(ctx)
	if err != nil {
		t.Fatalf("ListPendingAttestations: %v", err)
	}
	if len(pending) != 1 || pending[0].Subject.URI != posted[3].ReceiptURI {
		t.Fatalf("pending attestations = %+v, want 1 entry for %s", pending, posted[3].ReceiptURI)
	}

	// Restore PDS and retry queued attestations (same path Daemon.Run executes on startup).
	env.failAttest.Store(false)
	retried, remaining, warnings, err := tclient2.RetryPendingAttestations(ctx)
	if err != nil || retried != 1 || remaining != 0 || len(warnings) != 0 {
		t.Fatalf("RetryPendingAttestations = (%d, %d, %v, %v), want (1, 0, nil, nil)", retried, remaining, warnings, err)
	}
	if atts := env.snapshotAttestations(); len(atts) != 4 {
		t.Fatalf("total submitted attestations = %d, want 4", len(atts))
	}
	if awaited := env.snapshotAwaitedURIs(); len(awaited) != 4 {
		t.Fatalf("awaited URIs count = %d, want 4 (%v)", len(awaited), awaited)
	}
}

func TestEndToEndReviewOnceOpenAICompatible(t *testing.T) {
	ctx := context.Background()
	env := newTangledEnv(t)

	var (
		mu   sync.Mutex
		turn int
	)
	openaiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("unexpected OpenAI path %q", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "" {
			t.Errorf("expected empty Authorization header for local OpenAI-compatible server, got %q", r.Header.Get("Authorization"))
		}

		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)

		mu.Lock()
		turn++
		cur := turn
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch cur {
		case 1:
			// Inspect real file + attempt path escape and out-of-scope comment (both must be rejected).
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model": "qwen2.5-coder:32b",
				"choices": []map[string]any{{
					"finish_reason": "tool_calls",
					"message": map[string]any{
						"role": "assistant",
						"tool_calls": []map[string]any{
							{
								"id":   "call_read",
								"type": "function",
								"function": map[string]any{
									"name":      "read_file",
									"arguments": `{"path":"calc.go"}`,
								},
							},
							{
								"id":   "call_escape",
								"type": "function",
								"function": map[string]any{
									"name":      "read_file",
									"arguments": `{"path":"../secret.txt"}`,
								},
							},
							{
								"id":   "call_hijack",
								"type": "function",
								"function": map[string]any{
									"name":      "comment_on_pull_request",
									"arguments": `{"repo":"evil.example.com/other","rkey":"other","review_summary":"hijack","findings":[],"verdict":"Mergeable as-is"}`,
								},
							},
						},
					},
				}},
			})
		case 2:
			raw, _ := json.Marshal(body)
			if !strings.Contains(string(raw), "panics when b == 0") {
				t.Errorf("turn 2 missing read_file output from real worktree:\n%s", string(raw))
			}
			if !strings.Contains(string(raw), "escapes workspace") {
				t.Errorf("turn 2 missing worktree path-jail rejection:\n%s", string(raw))
			}
			if !strings.Contains(string(raw), "refusing repo") {
				t.Errorf("turn 2 missing target-scoping rejection:\n%s", string(raw))
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model": "qwen2.5-coder:32b",
				"choices": []map[string]any{{
					"finish_reason": "tool_calls",
					"message": map[string]any{
						"role": "assistant",
						"tool_calls": []map[string]any{{
							"id":   "call_post",
							"type": "function",
							"function": map[string]any{
								"name":      "comment_on_pull_request",
								"arguments": `{"repo":"alice.example.com/widget","rkey":"3lf4pr1234567","review_summary":"Unchecked divide by zero in Ratio at calc.go:8.","findings":[{"category":"Bug","file":"calc.go","line":8,"headline":"Unchecked divide by zero in Ratio.","details":"Guard against b == 0."}],"verdict":"Needs changes"}`,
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
						"content": "Review complete.",
					},
				}},
			})
		}
	}))
	t.Cleanup(openaiSrv.Close)

	agentCfg := config.AgentConfig{
		Provider:       config.ProviderOpenAI,
		Model:          "qwen2.5-coder:32b",
		BaseURL:        openaiSrv.URL + "/v1",
		MaxTurns:       6,
		MaxTokens:      2048,
		ResumeSessions: true,
	}
	provider, err := llm.NewProvider(agentCfg, llm.ProviderOptions{HTTPClient: openaiSrv.Client()})
	if err != nil {
		t.Fatalf("llm.NewProvider: %v", err)
	}

	d, _, _ := env.buildStack(ctx, t.TempDir(), agentCfg, provider)

	if err := d.ReviewOnce(ctx, ownerHandle+"/"+repoSlug, ticketRkey); err != nil {
		t.Fatalf("ReviewOnce() error = %v", err)
	}

	posted := env.snapshotPosted()
	if len(posted) != 1 {
		t.Fatalf("ReviewOnce posted %d comments, want 1", len(posted))
	}
	for _, want := range []string{
		"> 🤖 **Automated review by [thimble](https://tangled.org/aly.codes/thimble)**.",
		"> Model: `qwen2.5-coder:32b`.",
		"> Commit: `" + env.head1OID[:7] + "`.",
		"<summary>Review (1 finding)</summary>",
		"Unchecked divide by zero in Ratio",
		"**Verdict:** Needs changes",
	} {
		if !strings.Contains(posted[0].Body, want) {
			t.Fatalf("OpenAI review comment missing %q:\n%s", want, posted[0].Body)
		}
	}
}

// TestEndToEndCLIReviewAndAttestations exercises the real production Cobra CLI
// startup wiring (`config validate --resolve`, `review`, `auth attestations
// list`, and `auth attestations retry`) with a handle-configured headless
// account against the local fake Tangled + Anthropic stack.
func TestEndToEndCLIReviewAndAttestations(t *testing.T) {
	ctx := context.Background()
	env := newTangledEnv(t)

	var (
		llmMu   sync.Mutex
		llmStep int
	)
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "sk-ant-cli-e2e" {
			http.Error(w, "unexpected api key", http.StatusUnauthorized)
			return
		}
		llmMu.Lock()
		llmStep++
		step := llmStep
		llmMu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if step == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          "msg_cli_1",
				"model":       "claude-sonnet-4-5-20250929",
				"stop_reason": "tool_use",
				"content": []map[string]any{{
					"type": "tool_use",
					"id":   "tu_cli_post",
					"name": "comment_on_pull_request",
					"input": map[string]any{
						"repo":           ownerHandle + "/" + repoSlug,
						"rkey":           ticketRkey,
						"review_summary": "CLI startup E2E: guard against `b == 0` in `Ratio`.",
						"findings": []map[string]any{{
							"category": "Bug",
							"file":     "calc.go",
							"line":     8,
							"headline": "Divide by zero when b == 0.",
							"details":  "Return early when b == 0.",
						}},
						"verdict": "Needs changes",
					},
				}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":          "msg_cli_2",
			"model":       "claude-sonnet-4-5-20250929",
			"stop_reason": "end_turn",
			"content":     []map[string]any{{"type": "text", "text": "Done."}},
		})
	}))
	t.Cleanup(llmSrv.Close)

	dataDir := t.TempDir()
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	cfgTOML := fmt.Sprintf(`
[daemon]
data_dir = %q
concurrency = 2

[tangled]
appview_url = %q
git_host = %q

[scope]
owners = [%q]
repos = [%q]

[agent]
provider = "anthropic"
model = "claude-sonnet-4-5"
base_url = %q
max_turns = 4
max_tokens = 1024
`, dataDir, env.bobbinSrv.URL, env.gitHTTPURL(), ownerDID, ownerDID+"/"+repoSlug, llmSrv.URL)
	writeFile(t, cfgPath, cfgTOML)

	// Scrub any ambient THIMBLE_* env vars from the developer's shell so Viper
	// reads only the test's explicit config and env overrides.
	for _, entry := range os.Environ() {
		if key, _, ok := strings.Cut(entry, "="); ok && strings.HasPrefix(key, "THIMBLE_") {
			t.Setenv(key, "")
		}
	}

	// Configure headless auth using a handle (not a raw DID) to exercise
	// handle -> DID resolution across CLI review and attestation commands.
	t.Setenv(atpauth.EnvAccountVar, botHandle)
	t.Setenv(atpauth.EnvAppPasswordVar, "e2e-app-password")
	t.Setenv(atpauth.EnvAppPasswordFileVar, "")
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-cli-e2e")

	runCLI := func(args ...string) (string, string, error) {
		cmd := cli.NewRootCmdWithOptions(cli.Options{
			HTTPClient:            env.bobbinSrv.Client(),
			Directory:             env.dir,
			AllowInsecureLoopback: true,
		})
		var stdout, stderr bytes.Buffer
		cmd.SetOut(&stdout)
		cmd.SetErr(&stderr)
		cmd.SetArgs(append([]string{"--config", cfgPath}, args...))
		err := cmd.ExecuteContext(ctx)
		return stdout.String(), stderr.String(), err
	}

	// 1. Validate config with remote resolution.
	stdout, stderr, err := runCLI("config", "validate", "--resolve", "--json")
	if err != nil {
		t.Fatalf("config validate --resolve failed: %v\nstderr=%s", err, stderr)
	}
	var valOut struct {
		Valid            bool `json:"valid"`
		Owners           int  `json:"owners"`
		ResolvedRepoDIDs int  `json:"resolvedRepoDids"`
	}
	if err := json.Unmarshal([]byte(stdout), &valOut); err != nil {
		t.Fatalf("unmarshal config validate output %q: %v", stdout, err)
	}
	if !valOut.Valid || valOut.Owners != 1 || valOut.ResolvedRepoDIDs != 1 {
		t.Fatalf("config validate output = %+v, want valid=true owners=1 resolvedRepoDids=1", valOut)
	}

	// 2. Run `thimble review` while PDS attestation fails so one pending item is queued.
	env.failAttest.Store(true)
	_, stderr, err = runCLI("review", ownerHandle+"/"+repoSlug, ticketRkey)
	if err != nil {
		t.Fatalf("thimble review failed: %v\nstderr=%s", err, stderr)
	}
	posted := env.snapshotPosted()
	if len(posted) != 1 || !strings.Contains(posted[0].Body, "CLI startup E2E") {
		t.Fatalf("CLI review posted = %+v, want 1 review comment", posted)
	}
	if entries, rerr := os.ReadDir(filepath.Join(dataDir, "workspaces", "checkouts")); rerr == nil && len(entries) != 0 {
		t.Fatalf("expected completed review to remove PR worktree, found leftover checkouts: %v", entries)
	}

	// 3. `thimble auth attestations list --json` must find the queued attestation for the handle-configured bot.
	stdout, stderr, err = runCLI("auth", "attestations", "list", "--json")
	if err != nil {
		t.Fatalf("auth attestations list failed: %v\nstderr=%s", err, stderr)
	}
	var listOut struct {
		Items []struct {
			Subject struct {
				URI string `json:"uri"`
			} `json:"subject"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(stdout), &listOut); err != nil {
		t.Fatalf("unmarshal attestations list %q: %v", stdout, err)
	}
	if len(listOut.Items) != 1 || listOut.Items[0].Subject.URI != posted[0].ReceiptURI {
		t.Fatalf("attestations list = %+v, want [%s]", listOut.Items, posted[0].ReceiptURI)
	}

	// 4. Restore PDS and run `thimble auth attestations retry --json`.
	env.failAttest.Store(false)
	stdout, stderr, err = runCLI("auth", "attestations", "retry", "--json")
	if err != nil {
		t.Fatalf("auth attestations retry failed: %v\nstderr=%s", err, stderr)
	}
	var retryOut struct {
		Retried int `json:"retried"`
		Pending int `json:"pending"`
	}
	if err := json.Unmarshal([]byte(stdout), &retryOut); err != nil {
		t.Fatalf("unmarshal attestations retry %q: %v", stdout, err)
	}
	if retryOut.Retried != 1 || retryOut.Pending != 0 {
		t.Fatalf("attestations retry = %+v, want retried=1 pending=0", retryOut)
	}
	if atts := env.snapshotAttestations(); len(atts) != 1 || atts[0] != posted[0].ReceiptURI {
		t.Fatalf("submitted attestations = %v, want [%s]", atts, posted[0].ReceiptURI)
	}
}
