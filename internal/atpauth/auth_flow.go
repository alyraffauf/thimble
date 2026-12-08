package atpauth

import (
	"cmp"
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"

	"github.com/bluesky-social/indigo/atproto/atclient"
	"github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/syntax"

	"github.com/alyraffauf/thimble/internal/secretstore"
)

// ErrOAuthStateMismatch is returned when an OAuth callback's state parameter
// does not match the in-flight login attempt. The attempt remains active.
var ErrOAuthStateMismatch = errors.New("OAuth callback state mismatch")

// OAuthAttempt owns the isolated per-attempt OAuth client configuration,
// expected state, and in-memory staging store for one loopback login flow.
type OAuthAttempt struct {
	mgr         *SessionManager
	app         *oauth.ClientApp
	staging     *stagingAuthStore
	identifier  string
	callbackURL string
	clientID    string
	state       string
	loginURL    string
	useInsecure bool

	once      sync.Once
	finishErr error
}

// LoginURL returns the authorization URL to open in the user's browser.
func (a *OAuthAttempt) LoginURL() string {
	return a.loginURL
}

// State returns the OAuth state token generated for this login attempt.
func (a *OAuthAttempt) State() string {
	return a.state
}

// MatchesState reports whether query carries the expected OAuth state for this attempt.
func (a *OAuthAttempt) MatchesState(query url.Values) bool {
	if a == nil || a.state == "" {
		return false
	}
	got := query.Get("state")
	if got == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(a.state)) == 1
}

// Finish validates the callback state before consuming the attempt, exchanges
// the authorization code in memory, verifies required scopes before touching
// any persistent store, and then commits the credentials under the shared lock.
func (a *OAuthAttempt) Finish(ctx context.Context, query url.Values) error {
	if a == nil || a.mgr == nil {
		return errors.New("OAuth login attempt is not initialized")
	}
	if !a.MatchesState(query) {
		return ErrOAuthStateMismatch
	}

	a.once.Do(func() {
		a.finishErr = a.finishOnce(ctx, query)
	})
	return a.finishErr
}

func (a *OAuthAttempt) finishOnce(ctx context.Context, query url.Values) error {
	session, err := a.app.ProcessCallback(ctx, query)
	if err != nil {
		return err
	}

	handle := a.identifier
	if handle == "" {
		handle = session.AccountDID.String()
	}
	did := session.AccountDID.String()

	// Validate required scopes strictly in memory BEFORE writing to persistent
	// storage so a rejected login can never wipe a previously working session.
	if err = checkOAuthScopes(Account{DID: did, Handle: handle}, session.Scopes); err != nil {
		return err
	}

	unlock, err := acquireResourceLocks(ctx, a.mgr.allStoreLockKeys()...)
	if err != nil {
		return err
	}
	defer unlock()

	if a.useInsecure {
		if err := a.mgr.insecureStore.SaveOAuthLogin(*session, handle, a.callbackURL, a.clientID, true); err != nil {
			return err
		}
		a.mgr.setSelection(did, sessionSourceInsecureFile)
		return nil
	}

	if err := a.mgr.store.SaveOAuthLogin(ctx, *session, handle, a.callbackURL, a.clientID); err != nil {
		return err
	}
	if a.mgr.insecureStore != nil {
		if err := a.mgr.insecureStore.setActive(false); err != nil {
			return err
		}
	}
	a.mgr.setSelection(did, sessionSourceKeyring)
	return nil
}

// Cancel discards the in-memory staging state for an abandoned OAuth login.
func (a *OAuthAttempt) Cancel() {
	if a == nil || a.staging == nil {
		return
	}
	a.staging.clear()
}

