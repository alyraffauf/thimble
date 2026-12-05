package codexauth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	ClientID            = "app_EMoamEEZ73f0CkXaXp7hrann"
	DefaultAuthorizeURL = "https://auth.openai.com/oauth/authorize"
	DefaultTokenURL     = "https://auth.openai.com/oauth/token"
	DefaultRedirectURI  = "http://127.0.0.1:1455/auth/callback"
	CallbackAddr        = "127.0.0.1:1455"
	CallbackPath        = "/auth/callback"
	DefaultScope        = "openid profile email offline_access api.connectors.read api.connectors.invoke"
	Originator          = "thimble"

	maxTokenResponseBytes = 1024 * 1024
)

// Endpoints allows overriding OpenAI OAuth endpoints in tests.
type Endpoints struct {
	AuthorizeURL string
	TokenURL     string
	RedirectURI  string
}

func (e Endpoints) withDefaults() Endpoints {
	if strings.TrimSpace(e.AuthorizeURL) == "" {
		e.AuthorizeURL = DefaultAuthorizeURL
	}
	if strings.TrimSpace(e.TokenURL) == "" {
		e.TokenURL = DefaultTokenURL
	}
	if strings.TrimSpace(e.RedirectURI) == "" {
		e.RedirectURI = DefaultRedirectURI
	}
	return e
}

// Credentials holds a ChatGPT Codex OAuth session.
type Credentials struct {
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token,omitempty"`
	IDToken      string    `json:"id_token,omitempty"`
	AccountID    string    `json:"account_id"`
	UserID       string    `json:"user_id,omitempty"`
	Email        string    `json:"email,omitempty"`
	Plan         string    `json:"plan,omitempty"`
	ExpiresAt    time.Time `json:"expires_at,omitempty"`
}

// IsExpired reports whether the access token is expired or within skew of expiry.
func (c Credentials) IsExpired(now time.Time, skew time.Duration) bool {
	if strings.TrimSpace(c.AccessToken) == "" {
		return true
	}
	if c.ExpiresAt.IsZero() {
		return false
	}
	return !now.Add(skew).Before(c.ExpiresAt)
}

// PKCEChallenge holds the state, verifier, and authorize URL for one login attempt.
type PKCEChallenge struct {
	Verifier     string
	Challenge    string
	State        string
	RedirectURI  string
	AuthorizeURL string
}

// StartPKCE creates a PKCE S256 verifier, random state, and OpenAI authorize URL.
func StartPKCE(ep Endpoints) (PKCEChallenge, error) {
	ep = ep.withDefaults()

	var verifierBuf [32]byte
	if _, err := rand.Read(verifierBuf[:]); err != nil {
		return PKCEChallenge{}, fmt.Errorf("generate pkce verifier: %w", err)
	}
	verifier := base64.RawURLEncoding.EncodeToString(verifierBuf[:])
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	var stateBuf [16]byte
	if _, err := rand.Read(stateBuf[:]); err != nil {
		return PKCEChallenge{}, fmt.Errorf("generate oauth state: %w", err)
	}
	state := hex.EncodeToString(stateBuf[:])

	u, err := url.Parse(ep.AuthorizeURL)
	if err != nil {
		return PKCEChallenge{}, fmt.Errorf("parse authorize url: %w", err)
	}
	q := u.Query()
	q.Set("response_type", "code")
	q.Set("client_id", ClientID)
	q.Set("redirect_uri", ep.RedirectURI)
	q.Set("scope", DefaultScope)
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")
	q.Set("state", state)
	q.Set("id_token_add_organizations", "true")
	q.Set("codex_cli_simplified_flow", "true")
	q.Set("originator", Originator)
	u.RawQuery = q.Encode()

	return PKCEChallenge{
		Verifier:     verifier,
		Challenge:    challenge,
		State:        state,
		RedirectURI:  ep.RedirectURI,
		AuthorizeURL: u.String(),
	}, nil
}

// ExchangeCode exchanges an authorization code and PKCE verifier for Codex OAuth tokens.
func ExchangeCode(
	ctx context.Context,
	client *http.Client,
	ep Endpoints,
	code, verifier string,
) (Credentials, error) {
	ep = ep.withDefaults()
	code = strings.TrimSpace(code)
	verifier = strings.TrimSpace(verifier)
	if code == "" {
		return Credentials{}, errors.New("authorization code is required")
	}
	if verifier == "" {
		return Credentials{}, errors.New("pkce verifier is required")
	}

	form := url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {ClientID},
		"code":          {code},
		"code_verifier": {verifier},
		"redirect_uri":  {ep.RedirectURI},
	}
	return postTokenFormAt(ctx, client, ep.TokenURL, form, "", "", time.Now().UTC())
}

// Refresh exchanges a Codex refresh token for a fresh access token.
func Refresh(
	ctx context.Context,
	client *http.Client,
	ep Endpoints,
	refreshToken, fallbackAccountID string,
) (Credentials, error) {
	return refreshAt(ctx, client, ep, refreshToken, fallbackAccountID, time.Now().UTC())
}

