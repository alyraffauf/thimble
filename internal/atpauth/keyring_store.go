package atpauth

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"

	"github.com/alyraffauf/thimble/internal/secretstore"
	"github.com/bluesky-social/indigo/atproto/atclient"
	"github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/syntax"
)

const (
	compressedSecretPrefix = "gzip:"
	// Reverse-DNS namespace dedicated to thimble so sessions never collide with tg.
	keyringService             = "io.github.alyraffauf.thimble"
	accountIndexKey            = "accounts:index"
	maxDecompressedSecretBytes = 512 * 1024
)

const (
	AuthMethodOAuth    = "oauth"
	AuthMethodPassword = "password"
)

const (
	SessionStatusActive  = "active"
	SessionStatusExpired = "expired"
	SessionStatusUnknown = "unknown"
)

// SecretBackend aliases the shared secret store interface so tests can inject
// an in-memory backend.
type SecretBackend = secretstore.Backend

// Account describes one stored ATProto account in the keyring or insecure file store.
type Account struct {
	DID    string `json:"did"`
	Handle string `json:"handle,omitempty"`
	Method string `json:"method"`
	// Loopback OAuth client identity from the login that minted this session.
	// Refresh must reuse these values: ATProto localhost client_id embeds the
	// redirect URI and scopes, and rebuilding NewLocalhostConfig("") causes
	// HTTP 400 invalid_client_metadata.
	CallbackURL string `json:"callbackUrl,omitempty"`
	ClientID    string `json:"clientId,omitempty"`
}

type accountIndex struct {
	ActiveDID string    `json:"activeDid,omitempty"`
	Accounts  []Account `json:"accounts"`
}

// KeyringStore implements oauth.ClientAuthStore and app-password session
// persistence on top of the OS keyring (mirroring tg/atproto/keyring_store.go).
type KeyringStore struct {
	backend     SecretBackend
	isOSBackend bool
	service     string

	mu sync.Mutex
}

var _ oauth.ClientAuthStore = (*KeyringStore)(nil)

// NewKeyringStore returns a KeyringStore backed by the OS keyring (or backend if non-nil).
func NewKeyringStore(backend SecretBackend) *KeyringStore {
	isOS := false
	if backend == nil {
		backend = secretstore.OSBackend{}
		isOS = true
	}
	return &KeyringStore{backend: backend, isOSBackend: isOS, service: keyringService}
}

func sessionKey(did string) string  { return "oauth:" + did }
func passwordKey(did string) string { return "password:" + did }

// oauthSecretVersion marks OAuth secrets that carry their loopback client
// identity. Secrets without "v" are legacy raw oauth.ClientSessionData.
const oauthSecretVersion = 2

// oauthSecretEnvelope stores an OAuth session together with the client
// identity that minted it, so a refresh can never pair a session with another
// login's client_id even if the account index write failed.
type oauthSecretEnvelope struct {
	V           int                     `json:"v"`
	Session     oauth.ClientSessionData `json:"session"`
	ClientID    string                  `json:"clientId,omitempty"`
	CallbackURL string                  `json:"callbackUrl,omitempty"`
}

func (e oauthSecretEnvelope) hasClientIdentity() bool {
	return e.ClientID != "" || e.CallbackURL != ""
}

// getOAuthSecretLocked reads an OAuth secret in either the versioned envelope
// or the legacy raw-session format.
func (s *KeyringStore) getOAuthSecretLocked(did string) (oauthSecretEnvelope, error) {
	key := sessionKey(did)
	data, err := s.getSecretBytes(key)
	if err != nil {
		return oauthSecretEnvelope{}, err
	}
	var probe struct {
		V int `json:"v"`
	}
	if err := json.Unmarshal(data, &probe); err != nil {
		return oauthSecretEnvelope{}, fmt.Errorf("decode secret %q: %w", key, err)
	}
	switch probe.V {
	case 0:
		var legacy oauth.ClientSessionData
		if err := json.Unmarshal(data, &legacy); err != nil {
			return oauthSecretEnvelope{}, fmt.Errorf("decode secret %q: %w", key, err)
		}
		return oauthSecretEnvelope{Session: legacy}, nil
	case oauthSecretVersion:
		var env oauthSecretEnvelope
		if err := json.Unmarshal(data, &env); err != nil {
			return oauthSecretEnvelope{}, fmt.Errorf("decode secret %q: %w", key, err)
		}
		return env, nil
	default:
		return oauthSecretEnvelope{}, fmt.Errorf("decode secret %q: unsupported version %d", key, probe.V)
	}
}