// StartOAuthLogin initiates an isolated loopback ATProto OAuth flow using
// callbackURL (including the ephemeral port bound per RFC 8252) and returns
// an OAuthAttempt that stages tokens in memory until validated.
func (m *SessionManager) StartOAuthLogin(ctx context.Context, callbackURL, identifier string, useInsecureFileStore bool) (*OAuthAttempt, error) {
	if useInsecureFileStore {
		if m.insecureStore == nil {
			return nil, errors.New("insecure credential storage is unavailable")
		}
	} else {
		if m.store == nil {
			return nil, fmt.Errorf("OAuth login requires an OS keyring; run \"thimble auth login %s --insecure\" to store credentials in plaintext", identifier)
		}
		if _, _, err := m.store.Accounts(); err != nil && !errors.Is(err, secretstore.ErrNotFound) {
			return nil, fmt.Errorf("OAuth login requires an OS keyring: %w; enable a Secret Service provider or run \"thimble auth login %s --insecure\" to store credentials in plaintext", err, identifier)
		}
	}

	oauthCfg := oauth.NewLocalhostConfig(callbackURL, DefaultScopes())
	oauthCfg.UserAgent = "thimble"
	staging := newStagingAuthStore()
	app := oauth.NewClientApp(&oauthCfg, staging)
	app.Client = m.httpClient
	app.Resolver.Client = m.httpClient
	app.Dir = m.directory

	loginURL, err := app.StartAuthFlow(ctx, identifier)
	if err != nil {
		return nil, err
	}
	state := staging.latestState()
	if state == "" {
		return nil, errors.New("OAuth start flow did not produce a state token")
	}
	return &OAuthAttempt{
		mgr:         m,
		app:         app,
		staging:     staging,
		identifier:  identifier,
		callbackURL: callbackURL,
		clientID:    oauthCfg.ClientID,
		state:       state,
		loginURL:    loginURL,
		useInsecure: useInsecureFileStore,
	}, nil
}

// LoginWithPassword authenticates with an ATProto app password and persists the
// session in the OS keyring (or <StateDir>/auth/credentials.json when
// useInsecureFileStore is true), selecting the newly saved (source, DID).
func (m *SessionManager) LoginWithPassword(ctx context.Context, identifier, password string, useInsecureFileStore bool) error {
	if useInsecureFileStore && m.insecureStore == nil {
		return errors.New("insecure credential storage is unavailable")
	}
	if !useInsecureFileStore && m.store == nil {
		return errors.New("OS keyring storage is unavailable; pass --insecure to store credentials in plaintext")
	}
	parsedIdentifier, err := syntax.ParseAtIdentifier(identifier)
	if err != nil {
		return err
	}
	reqCtx, cancel := m.requestContext(ctx)
	defer cancel()

	// Perform network authentication outside the storage lock, then commit
	// atomically under the shared cross-process lock.
	client, err := atclient.LoginWithPassword(reqCtx, m.directory, parsedIdentifier, password, "", nil)
	if err != nil {
		return err
	}
	passwordAuth, ok := client.Auth.(*atclient.PasswordAuth)
	if !ok {
		return errors.New("password login returned an unexpected auth type")
	}

	unlock, err := acquireResourceLocks(ctx, m.allStoreLockKeys()...)
	if err != nil {
		return err
	}
	defer unlock()

	did := passwordAuth.Session.AccountDID.String()
	if useInsecureFileStore {
		if err := m.insecureStore.SavePasswordLogin(identifier, passwordAuth.Session, true); err != nil {
			return err
		}
		m.setSelection(did, sessionSourceInsecureFile)
		return nil
	}

	if err := m.store.SavePasswordLogin(ctx, passwordAuth.Session, identifier); err != nil {
		return err
	}
	if m.insecureStore != nil {
		if err := m.insecureStore.setActive(false); err != nil {
			return err
		}
	}
	m.setSelection(did, sessionSourceKeyring)
	return nil
}

// CurrentDID returns the DID for the active authenticated account.
func (m *SessionManager) CurrentDID(ctx context.Context) (syntax.DID, error) {
	if m.hasConfigPassword() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.did == "" {
			if _, err := m.resolvePDSLocked(ctx); err != nil {
				return "", err
			}
		}
		return m.did, nil
	}
	account, source, err := m.activeAccount()
	if err != nil {
		return "", err
	}
	did, err := syntax.ParseDID(account.DID)
	if err != nil {
		return "", err
	}
	if source == sessionSourceInsecureFile && account.Method == AuthMethodPassword {
		return did, nil
	}
	if account.Method == AuthMethodOAuth {
		session, resumeErr := m.resumeOAuthSessionReadOnly(ctx, account, source)
		if resumeErr != nil {
			return "", resumeErr
		}
		return session.Data.AccountDID, nil
	}
	passwordSession, err := m.store.GetPasswordSession(ctx, did)
	if err != nil {
		if errors.Is(err, secretstore.ErrNotFound) {
			return "", ErrNotAuthenticated
		}
		return "", err
	}
	return passwordSession.AccountDID, nil
}

