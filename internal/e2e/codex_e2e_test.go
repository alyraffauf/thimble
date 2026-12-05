package e2e_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alyraffauf/thimble/internal/agent"
	"github.com/alyraffauf/thimble/internal/codexauth"
	"github.com/alyraffauf/thimble/internal/config"
	"github.com/alyraffauf/thimble/internal/lex"
)

func makeCodexTestJWT(t *testing.T, accountID, email, plan string, exp time.Time) string {
	t.Helper()
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	claims, err := json.Marshal(map[string]any{
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id":      accountID,
			"chatgpt_account_user_id": "user-e2e",
			"chatgpt_plan_type":       plan,
		},
		"https://api.openai.com/profile": map[string]any{
			"email": email,
		},
		"exp": float64(exp.Unix()),
	})
	if err != nil {
		t.Fatal(err)
	}
	return hdr + "." + base64.RawURLEncoding.EncodeToString(claims) + ".sig"
}

func codexSSE(payload any) string {
	raw, _ := json.Marshal(payload)
	return "data: " + string(raw) + "\n\n"
}

func TestEndToEndCodexOAuthRefreshReviewAndSQLiteResume(t *testing.T) {
	ctx := context.Background()
	env := newTangledEnv(t)
	defer env.close()

	now := time.Date(2026, 12, 5, 14, 0, 0, 0, time.UTC)
	expiredJWT := makeCodexTestJWT(t, "acct-e2e-codex", "bot@example.com", "plus", now.Add(-10*time.Minute))
	freshJWT := makeCodexTestJWT(t, "acct-e2e-codex", "bot@example.com", "plus", now.Add(2*time.Hour))

	// 1. Mock OpenAI OAuth token refresh endpoint.
	var (
		refreshMu    sync.Mutex
		refreshCount int
	)
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if r.Form.Get("grant_type") != "refresh_token" || r.Form.Get("refresh_token") != "rt-e2e-old" {
			http.Error(w, "invalid refresh form", http.StatusBadRequest)
			return
		}
		refreshMu.Lock()
		refreshCount++
		refreshMu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  freshJWT,
			"refresh_token": "rt-e2e-new",
			"expires_in":    7200,
		})
	}))
	defer tokenSrv.Close()

	// 2. Write an expired Codex CLI-style auth.json and pass via THIMBLE_CODEX_AUTH_FILE.
	authFile := filepath.Join(t.TempDir(), "codex-auth.json")
	rawAuth, err := json.Marshal(map[string]any{
		"auth_mode": "chatgpt",
		"tokens": map[string]any{
			"access_token":  expiredJWT,
			"refresh_token": "rt-e2e-old",
			"account_id":    "acct-e2e-codex",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(authFile, rawAuth, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(codexauth.EnvAuthFileVar, authFile)

	// 3. Mock Codex Responses SSE backend verifying auth headers, tool execution, and resume.
	var (
		codexMu      sync.Mutex
		codexStep    int
		resumedInput int
		resumedRaw   string
	)
	codexSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/codex/responses" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+freshJWT {
			http.Error(w, "expected refreshed bearer token", http.StatusUnauthorized)
			return
		}
		if r.Header.Get("chatgpt-account-id") != "acct-e2e-codex" {
			http.Error(w, "missing chatgpt-account-id", http.StatusBadRequest)
			return
		}
		var body struct {
			Input []json.RawMessage `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		codexMu.Lock()
		codexStep++
		step := codexStep
		if step == 4 {
			resumedInput = len(body.Input)
			raw, _ := json.Marshal(body.Input)
			resumedRaw = string(raw)
		}
		codexMu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		switch step {
		case 1:
			// Initial review turn 1: inspect checked-out calc.go.
			_, _ = fmt.Fprint(w, codexSSE(map[string]any{
				"type": "response.completed",
				"response": map[string]any{
					"model":  "gpt-6.2-sol",
					"status": "completed",
					"output": []map[string]any{
						{
							"type":      "function_call",
							"call_id":   "call_read",
							"name":      "read_file",
							"arguments": `{"path":"calc.go"}`,
						},
					},
				},
			}))
		case 2:
			// Initial review turn 2: post review comment on Tangled.
			_, _ = fmt.Fprint(w, codexSSE(map[string]any{
				"type": "response.completed",
				"response": map[string]any{
					"model":  "gpt-6.2-sol",
					"status": "completed",
					"output": []map[string]any{
						{
							"type":      "function_call",
							"call_id":   "call_post",
							"name":      "comment_on_pull_request",
							"arguments": fmt.Sprintf(`{"repo":"%s/%s","rkey":"%s","review_summary":"Found divide-by-zero bug in calc.go.","findings":[{"category":"Bug","file":"calc.go","line":7,"headline":"Ratio divides by zero when b == 0.","details":"Check b == 0 before dividing."}],"verdict":"Needs changes"}`, ownerHandle, repoSlug, ticketRkey),
						},
					},
				},
			}))
		case 3:
			// Initial review turn 3: done.
			_, _ = fmt.Fprint(w, codexSSE(map[string]any{
				"type": "response.completed",
				"response": map[string]any{
					"model":  "gpt-6.2-sol",
					"status": "completed",
					"output": []map[string]any{
						{
							"type":    "message",
							"role":    "assistant",
							"content": []map[string]any{{"type": "output_text", "text": "Review posted."}},
						},
					},
				},
			}))
		case 4:
			// Resumed @mention walkthrough turn 1: post structured walkthrough.
			_, _ = fmt.Fprint(w, codexSSE(map[string]any{
				"type": "response.completed",
				"response": map[string]any{
					"model":  "gpt-6.2-sol",
					"status": "completed",
					"output": []map[string]any{
						{
							"type":      "function_call",
							"call_id":   "call_reply",
							"name":      "comment_on_pull_request",
							"arguments": fmt.Sprintf(`{"repo":"%s/%s","rkey":"%s","walkthrough":"Returning an error when b == 0 resolves it."}`, ownerHandle, repoSlug, ticketRkey),
						},
					},
				},
			}))
		default:
			_, _ = fmt.Fprint(w, codexSSE(map[string]any{
				"type": "response.completed",
				"response": map[string]any{
					"model":  "gpt-6.2-sol",
					"status": "completed",
					"output": []map[string]any{
						{
							"type":    "message",
							"role":    "assistant",
							"content": []map[string]any{{"type": "output_text", "text": "Reply posted."}},
						},
					},
				},
			}))
		}
	}))
	defer codexSrv.Close()

	// 4. Wire daemon stack with Codex OAuth TokenManager against the real git PR fixture.
	dataDir := t.TempDir()
	tokenMgr := codexauth.NewTokenManager(codexauth.ManagerOptions{
		DataDir:      dataDir,
		DisableRing:  true,
		CodexCLIPath: "-",
		Endpoints:    codexauth.Endpoints{TokenURL: tokenSrv.URL},
		HTTPClient:   tokenSrv.Client(),
		Now:          func() time.Time { return now },
	})
	agentCfg := config.AgentConfig{
		Provider:        config.ProviderCodex,
		Model:           config.DefaultModel(config.ProviderCodex),
		BaseURL:         codexSrv.URL,
		ReasoningEffort: "low",
		MaxTurns:        8,
		MaxTokens:       4096,
		ResumeSessions:  true,
	}
	provider, err := agent.NewProvider(agentCfg, agent.ProviderOptions{
		HTTPClient:  codexSrv.Client(),
		CodexTokens: tokenMgr,
	})
	if err != nil {
		t.Fatalf("agent.NewProvider(codex): %v", err)
	}

	d, st, _ := env.buildStack(ctx, dataDir, agentCfg, provider)
	defer func() { _ = st.Close() }()

	if err := d.ReviewOnce(ctx, ownerHandle+"/"+repoSlug, ticketRkey); err != nil {
		t.Fatalf("ReviewOnce(codex) error = %v", err)
	}

	// Follow-up @mention resumes the saved SQLite conversation.
	mentionRkey := "3e2ecodexmen1"
	env.recordCommentEditor(mentionRkey, collabDID)
	d.HandleEvent(ctx, makeCommitEvent(lex.CollectionComment, mentionRkey, cidMention, map[string]any{
		"$type": lex.CollectionComment,
		"subject": map[string]any{
			"$type": "com.atproto.repo.strongRef",
			"uri":   env.ticketURI(),
			"cid":   cidTicket,
		},
		"body": map[string]any{
			"$type": "org.tangled.markup.markdown",
			"text":  "@" + botHandle + " walkthrough",
		},
		"createdAt": "2026-12-05T14:05:00Z",
	}))
	d.Wait()

	refreshMu.Lock()
	gotRefreshes := refreshCount
	refreshMu.Unlock()
	if gotRefreshes != 1 {
		t.Fatalf("OAuth refresh count = %d, want 1", gotRefreshes)
	}

	posted := env.snapshotPosted()
	if len(posted) != 2 {
		t.Fatalf("posted %d comments, want 2", len(posted))
	}
	for _, want := range []string{
		"> 🤖 **Automated review by [thimble](https://tangled.org/aly.codes/thimble)**.",
		"> Model: `gpt-6.2-sol` (`low` effort).",
		"> Commit: `" + env.head1OID[:7] + "`.",
		"<summary>Review (1 finding)</summary>",
		"Found divide-by-zero bug",
		"**Verdict:** Needs changes",
	} {
		if !strings.Contains(posted[0].Body, want) {
			t.Fatalf("first posted comment missing %q:\n%s", want, posted[0].Body)
		}
	}
	if !strings.Contains(posted[1].Body, "<summary>Walkthrough</summary>") || !strings.Contains(posted[1].Body, "Returning an error when b == 0") {
		t.Fatalf("second posted comment missing expected walkthrough:\n%s", posted[1].Body)
	}

	codexMu.Lock()
	gotResumedInput := resumedInput
	gotResumedRaw := resumedRaw
	codexMu.Unlock()
	if gotResumedInput < 6 {
		t.Fatalf("resumed codex turn had only %d input items, expected full prior conversation history", gotResumedInput)
	}
	for _, want := range []string{"Review posted.", "Command: `@thimble walkthrough`"} {
		if !strings.Contains(gotResumedRaw, want) {
			t.Fatalf("resumed codex input missing %q:\n%s", want, gotResumedRaw)
		}
	}
}
