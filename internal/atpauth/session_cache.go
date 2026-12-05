package atpauth

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"github.com/alyraffauf/thimble/internal/atomicfile"
	"github.com/bluesky-social/indigo/atproto/atclient"
)

func (m *SessionManager) sessionFilePathForDID(did string) string {
	if m.stateDir == "" || did == "" {
		return ""
	}
	return filepath.Join(m.stateDir, "sessions", hashedName(did)+".json")
}

// loadCachedSessionLocked returns the persisted session only if it belongs to
// the configured DID on pdsHost and carries both tokens.
func (m *SessionManager) loadCachedSessionLocked(pdsHost string) (atclient.PasswordSessionData, bool) {
	path := m.sessionFilePathForDID(m.did.String())
	if path == "" {
		return atclient.PasswordSessionData{}, false
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return atclient.PasswordSessionData{}, false
	}
	var data atclient.PasswordSessionData
	if err := json.Unmarshal(raw, &data); err != nil {
		return atclient.PasswordSessionData{}, false
	}
	if data.AccountDID != m.did || strings.TrimRight(data.Host, "/") != pdsHost {
		return atclient.PasswordSessionData{}, false
	}
	if data.AccessToken == "" || data.RefreshToken == "" {
		return atclient.PasswordSessionData{}, false
	}
	return data, true
}

func (m *SessionManager) saveCachedSession(data atclient.PasswordSessionData) error {
	path := m.sessionFilePathForDID(data.AccountDID.String())
	if path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	encoded, err := json.Marshal(data)
	if err != nil {
		return err
	}
	return atomicfile.Write(path, encoded, 0o600)
}
