package codexauth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/alyraffauf/thimble/internal/atomicfile"
	"github.com/alyraffauf/thimble/internal/filelock"
	"github.com/alyraffauf/thimble/internal/secretstore"
)

const (
	EnvAuthFileVar = "THIMBLE_CODEX_AUTH_FILE"

	keyringService = "io.github.alyraffauf.thimble.codex"
	keyringAccount = "default"

	SourceEnvFile  = "env-file"
	SourceKeyring  = "keyring"
	SourceFile     = "file"
	SourceCodexCLI = "codex-cli"

	refreshSkew      = 60 * time.Second
	maxAuthFileBytes = 256 * 1024
)

var (
	// ErrNotAuthenticated is returned when no Codex OAuth credentials are available.
	ErrNotAuthenticated = errors.New("not logged in to Codex OAuth; run `thimble auth codex login` or set THIMBLE_CODEX_AUTH_FILE")

	// ErrAccountChanged is returned by ForceRefresh when stored credentials belong
	// to a different ChatGPT account than the rejected request.
	ErrAccountChanged = errors.New("codex credentials changed to a different account")

	// errCredentialsTooLarge is returned before writing credentials whose
	// serialized form exceeds what the matching reader accepts.
	errCredentialsTooLarge = errors.New("codex credentials exceed storage size limit")

	// errCredentialSourceChanged is returned when the active credential source
	// keeps moving outside the locks held for a refresh.
	errCredentialSourceChanged = errors.New("codex credential source changed concurrently")
)

// SecretBackend aliases the shared secret store interface so callers and tests
// can inject an in-memory backend.
type SecretBackend = secretstore.Backend

type credentialFormat int

const (
	formatThimbleFlat credentialFormat = iota
	formatCodexCLI
)

type loadedResource struct {
	creds   Credentials
	source  string
	path    string
	format  credentialFormat
	lockKey string
}

// Status describes the currently resolved Codex OAuth credential state.
type Status struct {
	Authenticated bool      `json:"authenticated"`
	Source        string    `json:"source,omitempty"`
	AccountID     string    `json:"accountId,omitempty"`
	Email         string    `json:"email,omitempty"`
	Plan          string    `json:"plan,omitempty"`
	ExpiresAt     time.Time `json:"expiresAt,omitzero"`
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

type pendingCredentials struct {
	priorRefreshToken string
	creds             Credentials
}

// TokenManager loads, refreshes, and persists Codex OAuth credentials.
type TokenManager struct {
	dataDir      string
	keyring      SecretBackend
	isOSKeyring  bool
	codexCLIPath string
	endpoints    Endpoints
	httpClient   *http.Client
	now          func() time.Time

	pendingMu      sync.Mutex
	pendingPersist map[string]pendingCredentials
}

// NewTokenManager builds a Codex OAuth TokenManager.
func NewTokenManager(opts ManagerOptions) *TokenManager {
	ring := opts.Keyring
	isOS := false
	if ring == nil && !opts.DisableRing {
		ring = secretstore.OSBackend{}
		isOS = true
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
		dataDir:        strings.TrimSpace(opts.DataDir),
		keyring:        ring,
		isOSKeyring:    isOS,
		codexCLIPath:   opts.CodexCLIPath,
		endpoints:      opts.Endpoints.withDefaults(),
		httpClient:     httpClient,
		now:            nowFn,
		pendingPersist: make(map[string]pendingCredentials),
	}
}

// FilePath returns the path used for thimble's --insecure Codex auth JSON file.
func (m *TokenManager) FilePath() string {
	if m.dataDir == "" {
		return ""
	}
	return filepath.Join(m.dataDir, "auth", "codex.json")
}

func (m *TokenManager) keyringLockKey() string {
	if m.isOSKeyring {
		return "os-keyring:" + keyringService + ":" + keyringAccount
	}
	return fmt.Sprintf("custom-keyring:%T:%p:%s:%s", m.keyring, m.keyring, keyringService, keyringAccount)
}

func fileLockKey(path string) string {
	return "file:" + canonicalPath(path)
}

func canonicalPath(path string) string {
	cleaned := filepath.Clean(strings.TrimSpace(path))
	if cleaned == "" {
		return ""
	}
	if abs, err := filepath.Abs(cleaned); err == nil {
		cleaned = abs
	}
	if resolved, err := filepath.EvalSymlinks(cleaned); err == nil {
		return resolved
	}
	// If the leaf file does not exist yet, resolve symlinks on its parent directory.
	dir := filepath.Dir(cleaned)
	if resolvedDir, err := filepath.EvalSymlinks(dir); err == nil {
		return filepath.Join(resolvedDir, filepath.Base(cleaned))
	}
	return cleaned
}

func lockPathForKey(key string) (string, error) {
	baseDir, err := sharedLockDir()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(key))
	return filepath.Join(baseDir, "codex-"+hex.EncodeToString(sum[:12])+".lock"), nil
}

