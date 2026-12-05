package codexauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/alyraffauf/thimble/internal/atomicfile"
	"github.com/zalando/go-keyring"
)

const (
	EnvAuthFileVar = "THIMBLE_CODEX_AUTH_FILE"

	keyringService = "io.github.alyraffauf.thimble.codex"
	keyringAccount = "default"

	SourceEnvFile  = "env-file"
	SourceKeyring  = "keyring"
	SourceFile     = "file"
	SourceCodexCLI = "codex-cli"

	refreshSkew = 60 * time.Second
)

// ErrNotAuthenticated is returned when no Codex OAuth credentials are available.
var ErrNotAuthenticated = errors.New("not logged in to Codex OAuth; run `thimble auth codex login` or set THIMBLE_CODEX_AUTH_FILE")

// SecretBackend abstracts OS keyring operations so tests can inject an in-memory store.
type SecretBackend interface {
	Get(service, user string) (string, error)
	Set(service, user, password string) error
	Delete(service, user string) error
}

type goKeyringBackend struct{}

func (goKeyringBackend) Get(service, user string) (string, error) {
	return keyring.Get(service, user)
}

func (goKeyringBackend) Set(service, user, password string) error {
	return keyring.Set(service, user, password)
}

func (goKeyringBackend) Delete(service, user string) error {
	return keyring.Delete(service, user)
}

// Status describes the currently resolved Codex OAuth credential state.
type Status struct {
	Authenticated bool      `json:"authenticated"`
	Source        string    `json:"source,omitempty"`
	AccountID     string    `json:"accountId,omitempty"`
	Email         string    `json:"email,omitempty"`
	Plan          string    `json:"plan,omitempty"`
	ExpiresAt     time.Time `json:"expiresAt,omitempty"`
	Expired       bool      `json:"expired,omitempty"`
}

// ManagerOptions configures a TokenManager.
type ManagerOptions struct {
	DataDir      string
	Keyring      SecretBackend
	DisableRing  bool
	CodexCLIPath string // override ~/.codex/auth.json path (mainly for tests); "-" disables fallback
	Endpoints    Endpoints
	HTTPClient   *http.Client
	Now          func() time.Time
}

// TokenManager loads, refreshes, and persists Codex OAuth credentials.
type TokenManager struct {
	dataDir      string
	keyring      SecretBackend
	disableRing  bool
	codexCLIPath string
	endpoints    Endpoints
	httpClient   *http.Client
	now          func() time.Time

	mu              sync.Mutex
	lastAccessToken string
}

// NewTokenManager builds a Codex OAuth TokenManager.
func NewTokenManager(opts ManagerOptions) *TokenManager {
	ring := opts.Keyring
	if ring == nil && !opts.DisableRing {
		ring = goKeyringBackend{}
	}
	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	return &TokenManager{
		dataDir:      strings.TrimSpace(opts.DataDir),
		keyring:      ring,
		disableRing:  opts.DisableRing,
		codexCLIPath: opts.CodexCLIPath,
		endpoints:    opts.Endpoints.withDefaults(),
		httpClient:   httpClient,
		now:          nowFn,
	}
}

// FilePath returns the path used for thimble's --insecure Codex auth JSON file.
func (m *TokenManager) FilePath() string {
	if m.dataDir == "" {
		return ""
	}
	return filepath.Join(m.dataDir, "auth", "codex.json")
}

func (m *TokenManager) lockPath() string {
	if m.dataDir == "" {
		return ""
	}
	return filepath.Join(m.dataDir, "auth", codexLockFileName)
}

// AccessToken returns a valid access token and ChatGPT account ID, refreshing
// automatically when the stored token is expired or near expiry.
func (m *TokenManager) AccessToken(ctx context.Context) (string, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	creds, source, err := m.loadFromStorageLocked()
	if err != nil {
		return "", "", err
	}
	if !creds.IsExpired(m.now(), refreshSkew) {
		m.lastAccessToken = creds.AccessToken
		return creds.AccessToken, creds.AccountID, nil
	}

	unlock, err := acquireCodexLock(ctx, m.lockPath())
	if err != nil {
		return "", "", err
	}
	defer unlock()

	// Re-read under the cross-process lock in case another process already
	// refreshed or logged out while we waited.
	creds, source, err = m.loadFromStorageLocked()
	if err != nil {
		return "", "", err
	}
	if !creds.IsExpired(m.now(), refreshSkew) {
		m.lastAccessToken = creds.AccessToken
		return creds.AccessToken, creds.AccountID, nil
	}

	refreshed, err := m.refreshAndPersistLocked(ctx, creds, source)
	if err != nil {
		return "", "", err
	}
	m.lastAccessToken = refreshed.AccessToken
	return refreshed.AccessToken, refreshed.AccountID, nil
}

