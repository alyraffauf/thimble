package e2e_test

import (
	"bytes"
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

	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/bluesky-social/jetstream"

	"github.com/alyraffauf/thimble/internal/atpauth"
	"github.com/alyraffauf/thimble/internal/cli"
	"github.com/alyraffauf/thimble/internal/codexauth"
	"github.com/alyraffauf/thimble/internal/config"
	"github.com/alyraffauf/thimble/internal/lex"
	"github.com/alyraffauf/thimble/internal/llm"
	"github.com/alyraffauf/thimble/internal/store"
	"github.com/alyraffauf/thimble/internal/tangledclient"
	"github.com/alyraffauf/thimble/internal/workspace"
)

const (
	fixtureTicketRkey = "3lf4fixture01"
	fixtureFile       = "calc.go"
	fixtureBugMarker  = "panics when b == 0"
)

// e2eFixture is a single-PR Tangled world (real Git repo over HTTP plus fake
// PDS, knot, and Bobbin) for deterministic, scripted-provider scenarios.
type e2eFixture struct {
	dataDir string
	wsDir   string
	git     *localGitRepo
	pds     *localPDS
	knot    *localKnot
	bobbin  *localBobbin
	dir     *staticDirectory
	val     *lex.Validator
	headOID string
}

func newE2EFixture(t *testing.T) *e2eFixture {
	t.Helper()
	base := t.TempDir()
	f := &e2eFixture{
		dataDir: filepath.Join(base, "data"),
		wsDir:   filepath.Join(base, "workspaces"),
	}
	if err := os.MkdirAll(f.dataDir, 0o700); err != nil {
		t.Fatalf("mkdir data: %v", err)
	}
	// Keep codexauth's shared lock dir and any XDG lookups inside the test.
	t.Setenv("XDG_CACHE_HOME", filepath.Join(base, "cache"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))

	var err error
	f.val, err = lex.NewValidator()
	if err != nil {
		t.Fatalf("lex.NewValidator: %v", err)
	}
	f.git = newLocalGitRepo(t, base)
	baseOID := f.git.headOID(t)
	f.headOID = f.git.commitFilesOnBranch(t, "feat/ratio", map[string]string{
		fixtureFile: "package demo\n\nfunc Ratio(a, b int) int {\n\treturn (a * 100) / b // bug: " + fixtureBugMarker + "\n}\n",
	}, "add Ratio helper")

	f.pds = newLocalPDS(t)
	f.knot = newLocalKnot(t)
	f.bobbin = newLocalBobbin(t, f.knot.srv.URL, fixtureTicketRkey)
	f.bobbin.prependPatch("3lf4fixpatch1", baseOID, f.headOID)
	f.dir = &staticDirectory{pdsURL: f.pds.srv.URL, knotURL: f.knot.srv.URL}
	return f
}

func (f *e2eFixture) ticketURI() string {
	return fmt.Sprintf("at://%s/%s/%s", e2eRepoDID, lex.CollectionTicket, fixtureTicketRkey)
}

func (f *e2eFixture) checkoutDir() string {
	return workspace.NewManager(f.wsDir).CheckoutDir(e2eRepoDID, fixtureTicketRkey)
}

// commentBodies returns the current rendered body of every comment the bot
// created on the knot, in creation order (in-place updates keep their slot).
func (f *e2eFixture) commentBodies() []string {
	f.knot.mu.Lock()
	defer f.knot.mu.Unlock()
	out := make([]string, 0, len(f.knot.created))
	for _, rkey := range f.knot.created {
		out = append(out, extractCommentBody(f.knot.comments[rkey].Value))
	}
	return out
}

// seedRecord stores a third-party record on the fake knot so getRecord-based
// revalidation sees it.
func (k *localKnot) seedRecord(rkey, uri, cid string, value map[string]any) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.comments[rkey] = storedKnotComment{URI: uri, CID: cid, Rkey: rkey, Value: value}
}