// saveOAuthSecretLocked writes session as a v2 envelope. When the new session
// carries no client identity of its own, it keeps the identity already stored
// with the secret, falling back to the index account's identity.
func (s *KeyringStore) saveOAuthSecretLocked(session oauth.ClientSessionData, clientID, callbackURL string, fallback Account) error {
	did := session.AccountDID.String()
	if clientID == "" && callbackURL == "" {
		if current, err := s.getOAuthSecretLocked(did); err == nil && current.hasClientIdentity() {
			clientID, callbackURL = current.ClientID, current.CallbackURL
		} else if err != nil && !errors.Is(err, secretstore.ErrNotFound) {
			return err
		} else {
			clientID, callbackURL = fallback.ClientID, fallback.CallbackURL
		}
	}
	return s.saveSecret(sessionKey(did), oauthSecretEnvelope{
		V:           oauthSecretVersion,
		Session:     session,
		ClientID:    clientID,
		CallbackURL: callbackURL,
	})
}

// ResolveOAuthClient returns account with the OAuth client identity stored
// alongside its session, which takes precedence over the index metadata.
// Legacy secrets without an identity keep the index values.
func (s *KeyringStore) ResolveOAuthClient(account Account) (Account, error) {
	if account.Method != AuthMethodOAuth {
		return account, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	env, err := s.getOAuthSecretLocked(account.DID)
	if err != nil {
		return Account{}, err
	}
	if env.hasClientIdentity() {
		account.ClientID = env.ClientID
		account.CallbackURL = env.CallbackURL
	}
	return account, nil
}

func (s *KeyringStore) getSecret(key string, target any) error {
	decoded, err := s.getSecretBytes(key)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(decoded, target); err != nil {
		return fmt.Errorf("decode secret %q: %w", key, err)
	}
	return nil
}

// getSecretBytes returns the stored JSON for key, transparently inflating
// compressed values.
func (s *KeyringStore) getSecretBytes(key string) ([]byte, error) {
	data, err := s.backend.Get(s.service, key)
	if err != nil {
		return nil, err
	}
	decoded := []byte(data)
	if strings.HasPrefix(data, compressedSecretPrefix) {
		compressed, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(data, compressedSecretPrefix))
		if err != nil {
			return nil, fmt.Errorf("decode compressed secret %q: %w", key, err)
		}
		reader, err := gzip.NewReader(bytes.NewReader(compressed))
		if err != nil {
			return nil, fmt.Errorf("open compressed secret %q: %w", key, err)
		}
		decoded, err = io.ReadAll(io.LimitReader(reader, maxDecompressedSecretBytes+1))
		closeErr := reader.Close()
		if err != nil {
			return nil, fmt.Errorf("read compressed secret %q: %w", key, err)
		}
		if closeErr != nil {
			return nil, fmt.Errorf("close compressed secret %q: %w", key, closeErr)
		}
		if len(decoded) > maxDecompressedSecretBytes {
			return nil, fmt.Errorf("decompressed secret %q exceeds %d bytes", key, maxDecompressedSecretBytes)
		}
	}
	return decoded, nil
}

// saveSecret refuses values whose JSON exceeds what getSecret will read back,
// so a successful write can never leave an unreadable secret behind.
func (s *KeyringStore) saveSecret(key string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("marshal value: %w", err)
	}
	if len(data) > maxDecompressedSecretBytes {
		return fmt.Errorf("secret %q is %d bytes, limit %d: %w", key, len(data), maxDecompressedSecretBytes, errCredentialsTooLarge)
	}
	if len(data) > 1024 {
		var compressed bytes.Buffer
		writer := gzip.NewWriter(&compressed)
		if _, err := writer.Write(data); err != nil {
			return fmt.Errorf("compress value: %w", err)
		}
		if err := writer.Close(); err != nil {
			return fmt.Errorf("finish compressed value: %w", err)
		}
		data = []byte(compressedSecretPrefix + base64.StdEncoding.EncodeToString(compressed.Bytes()))
	}
	return s.backend.Set(s.service, key, string(data))
}