func sharedLockDir() (string, error) {
	var base string
	if cacheDir, err := os.UserCacheDir(); err == nil && strings.TrimSpace(cacheDir) != "" {
		base = filepath.Join(cacheDir, "thimble", "locks")
	} else {
		base = filepath.Join(os.TempDir(), fmt.Sprintf("thimble-locks-%d", os.Getuid()))
	}
	if err := os.MkdirAll(base, 0o700); err != nil {
		return "", fmt.Errorf("create codex lock dir: %w", err)
	}
	return base, nil
}

func acquireResourceLocks(ctx context.Context, keys ...string) (func(), error) {
	unique := make([]string, 0, len(keys))
	seen := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		if k == "" {
			continue
		}
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		unique = append(unique, k)
	}
	slices.Sort(unique)

	unlocks := make([]func(), 0, len(unique))
	releaseAll := func() {
		for _, unlock := range slices.Backward(unlocks) {
			unlock()
		}
	}
	for _, k := range unique {
		lp, err := lockPathForKey(k)
		if err != nil {
			releaseAll()
			return nil, err
		}
		u, err := filelock.Acquire(ctx, lp, 0o600)
		if err != nil {
			releaseAll()
			return nil, err
		}
		unlocks = append(unlocks, u)
	}
	return releaseAll, nil
}

// AccessToken returns a valid access token and ChatGPT account ID, refreshing
// automatically when the stored token is expired or near expiry.
func (m *TokenManager) AccessToken(ctx context.Context) (string, string, error) {
	loaded, err := m.loadFromStorage()
	if err != nil {
		return "", "", err
	}
	if !loaded.creds.IsExpired(m.now(), refreshSkew) && !m.hasPending(loaded.lockKey) {
		return loaded.creds.AccessToken, loaded.creds.AccountID, nil
	}

	var refreshed Credentials
	err = m.withLoadedResourceLock(ctx, func(res loadedResource) error {
		if flushed, ok, ferr := m.flushPendingLocked(res); ferr != nil {
			return ferr
		} else if ok {
			if !flushed.IsExpired(m.now(), refreshSkew) {
				refreshed = flushed
				return nil
			}
			// The flushed credentials carry the only unspent refresh token;
			// the one in res was consumed by the rotation that produced them.
			res.creds = flushed
		}
		if !res.creds.IsExpired(m.now(), refreshSkew) {
			refreshed = res.creds
			return nil
		}
		next, rerr := m.refreshAndPersistLocked(ctx, res)
		if rerr != nil {
			return rerr
		}
		refreshed = next
		return nil
	})
	if err != nil {
		return "", "", err
	}
	return refreshed.AccessToken, refreshed.AccountID, nil
}

