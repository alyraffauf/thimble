package atpauth

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/bluesky-social/indigo/atproto/atclient"

	"github.com/alyraffauf/thimble/internal/atomicfile"
)

const maxCachedSessionBytes = 256 * 1024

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
	f, err := os.Open(path) //nolint:gosec // opens derived session cache file under configured stateDir
	if err != nil {
		return atclient.PasswordSessionData{}, false
	}
	defer func() { _ = f.Close() }()

	raw, err := io.ReadAll(io.LimitReader(f, maxCachedSessionBytes+1))
	if err != nil || len(raw) > maxCachedSessionBytes {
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

func (m *SessionManager) saveCachedSessionLocked(data atclient.PasswordSessionData) error {
	path := m.sessionFilePathForDID(data.AccountDID.String())
	if path == "" {
		return nil
	}
	if err := atomicfile.MkdirAllSync(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	encoded, err := json.Marshal(data) //nolint:gosec // intentionally marshals password session for local cache file
	if err != nil {
		return err
	}
	return atomicfile.Write(path, encoded, 0o600)
}