func makeCodexTestJWT(t *testing.T, accountID string, exp time.Time) string {
	t.Helper()
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	claims, err := json.Marshal(map[string]any{
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id":      accountID,
			"chatgpt_account_user_id": "user-e2e",
			"chatgpt_plan_type":       "plus",
		},
		"https://api.openai.com/profile": map[string]any{"email": "bot@e2e.test"},
		"exp":                            float64(exp.Unix()),
	})
	if err != nil {
		t.Fatal(err)
	}
	return hdr + "." + base64.RawURLEncoding.EncodeToString(claims) + ".sig"
}

func codexCompleted(output ...map[string]any) string {
	raw, err := json.Marshal(map[string]any{
		"type": "response.completed",
		"response": map[string]any{
			"model":  "gpt-e2e-codex",
			"status": "completed",
			"output": output,
		},
	})
	if err != nil {
		panic(err)
	}
	return "data: " + string(raw) + "\n\n"
}

func codexFunctionCall(callID, name string, args map[string]any) map[string]any {
	raw, err := json.Marshal(args)
	if err != nil {
		panic(err)
	}
	return map[string]any{"type": "function_call", "call_id": callID, "name": name, "arguments": string(raw)}
}

func codexMessage(text string) map[string]any {
	return map[string]any{
		"type":    "message",
		"role":    "assistant",
		"content": []map[string]any{{"type": "output_text", "text": text}},
	}
}