// ForceRefresh refreshes the stored Codex access token (used on HTTP 401 retry)
// after checking whether another request or process already rotated it for the
// same account. If storage now points to a different account than
// rejectedAccountID, ForceRefresh returns ErrAccountChanged.
//
// The account a refresh token belongs to is only known from the token
// endpoint's response, after the old refresh token has been consumed. When
// that response names a different account, ForceRefresh still persists the
// refreshed credentials before returning ErrAccountChanged: discarding them
// would leave storage holding only the spent refresh token and force a new
// login. Callers must not reuse the returned token for the rejected account.
func (m *TokenManager) ForceRefresh(ctx context.Context, rejectedAccessToken, rejectedAccountID string) (string, string, error) {
	if _, err := m.loadFromStorage(); err != nil {
		return "", "", err
	}

	var result Credentials
	err := m.withLoadedResourceLock(ctx, func(res loadedResource) error {
		if flushed, ok, ferr := m.flushPendingLocked(res); ferr != nil {
			return ferr
		} else if ok {
			res.creds = flushed
		}
		if rejectedAccountID != "" && res.creds.AccountID != rejectedAccountID {
			return fmt.Errorf("%w: request used %q, active storage has %q", ErrAccountChanged, rejectedAccountID, res.creds.AccountID)
		}
		if rejectedAccessToken != "" &&
			res.creds.AccessToken != rejectedAccessToken &&
			!res.creds.IsExpired(m.now(), refreshSkew) {
			result = res.creds
			return nil
		}
		next, rerr := m.refreshAndPersistLocked(ctx, res)
		if rerr != nil {
			return rerr
		}
		if rejectedAccountID != "" && next.AccountID != rejectedAccountID {
			return fmt.Errorf("%w: request used %q, refreshed token belongs to %q", ErrAccountChanged, rejectedAccountID, next.AccountID)
		}
		result = next
		return nil
	})
	if err != nil {
		return "", "", err
	}
	return result.AccessToken, result.AccountID, nil
}

// writableLockKeys returns the lock keys of every credential source this
// manager could write: the env-file override when set, otherwise the keyring
// and the insecure file (the same set Save and Logout lock). The read-only
// Codex CLI fallback needs no lock.
func (m *TokenManager) writableLockKeys() []string {
	if envPath := strings.TrimSpace(os.Getenv(EnvAuthFileVar)); envPath != "" {
		return []string{fileLockKey(envPath)}
	}
	keys := make([]string, 0, 2)
	if m.keyring != nil {
		keys = append(keys, m.keyringLockKey())
	}
	if path := m.FilePath(); path != "" {
		keys = append(keys, fileLockKey(path))
	}
	return keys
}

// withLoadedResourceLock locks every writable credential source (in sorted
// order, so it cannot deadlock with Save or Logout), reloads the active
// resource under those locks, and runs fn. Holding all candidates means the
// active source cannot switch (keyring <-> file, CLI -> file) while fn
// refreshes it. If the reloaded resource is outside the held set (for
// example the env override or a symlink changed in between), it retries and
// finally returns errCredentialSourceChanged.
func (m *TokenManager) withLoadedResourceLock(ctx context.Context, fn func(loadedResource) error) error {
	for range 3 {
		keys := m.writableLockKeys()
		unlock, err := acquireResourceLocks(ctx, keys...)
		if err != nil {
			return err
		}
		loaded, lerr := m.loadFromStorage()
		if lerr != nil {
			unlock()
			return lerr
		}
		if loaded.lockKey != "" && !slices.Contains(keys, loaded.lockKey) {
			unlock()
			continue
		}
		err = fn(loaded)
		unlock()
		return err
	}
	return errCredentialSourceChanged
}

