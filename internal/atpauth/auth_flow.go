package atpauth

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/bluesky-social/indigo/atproto/atclient"
	"github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/zalando/go-keyring"
)

// SetCallbackURL configures the loopback redirect URI (including the ephemeral
// port bound per RFC 8252) for the next OAuth login.
func (m *SessionManager) SetCallbackURL(callbackURL string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	updated := oauth.NewLocalhostConfig(callbackURL, DefaultScopes)
	updated.UserAgent = m.app.Config.UserAgent
	*m.app.Config = updated
}

// LoginWithPassword authenticates with an ATProto app password and persists the
// session in the OS keyring (or <StateDir>/credentials.json when useInsecureFileStore is true).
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

	savePasswordSession := func(data atclient.PasswordSessionData) error {
		if useInsecureFileStore {
			return m.insecureStore.SavePasswordSession(identifier, data)
		}
		return m.store.SavePasswordSession(context.Background(), data)
	}
	persist := func(_ context.Context, data atclient.PasswordSessionData) {
		_ = savePasswordSession(data)
	}
	client, err := atclient.LoginWithPassword(reqCtx, m.directory, parsedIdentifier, password, "", persist)
	if err != nil {
		return err
	}
	passwordAuth, ok := client.Auth.(*atclient.PasswordAuth)
	if !ok {
		return errors.New("password login returned an unexpected auth type")
	}
	client.Client = m.httpClient
	if err := savePasswordSession(passwordAuth.Session); err != nil {
		return err
	}
	did := passwordAuth.Session.AccountDID.String()
	if !useInsecureFileStore {
		if err := m.store.SetAccountHandle(did, identifier); err != nil {
			return err
		}
	}
	_, err = m.SelectAccount(did)
	return err
}

// StartLogin initiates a loopback ATProto OAuth flow and returns the browser
// authorization URL. SetCallbackURL must be called first.
func (m *SessionManager) StartLogin(ctx context.Context, identifier string, useInsecureFileStore bool) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if useInsecureFileStore {
		if m.insecureStore == nil {
			return "", errors.New("insecure credential storage is unavailable")
		}
		m.app.Store = m.insecureStore
	} else {
		if m.store == nil {
			return "", fmt.Errorf("OAuth login requires an OS keyring; run \"thimble auth login %s --insecure\" to store credentials in plaintext", identifier)
		}
		if _, _, err := m.store.Accounts(); err != nil && !errors.Is(err, keyring.ErrNotFound) {
			return "", fmt.Errorf("OAuth login requires an OS keyring: %w; enable a Secret Service provider or run \"thimble auth login %s --insecure\" to store credentials in plaintext", err, identifier)
		}
		m.app.Store = m.store
	}
	loginURL, err := m.app.StartAuthFlow(ctx, identifier)
	if err != nil {
		return "", err
	}
	if !useInsecureFileStore {
		if err := m.store.verifyPendingAuthRequest(); err != nil {
			return "", fmt.Errorf("could not store OAuth login request in the OS keyring: %w; run \"thimble auth login %s --insecure\" to store credentials in plaintext", err, identifier)
		}
	}
	m.pendingIdentifier = identifier
	return loginURL, nil
}

// FinishLogin exchanges the OAuth callback query parameters for tokens, checks
// granted scopes against DefaultScopes, and persists the loopback client identity.
func (m *SessionManager) FinishLogin(ctx context.Context, query url.Values) error {
	m.mu.Lock()
	app := m.app
	pendingHandle := m.pendingIdentifier
	m.pendingIdentifier = ""
	callbackURL := app.Config.CallbackURL
	clientID := app.Config.ClientID
	usedInsecure := app.Store == m.insecureStore
	m.mu.Unlock()

	session, err := app.ProcessCallback(ctx, query)
	if err != nil {
		return err
	}
	handle := pendingHandle
	if handle == "" {
		handle = session.AccountDID.String()
	}
	did := session.AccountDID.String()
	if err := validateOAuthScopes(ctx, Account{DID: did, Handle: handle}, session.Scopes, app.Store); err != nil {
		return err
	}
	if usedInsecure {
		if err := m.insecureStore.finishOAuthLogin(handle, callbackURL, clientID); err != nil {
			return err
		}
		m.SetAccount(did)
		return nil
	}
	if err := m.store.SetAccountHandle(did, handle); err != nil {
		return err
	}
	if err := m.store.SetAccountOAuthClient(did, callbackURL, clientID); err != nil {
		return err
	}
	_, err = m.SelectAccount(did)
	return err
}

