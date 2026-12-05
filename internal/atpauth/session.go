package atpauth

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/bluesky-social/indigo/atproto/atclient"
	"github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/identity"
	"github.com/bluesky-social/indigo/atproto/syntax"
)

const serviceAuthTTL = 60 * time.Second

// ErrNotConfigured is returned when authenticated operations are attempted
// without bot credentials.
var ErrNotConfigured = errors.New("tangled bot authentication is not configured")

// ErrNotAuthenticated is returned when no logged-in account is found in the
// keyring or insecure credential store.
var ErrNotAuthenticated = errors.New("not authenticated")

var errPasswordSource = errors.New("resolve configured app password")

// Options configures an ATProto PDS session manager supporting both stored
// OAuth / app-password logins (keyring or --insecure file store, matching tg)
// and headless env-supplied app passwords.
type Options struct {
	// Account accepts a handle (e.g. bot.example.com) or canonical DID (did:plc:...).
	Account string
	// DID is an alias for Account when a canonical DID is passed directly.
	DID              string
	PasswordProvider func() (string, error)
	StateDir         string
	UseKeyring       bool
	SecretBackend    SecretBackend
	HTTPClient       *http.Client
	Directory        identity.Directory
	Now              func() time.Time
}

// Status summarizes the active bot account's PDS authentication state.
type Status struct {
	Configured    bool   `json:"configured"`
	Authenticated bool   `json:"authenticated"`
	Status        string `json:"status,omitempty"`
	Method        string `json:"method,omitempty"`
	DID           string `json:"did,omitempty"`
	Handle        string `json:"handle,omitempty"`
	PDSHost       string `json:"pdsHost,omitempty"`
	EnvManaged    bool   `json:"envManaged,omitempty"`
}

// PutRecordInput describes a com.atproto.repo.putRecord write to the bot's PDS.
type PutRecordInput struct {
	Repo       string         `json:"repo"`
	Collection string         `json:"collection"`
	Rkey       string         `json:"rkey"`
	Record     map[string]any `json:"record"`
}

// SessionManager manages ATProto PDS authentication for thimble.
//
// When both Account/DID and PasswordProvider are supplied (headless env-var
// mode), it resolves the handle or DID, logs in via
// com.atproto.server.createSession, and caches rotated tokens in
// <StateDir>/sessions/. Otherwise it uses stored OAuth or app-password sessions
// from thimble's dedicated OS keyring namespace or <StateDir>/auth/credentials.json.
type SessionManager struct {
	account          syntax.AtIdentifier // optional pinned handle or DID
	passwordProvider func() (string, error)
	stateDir         string
	httpClient       *http.Client
	directory        identity.Directory
	now              func() time.Time

	app           *oauth.ClientApp
	store         *KeyringStore
	insecureStore *insecureFileStore

	// mu serializes login, OAuth flow setup, and env-password rotation.
	// gen increments whenever client is replaced so concurrent callers with
	// stale tokens trigger at most one forced re-login.
	mu                sync.Mutex
	gen               uint64
	did               syntax.DID
	pdsHost           string
	handle            string
	client            *atclient.APIClient
	selector          string
	pendingIdentifier string
}

