package codexauth_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/alyraffauf/thimble/internal/codexauth"
	"github.com/zalando/go-keyring"
)

type memKeyring struct {
	mu   sync.Mutex
	data map[string]string
}

func newMemKeyring() *memKeyring {
	return &memKeyring{data: make(map[string]string)}
}

func (m *memKeyring) Get(service, user string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.data[service+":"+user]
	if !ok {
		return "", keyring.ErrNotFound
	}
	return v, nil
}

func (m *memKeyring) Set(service, user, password string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data[service+":"+user] = password
	return nil
}

func (m *memKeyring) Delete(service, user string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := service + ":" + user
	if _, ok := m.data[k]; !ok {
		return keyring.ErrNotFound
	}
	delete(m.data, k)
	return nil
}

func makeFakeJWT(t *testing.T, claims map[string]any) string {
	t.Helper()
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	raw, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	body := base64.RawURLEncoding.EncodeToString(raw)
	return hdr + "." + body + ".sig"
}

func TestStartPKCEAndExchangeCode(t *testing.T) {
	pkce, err := codexauth.StartPKCE(codexauth.Endpoints{})
	if err != nil {
		t.Fatalf("StartPKCE() error = %v", err)
	}
	sum := sha256.Sum256([]byte(pkce.Verifier))
	wantChallenge := base64.RawURLEncoding.EncodeToString(sum[:])
	parsed, err := url.Parse(pkce.AuthorizeURL)
	if err != nil {
		t.Fatalf("parse authorize url: %v", err)
	}
	q := parsed.Query()
	if q.Get("client_id") != codexauth.ClientID ||
		q.Get("code_challenge_method") != "S256" ||
		q.Get("code_challenge") != wantChallenge ||
		q.Get("state") != pkce.State ||
		q.Get("originator") != codexauth.Originator {
		t.Fatalf("unexpected authorize query: %v", q)
	}

	accessJWT := makeFakeJWT(t, map[string]any{
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id":      "acct-123",
			"chatgpt_account_user_id": "user-456",
			"chatgpt_plan_type":       "plus",
		},
		"https://api.openai.com/profile": map[string]any{
			"email": "Alice@Example.COM",
		},
		"exp": float64(time.Now().Add(time.Hour).Unix()),
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if r.Form.Get("grant_type") != "authorization_code" ||
			r.Form.Get("client_id") != codexauth.ClientID ||
			r.Form.Get("code") != "auth-code-1" ||
			r.Form.Get("code_verifier") != pkce.Verifier {
			http.Error(w, "bad form params", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  accessJWT,
			"refresh_token": "rt-initial",
			"expires_in":    3600.0,
		})
	}))
	defer srv.Close()

	creds, err := codexauth.ExchangeCode(
		context.Background(),
		srv.Client(),
		codexauth.Endpoints{TokenURL: srv.URL},
		"auth-code-1",
		pkce.Verifier,
	)
	if err != nil {
		t.Fatalf("ExchangeCode() error = %v", err)
	}
	if creds.AccountID != "acct-123" || creds.UserID != "user-456" || creds.Email != "alice@example.com" || creds.Plan != "plus" || creds.RefreshToken != "rt-initial" {
		t.Fatalf("unexpected credentials: %+v", creds)
	}
}