// TestE2ECodexOAuthRefreshReviewAndSQLiteResume drives the Codex provider with
// an expired ChatGPT OAuth credential: the access token is refreshed against a
// fake token endpoint, the review is posted, the rotated credential is
// persisted to THIMBLE_CODEX_AUTH_FILE, and a follow-up @mention walkthrough
// resumes the SQLite-saved conversation.
func TestE2ECodexOAuthRefreshReviewAndSQLiteResume(t *testing.T) {
	ctx := t.Context()
	f := newE2EFixture(t)

	const accountID = "acct-e2e-codex"
	now := time.Date(2026, 12, 5, 14, 0, 0, 0, time.UTC)
	expiredJWT := makeCodexTestJWT(t, accountID, now.Add(-10*time.Minute))
	freshJWT := makeCodexTestJWT(t, accountID, now.Add(2*time.Hour))

	var (
		mu            sync.Mutex
		refreshCount  int
		codexInputs   [][]json.RawMessage
		codexAuthErrs []string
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
		mu.Lock()
		refreshCount++
		mu.Unlock()
		//nolint:gosec // synthetic test fixture OAuth refresh response
		writeJSON(w, http.StatusOK, map[string]any{
			"access_token":  freshJWT,
			"refresh_token": "rt-e2e-new",
			"expires_in":    7200,
		})
	}))
	t.Cleanup(tokenSrv.Close)

	authFile := filepath.Join(t.TempDir(), "codex-auth.json")
	//nolint:gosec // writes synthetic test credentials to temporary auth file
	rawAuth, err := json.Marshal(codexauth.Credentials{
		AccessToken:  expiredJWT,
		RefreshToken: "rt-e2e-old",
		AccountID:    accountID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(authFile, rawAuth, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(codexauth.EnvAuthFileVar, authFile)

	// Scripted Codex Responses backend: review = read_file, post, done;
	// mention = post walkthrough, done.
	codexSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/codex/responses" {
			http.NotFound(w, r)
			return
		}
		var body struct {
			Input []json.RawMessage `json:"input"`
		}
		if decErr := json.NewDecoder(r.Body).Decode(&body); decErr != nil {
			http.Error(w, decErr.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		if got := r.Header.Get("Authorization"); got != "Bearer "+freshJWT {
			codexAuthErrs = append(codexAuthErrs, "Authorization="+got)
		}
		if got := r.Header.Get("Chatgpt-Account-Id"); got != accountID {
			codexAuthErrs = append(codexAuthErrs, "chatgpt-account-id="+got)
		}
		codexInputs = append(codexInputs, body.Input)
		step := len(codexInputs)
		mu.Unlock()

		var event string
		switch step {
		case 1:
			event = codexCompleted(codexFunctionCall("call_read", "read_file", map[string]any{"path": fixtureFile}))
		case 2:
			event = codexCompleted(codexFunctionCall("call_post", "comment_on_pull_request", map[string]any{
				"repo":           e2eRepoDID,
				"rkey":           fixtureTicketRkey,
				"review_summary": "Found divide-by-zero bug in calc.go.",
				"findings": []map[string]any{{
					"category": "Bug",
					"file":     fixtureFile,
					"line":     4,
					"headline": "Ratio divides by zero when b == 0.",
					"details":  "Check b == 0 before dividing.",
				}},
				"verdict": "Needs changes",
			}))
		case 3:
			event = codexCompleted(codexMessage("Review posted."))
		case 4:
			event = codexCompleted(codexFunctionCall("call_reply", "comment_on_pull_request", map[string]any{
				"repo":        e2eRepoDID,
				"rkey":        fixtureTicketRkey,
				"walkthrough": "Returning an error when b == 0 resolves it.",
			}))
		default:
			event = codexCompleted(codexMessage("Reply posted."))
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, event)
	}))
	t.Cleanup(codexSrv.Close)

	tokenMgr := codexauth.NewTokenManager(codexauth.ManagerOptions{
		DataDir:      f.dataDir,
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
	provider, err := llm.NewProvider(agentCfg, llm.ProviderOptions{
		HTTPClient:  codexSrv.Client(),
		CodexTokens: tokenMgr,
	})
	if err != nil {
		t.Fatalf("llm.NewProvider(codex): %v", err)
	}

	st, err := store.Open(ctx, filepath.Join(f.dataDir, "thimble.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	d, _ := newE2EDaemon(t, e2eDaemonOptions{
		Store:         st,
		Attestations:  tangledclient.NewAttestationQueue(f.dataDir, time.Now),
		DataDir:       f.dataDir,
		WorkspacesDir: f.wsDir,
		Directory:     f.dir,
		HTTPClient:    &http.Client{Timeout: 10 * time.Second},
		AppViewURL:    f.bobbin.srv.URL,
		GitHost:       f.git.httpSrv.URL,
		Validator:     f.val,
		Provider:      provider,
		Configure: func(cfg *config.Config) {
			cfg.Agent = agentCfg
			cfg.Mentions.Enabled = true
			cfg.Mentions.Accounts = []string{e2eBotDID}
			cfg.Mentions.Scope = config.MentionScopeConfigured
			cfg.Mentions.AllowedCallers = config.CallersCollaborators
		},
	})

	// 1. Manual review with an expired access token.
	if err = d.ReviewOnce(ctx, e2eOwnerHdl+"/"+e2eRepoSlug, fixtureTicketRkey); err != nil {
		t.Fatalf("ReviewOnce(codex): %v", err)
	}

	mu.Lock()
	gotRefreshes := refreshCount
	mu.Unlock()
	if gotRefreshes != 1 {
		t.Fatalf("OAuth refresh count = %d, want 1", gotRefreshes)
	}
	var persisted codexauth.Credentials
	//nolint:gosec // reads temporary test auth file created in t.TempDir()
	rawPersisted, err := os.ReadFile(authFile)
	if err != nil {
		t.Fatalf("read refreshed auth file: %v", err)
	}
	if err = json.Unmarshal(rawPersisted, &persisted); err != nil {
		t.Fatalf("decode refreshed auth file: %v\n%s", err, rawPersisted)
	}
	if persisted.AccessToken != freshJWT || persisted.RefreshToken != "rt-e2e-new" || persisted.AccountID != accountID {
		t.Fatalf("persisted credential = access(fresh=%v) refresh=%q account=%q, want refreshed token, rt-e2e-new, %s",
			persisted.AccessToken == freshJWT, persisted.RefreshToken, persisted.AccountID, accountID)
	}

	bodies := f.commentBodies()
	if len(bodies) != 1 {
		t.Fatalf("after review: %d comments, want 1: %q", len(bodies), bodies)
	}
	for _, want := range []string{"Found divide-by-zero bug", "**Verdict:** Needs changes."} {
		if !strings.Contains(bodies[0], want) {
			t.Fatalf("review comment missing %q:\n%s", want, bodies[0])
		}
	}
	sess, err := st.GetPRSession(ctx, f.ticketURI())
	if err != nil {
		t.Fatalf("GetPRSession after review: %v", err)
	}
	if sess.SessionID == "" {
		t.Fatalf("review did not persist a resumable session: %+v", sess)
	}

	// 2. Owner @mention walkthrough resumes the saved conversation.
	const mentionRkey = "3lf4codexmen1"
	mentionURI := fmt.Sprintf("at://%s/%s/%s", e2eRepoDID, lex.CollectionComment, mentionRkey)
	mentionRec := map[string]any{
		"$type": lex.CollectionComment,
		"subject": map[string]any{
			"$type": "com.atproto.repo.strongRef",
			"uri":   f.ticketURI(),
			"cid":   e2eValidCID1,
		},
		"body": map[string]any{
			"$type": "org.tangled.markup.markdown",
			"text":  "@" + e2eBotHdl + " walkthrough",
		},
		"createdAt": "2026-12-05T14:05:00Z",
	}
	// The fake Bobbin reports the owner as editor of CID1 for every record.
	f.knot.seedRecord(mentionRkey, mentionURI, e2eValidCID1, mentionRec)
	d.HandleEvent(ctx, &jetstream.Event{
		DID:  e2eRepoDID,
		Kind: jetstream.KindCommit,
		Commit: &jetstream.Commit{
			Operation:  jetstream.OpCreate,
			Collection: lex.CollectionComment,
			Rkey:       mentionRkey,
			Rev:        syntax.NewTID(now.Add(5*time.Minute).UnixMicro(), 1).String(),
			CID:        e2eValidCID1,
			Record:     mentionRec,
		},
	})
	d.Wait()

	bodies = f.commentBodies()
	if len(bodies) != 2 {
		t.Fatalf("after mention: %d comments, want 2: %q", len(bodies), bodies)
	}
	if !strings.Contains(bodies[1], "<summary>Walkthrough</summary>") || !strings.Contains(bodies[1], "Returning an error when b == 0") {
		t.Fatalf("mention reply missing walkthrough:\n%s", bodies[1])
	}

	mu.Lock()
	defer mu.Unlock()
	if len(codexAuthErrs) != 0 {
		t.Fatalf("codex requests with wrong credentials: %v", codexAuthErrs)
	}
	if len(codexInputs) < 4 {
		t.Fatalf("codex saw %d requests, want >= 4", len(codexInputs))
	}
	resumed := codexInputs[3]
	if len(resumed) <= len(codexInputs[2]) {
		t.Fatalf("resumed turn carried %d input items, want more than the %d of the final review turn", len(resumed), len(codexInputs[2]))
	}
	resumedRaw, err := json.Marshal(resumed)
	if err != nil {
		t.Fatalf("marshal resumed input: %v", err)
	}
	for _, want := range []string{`"call_read"`, `"call_post"`, "Review posted.", "Command: `@thimble walkthrough`"} {
		if !strings.Contains(string(resumedRaw), want) {
			t.Fatalf("resumed codex input missing prior history %q:\n%s", want, resumedRaw)
		}
	}
}

// TestE2ECLIReviewOpenAICompatibleLocal runs the production `thimble review`
// Cobra command against a keyless local OpenAI-compatible server selected via
// agent.base_url.
func TestE2ECLIReviewOpenAICompatibleLocal(t *testing.T) {
	ctx := t.Context()
	f := newE2EFixture(t)

	var (
		mu       sync.Mutex
		paths    []string
		authHdrs []string
		turn     int
		readOut  string
	)
	openaiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Role       string `json:"role"`
				Content    any    `json:"content"`
				ToolCallID string `json:"tool_call_id"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)

		mu.Lock()
		paths = append(paths, r.URL.Path)
		authHdrs = append(authHdrs, r.Header.Get("Authorization"))
		turn++
		cur := turn
		for _, m := range body.Messages {
			if m.Role == "tool" && m.ToolCallID == "call_read" {
				readOut, _ = m.Content.(string)
			}
		}
		mu.Unlock()

		var msg map[string]any
		finish := "tool_calls"
		switch cur {
		case 1:
			msg = map[string]any{"role": "assistant", "tool_calls": []map[string]any{{
				"id":       "call_read",
				"type":     "function",
				"function": map[string]any{"name": "read_file", "arguments": `{"path":"` + fixtureFile + `"}`},
			}}}
		case 2:
			args, _ := json.Marshal(map[string]any{
				"repo":           e2eRepoDID,
				"rkey":           fixtureTicketRkey,
				"review_summary": "Unchecked divide by zero in Ratio.",
				"findings": []map[string]any{{
					"category": "Bug",
					"file":     fixtureFile,
					"line":     4,
					"headline": "Unchecked divide by zero in Ratio.",
					"details":  "Guard against b == 0.",
				}},
				"verdict": "Needs changes",
			})
			msg = map[string]any{"role": "assistant", "tool_calls": []map[string]any{{
				"id":       "call_post",
				"type":     "function",
				"function": map[string]any{"name": "comment_on_pull_request", "arguments": string(args)},
			}}}
		default:
			finish = "stop"
			msg = map[string]any{"role": "assistant", "content": "Review complete."}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"model":   "qwen-e2e",
			"choices": []map[string]any{{"finish_reason": finish, "message": msg}},
		})
	}))
	t.Cleanup(openaiSrv.Close)

	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	cfgTOML := fmt.Sprintf(`
[daemon]
data_dir = %q
workspaces_dir = %q
state_db = %q

[tangled]
appview_url = %q
git_host = %q

[scope]
owners = [%q]

[agent]
provider = "openai"
model = "qwen-e2e"
base_url = %q
max_turns = 4
max_tokens = 1024
`, f.dataDir, f.wsDir, filepath.Join(f.dataDir, "thimble.db"),
		f.bobbin.srv.URL, f.git.httpSrv.URL, e2eOwnerDID, openaiSrv.URL+"/v1")
	if err := os.WriteFile(cfgPath, []byte(cfgTOML), 0o600); err != nil {
		t.Fatal(err)
	}

	// Only the test's config and env may influence the run.
	for _, entry := range os.Environ() {
		if key, _, ok := strings.Cut(entry, "="); ok && strings.HasPrefix(key, "THIMBLE_") {
			t.Setenv(key, "")
		}
	}
	t.Setenv(atpauth.EnvAccountVar, e2eBotDID)
	t.Setenv(atpauth.EnvAppPasswordVar, "e2e-app-password")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("OPENAI_API_KEY_FILE", "")

	cmd := cli.NewRootCmdWithOptions(cli.Options{
		HTTPClient:            &http.Client{Timeout: 10 * time.Second},
		Directory:             f.dir,
		AllowInsecureLoopback: true,
	})
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"--config", cfgPath, "review", e2eOwnerHdl + "/" + e2eRepoSlug, fixtureTicketRkey})
	if err := cmd.ExecuteContext(ctx); err != nil {
		t.Fatalf("thimble review: %v\nstderr=%s", err, stderr.String())
	}

	mu.Lock()
	gotPaths := append([]string(nil), paths...)
	gotAuth := append([]string(nil), authHdrs...)
	gotRead := readOut
	mu.Unlock()
	if len(gotPaths) < 3 {
		t.Fatalf("OpenAI-compatible server saw %d requests, want >= 3: %v", len(gotPaths), gotPaths)
	}
	for i, p := range gotPaths {
		if p != "/v1/chat/completions" {
			t.Fatalf("request %d hit %q, want /v1/chat/completions under agent.base_url", i, p)
		}
		if gotAuth[i] != "" {
			t.Fatalf("request %d sent Authorization %q, want none for a keyless local server", i, gotAuth[i])
		}
	}
	if !strings.Contains(gotRead, fixtureBugMarker) {
		t.Fatalf("read_file result did not come from the PR worktree:\n%s", gotRead)
	}

	bodies := f.commentBodies()
	if len(bodies) != 1 {
		t.Fatalf("CLI review posted %d comments, want 1: %q", len(bodies), bodies)
	}
	for _, want := range []string{
		"> Model: `qwen-e2e`.",
		"> Commit: `" + f.headOID[:7] + "`.",
		"<summary>Review (1 finding)</summary>",
		"Unchecked divide by zero in Ratio",
		"**Verdict:** Needs changes.",
	} {
		if !strings.Contains(bodies[0], want) {
			t.Fatalf("CLI review comment missing %q:\n%s", want, bodies[0])
		}
	}
	assertPathRemoved(t, f.checkoutDir(), "PR worktree")
}