// NewSessionManager creates a SessionManager from opts.
func NewSessionManager(opts Options) (*SessionManager, error) {
	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	dir := opts.Directory
	if dir == nil {
		dir = identity.DefaultDirectory()
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	var store *KeyringStore
	if opts.UseKeyring || opts.SecretBackend != nil {
		store = NewKeyringStore(opts.SecretBackend)
	}
	stateDir := strings.TrimSpace(opts.StateDir)
	var insecureStore *insecureFileStore
	if stateDir != "" {
		insecureStore, _ = newInsecureFileStore(stateDir)
	}

	oauthCfg := oauth.NewLocalhostConfig("", DefaultScopes)
	oauthCfg.UserAgent = "thimble"
	var initialStore oauth.ClientAuthStore
	if store != nil {
		initialStore = store
	} else if insecureStore != nil {
		initialStore = insecureStore
	}
	oauthApp := oauth.NewClientApp(&oauthCfg, initialStore)
	oauthApp.Client = httpClient
	oauthApp.Resolver.Client = httpClient
	oauthApp.Dir = dir

	mgr := &SessionManager{
		passwordProvider: opts.PasswordProvider,
		stateDir:         stateDir,
		httpClient:       httpClient,
		directory:        dir,
		now:              nowFn,
		app:              oauthApp,
		store:            store,
		insecureStore:    insecureStore,
	}

	rawAccount := strings.TrimPrefix(strings.TrimSpace(cmp.Or(opts.Account, opts.DID)), "@")
	if rawAccount != "" {
		atid, err := syntax.ParseAtIdentifier(rawAccount)
		if err != nil {
			return nil, fmt.Errorf("parse account %q: %w", rawAccount, err)
		}
		mgr.account = atid
		mgr.selector = rawAccount
		if atid.IsDID() {
			if did, err := atid.AsDID(); err == nil {
				mgr.did = did
			}
		} else {
			mgr.handle = rawAccount
		}
	}
	if opts.PasswordProvider != nil && mgr.account == "" {
		return nil, errors.New("account handle or DID must be set when an app password is supplied")
	}
	return mgr, nil
}

func (m *SessionManager) authLockPath() string {
	if m == nil || m.stateDir == "" {
		return ""
	}
	return filepath.Join(m.stateDir, authSubdir, authLockFileName)
}

func (m *SessionManager) hasConfigPassword() bool {
	return m != nil && m.account != "" && m.passwordProvider != nil
}

// Configured reports whether an account is configured or a stored account exists.
func (m *SessionManager) Configured() bool {
	if m == nil {
		return false
	}
	if m.account != "" {
		return true
	}
	_, _, err := m.activeAccount()
	return err == nil
}

// DID returns the pinned/resolved bot DID or the active stored account's DID.
func (m *SessionManager) DID() string {
	if m == nil {
		return ""
	}
	m.mu.Lock()
	did := m.did.String()
	m.mu.Unlock()
	if did != "" {
		return did
	}
	account, _, err := m.activeAccount()
	if err != nil {
		return ""
	}
	return account.DID
}

// GetServiceAuth mints a short-lived service-auth JWT scoped to one audience
// (e.g. a repository DID) and lexicon method.
func (m *SessionManager) GetServiceAuth(ctx context.Context, audience, lexiconMethod string) (string, error) {
	if !m.Configured() {
		return "", ErrNotConfigured
	}
	var token string
	err := m.doAuthenticated(ctx, func(client *atclient.APIClient) error {
		var out struct {
			Token string `json:"token"`
		}
		params := map[string]any{
			"aud": audience,
			"exp": m.now().Add(serviceAuthTTL).Unix(),
			"lxm": lexiconMethod,
		}
		if err := client.Get(ctx, syntax.NSID("com.atproto.server.getServiceAuth"), params, &out); err != nil {
			return err
		}
		if out.Token == "" {
			return fmt.Errorf("PDS returned an empty service auth token for %q", audience)
		}
		token = out.Token
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("get service auth for %q (%s): %w", audience, lexiconMethod, err)
	}
	return token, nil
}

// PutRecord writes a record to the bot's own PDS (used for Tangled attestations).
func (m *SessionManager) PutRecord(ctx context.Context, input PutRecordInput) error {
	if !m.Configured() {
		return ErrNotConfigured
	}
	return m.doAuthenticated(ctx, func(client *atclient.APIClient) error {
		var out struct {
			URI string `json:"uri"`
			CID string `json:"cid"`
		}
		return client.Post(ctx, syntax.NSID("com.atproto.repo.putRecord"), input, &out)
	})
}

// Status probes the bot's PDS session and classifies it as active, expired, or unknown.
func (m *SessionManager) Status(ctx context.Context) (Status, error) {
	if !m.Configured() {
		return Status{}, nil
	}
	if m.hasConfigPassword() {
		return m.configPasswordStatus(ctx)
	}
	return m.storedSessionStatus(ctx)
}

func (m *SessionManager) configPasswordStatus(ctx context.Context) (Status, error) {
	m.mu.Lock()
	initDID := m.did.String()
	initHandle := m.handle
	m.mu.Unlock()

	if _, err := m.appPassword(); err != nil {
		return Status{
			Configured: true,
			Method:     AuthMethodPassword,
			DID:        initDID,
			Handle:     initHandle,
			EnvManaged: true,
		}, err
	}

	var out struct {
		DID    string `json:"did"`
		Handle string `json:"handle"`
	}
	err := m.withSessionRetry(ctx, func(client *atclient.APIClient) error {
		if err := client.Get(ctx, syntax.NSID("com.atproto.server.getSession"), nil, &out); err != nil {
			return err
		}
		m.mu.Lock()
		expectedDID := m.did.String()
		m.mu.Unlock()
		if out.DID != "" && expectedDID != "" && out.DID != expectedDID {
			return fmt.Errorf("PDS getSession returned DID %q, expected %q", out.DID, expectedDID)
		}
		return nil
	})

	m.mu.Lock()
	resolvedDID := cmp.Or(out.DID, m.did.String())
	cachedHandle := m.handle
	pdsHost := m.pdsHost
	m.mu.Unlock()

	handle := cmp.Or(out.Handle, cachedHandle)
	if handle == "" && resolvedDID != "" {
		handle = m.ResolveHandle(ctx, resolvedDID)
	}

	if err != nil {
		// Surface password-source errors directly; classify auth rejections and
		// transient transport failures like tg's SessionStatus.
		if errors.Is(err, errPasswordSource) || errors.Is(err, ErrNotConfigured) {
			return Status{
				Configured: true,
				Method:     AuthMethodPassword,
				DID:        resolvedDID,
				Handle:     handle,
				PDSHost:    pdsHost,
				EnvManaged: true,
			}, err
		}
		state := SessionStatusUnknown
		if isAuthError(err) {
			state = SessionStatusExpired
		}
		return Status{
			Configured:    true,
			Authenticated: false,
			Status:        state,
			Method:        AuthMethodPassword,
			DID:           resolvedDID,
			Handle:        handle,
			PDSHost:       pdsHost,
			EnvManaged:    true,
		}, nil
	}

	return Status{
		Configured:    true,
		Authenticated: true,
		Status:        SessionStatusActive,
		Method:        AuthMethodPassword,
		DID:           resolvedDID,
		Handle:        handle,
		PDSHost:       pdsHost,
		EnvManaged:    true,
	}, nil
}

func (m *SessionManager) doAuthenticated(ctx context.Context, fn func(*atclient.APIClient) error) error {
	if m.hasConfigPassword() {
		return m.withSessionRetry(ctx, fn)
	}
	unlock, err := acquireAuthLock(ctx, m.authLockPath())
	if err != nil {
		return err
	}
	defer unlock()

	client, _, err := m.APIClient(ctx)
	if err != nil {
		return err
	}
	return fn(client)
}

func (m *SessionManager) withSessionRetry(ctx context.Context, fn func(*atclient.APIClient) error) error {
	client, gen, fromCache, err := m.ensureClient(ctx, false, 0)
	if err != nil {
		return err
	}
	err = fn(client)
	if err == nil || !fromCache || !isAuthError(err) {
		return err
	}
	client, _, _, reloginErr := m.ensureClient(ctx, true, gen)
	if reloginErr != nil {
		return reloginErr
	}
	return fn(client)
}

func (m *SessionManager) ensureClient(ctx context.Context, forceLogin bool, failedGen uint64) (*atclient.APIClient, uint64, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if forceLogin {
		if m.client != nil && m.gen != failedGen {
			return m.client, m.gen, false, nil
		}
		m.pdsHost = ""
		m.client = nil
	} else if m.client != nil {
		return m.client, m.gen, true, nil
	}

	pdsHost, err := m.resolvePDSLocked(ctx)
	if err != nil {
		return nil, 0, false, err
	}

	if !forceLogin {
		if cached, ok := m.loadCachedSessionLocked(pdsHost); ok {
			return m.installClientLocked(cached), m.gen, true, nil
		}
	}

	sessionData, err := m.createSessionLocked(ctx, pdsHost)
	if err != nil {
		return nil, 0, false, err
	}
	_ = m.saveCachedSession(sessionData)
	return m.installClientLocked(sessionData), m.gen, false, nil
}

func (m *SessionManager) installClientLocked(data atclient.PasswordSessionData) *atclient.APIClient {
	m.gen++
	m.client = m.resumeClient(data, m.gen)
	return m.client
}

func (m *SessionManager) resolvePDSLocked(ctx context.Context) (string, error) {
	if m.pdsHost != "" && m.did != "" {
		return m.pdsHost, nil
	}
	ident, err := m.directory.Lookup(ctx, m.account)
	if err != nil {
		return "", fmt.Errorf("resolve account %s: %w", m.account, err)
	}
	pds := strings.TrimRight(ident.PDSEndpoint(), "/")
	if pds == "" {
		return "", fmt.Errorf("account %s has no PDS service endpoint", m.account)
	}
	m.did = ident.DID
	m.pdsHost = pds
	if !ident.Handle.IsInvalidHandle() {
		m.handle = ident.Handle.String()
	}
	return pds, nil
}

func (m *SessionManager) appPassword() (string, error) {
	if m.passwordProvider == nil {
		return "", fmt.Errorf("%w: no app password configured for %s", ErrNotConfigured, m.account)
	}
	password, err := m.passwordProvider()
	if err != nil {
		return "", fmt.Errorf("%w: %w", errPasswordSource, err)
	}
	if strings.TrimSpace(password) == "" {
		return "", fmt.Errorf("%w: app password is empty for %s", ErrNotConfigured, m.account)
	}
	return password, nil
}

func (m *SessionManager) createSessionLocked(ctx context.Context, pdsHost string) (atclient.PasswordSessionData, error) {
	password, err := m.appPassword()
	if err != nil {
		return atclient.PasswordSessionData{}, err
	}
	rawClient := &atclient.APIClient{Client: m.httpClient, Host: pdsHost}
	var out struct {
		DID        string `json:"did"`
		Handle     string `json:"handle"`
		AccessJwt  string `json:"accessJwt"`
		RefreshJwt string `json:"refreshJwt"`
	}
	body := map[string]any{
		"identifier": m.did.String(),
		"password":   password,
	}
	if err := rawClient.Post(ctx, syntax.NSID("com.atproto.server.createSession"), body, &out); err != nil {
		return atclient.PasswordSessionData{}, fmt.Errorf("create PDS session on %s: %w", pdsHost, err)
	}
	accountDID, err := syntax.ParseDID(out.DID)
	if err != nil {
		return atclient.PasswordSessionData{}, fmt.Errorf("invalid DID %q in createSession response: %w", out.DID, err)
	}
	if out.AccessJwt == "" || out.RefreshJwt == "" {
		return atclient.PasswordSessionData{}, errors.New("PDS createSession returned empty tokens")
	}
	if accountDID != m.did {
		return atclient.PasswordSessionData{}, fmt.Errorf("PDS authenticated DID %s, expected %s", accountDID, m.did)
	}
	if out.Handle != "" {
		m.handle = out.Handle
	}
	return atclient.PasswordSessionData{
		AccessToken:  out.AccessJwt,
		RefreshToken: out.RefreshJwt,
		AccountDID:   accountDID,
		Host:         pdsHost,
	}, nil
}

func (m *SessionManager) resumeClient(data atclient.PasswordSessionData, gen uint64) *atclient.APIClient {
	client := atclient.ResumePasswordSession(data, func(_ context.Context, updated atclient.PasswordSessionData) {
		m.mu.Lock()
		current := m.gen == gen
		m.mu.Unlock()
		if current {
			_ = m.saveCachedSession(updated)
		}
	})
	client.Client = m.httpClient
	return client
}

func isAuthError(err error) bool {
	var apiErr *atclient.APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	return apiErr.StatusCode == http.StatusUnauthorized ||
		apiErr.Name == "ExpiredToken" || apiErr.Name == "InvalidToken"
}