// ForceRefresh refreshes the stored Codex access token (used on HTTP 401 retry)
// after checking whether another process already rotated it on disk or keyring.
func (m *TokenManager) ForceRefresh(ctx context.Context) (string, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	unlock, err := acquireCodexLock(ctx, m.lockPath())
	if err != nil {
		return "", "", err
	}
	defer unlock()

	creds, source, err := m.loadFromStorageLocked()
	if err != nil {
		return "", "", err
	}
	if m.lastAccessToken != "" && creds.AccessToken != m.lastAccessToken && !creds.IsExpired(m.now(), refreshSkew) {
		m.lastAccessToken = creds.AccessToken
		return creds.AccessToken, creds.AccountID, nil
	}

	refreshed, err := m.refreshAndPersistLocked(ctx, creds, source)
	if err != nil {
		return "", "", err
	}
	m.lastAccessToken = refreshed.AccessToken
	return refreshed.AccessToken, refreshed.AccountID, nil
}

// Save stores Codex OAuth credentials in either the OS keyring or thimble's
// plaintext file store when insecure is true.
func (m *TokenManager) Save(creds Credentials, insecure bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	unlock, err := acquireCodexLock(context.Background(), m.lockPath())
	if err != nil {
		return err
	}
	defer unlock()

	creds = enrichCredentials(creds)
	if strings.TrimSpace(creds.AccessToken) == "" || strings.TrimSpace(creds.AccountID) == "" {
		return errors.New("codex credentials require access_token and account_id")
	}

	if insecure {
		path := m.FilePath()
		if path == "" {
			return errors.New("data directory is required for --insecure codex auth storage")
		}
		if err := writeCredentialsFile(path, creds); err != nil {
			return err
		}
		if m.keyring != nil {
			if derr := m.keyring.Delete(keyringService, keyringAccount); derr != nil && !errors.Is(derr, keyring.ErrNotFound) {
				if existing, gerr := m.keyring.Get(keyringService, keyringAccount); gerr == nil && strings.TrimSpace(existing) != "" {
					return fmt.Errorf("saved file credentials, but failed to clear prior OS keyring entry (which takes precedence): %w", derr)
				}
			}
		}
		m.lastAccessToken = creds.AccessToken
		return nil
	}

	if m.keyring == nil {
		return errors.New("OS keyring is disabled; pass --insecure to store Codex OAuth tokens on disk")
	}
	raw, err := json.Marshal(creds)
	if err != nil {
		return fmt.Errorf("marshal codex credentials: %w", err)
	}
	if err := m.keyring.Set(keyringService, keyringAccount, string(raw)); err != nil {
		return fmt.Errorf("save codex credentials to OS keyring (rerun with --insecure for file storage): %w", err)
	}
	if path := m.FilePath(); path != "" {
		if rerr := os.Remove(path); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			return fmt.Errorf("saved keyring credentials, but failed to remove old plaintext file %q: %w", path, rerr)
		}
	}
	m.lastAccessToken = creds.AccessToken
	return nil
}

// Logout removes thimble-managed Codex OAuth credentials from the OS keyring
// and thimble's insecure file store. It never modifies ~/.codex/auth.json or
// THIMBLE_CODEX_AUTH_FILE.
func (m *TokenManager) Logout() (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	unlock, err := acquireCodexLock(context.Background(), m.lockPath())
	if err != nil {
		return false, err
	}
	defer unlock()

	var (
		keyringRemoved bool
		fileRemoved    bool
		keyringErr     error
		keyringHasData bool
		fileErr        error
	)

	if m.keyring != nil {
		err := m.keyring.Delete(keyringService, keyringAccount)
		switch {
		case err == nil:
			keyringRemoved = true
		case errors.Is(err, keyring.ErrNotFound):
		default:
			if existing, gerr := m.keyring.Get(keyringService, keyringAccount); gerr == nil && strings.TrimSpace(existing) != "" {
				keyringHasData = true
				keyringErr = fmt.Errorf("delete codex credentials from keyring: %w", err)
			} else if gerr != nil && !errors.Is(gerr, keyring.ErrNotFound) {
				keyringErr = fmt.Errorf("delete codex credentials from keyring: %w", err)
			}
		}
	}
	if path := m.FilePath(); path != "" {
		if err := os.Remove(path); err == nil {
			fileRemoved = true
		} else if !errors.Is(err, os.ErrNotExist) {
			fileErr = fmt.Errorf("remove %q: %w", path, err)
		}
	}

	m.lastAccessToken = ""
	removed := keyringRemoved || fileRemoved

	// If the keyring daemon is simply unavailable on a headless server while
	// removing the plaintext file store succeeded, do not treat the unavailable
	// keyring as a logout failure. If a keyring entry still exists or nothing
	// was removed, surface the error.
	if keyringErr != nil && !keyringHasData && fileRemoved && fileErr == nil {
		keyringErr = nil
	}
	return removed, errors.Join(keyringErr, fileErr)
}