// OAuthSessionHasScope reports whether the active OAuth session grants scope.
// It is strictly read-only and never deletes or mutates stored credentials.
// isOAuth is false for app-password and missing sessions.
func (m *SessionManager) OAuthSessionHasScope(ctx context.Context, scope string) (hasScope, isOAuth bool, err error) {
	if m.hasConfigPassword() {
		return false, false, nil
	}
	account, source, err := m.activeAccount()
	if errors.Is(err, ErrNotAuthenticated) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	if account.Method != AuthMethodOAuth {
		return false, false, nil
	}
	did, err := syntax.ParseDID(account.DID)
	if err != nil {
		return false, false, err
	}
	store := m.oauthStore(source)
	if store == nil {
		return false, false, nil
	}
	sessData, err := store.GetSession(ctx, did, "")
	if errors.Is(err, secretstore.ErrNotFound) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	return hasOAuthScopes(sessData.Scopes, []string{scope}), true, nil
}

// AccessToken returns the active session's current access token across OAuth,
// stored app-password, and headless config app-password sessions.
func (m *SessionManager) AccessToken(ctx context.Context) (string, error) {
	if m.hasConfigPassword() {
		client, _, _, _, err := m.ensureClient(ctx, false, 0, "")
		if err != nil {
			return "", err
		}
		passwordAuth, ok := client.Auth.(*atclient.PasswordAuth)
		if !ok {
			return "", ErrNotAuthenticated
		}
		token, _ := passwordAuth.GetTokens()
		if token == "" {
			return "", errors.New("current session has no access token")
		}
		return token, nil
	}

	account, source, unlock, err := m.lockActiveAccount(ctx)
	if err != nil {
		return "", err
	}
	defer unlock()

	if account.Method == AuthMethodOAuth {
		session, resumeErr := m.resumeOAuthSessionLocked(ctx, account, source, true)
		if resumeErr != nil {
			return "", fmt.Errorf("resume OAuth session: %w", resumeErr)
		}
		token, _ := session.GetHostAccessData()
		if token == "" {
			return "", errors.New("current session has no access token")
		}
		return token, nil
	}

	client, _, err := m.apiClientForAccountLocked(ctx, account, source, true)
	if err != nil {
		return "", err
	}
	passwordAuth, ok := client.Auth.(*atclient.PasswordAuth)
	if !ok {
		return "", ErrNotAuthenticated
	}
	token, _ := passwordAuth.GetTokens()
	if token == "" {
		return "", errors.New("current session has no access token")
	}
	return token, nil
}

// ResolveHandle looks up the live ATProto handle for did via the configured
// directory, returning "" on invalid DIDs or lookup failures.
func (m *SessionManager) ResolveHandle(ctx context.Context, did string) string {
	if m == nil || m.directory == nil || strings.TrimSpace(did) == "" {
		return ""
	}
	parsed, err := syntax.ParseDID(strings.TrimSpace(did))
	if err != nil {
		return ""
	}
	reqCtx, cancel := m.requestContext(ctx)
	defer cancel()
	ident, err := m.directory.LookupDID(reqCtx, parsed)
	if err != nil || ident == nil || ident.Handle.IsInvalidHandle() {
		return ""
	}
	return ident.Handle.String()
}

func (m *SessionManager) apiClientForAccountLocked(
	ctx context.Context,
	account Account,
	source sessionSource,
	callerHoldsLock bool,
) (*atclient.APIClient, syntax.DID, error) {
	if source == sessionSourceInsecureFile && account.Method == AuthMethodPassword {
		session, _, err := m.insecureStore.GetPasswordSession()
		if err != nil {
			if errors.Is(err, secretstore.ErrNotFound) {
				return nil, "", ErrNotAuthenticated
			}
			return nil, "", err
		}
		persist := m.guardedPasswordPersist(source, session.RefreshToken, callerHoldsLock)
		client := atclient.ResumePasswordSession(*session, persist)
		client.Client = m.httpClient
		return client, session.AccountDID, nil
	}

	did, err := syntax.ParseDID(account.DID)
	if err != nil {
		return nil, "", err
	}
	if account.Method == AuthMethodOAuth {
		var session *oauth.ClientSession
		if callerHoldsLock {
			session, err = m.resumeOAuthSessionLocked(ctx, account, source, true)
		} else {
			session, err = m.resumeOAuthSessionReadOnly(ctx, account, source)
		}
		if err != nil {
			return nil, "", err
		}
		return session.APIClient(), session.Data.AccountDID, nil
	}

	passwordSession, err := m.store.GetPasswordSession(ctx, did)
	if err != nil {
		if errors.Is(err, secretstore.ErrNotFound) {
			return nil, "", ErrNotAuthenticated
		}
		return nil, "", err
	}
	persist := m.guardedPasswordPersist(source, passwordSession.RefreshToken, callerHoldsLock)
	client := atclient.ResumePasswordSession(*passwordSession, persist)
	client.Client = m.httpClient
	return client, passwordSession.AccountDID, nil
}