func (s *KeyringStore) deleteSecret(key string) error {
	err := s.backend.Delete(s.service, key)
	if err != nil && !errors.Is(err, secretstore.ErrNotFound) {
		return err
	}
	return nil
}

func (s *KeyringStore) loadIndexLocked() (accountIndex, error) {
	var index accountIndex
	err := s.getSecret(accountIndexKey, &index)
	if err == nil {
		return index, nil
	}
	if errors.Is(err, secretstore.ErrNotFound) {
		return accountIndex{Accounts: []Account{}}, nil
	}
	return accountIndex{}, err
}

func (s *KeyringStore) saveIndexLocked(index accountIndex) error {
	return s.saveSecret(accountIndexKey, index)
}

func (s *KeyringStore) upsertAccountLocked(index *accountIndex, account Account) {
	for i := range index.Accounts {
		if index.Accounts[i].DID == account.DID {
			if account.Handle == "" {
				account.Handle = index.Accounts[i].Handle
			}
			if account.CallbackURL == "" {
				account.CallbackURL = index.Accounts[i].CallbackURL
			}
			if account.ClientID == "" {
				account.ClientID = index.Accounts[i].ClientID
			}
			index.Accounts[i] = account
			return
		}
	}
	index.Accounts = append(index.Accounts, account)
	if index.ActiveDID == "" {
		index.ActiveDID = account.DID
	}
}

func (s *KeyringStore) removeAccountLocked(index *accountIndex, did, method string) {
	index.Accounts = slices.DeleteFunc(index.Accounts, func(a Account) bool {
		return a.DID == did && a.Method == method
	})
	if index.ActiveDID == did && len(index.Accounts) > 0 {
		index.ActiveDID = index.Accounts[0].DID
	} else if len(index.Accounts) == 0 {
		index.ActiveDID = ""
	}
}

func findAccount(index accountIndex, selector string) (Account, error) {
	if selector == "" {
		selector = index.ActiveDID
	}
	for _, account := range index.Accounts {
		if account.DID == selector || strings.EqualFold(account.Handle, selector) {
			return account, nil
		}
	}
	return Account{}, secretstore.ErrNotFound
}

func (s *KeyringStore) Accounts() ([]Account, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	index, err := s.loadIndexLocked()
	if err != nil {
		return nil, "", err
	}
	return slices.Clone(index.Accounts), index.ActiveDID, nil
}

func (s *KeyringStore) Account(selector string) (Account, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	index, err := s.loadIndexLocked()
	if err != nil {
		return Account{}, err
	}
	return findAccount(index, selector)
}

func (s *KeyringStore) SelectAccount(selector string) (Account, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	index, err := s.loadIndexLocked()
	if err != nil {
		return Account{}, err
	}
	account, err := findAccount(index, selector)
	if err != nil {
		return Account{}, err
	}
	switch account.Method {
	case AuthMethodOAuth:
		if _, err := s.getOAuthSecretLocked(account.DID); err != nil {
			return Account{}, err
		}
	case AuthMethodPassword:
		var session atclient.PasswordSessionData
		if err := s.getSecret(passwordKey(account.DID), &session); err != nil {
			return Account{}, err
		}
	default:
		return Account{}, fmt.Errorf("unsupported auth method %q", account.Method)
	}
	index.ActiveDID = account.DID
	return account, s.saveIndexLocked(index)
}

func (s *KeyringStore) SetAccountHandle(did, handle string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	index, err := s.loadIndexLocked()
	if err != nil {
		return err
	}
	for i := range index.Accounts {
		if index.Accounts[i].DID == did {
			index.Accounts[i].Handle = handle
			return s.saveIndexLocked(index)
		}
	}
	return secretstore.ErrNotFound
}