// Save stores Codex OAuth credentials in either the OS keyring or thimble's
// plaintext file store when insecure is true.
func (m *TokenManager) Save(ctx context.Context, creds Credentials, insecure bool) error {
	keys := make([]string, 0, 2)
	if m.keyring != nil {
		keys = append(keys, m.keyringLockKey())
	}
	if path := m.FilePath(); path != "" {
		keys = append(keys, fileLockKey(path))
	}
	unlock, err := acquireResourceLocks(ctx, keys...)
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
		if err = writeCredentialsFile(path, creds); err != nil {
			return err
		}
		m.clearPending(fileLockKey(path))
		if m.keyring != nil {
			if derr := m.keyring.Delete(keyringService, keyringAccount); derr != nil && !errors.Is(derr, secretstore.ErrNotFound) {
				if existing, gerr := m.keyring.Get(keyringService, keyringAccount); gerr == nil && strings.TrimSpace(existing) != "" {
					return fmt.Errorf("saved file credentials, but failed to clear prior OS keyring entry (which takes precedence): %w", derr)
				}
			}
			m.clearPending(m.keyringLockKey())
		}
		return nil
	}

	if m.keyring == nil {
		return errors.New("OS keyring is disabled; pass --insecure to store Codex OAuth tokens on disk")
	}
	raw, err := marshalKeyringCredentials(creds)
	if err != nil {
		return err
	}
	if err := m.keyring.Set(keyringService, keyringAccount, string(raw)); err != nil {
		return fmt.Errorf("save codex credentials to OS keyring (rerun with --insecure for file storage): %w", err)
	}
	m.clearPending(m.keyringLockKey())
	if path := m.FilePath(); path != "" {
		if rerr := os.Remove(path); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			return fmt.Errorf("saved keyring credentials, but failed to remove old plaintext file %q: %w", path, rerr)
		}
		m.clearPending(fileLockKey(path))
	}
	return nil
}

// Logout removes thimble-managed Codex OAuth credentials from the OS keyring
// and thimble's insecure file store. It never modifies ~/.codex/auth.json or
// THIMBLE_CODEX_AUTH_FILE.
func (m *TokenManager) Logout(ctx context.Context) (bool, error) {
	keys := make([]string, 0, 2)
	if m.keyring != nil {
		keys = append(keys, m.keyringLockKey())
	}
	if path := m.FilePath(); path != "" {
		keys = append(keys, fileLockKey(path))
	}
	unlock, err := acquireResourceLocks(ctx, keys...)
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
		case errors.Is(err, secretstore.ErrNotFound):
		default:
			if existing, gerr := m.keyring.Get(keyringService, keyringAccount); gerr == nil && strings.TrimSpace(existing) != "" {
				keyringHasData = true
				keyringErr = fmt.Errorf("delete codex credentials from keyring: %w", err)
			} else if gerr != nil && !errors.Is(gerr, secretstore.ErrNotFound) {
				keyringErr = fmt.Errorf("delete codex credentials from keyring: %w", err)
			}
		}
		m.clearPending(m.keyringLockKey())
	}
	if path := m.FilePath(); path != "" {
		if err := os.Remove(path); err == nil {
			fileRemoved = true
		} else if !errors.Is(err, os.ErrNotExist) {
			fileErr = fmt.Errorf("remove %q: %w", path, err)
		}
		m.clearPending(fileLockKey(path))
	}

	removed := keyringRemoved || fileRemoved
	if keyringErr != nil && !keyringHasData && fileRemoved && fileErr == nil {
		keyringErr = nil
	}
	return removed, errors.Join(keyringErr, fileErr)
}

// Status inspects the active Codex OAuth credential source without mutating
// external files or triggering network requests.
func (m *TokenManager) Status() (Status, error) {
	loaded, err := m.loadFromStorage()
	if err != nil {
		if errors.Is(err, ErrNotAuthenticated) {
			return Status{Authenticated: false}, nil
		}
		return Status{}, err
	}
	return Status{
		Authenticated: true,
		Source:        loaded.source,
		AccountID:     loaded.creds.AccountID,
		Email:         loaded.creds.Email,
		Plan:          loaded.creds.Plan,
		ExpiresAt:     loaded.creds.ExpiresAt,
		Expired:       loaded.creds.IsExpired(m.now(), 0),
	}, nil
}

func (m *TokenManager) hasPending(lockKey string) bool {
	if lockKey == "" {
		return false
	}
	m.pendingMu.Lock()
	defer m.pendingMu.Unlock()
	_, ok := m.pendingPersist[lockKey]
	return ok
}