// Status inspects the active Codex OAuth credential source without mutating
// external files or triggering network requests.
func (m *TokenManager) Status() (Status, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	creds, source, err := m.loadFromStorageLocked()
	if err != nil {
		if errors.Is(err, ErrNotAuthenticated) {
			return Status{Authenticated: false}, nil
		}
		return Status{}, err
	}
	return Status{
		Authenticated: true,
		Source:        source,
		AccountID:     creds.AccountID,
		Email:         creds.Email,
		Plan:          creds.Plan,
		ExpiresAt:     creds.ExpiresAt,
		Expired:       creds.IsExpired(m.now(), 0),
	}, nil
}

func (m *TokenManager) refreshAndPersistLocked(ctx context.Context, creds Credentials, source string) (Credentials, error) {
	switch source {
	case SourceCodexCLI:
		// Never exchange Codex CLI's rotating refresh token without updating
		// ~/.codex/auth.json, which would invalidate Codex CLI's own session.
		return Credentials{}, fmt.Errorf(
			"codex credentials from %q are expired or rejected; refresh via `codex` or run `thimble auth codex login` so thimble manages its own tokens",
			m.resolveCodexCLIPath(),
		)
	case SourceEnvFile:
		envPath := strings.TrimSpace(os.Getenv(EnvAuthFileVar))
		if !isFileWritable(envPath) {
			return Credentials{}, fmt.Errorf(
				"codex credentials from %s (%q) are expired or rejected and the file is read-only; refresh it externally or mount it writable",
				EnvAuthFileVar, envPath,
			)
		}
	}

	refreshed, err := refreshAt(ctx, m.httpClient, m.endpoints, creds.RefreshToken, creds.AccountID, m.now())
	if err != nil {
		return Credentials{}, err
	}
	if refreshed.Email == "" {
		refreshed.Email = creds.Email
	}
	if refreshed.Plan == "" {
		refreshed.Plan = creds.Plan
	}
	if refreshed.UserID == "" {
		refreshed.UserID = creds.UserID
	}

	switch source {
	case SourceKeyring:
		if m.keyring == nil {
			return Credentials{}, errors.New("persist refreshed codex credentials: OS keyring unavailable")
		}
		raw, err := json.Marshal(refreshed)
		if err != nil {
			return Credentials{}, fmt.Errorf("marshal refreshed codex credentials: %w", err)
		}
		if err := m.keyring.Set(keyringService, keyringAccount, string(raw)); err != nil {
			return Credentials{}, fmt.Errorf("persist refreshed codex credentials to OS keyring: %w", err)
		}
	case SourceFile:
		path := m.FilePath()
		if path == "" {
			return Credentials{}, errors.New("persist refreshed codex credentials: data directory is empty")
		}
		if err := writeCredentialsFile(path, refreshed); err != nil {
			return Credentials{}, fmt.Errorf("persist refreshed codex credentials: %w", err)
		}
	case SourceEnvFile:
		envPath := strings.TrimSpace(os.Getenv(EnvAuthFileVar))
		if err := writeCredentialsFile(envPath, refreshed); err != nil {
			return Credentials{}, fmt.Errorf("persist refreshed codex credentials to %s: %w", EnvAuthFileVar, err)
		}
	}

	return refreshed, nil
}

func isFileWritable(path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return false
	}
	_ = f.Close()
	return true
}

