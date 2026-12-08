package atpauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/bluesky-social/indigo/atproto/atclient"
	"github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/syntax"

	"github.com/alyraffauf/thimble/internal/atomicfile"
	"github.com/alyraffauf/thimble/internal/secretstore"
)

var (
	errCredentialsCorrupt  = errors.New("corrupt credentials")
	errCredentialsTooLarge = errors.New("credentials exceed the storage size limit")
)

const (
	authSubdir               = "auth"
	credentialsDirectoryMode = 0o700
	credentialsFileMode      = 0o600
	credentialsFileName      = "credentials.json"
	maxCredentialsFileBytes  = 512 * 1024
	// quarantineSuffix marks a corrupt credentials file moved aside so a
	// keyring login is not blocked by it; LogoutAll deletes these copies.
	quarantineSuffix = ".corrupt-"
)

// insecureFileStore persists a single OAuth or app-password session to a
// plaintext file inside <StateDir>/auth/credentials.json for headless systems
// without a Secret Service provider (opt-in via `thimble auth login --insecure`).
type insecureFileStore struct {
	path string
	mu   sync.Mutex
}

var _ oauth.ClientAuthStore = (*insecureFileStore)(nil)

type credentialRecord struct {
	OAuth       *oauth.ClientSessionData      `json:"oauth,omitempty"`
	CallbackURL string                        `json:"callbackUrl,omitempty"`
	ClientID    string                        `json:"clientId,omitempty"`
	Active      bool                          `json:"active,omitempty"`
	Handle      string                        `json:"handle"`
	Session     *atclient.PasswordSessionData `json:"session,omitempty"`
}

func newInsecureFileStore(stateDir string) (*insecureFileStore, error) {
	if stateDir == "" {
		return nil, errors.New("state directory is empty")
	}
	return &insecureFileStore{path: filepath.Join(stateDir, authSubdir, credentialsFileName)}, nil
}

func (s *insecureFileStore) load() (*credentialRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadLocked()
}

func (s *insecureFileStore) loadLocked() (*credentialRecord, error) {
	f, err := os.Open(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, secretstore.ErrNotFound
		}
		return nil, fmt.Errorf("read credentials file %q: %w", s.path, err)
	}
	defer func() { _ = f.Close() }()

	data, err := io.ReadAll(io.LimitReader(f, maxCredentialsFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read credentials file %q: %w", s.path, err)
	}
	if len(data) > maxCredentialsFileBytes {
		return nil, fmt.Errorf("credentials file %q exceeds %d bytes: %w", s.path, maxCredentialsFileBytes, errCredentialsCorrupt)
	}
	var record credentialRecord
	if err := json.Unmarshal(data, &record); err != nil {
		return nil, fmt.Errorf("parse credentials file %q: %w: %w", s.path, errCredentialsCorrupt, err)
	}
	if record.OAuth == nil && record.Session == nil {
		return nil, fmt.Errorf("credentials file %q has no session: %w", s.path, errCredentialsCorrupt)
	}
	return &record, nil
}

func (s *insecureFileStore) saveLocked(record credentialRecord) error {
	dir := filepath.Dir(s.path)
	if err := atomicfile.MkdirAllSync(dir, credentialsDirectoryMode); err != nil {
		return fmt.Errorf("create credentials directory: %w", err)
	}
	if err := os.Chmod(dir, credentialsDirectoryMode); err != nil {
		return fmt.Errorf("secure credentials directory: %w", err)
	}
	data, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("marshal credentials: %w", err)
	}
	if len(data) > maxCredentialsFileBytes {
		return fmt.Errorf("credentials are %d bytes, limit %d: %w", len(data), maxCredentialsFileBytes, errCredentialsTooLarge)
	}
	if err := atomicfile.Write(s.path, data, credentialsFileMode); err != nil {
		return fmt.Errorf("write credentials file: %w", err)
	}
	return nil
}

func (r *credentialRecord) account() Account {
	if r.OAuth != nil {
		return Account{
			DID:         r.OAuth.AccountDID.String(),
			Handle:      r.Handle,
			Method:      AuthMethodOAuth,
			CallbackURL: r.CallbackURL,
			ClientID:    r.ClientID,
		}
	}
	return Account{
		DID:    r.Session.AccountDID.String(),
		Handle: r.Handle,
		Method: AuthMethodPassword,
	}
}

func (s *insecureFileStore) FindAccount() (Account, bool, bool, error) {
	record, err := s.load()
	if errors.Is(err, secretstore.ErrNotFound) {
		return Account{}, false, false, nil
	}
	if err != nil {
		return Account{}, false, false, err
	}
	return record.account(), true, record.Active, nil
}

func (s *insecureFileStore) GetPasswordSession() (*atclient.PasswordSessionData, string, error) {
	record, err := s.load()
	if err != nil {
		return nil, "", err
	}
	if record.OAuth != nil || record.Session == nil {
		return nil, "", secretstore.ErrNotFound
	}
	session := *record.Session
	return &session, record.Handle, nil
}

func (s *insecureFileStore) SavePasswordLogin(handle string, session atclient.PasswordSessionData, active bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveLocked(credentialRecord{Handle: handle, Session: &session, Active: active})
}