func (m *SessionManager) guardedPasswordPersist(source sessionSource, initialRefreshToken string, callerHoldsLock bool) func(context.Context, atclient.PasswordSessionData) {
	var (
		mu              sync.Mutex
		expectedRefresh = initialRefreshToken
	)
	return func(ctx context.Context, updated atclient.PasswordSessionData) {
		mu.Lock()
		defer mu.Unlock()

		if !callerHoldsLock {
			unlock, err := acquireResourceLocks(ctx, m.allStoreLockKeys()...)
			if err != nil {
				return
			}
			defer unlock()
		}

		var applied bool
		if source == sessionSourceInsecureFile {
			applied, _ = m.insecureStore.RefreshPasswordSession(expectedRefresh, updated)
		} else {
			applied, _ = m.store.RefreshPasswordSession(expectedRefresh, updated)
		}
		// Advance only after the new token is actually stored: after a failed
		// write the store still holds expectedRefresh, and the next rotation
		// must be able to replace it.
		if applied {
			expectedRefresh = updated.RefreshToken
		}
	}
}

func (m *SessionManager) storedSessionStatus(ctx context.Context) (Status, error) {
	var (
		out struct {
			DID    string `json:"did"`
			Handle string `json:"handle"`
		}
		did       syntax.DID
		pdsHost   string
		clientErr error
		getErr    error
	)

	// Resolve the active account under every store lock, run the session
	// probe, and release the locks before any optional ResolveHandle lookup.
	account, source, unlock, err := m.lockActiveAccount(ctx)
	if err != nil {
		if errors.Is(err, ErrNotAuthenticated) {
			m.mu.Lock()
			didStr := m.did.String()
			m.mu.Unlock()
			return Status{DID: didStr}, nil
		}
		m.mu.Lock()
		configured := m.did != ""
		didStr := m.did.String()
		m.mu.Unlock()
		return Status{Configured: configured, DID: didStr}, err
	}

	var client *atclient.APIClient
	client, did, clientErr = m.apiClientForAccountLocked(ctx, account, source, true)
	if clientErr == nil {
		pdsHost = strings.TrimRight(client.Host, "/")
		getErr = client.Get(ctx, syntax.NSID("com.atproto.server.getSession"), nil, &out)
	}
	unlock()

	if clientErr != nil {
		handle := account.Handle
		if handle == "" {
			handle = m.ResolveHandle(ctx, account.DID)
		}
		return Status{
			Configured: true,
			Method:     account.Method,
			DID:        account.DID,
			Handle:     handle,
		}, clientErr
	}

	handle := cmp.Or(out.Handle, account.Handle)
	if handle == "" {
		handle = m.ResolveHandle(ctx, did.String())
	}

	if getErr == nil {
		return Status{
			Configured:    true,
			Authenticated: true,
			Status:        SessionStatusActive,
			Method:        account.Method,
			DID:           did.String(),
			Handle:        handle,
			PDSHost:       pdsHost,
		}, nil
	}

	state := SessionStatusUnknown
	if isAuthError(getErr) {
		state = SessionStatusExpired
	} else {
		switch classifyIndigoRefreshError(getErr) {
		case indigoRefreshInvalidClient:
			return Status{
				Configured: true,
				Method:     account.Method,
				DID:        did.String(),
				Handle:     handle,
			}, fmt.Errorf("OAuth client identity does not match the stored session; run \"thimble auth login\" once to persist it: %w", getErr)
		case indigoRefreshExpired:
			state = SessionStatusExpired
		case indigoRefreshOther:
		}
	}
	return Status{
		Configured:    true,
		Authenticated: false,
		Status:        state,
		Method:        account.Method,
		DID:           did.String(),
		Handle:        handle,
		PDSHost:       pdsHost,
	}, nil
}