func TestTokenManagerRefreshPersistsRotatedTokenAndKeepsCodexCLIReadOnly(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

	expiredJWT := makeFakeJWT(t, map[string]any{
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": "acct-ring",
			"chatgpt_plan_type":  "pro",
		},
		"https://api.openai.com/profile": map[string]any{
			"email": "dev@example.com",
		},
		"exp": float64(now.Add(-5 * time.Minute).Unix()),
	})
	freshJWT := makeFakeJWT(t, map[string]any{
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": "acct-ring",
			"chatgpt_plan_type":  "pro",
		},
		"https://api.openai.com/profile": map[string]any{
			"email": "dev@example.com",
		},
		"exp": float64(now.Add(2 * time.Hour).Unix()),
	})
	freshJWT2 := makeFakeJWT(t, map[string]any{
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": "acct-ring",
			"chatgpt_plan_type":  "pro",
		},
		"https://api.openai.com/profile": map[string]any{
			"email": "dev@example.com",
		},
		"exp": float64(now.Add(5 * time.Hour).Unix()),
	})

	var seenRefreshTokens []string
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if r.Form.Get("grant_type") != "refresh_token" {
			http.Error(w, "expected refresh_token", http.StatusBadRequest)
			return
		}
		seenRefreshTokens = append(seenRefreshTokens, r.Form.Get("refresh_token"))
		w.Header().Set("Content-Type", "application/json")
		if len(seenRefreshTokens) == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  freshJWT,
				"refresh_token": "rt-rotated",
				"expires_in":    7200,
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  freshJWT2,
			"refresh_token": "rt-rotated-2",
			"expires_in":    7200,
		})
	}))
	defer tokenSrv.Close()

	// 1. Keyring storage: save expired token, AccessToken auto-refreshes using the
	// injected clock and persists the rotated refresh token.
	ring := newMemKeyring()
	dataDir := t.TempDir()
	currentNow := now
	mgr := codexauth.NewTokenManager(codexauth.ManagerOptions{
		DataDir:      dataDir,
		Keyring:      ring,
		CodexCLIPath: "-",
		Endpoints:    codexauth.Endpoints{TokenURL: tokenSrv.URL},
		HTTPClient:   tokenSrv.Client(),
		Now:          func() time.Time { return currentNow },
	})
	if err := mgr.Save(ctx, codexauth.Credentials{
		AccessToken:  expiredJWT,
		RefreshToken: "rt-old",
		AccountID:    "acct-ring",
		ExpiresAt:    now.Add(-5 * time.Minute),
	}, false); err != nil {
		t.Fatalf("Save() error = %v", err)
	}

	tok, acct, err := mgr.AccessToken(ctx)
	if err != nil {
		t.Fatalf("AccessToken() error = %v", err)
	}
	if tok != freshJWT || acct != "acct-ring" || len(seenRefreshTokens) != 1 || seenRefreshTokens[0] != "rt-old" {
		t.Fatalf("got tok=%q acct=%q refreshTokens=%v", tok, acct, seenRefreshTokens)
	}

	// Late 401 for the already-superseded expiredJWT must reuse freshJWT without rotating again.
	reusedTok, reusedAcct, err := mgr.ForceRefresh(ctx, expiredJWT, "acct-ring")
	if err != nil || reusedTok != freshJWT || reusedAcct != "acct-ring" || len(seenRefreshTokens) != 1 {
		t.Fatalf("ForceRefresh(stale) = (%q, %q, %v) calls=%v", reusedTok, reusedAcct, err, seenRefreshTokens)
	}

	// ForceRefresh for a different account must return ErrAccountChanged without rotating.
	if _, _, err := mgr.ForceRefresh(ctx, freshJWT, "acct-other"); !errors.Is(err, codexauth.ErrAccountChanged) {
		t.Fatalf("ForceRefresh(other account) err = %v, want ErrAccountChanged", err)
	}
	if len(seenRefreshTokens) != 1 {
		t.Fatalf("ForceRefresh(other account) rotated token unexpectedly: %v", seenRefreshTokens)
	}

	// Verify rotated token was persisted to keyring by reading with a fresh TokenManager.
	mgr2 := codexauth.NewTokenManager(codexauth.ManagerOptions{
		DataDir:      dataDir,
		Keyring:      ring,
		CodexCLIPath: "-",
		Endpoints:    codexauth.Endpoints{TokenURL: tokenSrv.URL},
		HTTPClient:   tokenSrv.Client(),
		Now:          func() time.Time { return currentNow },
	})
	tok2, _, err := mgr2.AccessToken(ctx)
	if err != nil || tok2 != freshJWT || len(seenRefreshTokens) != 1 {
		t.Fatalf("fresh manager did not load persisted refreshed token: err=%v calls=%v", err, seenRefreshTokens)
	}

	// Advancing the injected clock past expires_in triggers a second refresh that
	// must send the rotated refresh token persisted on the first refresh.
	currentNow = now.Add(3 * time.Hour)
	tok3, _, err := mgr2.AccessToken(ctx)
	if err != nil || tok3 != freshJWT2 || len(seenRefreshTokens) != 2 || seenRefreshTokens[1] != "rt-rotated" {
		t.Fatalf("second refresh got tok=%q err=%v refreshTokens=%v", tok3, err, seenRefreshTokens)
	}

	// Logout clears keyring and is immediately visible to other managers.
	wasLoggedIn, err := mgr2.Logout(ctx)
	if err != nil || !wasLoggedIn {
		t.Fatalf("Logout() = (%v, %v), want (true, nil)", wasLoggedIn, err)
	}
	if _, _, err := mgr.AccessToken(ctx); !errors.Is(err, codexauth.ErrNotAuthenticated) {
		t.Fatalf("after logout AccessToken() on prior manager err = %v, want ErrNotAuthenticated", err)
	}

	// 2. Codex CLI ~/.codex/auth.json read-only fallback AND THIMBLE_CODEX_AUTH_FILE
	// pointing at a Codex CLI nested-format file must both refuse refresh/overwrite.
	currentNow = now
	cliAuthPath := filepath.Join(t.TempDir(), "auth.json")
	validCLIContent, err := json.Marshal(map[string]any{
		"auth_mode": "chatgpt",
		"tokens": map[string]any{
			"access_token":  freshJWT,
			"refresh_token": "rt-cli",
			"account_id":    "acct-ring",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cliAuthPath, validCLIContent, 0o600); err != nil {
		t.Fatal(err)
	}

	cliMgr := codexauth.NewTokenManager(codexauth.ManagerOptions{
		DataDir:      t.TempDir(),
		DisableRing:  true,
		CodexCLIPath: cliAuthPath,
		Endpoints:    codexauth.Endpoints{TokenURL: tokenSrv.URL},
		HTTPClient:   tokenSrv.Client(),
		Now:          func() time.Time { return currentNow },
	})
	st, err := cliMgr.Status()
	if err != nil || !st.Authenticated || st.Source != codexauth.SourceCodexCLI || st.Expired {
		t.Fatalf("unexpected codex-cli status: %+v err=%v", st, err)
	}
	tokCLI, acctCLI, err := cliMgr.AccessToken(ctx)
	if err != nil || tokCLI != freshJWT || acctCLI != "acct-ring" {
		t.Fatalf("valid codex-cli AccessToken() = (%q, %q, %v)", tokCLI, acctCLI, err)
	}

	// Once expired, cliMgr must not call the token endpoint or mutate auth.json.
	callsBefore := len(seenRefreshTokens)
	currentNow = now.Add(3 * time.Hour)
	if _, _, err := cliMgr.AccessToken(ctx); err == nil {
		t.Fatal("expected error for expired read-only codex-cli credentials, got nil")
	}
	if len(seenRefreshTokens) != callsBefore {
		t.Fatalf("codex-cli fallback called refresh endpoint (%d -> %d)", callsBefore, len(seenRefreshTokens))
	}
	// Even when supplied via THIMBLE_CODEX_AUTH_FILE, nested Codex CLI format must not be overwritten.
	t.Setenv(codexauth.EnvAuthFileVar, cliAuthPath)
	if _, _, err := cliMgr.AccessToken(ctx); err == nil {
		t.Fatal("expected error for expired Codex CLI format in THIMBLE_CODEX_AUTH_FILE")
	}
	if len(seenRefreshTokens) != callsBefore {
		t.Fatalf("env-file Codex CLI format called refresh endpoint (%d -> %d)", callsBefore, len(seenRefreshTokens))
	}
	afterCLIBytes, err := os.ReadFile(cliAuthPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(afterCLIBytes) != string(validCLIContent) {
		t.Fatalf("codex-cli auth.json was mutated")
	}
}

type failingKeyring struct{ err error }

func (f failingKeyring) Get(string, string) (string, error) { return "", f.err }
func (f failingKeyring) Set(string, string, string) error   { return f.err }
func (f failingKeyring) Delete(string, string) error        { return f.err }

func TestTokenManagerSurfacesKeyringErrorInsteadOfFallingThroughToCodexCLI(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	cliAuthPath := filepath.Join(t.TempDir(), "auth.json")
	jwt := makeFakeJWT(t, map[string]any{
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": "acct-cli"},
		"exp":                         float64(now.Add(time.Hour).Unix()),
	})
	raw, _ := json.Marshal(map[string]any{
		"tokens": map[string]any{"access_token": jwt, "account_id": "acct-cli"},
	})
	if err := os.WriteFile(cliAuthPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	ringErr := errors.New("dbus unavailable")
	mgr := codexauth.NewTokenManager(codexauth.ManagerOptions{
		DataDir:      t.TempDir(),
		Keyring:      failingKeyring{err: ringErr},
		CodexCLIPath: cliAuthPath,
		Now:          func() time.Time { return now },
	})
	if _, err := mgr.Status(); !errors.Is(err, ringErr) {
		t.Fatalf("Status() err = %v, want wrapped %v", err, ringErr)
	}
}