// RefreshPasswordSession updates the stored password session only if the file
// still holds the same account's password session with the expected refresh
// token. applied is false with a nil error only when the file or that session
// is gone or the refresh token no longer matches.
func (s *insecureFileStore) RefreshPasswordSession(expectedRefreshToken string, updated atclient.PasswordSessionData) (applied bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	record, err := s.loadLocked()
	if errors.Is(err, secretstore.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if record.OAuth != nil || record.Session == nil || record.Session.AccountDID != updated.AccountDID {
		return false, nil
	}
	if expectedRefreshToken != "" && record.Session.RefreshToken != expectedRefreshToken {
		return false, nil
	}
	record.Session = &updated
	if err := s.saveLocked(*record); err != nil {
		return false, err
	}
	return true, nil
}

// RefreshSession is the OAuth counterpart of RefreshPasswordSession: it
// replaces the stored OAuth session only while the file still holds the same
// account with expectedRefreshToken.
func (s *insecureFileStore) RefreshSession(expectedRefreshToken string, updated oauth.ClientSessionData) (applied bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	record, err := s.loadLocked()
	if errors.Is(err, secretstore.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if record.OAuth == nil || record.OAuth.AccountDID != updated.AccountDID {
		return false, nil
	}
	if expectedRefreshToken != "" && record.OAuth.RefreshToken != expectedRefreshToken {
		return false, nil
	}
	record.OAuth = &updated
	if err := s.saveLocked(*record); err != nil {
		return false, err
	}
	return true, nil
}

func (s *insecureFileStore) SaveOAuthLogin(session oauth.ClientSessionData, handle, callbackURL, clientID string, active bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveLocked(credentialRecord{
		OAuth:       &session,
		CallbackURL: callbackURL,
		ClientID:    clientID,
		Active:      active,
		Handle:      handle,
	})
}

func (s *insecureFileStore) DeletePasswordSession() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.deleteLocked()
}

func (s *insecureFileStore) deleteLocked() error {
	err := os.Remove(s.path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("delete credentials file: %w", err)
	}
	return nil
}

// setActive persists whether the file account is the active selection.
// Deactivating a corrupt file moves it aside (see quarantineLocked) so it
// cannot block keyring logins; other read failures are left untouched.
func (s *insecureFileStore) setActive(active bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	record, err := s.loadLocked()
	if err != nil && !active {
		if errors.Is(err, errCredentialsCorrupt) {
			return s.quarantineLocked()
		}
		return nil
	}
	if err != nil {
		return err
	}
	record.Active = active
	return s.saveLocked(*record)
}

// quarantineLocked renames the credentials file to
// credentials.json.corrupt-<UTC timestamp>, keeping the bytes for inspection.
func (s *insecureFileStore) quarantineLocked() error {
	stamp := time.Now().UTC().Format("20060102T150405.000000000Z")
	target := s.path + quarantineSuffix + stamp
	for i := 1; ; i++ {
		if _, err := os.Lstat(target); errors.Is(err, os.ErrNotExist) {
			break
		}
		target = fmt.Sprintf("%s%s%s-%d", s.path, quarantineSuffix, stamp, i)
	}
	if err := os.Rename(s.path, target); err != nil {
		return fmt.Errorf("quarantine corrupt credentials file: %w", err)
	}
	return nil
}

func (s *insecureFileStore) quarantinedFiles() ([]string, error) {
	dir := filepath.Dir(s.path)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list quarantined credentials: %w", err)
	}
	prefix := filepath.Base(s.path) + quarantineSuffix
	var paths []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), prefix) {
			paths = append(paths, filepath.Join(dir, entry.Name()))
		}
	}
	return paths, nil
}

// removeCorrupt deletes the credentials file if it is corrupt, plus any
// quarantined copies. It reports whether anything was removed.
func (s *insecureFileStore) removeCorrupt() (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	removed := false
	if _, err := s.loadLocked(); errors.Is(err, errCredentialsCorrupt) {
		if err := s.deleteLocked(); err != nil {
			return false, err
		}
		removed = true
	}
	quarantined, err := s.quarantinedFiles()
	if err != nil {
		return removed, err
	}
	var errs []error
	for _, path := range quarantined {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("delete quarantined credentials: %w", err))
			continue
		}
		removed = true
	}
	return removed, errors.Join(errs...)
}

func (s *insecureFileStore) GetSession(_ context.Context, did syntax.DID, _ string) (*oauth.ClientSessionData, error) {
	record, err := s.load()
	if err != nil {
		return nil, err
	}
	if record.OAuth == nil || record.OAuth.AccountDID != did {
		return nil, secretstore.ErrNotFound
	}
	return record.OAuth, nil
}

// SaveSession updates an existing OAuth session during token refresh; it refuses
// to overwrite a different account or auth method if storage was replaced concurrently.
func (s *insecureFileStore) SaveSession(_ context.Context, session oauth.ClientSessionData) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	record, err := s.loadLocked()
	if err != nil {
		return err
	}
	if record.OAuth == nil || record.OAuth.AccountDID != session.AccountDID {
		return nil
	}
	record.OAuth = &session
	return s.saveLocked(*record)
}

func (s *insecureFileStore) DeleteSession(_ context.Context, did syntax.DID, _ string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	record, err := s.loadLocked()
	if errors.Is(err, secretstore.ErrNotFound) {
		return nil
	}
	if errors.Is(err, errCredentialsCorrupt) {
		// A corrupt file cannot name its account; logging out removes it.
		return s.deleteLocked()
	}
	if err != nil {
		return err
	}
	if record.OAuth == nil || record.OAuth.AccountDID != did {
		return nil
	}
	return s.deleteLocked()
}

func (s *insecureFileStore) GetAuthRequestInfo(_ context.Context, _ string) (*oauth.AuthRequestData, error) {
	return nil, secretstore.ErrNotFound
}

func (s *insecureFileStore) SaveAuthRequestInfo(_ context.Context, _ oauth.AuthRequestData) error {
	return errors.New("insecureFileStore does not persist in-flight OAuth auth requests")
}

func (s *insecureFileStore) DeleteAuthRequestInfo(_ context.Context, _ string) error {
	return nil
}