type indigoRefreshErrKind int

const (
	indigoRefreshOther indigoRefreshErrKind = iota
	indigoRefreshInvalidClient
	indigoRefreshExpired
)

// classifyIndigoRefreshError isolates Indigo's untyped OAuth token-refresh
// error strings in a single adapter.
func classifyIndigoRefreshError(err error) indigoRefreshErrKind {
	if err == nil {
		return indigoRefreshOther
	}
	msg := err.Error()
	if !strings.Contains(msg, "failed to refresh OAuth tokens") {
		return indigoRefreshOther
	}
	if strings.Contains(msg, "invalid_client_metadata") {
		return indigoRefreshInvalidClient
	}
	if strings.Contains(msg, "token refresh failed (HTTP 401):") || strings.Contains(msg, "invalid_grant") {
		return indigoRefreshExpired
	}
	return indigoRefreshOther
}

func (m *SessionManager) oauthAppForAccount(account Account, store oauth.ClientAuthStore) (*oauth.ClientApp, error) {
	var cfg oauth.ClientConfig
	switch {
	case account.ClientID != "":
		cfg = oauth.NewLocalhostConfig(account.CallbackURL, DefaultScopes())
		cfg.ClientID = account.ClientID
		cfg.UserAgent = "thimble"
	case account.CallbackURL != "":
		cfg = oauth.NewLocalhostConfig(account.CallbackURL, DefaultScopes())
		cfg.UserAgent = "thimble"
	default:
		return nil, errors.New("OAuth session is missing the login client identity; run \"thimble auth login\" once to persist it")
	}

	app := oauth.NewClientApp(&cfg, store)
	app.Client = m.httpClient
	app.Resolver.Client = m.httpClient
	app.Dir = m.directory
	return app, nil
}

func (m *SessionManager) resumeOAuthSessionReadOnly(ctx context.Context, account Account, source sessionSource) (*oauth.ClientSession, error) {
	return m.resumeOAuthSessionLocked(ctx, account, source, false)
}

func (m *SessionManager) resumeOAuthSessionLocked(
	ctx context.Context,
	account Account,
	source sessionSource,
	invalidateOnScopeMismatch bool,
) (*oauth.ClientSession, error) {
	did, err := syntax.ParseDID(account.DID)
	if err != nil {
		return nil, err
	}
	rawStore := m.oauthStore(source)
	if rawStore == nil {
		return nil, ErrNotAuthenticated
	}
	if source != sessionSourceInsecureFile {
		// The identity stored with the session wins over index metadata.
		account, err = m.store.ResolveOAuthClient(account)
		if err != nil {
			if errors.Is(err, secretstore.ErrNotFound) {
				return nil, ErrNotAuthenticated
			}
			return nil, err
		}
	}

	existing, err := rawStore.GetSession(ctx, did, "")
	if err != nil {
		if errors.Is(err, secretstore.ErrNotFound) {
			return nil, ErrNotAuthenticated
		}
		return nil, err
	}

	guarded := &guardedOAuthStore{
		mgr:             m,
		source:          source,
		inner:           rawStore,
		expectedRefresh: existing.RefreshToken,
		callerHoldsLock: invalidateOnScopeMismatch,
	}
	app, err := m.oauthAppForAccount(account, guarded)
	if err != nil {
		return nil, err
	}
	session, err := app.ResumeSession(ctx, did, "")
	if err != nil {
		if errors.Is(err, secretstore.ErrNotFound) {
			return nil, ErrNotAuthenticated
		}
		return nil, err
	}
	if err := checkOAuthScopes(account, session.Data.Scopes); err != nil {
		if invalidateOnScopeMismatch {
			if derr := rawStore.DeleteSession(ctx, did, ""); derr != nil {
				return nil, fmt.Errorf("%w; could not clear saved credentials: %w", err, derr)
			}
		}
		return nil, err
	}
	return session, nil
}

func (m *SessionManager) oauthStore(source sessionSource) oauth.ClientAuthStore {
	if source == sessionSourceInsecureFile {
		if m.insecureStore == nil {
			return nil
		}
		return m.insecureStore
	}
	if m.store == nil {
		return nil
	}
	return m.store
}

func (m *SessionManager) requestContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if m.httpClient == nil || m.httpClient.Timeout <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, m.httpClient.Timeout)
}

