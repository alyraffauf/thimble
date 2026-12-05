package atpauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/alyraffauf/thimble/internal/atomicfile"
	"github.com/bluesky-social/indigo/atproto/atclient"
	"github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/zalando/go-keyring"
)

var errCredentialsCorrupt = errors.New("corrupt credentials")

const (
	authSubdir               = "auth"
	credentialsDirectoryMode = 0o700
	credentialsFileMode      = 0o600
	credentialsFileName      = "credentials.json"
)

// insecureFileStore persists a single OAuth or app-password session to a
// plaintext file inside <StateDir>/auth/credentials.json for headless systems
// without a Secret Service provider (opt-in via `thimble auth login --insecure`).
type insecureFileStore struct {
	path    string
	mu      sync.Mutex
	pending *oauth.AuthRequestData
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
	data, err := os.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, keyring.ErrNotFound
		}
		return nil, fmt.Errorf("read credentials file %q: %w", s.path, err)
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
	if err := os.MkdirAll(dir, credentialsDirectoryMode); err != nil {
		return fmt.Errorf("create credentials directory: %w", err)
	}
	if err := os.Chmod(dir, credentialsDirectoryMode); err != nil {
		return fmt.Errorf("secure credentials directory: %w", err)
	}
	data, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("marshal credentials: %w", err)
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

func (s *insecureFileStore) FindAccount() (Account, bool, error) {
	record, err := s.load()
	if errors.Is(err, keyring.ErrNotFound) {
		return Account{}, false, nil
	}
	if err != nil {
		return Account{}, false, err
	}
	return record.account(), true, nil
}

func (s *insecureFileStore) GetPasswordSession() (*atclient.PasswordSessionData, string, error) {
	record, err := s.load()
	if err != nil {
		return nil, "", err
	}
	if record.OAuth != nil || record.Session == nil {
		return nil, "", keyring.ErrNotFound
	}
	session := *record.Session
	return &session, record.Handle, nil
}

func (s *insecureFileStore) SavePasswordSession(handle string, session atclient.PasswordSessionData) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	record, err := s.loadLocked()
	if err != nil && !errors.Is(err, keyring.ErrNotFound) && !errors.Is(err, errCredentialsCorrupt) {
		return err
	}
	active := record != nil && record.Active && record.account().DID == session.AccountDID.String()
	return s.saveLocked(credentialRecord{Handle: handle, Session: &session, Active: active})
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

func (s *insecureFileStore) setActive(active bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	record, err := s.loadLocked()
	if err != nil && !active {
		return nil
	}
	if err != nil {
		return err
	}
	record.Active = active
	return s.saveLocked(*record)
}

func (s *insecureFileStore) activeDID() string {
	record, err := s.load()
	if err != nil {
		return ""
	}
	if record.Active {
		return record.account().DID
	}
	return ""
}

func (s *insecureFileStore) GetSession(_ context.Context, did syntax.DID, _ string) (*oauth.ClientSessionData, error) {
	record, err := s.load()
	if err != nil {
		return nil, err
	}
	if record.OAuth == nil || record.OAuth.AccountDID != did {
		return nil, keyring.ErrNotFound
	}
	return record.OAuth, nil
}

func (s *insecureFileStore) SaveSession(_ context.Context, session oauth.ClientSessionData) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	record, err := s.loadLocked()
	if err != nil && !errors.Is(err, keyring.ErrNotFound) && !errors.Is(err, errCredentialsCorrupt) {
		return err
	}
	if record == nil || record.account().DID != session.AccountDID.String() || record.OAuth == nil {
		record = &credentialRecord{}
	}
	record.Session = nil
	record.OAuth = &session
	return s.saveLocked(*record)
}

func (s *insecureFileStore) DeleteSession(_ context.Context, did syntax.DID, _ string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	record, err := s.loadLocked()
	if errors.Is(err, keyring.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if record.OAuth == nil || record.OAuth.AccountDID != did {
		return nil
	}
	return s.deleteLocked()
}

func (s *insecureFileStore) GetAuthRequestInfo(_ context.Context, state string) (*oauth.AuthRequestData, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending == nil || s.pending.State != state {
		return nil, keyring.ErrNotFound
	}
	info := *s.pending
	return &info, nil
}

func (s *insecureFileStore) SaveAuthRequestInfo(_ context.Context, info oauth.AuthRequestData) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pending = &info
	return nil
}

func (s *insecureFileStore) DeleteAuthRequestInfo(_ context.Context, state string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending != nil && s.pending.State == state {
		s.pending = nil
	}
	return nil
}

func (s *insecureFileStore) finishOAuthLogin(handle, callbackURL, clientID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	record, err := s.loadLocked()
	if err != nil {
		return err
	}
	record.Handle = handle
	record.CallbackURL = callbackURL
	record.ClientID = clientID
	record.Active = true
	return s.saveLocked(*record)
}

func (s *insecureFileStore) cancelLogin() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pending = nil
}