func refreshAt(
	ctx context.Context,
	client *http.Client,
	ep Endpoints,
	refreshToken, fallbackAccountID string,
	now time.Time,
) (Credentials, error) {
	ep = ep.withDefaults()
	refreshToken = strings.TrimSpace(refreshToken)
	if refreshToken == "" {
		return Credentials{}, errors.New("refresh token is empty; run `thimble auth codex login`")
	}

	form := url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {ClientID},
		"refresh_token": {refreshToken},
	}
	return postTokenFormAt(ctx, client, ep.TokenURL, form, refreshToken, fallbackAccountID, now)
}

func postTokenFormAt(
	ctx context.Context,
	client *http.Client,
	tokenURL string,
	form url.Values,
	fallbackRefresh, fallbackAccountID string,
	now time.Time,
) (Credentials, error) {
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return Credentials{}, fmt.Errorf("build token request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return Credentials{}, fmt.Errorf("token request failed: %w", err)
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxTokenResponseBytes))
	_ = resp.Body.Close()
	if readErr != nil {
		return Credentials{}, fmt.Errorf("read token response: %w", readErr)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return Credentials{}, fmt.Errorf("codex oauth token error (%d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var parsed struct {
		AccessToken  string  `json:"access_token"`
		RefreshToken string  `json:"refresh_token"`
		IDToken      string  `json:"id_token"`
		ExpiresIn    float64 `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return Credentials{}, fmt.Errorf("decode token response: %w", err)
	}
	if strings.TrimSpace(parsed.AccessToken) == "" {
		return Credentials{}, errors.New("codex oauth response missing access_token")
	}

	refresh := strings.TrimSpace(parsed.RefreshToken)
	if refresh == "" {
		refresh = strings.TrimSpace(fallbackRefresh)
	}

	claims := ExtractClaims(parsed.AccessToken, parsed.IDToken)
	accountID := claims.AccountID
	if accountID == "" {
		accountID = strings.TrimSpace(fallbackAccountID)
	}
	if accountID == "" {
		return Credentials{}, errors.New("codex oauth token missing chatgpt_account_id claim")
	}

	var expiresAt time.Time
	if parsed.ExpiresIn > 0 {
		expiresAt = now.UTC().Add(time.Duration(parsed.ExpiresIn * float64(time.Second)))
	} else if !claims.ExpiresAt.IsZero() {
		expiresAt = claims.ExpiresAt
	}

	return Credentials{
		AccessToken:  parsed.AccessToken,
		RefreshToken: refresh,
		IDToken:      parsed.IDToken,
		AccountID:    accountID,
		UserID:       claims.UserID,
		Email:        claims.Email,
		Plan:         claims.Plan,
		ExpiresAt:    expiresAt,
	}, nil
}

// JWTClaims holds the ChatGPT account metadata decoded from a Codex OAuth JWT.
type JWTClaims struct {
	AccountID string
	UserID    string
	Email     string
	Plan      string
	ExpiresAt time.Time
}

// ExtractClaims decodes unsigned JWT payload claims from accessToken, falling
// back to idToken for any missing fields.
func ExtractClaims(accessToken, idToken string) JWTClaims {
	primary := parseJWTPayload(accessToken)
	fallback := parseJWTPayload(idToken)
	out := primary
	if out.AccountID == "" {
		out.AccountID = fallback.AccountID
	}
	if out.UserID == "" {
		out.UserID = fallback.UserID
	}
	if out.Email == "" {
		out.Email = fallback.Email
	}
	if out.Plan == "" {
		out.Plan = fallback.Plan
	}
	if out.ExpiresAt.IsZero() {
		out.ExpiresAt = fallback.ExpiresAt
	}
	return out
}

func parseJWTPayload(token string) JWTClaims {
	parts := strings.Split(strings.TrimSpace(token), ".")
	if len(parts) < 2 {
		return JWTClaims{}
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		// Fall back to padded base64url just in case.
		raw, err = base64.URLEncoding.DecodeString(parts[1])
		if err != nil {
			return JWTClaims{}
		}
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return JWTClaims{}
	}

	var out JWTClaims
	if authMap, ok := payload["https://api.openai.com/auth"].(map[string]any); ok {
		out.AccountID = stringField(authMap, "chatgpt_account_id")
		out.UserID = stringField(authMap, "chatgpt_account_user_id")
		out.Plan = stringField(authMap, "chatgpt_plan_type")
	}
	if out.UserID == "" {
		out.UserID = stringField(payload, "sub")
	}
	if profileMap, ok := payload["https://api.openai.com/profile"].(map[string]any); ok {
		out.Email = strings.ToLower(stringField(profileMap, "email"))
	}
	if out.Email == "" {
		out.Email = strings.ToLower(stringField(payload, "email"))
	}
	if exp, ok := payload["exp"].(float64); ok && exp > 0 {
		out.ExpiresAt = time.Unix(int64(exp), 0).UTC()
	}
	return out
}

func stringField(m map[string]any, key string) string {
	v, ok := m[key].(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(v)
}