// guardedOAuthStore wraps a persistent oauth.ClientAuthStore so OAuth token
// refreshes serialize via resource locks and only update the session they loaded.
type guardedOAuthStore struct {
	mgr             *SessionManager
	source          sessionSource
	inner           oauth.ClientAuthStore
	callerHoldsLock bool

	mu              sync.Mutex
	expectedRefresh string
}

var _ oauth.ClientAuthStore = (*guardedOAuthStore)(nil)

func (g *guardedOAuthStore) GetSession(ctx context.Context, did syntax.DID, sessionID string) (*oauth.ClientSessionData, error) {
	return g.inner.GetSession(ctx, did, sessionID)
}

func (g *guardedOAuthStore) SaveSession(ctx context.Context, sess oauth.ClientSessionData) error {
	g.mu.Lock()
	defer g.mu.Unlock()

	if !g.callerHoldsLock {
		unlock, err := acquireResourceLocks(ctx, g.mgr.allStoreLockKeys()...)
		if err != nil {
			return err
		}
		defer unlock()
	}

	var (
		applied bool
		err     error
	)
	switch {
	case g.source == sessionSourceInsecureFile && g.mgr.insecureStore != nil:
		applied, err = g.mgr.insecureStore.RefreshSession(g.expectedRefresh, sess)
	case g.mgr.store != nil:
		applied, err = g.mgr.store.RefreshSession(g.expectedRefresh, sess)
	default:
		return errors.New("no credential store for OAuth refresh")
	}
	if applied {
		g.expectedRefresh = sess.RefreshToken
	}
	return err
}

func (g *guardedOAuthStore) DeleteSession(ctx context.Context, did syntax.DID, sessionID string) error {
	return g.inner.DeleteSession(ctx, did, sessionID)
}

func (g *guardedOAuthStore) GetAuthRequestInfo(ctx context.Context, state string) (*oauth.AuthRequestData, error) {
	return g.inner.GetAuthRequestInfo(ctx, state)
}

func (g *guardedOAuthStore) SaveAuthRequestInfo(ctx context.Context, info oauth.AuthRequestData) error {
	return g.inner.SaveAuthRequestInfo(ctx, info)
}

func (g *guardedOAuthStore) DeleteAuthRequestInfo(ctx context.Context, state string) error {
	return g.inner.DeleteAuthRequestInfo(ctx, state)
}

// stagingAuthStore is an in-memory oauth.ClientAuthStore used during one
// OAuthAttempt so Indigo's ProcessCallback never mutates persistent stores
// before scopes and identity are validated.
type stagingAuthStore struct {
	mu         sync.Mutex
	requests   map[string]oauth.AuthRequestData
	sessions   map[string]oauth.ClientSessionData
	lastReqKey string
}

var _ oauth.ClientAuthStore = (*stagingAuthStore)(nil)

func newStagingAuthStore() *stagingAuthStore {
	return &stagingAuthStore{
		requests: make(map[string]oauth.AuthRequestData),
		sessions: make(map[string]oauth.ClientSessionData),
	}
}

func (s *stagingAuthStore) latestState() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastReqKey
}

func (s *stagingAuthStore) clear() {
	s.mu.Lock()
	clear(s.requests)
	clear(s.sessions)
	s.lastReqKey = ""
	s.mu.Unlock()
}

func (s *stagingAuthStore) GetSession(_ context.Context, did syntax.DID, _ string) (*oauth.ClientSessionData, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.sessions[did.String()]
	if !ok {
		return nil, secretstore.ErrNotFound
	}
	return &sess, nil
}

func (s *stagingAuthStore) SaveSession(_ context.Context, sess oauth.ClientSessionData) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessions[sess.AccountDID.String()] = sess
	return nil
}

func (s *stagingAuthStore) DeleteSession(_ context.Context, did syntax.DID, _ string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.sessions, did.String())
	return nil
}

func (s *stagingAuthStore) GetAuthRequestInfo(_ context.Context, state string) (*oauth.AuthRequestData, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	info, ok := s.requests[state]
	if !ok {
		return nil, secretstore.ErrNotFound
	}
	return &info, nil
}

func (s *stagingAuthStore) SaveAuthRequestInfo(_ context.Context, info oauth.AuthRequestData) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests[info.State] = info
	s.lastReqKey = info.State
	return nil
}

func (s *stagingAuthStore) DeleteAuthRequestInfo(_ context.Context, state string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.requests, state)
	return nil
}