// SetAccountOAuthClient updates the index metadata only. For accounts whose
// secret is a v2 envelope, ResolveOAuthClient prefers the identity stored with
// the session; the index values apply to legacy secrets.
func (s *KeyringStore) SetAccountOAuthClient(did, callbackURL, clientID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	index, err := s.loadIndexLocked()
	if err != nil {
		return err
	}
	for i := range index.Accounts {
		if index.Accounts[i].DID == did {
			index.Accounts[i].CallbackURL = callbackURL
			index.Accounts[i].ClientID = clientID
			return s.saveIndexLocked(index)
		}
	}
	return secretstore.ErrNotFound
}

// SaveOAuthLogin atomically commits a validated OAuth session alongside its
// handle, loopback client identity, and active selection.
func (s *KeyringStore) SaveOAuthLogin(_ context.Context, session oauth.ClientSessionData, handle, callbackURL, clientID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	index, err := s.loadIndexLocked()
	if err != nil {
		return err
	}
	did := session.AccountDID.String()
	// The client identity travels inside the secret, so a failed index write
	// below cannot pair this session with a previous login's client_id.
	if err := s.saveSecret(sessionKey(did), oauthSecretEnvelope{
		V:           oauthSecretVersion,
		Session:     session,
		ClientID:    clientID,
		CallbackURL: callbackURL,
	}); err != nil {
		return err
	}
	s.upsertAccountLocked(&index, Account{
		DID:         did,
		Handle:      handle,
		Method:      AuthMethodOAuth,
		CallbackURL: callbackURL,
		ClientID:    clientID,
	})
	index.ActiveDID = did
	if err := s.saveIndexLocked(index); err != nil {
		return err
	}
	return s.deleteSecret(passwordKey(did))
}

// SavePasswordLogin commits an app-password session with its handle and marks it active.
func (s *KeyringStore) SavePasswordLogin(_ context.Context, session atclient.PasswordSessionData, handle string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	index, err := s.loadIndexLocked()
	if err != nil {
		return err
	}
	did := session.AccountDID.String()
	if err := s.saveSecret(passwordKey(did), session); err != nil {
		return err
	}
	s.upsertAccountLocked(&index, Account{
		DID:    did,
		Handle: handle,
		Method: AuthMethodPassword,
	})
	index.ActiveDID = did
	if err := s.saveIndexLocked(index); err != nil {
		return err
	}
	return s.deleteSecret(sessionKey(did))
}

func (s *KeyringStore) GetSession(_ context.Context, did syntax.DID, _ string) (*oauth.ClientSessionData, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	index, err := s.loadIndexLocked()
	if err != nil {
		return nil, err
	}
	account, err := findAccount(index, did.String())
	if err != nil || account.Method != AuthMethodOAuth {
		return nil, secretstore.ErrNotFound
	}
	env, err := s.getOAuthSecretLocked(account.DID)
	if err != nil {
		return nil, err
	}
	return &env.Session, nil
}

func (s *KeyringStore) SaveSession(_ context.Context, session oauth.ClientSessionData) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	index, err := s.loadIndexLocked()
	if err != nil {
		return err
	}
	did := session.AccountDID.String()
	existing, _ := findAccount(index, did)
	if err := s.saveOAuthSecretLocked(session, "", "", existing); err != nil {
		return err
	}
	s.upsertAccountLocked(&index, Account{DID: did, Method: AuthMethodOAuth})
	if err := s.saveIndexLocked(index); err != nil {
		return err
	}
	return s.deleteSecret(passwordKey(did))
}

// RefreshSession updates an existing OAuth session only if the stored account
// is still OAuth for the same DID and still matches expectedRefreshToken.
// applied is false with a nil error only when the account or its secret is
// gone or the stored refresh token no longer matches; backend failures are
// returned so callers keep their expected token.
func (s *KeyringStore) RefreshSession(expectedRefreshToken string, updated oauth.ClientSessionData) (applied bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	index, err := s.loadIndexLocked()
	if err != nil {
		return false, err
	}
	did := updated.AccountDID.String()
	account, err := findAccount(index, did)
	if err != nil || account.Method != AuthMethodOAuth {
		return false, nil
	}
	clientID, callbackURL := account.ClientID, account.CallbackURL
	current, err := s.getOAuthSecretLocked(did)
	switch {
	case errors.Is(err, secretstore.ErrNotFound):
		if expectedRefreshToken != "" {
			return false, nil
		}
	case err != nil:
		return false, err
	default:
		if expectedRefreshToken != "" && current.Session.RefreshToken != expectedRefreshToken {
			return false, nil
		}
		if current.hasClientIdentity() {
			clientID, callbackURL = current.ClientID, current.CallbackURL
		}
	}
	if err := s.saveSecret(sessionKey(did), oauthSecretEnvelope{
		V:           oauthSecretVersion,
		Session:     updated,
		ClientID:    clientID,
		CallbackURL: callbackURL,
	}); err != nil {
		return false, err
	}
	return true, nil
}