func (m *TokenManager) setPending(lockKey, priorRefreshToken string, creds Credentials) {
	if lockKey == "" {
		return
	}
	m.pendingMu.Lock()
	m.pendingPersist[lockKey] = pendingCredentials{
		priorRefreshToken: priorRefreshToken,
		creds:             creds,
	}
	m.pendingMu.Unlock()
}

func (m *TokenManager) clearPending(lockKey string) {
	if lockKey == "" {
		return
	}
	m.pendingMu.Lock()
	delete(m.pendingPersist, lockKey)
	m.pendingMu.Unlock()
}

func (m *TokenManager) flushPendingLocked(res loadedResource) (Credentials, bool, error) {
	if res.lockKey == "" {
		return Credentials{}, false, nil
	}
	m.pendingMu.Lock()
	pending, ok := m.pendingPersist[res.lockKey]
	m.pendingMu.Unlock()
	if !ok {
		return Credentials{}, false, nil
	}
	// Only flush if storage still holds the refresh token we rotated from,
	// so a newer login or external rotation is never overwritten.
	if pending.priorRefreshToken != "" && res.creds.RefreshToken != pending.priorRefreshToken {
		m.clearPending(res.lockKey)
		return Credentials{}, false, nil
	}
	if err := m.persistResource(res, pending.creds); err != nil {
		return Credentials{}, false, err
	}
	m.clearPending(res.lockKey)
	return pending.creds, true, nil
}

func (m *TokenManager) refreshAndPersistLocked(ctx context.Context, res loadedResource) (Credentials, error) {
	if res.source == SourceCodexCLI || res.format == formatCodexCLI {
		// Never exchange or overwrite Codex CLI-format credentials, which are
		// externally managed and use a nested envelope format.
		target := res.path
		if target == "" {
			target = m.resolveCodexCLIPath()
		}
		return Credentials{}, fmt.Errorf(
			"codex credentials from %q are in externally managed Codex CLI format and are expired or rejected; refresh via `codex` or run `thimble auth codex login` so thimble manages its own tokens",
			target,
		)
	}

	switch res.source {
	case SourceFile, SourceEnvFile:
		if err := verifyPathReplaceable(res.path); err != nil {
			return Credentials{}, fmt.Errorf(
				"codex credentials at %q cannot be atomically replaced before rotating refresh token: %w",
				res.path, err,
			)
		}
	case SourceKeyring:
		if m.keyring == nil {
			return Credentials{}, errors.New("persist refreshed codex credentials: OS keyring unavailable")
		}
	}

	refreshed, err := refreshAt(ctx, m.httpClient, m.endpoints, res.creds.RefreshToken, res.creds.AccountID, m.now())
	if err != nil {
		return Credentials{}, err
	}
	if refreshed.Email == "" {
		refreshed.Email = res.creds.Email
	}
	if refreshed.Plan == "" {
		refreshed.Plan = res.creds.Plan
	}
	if refreshed.UserID == "" {
		refreshed.UserID = res.creds.UserID
	}

	if err := m.persistResource(res, refreshed); err != nil {
		// Retain rotated credentials in memory so a subsequent call retries
		// persistence without re-spending the invalidated old refresh token.
		if !atomicfile.IsSyncDirError(err) {
			m.setPending(res.lockKey, res.creds.RefreshToken, refreshed)
		}
		return Credentials{}, err
	}
	m.clearPending(res.lockKey)
	return refreshed, nil
}