// CancelLogin removes any abandoned OAuth auth request written by StartLogin.
func (m *SessionManager) CancelLogin() {
	m.mu.Lock()
	m.pendingIdentifier = ""
	m.mu.Unlock()
	if m.insecureStore != nil {
		m.insecureStore.cancelLogin()
	}
	if m.store != nil {
		_ = m.store.DeletePendingAuthRequest()
	}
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
		session, err := m.resumeOAuthSession(ctx, account, source)
		if err != nil {
			return "", err
		}
		return session.Data.AccountDID, nil
	}
	passwordSession, err := m.store.GetPasswordSession(ctx, did)
	if err != nil {
		if errors.Is(err, keyring.ErrNotFound) {
			return "", ErrNotAuthenticated
		}
		return "", err
	}
	return passwordSession.AccountDID, nil
}

// CurrentSession returns the active OAuth ClientSession, or ErrNotAuthenticated
// when the active account uses an app password or no account is logged in.
func (m *SessionManager) CurrentSession(ctx context.Context) (*oauth.ClientSession, error) {
	if m.hasConfigPassword() {
		return nil, ErrNotAuthenticated
	}
	account, source, err := m.activeAccount()
	if err != nil {
		return nil, err
	}
	if account.Method != AuthMethodOAuth {
		return nil, ErrNotAuthenticated
	}
	return m.resumeOAuthSession(ctx, account, source)
}

// OAuthSessionHasScope reports whether the active OAuth session grants scope.
// isOAuth is false for app-password and missing sessions.
func (m *SessionManager) OAuthSessionHasScope(ctx context.Context, scope string) (hasScope, isOAuth bool, err error) {
	session, err := m.CurrentSession(ctx)
	if errors.Is(err, ErrNotAuthenticated) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	return hasOAuthScopes(session.Data.Scopes, []string{scope}), true, nil
}

