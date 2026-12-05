package atpauth

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/bluesky-social/indigo/atproto/atclient"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/zalando/go-keyring"
)

type sessionSource int

const (
	sessionSourceKeyring sessionSource = iota
	sessionSourceInsecureFile
)

// SetAccount selects a specific account DID or handle for subsequent operations.
func (m *SessionManager) SetAccount(selector string) {
	m.mu.Lock()
	m.selector = strings.TrimSpace(selector)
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
	fileAccount, hasFileAccount, err := m.findInsecureFileAccount()
	if err != nil {
		return nil, "", err
	}
	if hasFileAccount {
		accounts = append(accounts, fileAccount)
		fileActiveDID := m.insecureStore.activeDID()
		if activeDID == "" || fileActiveDID != "" {
			activeDID = fileAccount.DID
		}
	}
	if keyringErr != nil && !errors.Is(keyringErr, keyring.ErrNotFound) && !hasFileAccount {
		return nil, "", keyringErr
	}
	return accounts, activeDID, nil
}

// SelectAccount marks the stored account matching selector (DID or handle) active.
func (m *SessionManager) SelectAccount(selector string) (Account, error) {
	var keyringErr error
	if m.store != nil {
		account, err := m.store.SelectAccount(selector)
		if err == nil {
			if m.insecureStore != nil {
				if err := m.insecureStore.setActive(false); err != nil {
					return Account{}, err
				}
			}
			m.SetAccount(account.DID)
			return account, nil
		}
		keyringErr = err
	}
	fileAccount, hasFileAccount, fileErr := m.findInsecureFileAccount()
	if fileErr != nil {
		return Account{}, fileErr
	}
	if hasFileAccount && selectorMatches(selector, fileAccount) {
		if err := m.insecureStore.setActive(true); err != nil {
			return Account{}, err
		}
		m.SetAccount(fileAccount.DID)
		return fileAccount, nil
	}
	if keyringErr != nil {
		return Account{}, keyringErr
	}
	return Account{}, ErrNotAuthenticated
}

// Logout revokes (best-effort) and deletes credentials for the active stored account.
func (m *SessionManager) Logout(ctx context.Context) error {
	unlock, err := acquireAuthLock(ctx, m.authLockPath())
	if err != nil {
		return err
	}
	defer unlock()
	return m.logoutLocked(ctx)
}

func (m *SessionManager) logoutLocked(ctx context.Context) error {
	account, source, err := m.activeAccount()
	if err != nil {
		return err
	}
	if source == sessionSourceInsecureFile {
		return m.logoutFileLocked(ctx)
	}
	did, err := syntax.ParseDID(account.DID)
	if err != nil {
		return err
	}
	switch account.Method {
	case AuthMethodOAuth:
		if app, err := m.oauthAppForAccount(account, source); err == nil {
			_ = app.Logout(ctx, did, "")
		}
		if err := m.store.DeleteSession(ctx, did, ""); err != nil {
			return fmt.Errorf("clear local session: %w", err)
		}
	case AuthMethodPassword:
		passwordSession, err := m.store.GetPasswordSession(ctx, did)
		if err != nil && !errors.Is(err, keyring.ErrNotFound) {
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

// LogoutAll revokes (best-effort) and clears all stored accounts across both stores.
func (m *SessionManager) LogoutAll(ctx context.Context) error {
	unlock, err := acquireAuthLock(ctx, m.authLockPath())
	if err != nil {
		return err
	}
	defer unlock()

	var (
		accounts   []Account
		keyringErr error
	)
	if m.store != nil {
		accounts, _, keyringErr = m.store.Accounts()
	}
	_, hasFileAccount, err := m.findInsecureFileAccount()
	if err != nil {
		return err
	}
	if keyringErr != nil && !errors.Is(keyringErr, keyring.ErrNotFound) {
		if !hasFileAccount {
			return keyringErr
		}
		accounts = nil
	}
	if len(accounts) == 0 && !hasFileAccount {
		return ErrNotAuthenticated
	}

	m.mu.Lock()
	originalSelector := m.selector
	m.mu.Unlock()
	defer m.SetAccount(originalSelector)

	var errs []error
	for _, account := range accounts {
		m.SetAccount(account.DID)
		if err := m.logoutLocked(ctx); err != nil {
			errs = append(errs, fmt.Errorf("logout %s: %w", account.DID, err))
		}
	}
	if hasFileAccount {
		if err := m.logoutFileLocked(ctx); err != nil {
			errs = append(errs, fmt.Errorf("logout file session: %w", err))
		}
	}
	return errors.Join(errs...)
}

func (m *SessionManager) logoutFileLocked(ctx context.Context) error {
	account, found, err := m.insecureStore.FindAccount()
	if err != nil {
		return err
	}
	if found && account.Method == AuthMethodOAuth {
		if app, appErr := m.oauthAppForAccount(account, sessionSourceInsecureFile); appErr == nil {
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

func (m *SessionManager) activeAccount() (Account, sessionSource, error) {
	m.mu.Lock()
	selector := m.selector
	m.mu.Unlock()

	if selector == "" && m.insecureStore != nil {
		selector = m.insecureStore.activeDID()
	}

	var keyringErr error
	if m.store != nil {
		account, err := m.store.Account(selector)
		if err == nil {
			return account, sessionSourceKeyring, nil
		}
		keyringErr = err
	}
	fileAccount, hasFileAccount, fileErr := m.findInsecureFileAccount()
	if fileErr != nil {
		return Account{}, sessionSourceKeyring, fileErr
	}
	if hasFileAccount && selectorMatches(selector, fileAccount) {
		return fileAccount, sessionSourceInsecureFile, nil
	}
	if keyringErr != nil && !errors.Is(keyringErr, keyring.ErrNotFound) {
		return Account{}, sessionSourceKeyring, keyringErr
	}
	return Account{}, sessionSourceKeyring, ErrNotAuthenticated
}

func (m *SessionManager) findInsecureFileAccount() (Account, bool, error) {
	if m.insecureStore == nil {
		return Account{}, false, nil
	}
	return m.insecureStore.FindAccount()
}

func selectorMatches(selector string, account Account) bool {
	if selector == "" {
		return true
	}
	return account.DID == selector || strings.EqualFold(account.Handle, selector)
}