func (m *TokenManager) persistResource(res loadedResource, creds Credentials) error {
	switch res.source {
	case SourceKeyring:
		if m.keyring == nil {
			return errors.New("persist refreshed codex credentials: OS keyring unavailable")
		}
		raw, err := marshalKeyringCredentials(creds)
		if err != nil {
			return fmt.Errorf("persist refreshed codex credentials: %w", err)
		}
		if err := m.keyring.Set(keyringService, keyringAccount, string(raw)); err != nil {
			return fmt.Errorf("persist refreshed codex credentials to OS keyring: %w", err)
		}
		return nil
	case SourceFile:
		if res.path == "" {
			return errors.New("persist refreshed codex credentials: data directory is empty")
		}
		if err := writeCredentialsFile(res.path, creds); err != nil {
			return fmt.Errorf("persist refreshed codex credentials: %w", err)
		}
		return nil
	case SourceEnvFile:
		if err := writeCredentialsFile(res.path, creds); err != nil {
			return fmt.Errorf("persist refreshed codex credentials to %s: %w", EnvAuthFileVar, err)
		}
		return nil
	default:
		return fmt.Errorf("codex credential source %q is not writable", res.source)
	}
}

func verifyPathReplaceable(path string) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("path is empty")
	}
	if err := verifySameMount(path); err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	probe, err := os.CreateTemp(dir, ".thimble-codex-probe-*")
	if err != nil {
		return err
	}
	probeName := probe.Name()
	_ = probe.Close()
	_ = os.Remove(probeName)
	return nil
}