// AccessToken returns the active session's current access token across OAuth,
// stored app-password, and headless config app-password sessions.
func (m *SessionManager) AccessToken(ctx context.Context) (string, error) {
	if m.hasConfigPassword() {
		client, _, _, err := m.ensureClient(ctx, false, 0)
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

	unlock, err := acquireAuthLock(ctx, m.authLockPath())
	if err != nil {
		return "", err
	}
	defer unlock()

	session, err := m.CurrentSession(ctx)
	if err == nil {
		token, _ := session.GetHostAccessData()
		if token == "" {
			return "", errors.New("current session has no access token")
		}
		return token, nil
	}
	if !errors.Is(err, ErrNotAuthenticated) {
		return "", fmt.Errorf("resume OAuth session: %w", err)
	}

	client, _, err := m.APIClient(ctx)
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

// APIClient returns an authenticated ATProto API client and account DID for the
// active stored session (OAuth or app password, keyring or insecure file).
func (m *SessionManager) APIClient(ctx context.Context) (*atclient.APIClient, syntax.DID, error) {
	account, source, err := m.activeAccount()
	if err != nil {
		return nil, "", err
	}
	if source == sessionSourceInsecureFile && account.Method == AuthMethodPassword {
		session, _, err := m.insecureStore.GetPasswordSession()
		if err != nil {
			if errors.Is(err, keyring.ErrNotFound) {
				return nil, "", ErrNotAuthenticated
			}
			return nil, "", err
		}
		persist := func(_ context.Context, data atclient.PasswordSessionData) {
			_ = m.insecureStore.SavePasswordSession(account.Handle, data)
		}
		client := atclient.ResumePasswordSession(*session, persist)
		client.Client = m.httpClient
		return client, session.AccountDID, nil
	}
	did, err := syntax.ParseDID(account.DID)
	if err != nil {
		return nil, "", err
	}
	if account.Method == AuthMethodOAuth {
		session, err := m.resumeOAuthSession(ctx, account, source)
		if err != nil {
			return nil, "", err
		}
		return session.APIClient(), session.Data.AccountDID, nil
	}
	passwordSession, err := m.store.GetPasswordSession(ctx, did)
	if err != nil {
		if errors.Is(err, keyring.ErrNotFound) {
			return nil, "", ErrNotAuthenticated
		}
		return nil, "", err
	}
	persist := func(_ context.Context, data atclient.PasswordSessionData) {
		_ = m.store.SavePasswordSession(context.Background(), data)
	}
	client := atclient.ResumePasswordSession(*passwordSession, persist)
	client.Client = m.httpClient
	return client, passwordSession.AccountDID, nil
}

func (m *SessionManager) storedSessionStatus(ctx context.Context) (Status, error) {
	unlock, err := acquireAuthLock(ctx, m.authLockPath())
	if err != nil {
		return Status{}, err
	}
	defer unlock()

	account, _, err := m.activeAccount()
	if err != nil {
		if errors.Is(err, ErrNotAuthenticated) {
			return Status{DID: m.did.String()}, nil
		}
		return Status{Configured: m.did != "", DID: m.did.String()}, err
	}
	client, did, err := m.APIClient(ctx)
	if err != nil {
		return Status{
			Configured: true,
			Method:     account.Method,
			DID:        account.DID,
			Handle:     cmp.Or(m.ResolveHandle(ctx, account.DID), account.Handle),
		}, err
	}
	var out struct {
		DID    string `json:"did"`
		Handle string `json:"handle"`
	}
	err = client.Get(ctx, syntax.NSID("com.atproto.server.getSession"), nil, &out)
	handle := cmp.Or(out.Handle, m.ResolveHandle(ctx, did.String()), account.Handle)
	if err == nil {
		return Status{
			Configured:    true,
			Authenticated: true,
			Status:        SessionStatusActive,
			Method:        account.Method,
			DID:           did.String(),
			Handle:        handle,
			PDSHost:       strings.TrimRight(client.Host, "/"),
		}, nil
	}
	state := SessionStatusUnknown
	if isAuthError(err) {
		state = SessionStatusExpired
	} else if strings.Contains(err.Error(), "failed to refresh OAuth tokens") {
		if strings.Contains(err.Error(), "invalid_client_metadata") {
			return Status{
				Configured: true,
				Method:     account.Method,
				DID:        did.String(),
				Handle:     handle,
			}, fmt.Errorf("OAuth client identity does not match the stored session; run \"thimble auth login\" once to persist it: %w", err)
		}
		if strings.Contains(err.Error(), "token refresh failed (HTTP 401):") || strings.Contains(err.Error(), "invalid_grant") {
			state = SessionStatusExpired
		}
	}
	return Status{
		Configured:    true,
		Authenticated: false,
		Status:        state,
		Method:        account.Method,
		DID:           did.String(),
		Handle:        handle,
		PDSHost:       strings.TrimRight(client.Host, "/"),
	}, nil
}

func (m *SessionManager) oauthAppForAccount(account Account, source sessionSource) (*oauth.ClientApp, error) {
	m.mu.Lock()
	cfg := *m.app.Config
	app := *m.app
	m.mu.Unlock()

	switch {
	case account.ClientID != "":
		cfg.ClientID = account.ClientID
		if account.CallbackURL != "" {
			cfg.CallbackURL = account.CallbackURL
		}
	case account.CallbackURL != "":
		rebuilt := oauth.NewLocalhostConfig(account.CallbackURL, DefaultScopes)
		rebuilt.UserAgent = cfg.UserAgent
		cfg = rebuilt
	case cfg.CallbackURL == "" || cfg.ClientID == "":
		return nil, errors.New("OAuth session is missing the login client identity; run \"thimble auth login\" once to persist it")
	}

	app.Config = &cfg
	app.Store = m.oauthStore(source)
	return &app, nil
}

func (m *SessionManager) resumeOAuthSession(ctx context.Context, account Account, source sessionSource) (*oauth.ClientSession, error) {
	did, err := syntax.ParseDID(account.DID)
	if err != nil {
		return nil, err
	}
	app, err := m.oauthAppForAccount(account, source)
	if err != nil {
		return nil, err
	}
	session, err := app.ResumeSession(ctx, did, "")
	if err != nil {
		if errors.Is(err, keyring.ErrNotFound) {
			return nil, ErrNotAuthenticated
		}
		return nil, err
	}
	if err := validateOAuthScopes(ctx, account, session.Data.Scopes, app.Store); err != nil {
		return nil, err
	}
	return session, nil
}

func (m *SessionManager) oauthStore(source sessionSource) oauth.ClientAuthStore {
	if source == sessionSourceInsecureFile {
		return m.insecureStore
	}
	return m.store
}

func (m *SessionManager) requestContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if m.httpClient == nil || m.httpClient.Timeout <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, m.httpClient.Timeout)
}