func (m *TokenManager) loadFromStorageLocked() (Credentials, string, error) {
	// 1. Explicit env auth file override (Docker / headless mounts).
	if envPath := strings.TrimSpace(os.Getenv(EnvAuthFileVar)); envPath != "" {
		creds, err := readAuthFile(envPath)
		if err != nil {
			return Credentials{}, "", fmt.Errorf("load %s (%q): %w", EnvAuthFileVar, envPath, err)
		}
		return creds, SourceEnvFile, nil
	}

	// 2. OS keyring entry saved by `thimble auth codex login`.
	if m.keyring != nil {
		if raw, err := m.keyring.Get(keyringService, keyringAccount); err == nil && strings.TrimSpace(raw) != "" {
			creds, perr := parseAuthJSON([]byte(raw))
			if perr != nil {
				return Credentials{}, "", fmt.Errorf("decode keyring codex credentials: %w", perr)
			}
			return creds, SourceKeyring, nil
		}
	}

	// 3. Thimble's --insecure file store (<dataDir>/auth/codex.json).
	if path := m.FilePath(); path != "" {
		if creds, err := readAuthFile(path); err == nil {
			return creds, SourceFile, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return Credentials{}, "", fmt.Errorf("load %q: %w", path, err)
		}
	}

	// 4. Read-only fallback to Codex CLI's ~/.codex/auth.json ($CODEX_HOME/auth.json).
	if cliPath := m.resolveCodexCLIPath(); cliPath != "" {
		if creds, err := readAuthFile(cliPath); err == nil {
			return creds, SourceCodexCLI, nil
		}
	}

	return Credentials{}, "", ErrNotAuthenticated
}

func (m *TokenManager) resolveCodexCLIPath() string {
	if m.codexCLIPath == "-" {
		return ""
	}
	if strings.TrimSpace(m.codexCLIPath) != "" {
		return strings.TrimSpace(m.codexCLIPath)
	}
	if codexHome := strings.TrimSpace(os.Getenv("CODEX_HOME")); codexHome != "" {
		return filepath.Join(codexHome, "auth.json")
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".codex", "auth.json")
}

func readAuthFile(path string) (Credentials, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Credentials{}, err
	}
	return parseAuthJSON(data)
}

// parseAuthJSON parses either thimble's flat Credentials JSON or Codex CLI's
// nested {"tokens": {"access_token", "refresh_token", "id_token", "account_id"}}
// auth.json format.
func parseAuthJSON(data []byte) (Credentials, error) {
	var flat Credentials
	if err := json.Unmarshal(data, &flat); err != nil {
		return Credentials{}, err
	}
	if strings.TrimSpace(flat.AccessToken) != "" || strings.TrimSpace(flat.RefreshToken) != "" {
		creds := enrichCredentials(flat)
		if creds.AccountID == "" {
			return Credentials{}, errors.New("codex auth file missing account_id")
		}
		return creds, nil
	}

	var codexCLI struct {
		Tokens *struct {
			IDToken      string `json:"id_token"`
			AccessToken  string `json:"access_token"`
			RefreshToken string `json:"refresh_token"`
			AccountID    string `json:"account_id"`
		} `json:"tokens"`
	}
	if err := json.Unmarshal(data, &codexCLI); err != nil {
		return Credentials{}, err
	}
	if codexCLI.Tokens == nil || (strings.TrimSpace(codexCLI.Tokens.AccessToken) == "" && strings.TrimSpace(codexCLI.Tokens.RefreshToken) == "") {
		return Credentials{}, errors.New("codex auth file has no OAuth tokens")
	}
	creds := enrichCredentials(Credentials{
		AccessToken:  codexCLI.Tokens.AccessToken,
		RefreshToken: codexCLI.Tokens.RefreshToken,
		IDToken:      codexCLI.Tokens.IDToken,
		AccountID:    codexCLI.Tokens.AccountID,
	})
	if creds.AccountID == "" {
		return Credentials{}, errors.New("codex auth file missing account_id")
	}
	return creds, nil
}

func enrichCredentials(c Credentials) Credentials {
	claims := ExtractClaims(c.AccessToken, c.IDToken)
	if c.AccountID == "" {
		c.AccountID = claims.AccountID
	}
	if c.UserID == "" {
		c.UserID = claims.UserID
	}
	if c.Email == "" {
		c.Email = claims.Email
	}
	if c.Plan == "" {
		c.Plan = claims.Plan
	}
	if c.ExpiresAt.IsZero() && !claims.ExpiresAt.IsZero() {
		c.ExpiresAt = claims.ExpiresAt
	}
	return c
}

func writeCredentialsFile(path string, creds Credentials) error {
	raw, err := json.MarshalIndent(creds, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal codex credentials: %w", err)
	}
	raw = append(raw, '\n')
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create codex auth dir: %w", err)
	}
	if err := atomicfile.Write(path, raw, 0o600); err != nil {
		return fmt.Errorf("write codex credentials %q: %w", path, err)
	}
	return nil
}