func (m *TokenManager) loadFromStorage() (loadedResource, error) {
	// 1. Explicit env auth file override (Docker / headless mounts).
	if envPath := strings.TrimSpace(os.Getenv(EnvAuthFileVar)); envPath != "" {
		creds, format, err := readAuthFile(envPath)
		if err != nil {
			return loadedResource{}, fmt.Errorf("load %s (%q): %w", EnvAuthFileVar, envPath, err)
		}
		return loadedResource{
			creds:   creds,
			source:  SourceEnvFile,
			path:    envPath,
			format:  format,
			lockKey: fileLockKey(envPath),
		}, nil
	}

	// 2. OS keyring entry saved by `thimble auth codex login`.
	var keyringErr error
	if m.keyring != nil {
		raw, err := m.keyring.Get(keyringService, keyringAccount)
		switch {
		case err == nil && strings.TrimSpace(raw) != "":
			creds, format, perr := parseAuthJSON([]byte(raw))
			if perr != nil {
				return loadedResource{}, fmt.Errorf("decode keyring codex credentials: %w", perr)
			}
			return loadedResource{
				creds:   creds,
				source:  SourceKeyring,
				format:  format,
				lockKey: m.keyringLockKey(),
			}, nil
		case err == nil || errors.Is(err, secretstore.ErrNotFound):
			// Keyring entry is absent; fall through to lower-priority sources.
		default:
			keyringErr = err
		}
	}

	// 3. Thimble's --insecure file store (<dataDir>/auth/codex.json).
	if path := m.FilePath(); path != "" {
		creds, format, err := readAuthFile(path)
		if err == nil {
			return loadedResource{
				creds:   creds,
				source:  SourceFile,
				path:    path,
				format:  format,
				lockKey: fileLockKey(path),
			}, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return loadedResource{}, fmt.Errorf("load %q: %w", path, err)
		}
	}

	// Do not silently expose a lower-priority credential or mask a keyring failure
	// as logged-out when the preferred OS keyring failed to respond.
	if keyringErr != nil {
		return loadedResource{}, fmt.Errorf("read codex credentials from OS keyring: %w", keyringErr)
	}

	// 4. Read-only fallback to Codex CLI's ~/.codex/auth.json ($CODEX_HOME/auth.json).
	if cliPath := m.resolveCodexCLIPath(); cliPath != "" {
		creds, _, err := readAuthFile(cliPath)
		if err == nil {
			return loadedResource{
				creds:  creds,
				source: SourceCodexCLI,
				path:   cliPath,
				format: formatCodexCLI,
			}, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return loadedResource{}, fmt.Errorf("load Codex CLI credentials %q: %w", cliPath, err)
		}
	}

	return loadedResource{}, ErrNotAuthenticated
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

func readAuthFile(path string) (Credentials, credentialFormat, error) {
	f, err := os.Open(path) //nolint:gosec // readAuthFile opens configured codex auth file path
	if err != nil {
		return Credentials{}, formatThimbleFlat, err
	}
	defer func() { _ = f.Close() }()

	data, err := io.ReadAll(io.LimitReader(f, maxAuthFileBytes+1))
	if err != nil {
		return Credentials{}, formatThimbleFlat, err
	}
	if len(data) > maxAuthFileBytes {
		return Credentials{}, formatThimbleFlat, fmt.Errorf("codex auth file %q exceeds %d bytes", path, maxAuthFileBytes)
	}
	return parseAuthJSON(data)
}

// parseAuthJSON parses either thimble's flat Credentials JSON or Codex CLI's
// nested {"tokens": {"access_token", "refresh_token", "id_token", "account_id"}}
// auth.json format, returning the detected format alongside the credentials.
func parseAuthJSON(data []byte) (Credentials, credentialFormat, error) {
	var flat Credentials
	if err := json.Unmarshal(data, &flat); err != nil {
		return Credentials{}, formatThimbleFlat, err
	}
	if strings.TrimSpace(flat.AccessToken) != "" || strings.TrimSpace(flat.RefreshToken) != "" {
		creds := enrichCredentials(flat)
		if creds.AccountID == "" {
			return Credentials{}, formatThimbleFlat, errors.New("codex auth file missing account_id")
		}
		return creds, formatThimbleFlat, nil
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
		return Credentials{}, formatCodexCLI, err
	}
	if codexCLI.Tokens == nil || (strings.TrimSpace(codexCLI.Tokens.AccessToken) == "" && strings.TrimSpace(codexCLI.Tokens.RefreshToken) == "") {
		return Credentials{}, formatCodexCLI, errors.New("codex auth file has no OAuth tokens")
	}
	creds := enrichCredentials(Credentials{
		AccessToken:  codexCLI.Tokens.AccessToken,
		RefreshToken: codexCLI.Tokens.RefreshToken,
		IDToken:      codexCLI.Tokens.IDToken,
		AccountID:    codexCLI.Tokens.AccountID,
	})
	if creds.AccountID == "" {
		return Credentials{}, formatCodexCLI, errors.New("codex auth file missing account_id")
	}
	return creds, formatCodexCLI, nil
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

// marshalKeyringCredentials serializes creds for the keyring, enforcing the
// same size cap as the file reader so every stored form stays loadable.
func marshalKeyringCredentials(creds Credentials) ([]byte, error) {
	raw, err := json.Marshal(creds) //nolint:gosec // intentionally marshals OAuth credentials for keyring storage
	if err != nil {
		return nil, fmt.Errorf("marshal codex credentials: %w", err)
	}
	if len(raw) > maxAuthFileBytes {
		return nil, fmt.Errorf("%w: %d bytes exceeds %d", errCredentialsTooLarge, len(raw), maxAuthFileBytes)
	}
	return raw, nil
}

// marshalCredentialsFile serializes creds for an auth file, refusing output
// larger than readAuthFile accepts.
func marshalCredentialsFile(creds Credentials) ([]byte, error) {
	raw, err := json.MarshalIndent(creds, "", "  ") //nolint:gosec // intentionally marshals OAuth credentials for auth file storage
	if err != nil {
		return nil, fmt.Errorf("marshal codex credentials: %w", err)
	}
	raw = append(raw, '\n')
	if len(raw) > maxAuthFileBytes {
		return nil, fmt.Errorf("%w: %d bytes exceeds %d", errCredentialsTooLarge, len(raw), maxAuthFileBytes)
	}
	return raw, nil
}

func writeCredentialsFile(path string, creds Credentials) error {
	raw, err := marshalCredentialsFile(creds)
	if err != nil {
		return err
	}
	if err := atomicfile.MkdirAllSync(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create codex auth dir: %w", err)
	}
	if err := atomicfile.Write(path, raw, 0o600); err != nil {
		return fmt.Errorf("write codex credentials %q: %w", path, err)
	}
	return nil
}
