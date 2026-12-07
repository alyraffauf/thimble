package atpauth

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/alyraffauf/thimble/internal/secretstore"
	"github.com/bluesky-social/indigo/atproto/atclient"
	"github.com/bluesky-social/indigo/atproto/syntax"
)

type sessionSource int

const (
	sessionSourceAny sessionSource = iota
	sessionSourceKeyring
	sessionSourceInsecureFile
)

// SetAccount selects a specific account DID or handle for subsequent operations.
func (m *SessionManager) SetAccount(selector string) {
	m.setSelection(selector, sessionSourceAny)
}

func (m *SessionManager) setSelection(selector string, source sessionSource) {
	m.mu.Lock()
	m.selector = strings.TrimSpace(selector)
	m.selectorSource = source
	m.mu.Unlock()
}

// Accounts lists stored accounts across the OS keyring and insecure file store.
func (m *SessionManager) Accounts() ([]Account, string, error) {
	var (
		accounts   []Account
		activeDID  string
		keyringErr error
	)
	if m.store != nil {
		accounts, activeDID, keyringErr = m.store.Accounts()
	}
	fileAccount, hasFileAccount, fileActive, err := m.findInsecureFileAccount()
	if err != nil {
		return nil, "", err
	}
	if hasFileAccount {
		accounts = append(accounts, fileAccount)
		if activeDID == "" || fileActive {
			activeDID = fileAccount.DID
		}
	}
	if keyringErr != nil && !errors.Is(keyringErr, secretstore.ErrNotFound) && !hasFileAccount {
		return nil, "", keyringErr
	}
	return accounts, activeDID, nil
}

// SelectAccount marks the stored account matching selector (DID or handle) active.
func (m *SessionManager) SelectAccount(ctx context.Context, selector string) (Account, error) {
	unlock, err := acquireResourceLocks(ctx, m.allStoreLockKeys()...)
	if err != nil {
		return Account{}, err
	}
	defer unlock()

	var keyringErr error
	if m.store != nil {
		account, err := m.store.SelectAccount(selector)
		if err == nil {
			if m.insecureStore != nil {
				if err := m.insecureStore.setActive(false); err != nil {
					return Account{}, err
				}
			}
			m.setSelection(account.DID, sessionSourceKeyring)
			return account, nil
		}
		keyringErr = err
	}
	fileAccount, hasFileAccount, _, fileErr := m.findInsecureFileAccount()
	if fileErr != nil {
		return Account{}, fileErr
	}
	if hasFileAccount && selectorMatches(selector, fileAccount) {
		if err := m.insecureStore.setActive(true); err != nil {
			return Account{}, err
		}
		m.setSelection(fileAccount.DID, sessionSourceInsecureFile)
		return fileAccount, nil
	}
	if keyringErr != nil && !errors.Is(keyringErr, secretstore.ErrNotFound) {
		return Account{}, keyringErr
	}
	return Account{}, ErrNotAuthenticated
}

// Logout revokes (best-effort) and deletes credentials for the active stored account.
func (m *SessionManager) Logout(ctx context.Context) error {
	unlock, err := acquireResourceLocks(ctx, m.allStoreLockKeys()...)
	if err != nil {
		return err
	}
	defer unlock()

	account, source, err := m.activeAccount()
	if err != nil {
		return err
	}
	return m.logoutAccountLocked(ctx, account, source)
}

func (m *SessionManager) logoutAccountLocked(ctx context.Context, account Account, source sessionSource) error {
	if source == sessionSourceInsecureFile {
		return m.logoutFileLocked(ctx)
	}
	did, err := syntax.ParseDID(account.DID)
	if err != nil {
		return err
	}
	switch account.Method {
	case AuthMethodOAuth:
		if resolved, err := m.store.ResolveOAuthClient(account); err == nil {
			if app, err := m.oauthAppForAccount(resolved, m.store); err == nil {
				_ = app.Logout(ctx, did, "")
			}
		}
		if err := m.store.DeleteSession(ctx, did, ""); err != nil {
			return fmt.Errorf("clear local session: %w", err)
		}
	case AuthMethodPassword:
		passwordSession, err := m.store.GetPasswordSession(ctx, did)
		if err != nil && !errors.Is(err, secretstore.ErrNotFound) {
			return err
		}
		if passwordSession != nil {
			client := atclient.ResumePasswordSession(*passwordSession, nil)
			client.Client = m.httpClient
			if passwordAuth, ok := client.Auth.(*atclient.PasswordAuth); ok {
				_ = passwordAuth.Logout(ctx, client.Client)
			}
		}
		if err := m.store.DeletePasswordSession(ctx, did); err != nil {
			return fmt.Errorf("clear local session: %w", err)
		}
	default:
		return fmt.Errorf("unsupported auth method %q", account.Method)
	}
	return nil
}