func (s *KeyringStore) DeleteSession(_ context.Context, did syntax.DID, _ string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	index, err := s.loadIndexLocked()
	if err != nil {
		return err
	}
	account, err := findAccount(index, did.String())
	if err != nil || account.Method != AuthMethodOAuth {
		return nil
	}
	// Unlist the account before deleting its secret: a failure in between
	// leaves an unreachable secret, never a listed account without one.
	s.removeAccountLocked(&index, account.DID, AuthMethodOAuth)
	if err := s.saveIndexLocked(index); err != nil {
		return err
	}
	return s.deleteSecret(sessionKey(account.DID))
}

func (s *KeyringStore) GetPasswordSession(_ context.Context, did syntax.DID) (*atclient.PasswordSessionData, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	index, err := s.loadIndexLocked()
	if err != nil {
		return nil, err
	}
	account, err := findAccount(index, did.String())
	if err != nil || account.Method != AuthMethodPassword {
		return nil, secretstore.ErrNotFound
	}
	var session atclient.PasswordSessionData
	if err := s.getSecret(passwordKey(account.DID), &session); err != nil {
		return nil, err
	}
	return &session, nil
}

func (s *KeyringStore) SavePasswordSession(_ context.Context, session atclient.PasswordSessionData) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	index, err := s.loadIndexLocked()
	if err != nil {
		return err
	}
	did := session.AccountDID.String()
	if err := s.saveSecret(passwordKey(did), session); err != nil {
		return err
	}
	s.upsertAccountLocked(&index, Account{DID: did, Method: AuthMethodPassword})
	if err := s.saveIndexLocked(index); err != nil {
		return err
	}
	return s.deleteSecret(sessionKey(did))
}

// RefreshPasswordSession updates a stored password session only if the stored
// account is still password-authenticated for the same DID and matches
// expectedRefreshToken. It reports applied like RefreshSession.
func (s *KeyringStore) RefreshPasswordSession(expectedRefreshToken string, updated atclient.PasswordSessionData) (applied bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	index, err := s.loadIndexLocked()
	if err != nil {
		return false, err
	}
	did := updated.AccountDID.String()
	account, err := findAccount(index, did)
	if err != nil || account.Method != AuthMethodPassword {
		return false, nil
	}
	if expectedRefreshToken != "" {
		var current atclient.PasswordSessionData
		if err := s.getSecret(passwordKey(did), &current); err != nil {
			if errors.Is(err, secretstore.ErrNotFound) {
				return false, nil
			}
			return false, err
		}
		if current.RefreshToken != expectedRefreshToken {
			return false, nil
		}
	}
	if err := s.saveSecret(passwordKey(did), updated); err != nil {
		return false, err
	}
	return true, nil
}

func (s *KeyringStore) DeletePasswordSession(_ context.Context, did syntax.DID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	index, err := s.loadIndexLocked()
	if err != nil {
		return err
	}
	account, err := findAccount(index, did.String())
	if err != nil || account.Method != AuthMethodPassword {
		return nil
	}
	s.removeAccountLocked(&index, account.DID, AuthMethodPassword)
	if err := s.saveIndexLocked(index); err != nil {
		return err
	}
	return s.deleteSecret(passwordKey(account.DID))
}

func (s *KeyringStore) GetAuthRequestInfo(_ context.Context, _ string) (*oauth.AuthRequestData, error) {
	return nil, secretstore.ErrNotFound
}

func (s *KeyringStore) SaveAuthRequestInfo(_ context.Context, _ oauth.AuthRequestData) error {
	return errors.New("KeyringStore does not persist in-flight OAuth auth requests")
}

func (s *KeyringStore) DeleteAuthRequestInfo(_ context.Context, _ string) error {
	return nil
}