// LogoutAll revokes (best-effort) and clears all stored accounts across both
// stores independently without mutating the manager's selector. Returns
// ErrNotAuthenticated only when both stores are confirmed empty with no errors.
func (m *SessionManager) LogoutAll(ctx context.Context) error {
	unlock, err := acquireResourceLocks(ctx, m.allStoreLockKeys()...)
	if err != nil {
		return err
	}
	defer unlock()

	var (
		keyringAccounts []Account
		keyringErr      error
	)
	if m.store != nil {
		keyringAccounts, _, keyringErr = m.store.Accounts()
		if errors.Is(keyringErr, secretstore.ErrNotFound) {
			keyringErr = nil
		}
	}

	_, hasFileAccount, _, fileErr := m.findInsecureFileAccount()
	// A corrupt credentials file (or a quarantined copy) is still plaintext
	// credential material, so logging out of everything deletes it.
	hasCorruptFile := errors.Is(fileErr, errCredentialsCorrupt)
	if hasCorruptFile {
		fileErr = nil
	}
	var quarantined []string
	if m.insecureStore != nil {
		var qerr error
		quarantined, qerr = m.insecureStore.quarantinedFiles()
		fileErr = errors.Join(fileErr, qerr)
	}

	if len(keyringAccounts) == 0 && !hasFileAccount && !hasCorruptFile && len(quarantined) == 0 &&
		keyringErr == nil && fileErr == nil {
		return ErrNotAuthenticated
	}

	var errs []error
	if keyringErr != nil {
		errs = append(errs, fmt.Errorf("list keyring accounts: %w", keyringErr))
	}
	if fileErr != nil {
		errs = append(errs, fmt.Errorf("read credentials file: %w", fileErr))
	}
	for _, account := range keyringAccounts {
		if err := m.logoutAccountLocked(ctx, account, sessionSourceKeyring); err != nil {
			errs = append(errs, fmt.Errorf("logout %s: %w", account.DID, err))
		}
	}
	if hasFileAccount {
		if err := m.logoutFileLocked(ctx); err != nil {
			errs = append(errs, fmt.Errorf("logout file session: %w", err))
		}
	}
	if hasCorruptFile || len(quarantined) > 0 {
		if _, err := m.insecureStore.removeCorrupt(); err != nil {
			errs = append(errs, fmt.Errorf("remove corrupt credentials file: %w", err))
		}
	}
	return errors.Join(errs...)
}

func (m *SessionManager) logoutFileLocked(ctx context.Context) error {
	account, found, _, err := m.insecureStore.FindAccount()
	if err != nil {
		return err
	}
	if found && account.Method == AuthMethodOAuth {
		if app, appErr := m.oauthAppForAccount(account, m.insecureStore); appErr == nil {
			_ = app.Logout(ctx, syntax.DID(account.DID), "")
		}
		return m.insecureStore.DeleteSession(ctx, syntax.DID(account.DID), "")
	}
	session, _, _ := m.insecureStore.GetPasswordSession()
	if session != nil {
		client := atclient.ResumePasswordSession(*session, nil)
		client.Client = m.httpClient
		if passwordAuth, ok := client.Auth.(*atclient.PasswordAuth); ok {
			_ = passwordAuth.Logout(ctx, client.Client)
		}
	}
	if err := m.insecureStore.DeletePasswordSession(); err != nil {
		return fmt.Errorf("clear local session: %w", err)
	}
	return nil
}

// lockActiveAccount acquires every credential-store lock (in the global
// sorted order) and then resolves the active account. Resolving first and
// locking only that account's store would let the selection move to the other
// store while waiting, leaving that store's refresh unserialized.
func (m *SessionManager) lockActiveAccount(ctx context.Context) (Account, sessionSource, func(), error) {
	unlock, err := acquireResourceLocks(ctx, m.allStoreLockKeys()...)
	if err != nil {
		return Account{}, sessionSourceAny, nil, err
	}
	account, source, err := m.activeAccount()
	if err != nil {
		unlock()
		return Account{}, source, nil, err
	}
	return account, source, unlock, nil
}

func (m *SessionManager) activeAccount() (Account, sessionSource, error) {
	m.mu.Lock()
	selector := m.selector
	preferredSource := m.selectorSource
	m.mu.Unlock()

	// An explicit keyring selection never consults the plaintext file, so an
	// unreadable or corrupt credentials.json cannot block keyring accounts.
	if preferredSource == sessionSourceKeyring {
		return m.keyringAccount(selector)
	}

	fileAccount, hasFileAccount, fileActive, fileErr := m.findInsecureFileAccount()
	if fileErr != nil {
		return Account{}, sessionSourceAny, fileErr
	}

	// If the caller explicitly selected the insecure file store, or if the
	// insecure file store is persisted as active and matches the selector,
	// prefer the file store over any keyring account with the same DID.
	if preferredSource == sessionSourceInsecureFile ||
		(preferredSource == sessionSourceAny && hasFileAccount && fileActive && selectorMatches(selector, fileAccount)) {
		if hasFileAccount && selectorMatches(selector, fileAccount) {
			return fileAccount, sessionSourceInsecureFile, nil
		}
		if preferredSource == sessionSourceInsecureFile {
			return Account{}, sessionSourceInsecureFile, ErrNotAuthenticated
		}
	}

	var keyringErr error
	if m.store != nil {
		account, err := m.store.Account(selector)
		if err == nil {
			return account, sessionSourceKeyring, nil
		}
		keyringErr = err
	}

	if hasFileAccount && selectorMatches(selector, fileAccount) {
		return fileAccount, sessionSourceInsecureFile, nil
	}
	if keyringErr != nil && !errors.Is(keyringErr, secretstore.ErrNotFound) {
		return Account{}, sessionSourceKeyring, keyringErr
	}
	return Account{}, sessionSourceAny, ErrNotAuthenticated
}

func (m *SessionManager) keyringAccount(selector string) (Account, sessionSource, error) {
	if m.store == nil {
		return Account{}, sessionSourceAny, ErrNotAuthenticated
	}
	account, err := m.store.Account(selector)
	if err == nil {
		return account, sessionSourceKeyring, nil
	}
	if errors.Is(err, secretstore.ErrNotFound) {
		return Account{}, sessionSourceAny, ErrNotAuthenticated
	}
	return Account{}, sessionSourceKeyring, err
}

func (m *SessionManager) findInsecureFileAccount() (Account, bool, bool, error) {
	if m.insecureStore == nil {
		return Account{}, false, false, nil
	}
	return m.insecureStore.FindAccount()
}

func selectorMatches(selector string, account Account) bool {
	if selector == "" {
		return true
	}
	return account.DID == selector || strings.EqualFold(account.Handle, selector)
}
