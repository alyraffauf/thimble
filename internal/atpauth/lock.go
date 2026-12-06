package atpauth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/alyraffauf/thimble/internal/filelock"
)

func (m *SessionManager) keyringLockKey() string {
	if m == nil || m.store == nil {
		return ""
	}
	if m.store.isOSBackend {
		return "atp-os-keyring:" + m.store.service
	}
	return fmt.Sprintf("atp-custom-keyring:%T:%p:%s", m.store.backend, m.store.backend, m.store.service)
}

func (m *SessionManager) insecureFileLockKey() string {
	if m == nil || m.insecureStore == nil {
		return ""
	}
	return "atp-file:" + canonicalLockPath(m.insecureStore.path)
}

func cacheFileLockKey(path string) string {
	if strings.TrimSpace(path) == "" {
		return ""
	}
	return "atp-cache:" + canonicalLockPath(path)
}

func (m *SessionManager) lockKeysForSource(source sessionSource) []string {
	switch source {
	case sessionSourceKeyring:
		return []string{m.keyringLockKey()}
	case sessionSourceInsecureFile:
		return []string{m.insecureFileLockKey()}
	default:
		return []string{m.keyringLockKey(), m.insecureFileLockKey()}
	}
}

func (m *SessionManager) allStoreLockKeys() []string {
	return []string{m.keyringLockKey(), m.insecureFileLockKey()}
}

func canonicalLockPath(path string) string {
	cleaned := filepath.Clean(strings.TrimSpace(path))
	if cleaned == "" {
		return ""
	}
	if abs, err := filepath.Abs(cleaned); err == nil {
		cleaned = abs
	}
	if resolved, err := filepath.EvalSymlinks(cleaned); err == nil {
		return resolved
	}
	dir := filepath.Dir(cleaned)
	if resolvedDir, err := filepath.EvalSymlinks(dir); err == nil {
		return filepath.Join(resolvedDir, filepath.Base(cleaned))
	}
	return cleaned
}

func sharedLockDir() (string, error) {
	var base string
	if cacheDir, err := os.UserCacheDir(); err == nil && strings.TrimSpace(cacheDir) != "" {
		base = filepath.Join(cacheDir, "thimble", "locks")
	} else {
		base = filepath.Join(os.TempDir(), fmt.Sprintf("thimble-locks-%d", os.Getuid()))
	}
	if err := os.MkdirAll(base, 0o700); err != nil {
		return "", fmt.Errorf("create atpauth lock dir: %w", err)
	}
	return base, nil
}

func acquireResourceLocks(ctx context.Context, keys ...string) (func(), error) {
	unique := make([]string, 0, len(keys))
	seen := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		if k == "" {
			continue
		}
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		unique = append(unique, k)
	}
	if len(unique) == 0 {
		return func() {}, nil
	}
	slices.Sort(unique)

	baseDir, err := sharedLockDir()
	if err != nil {
		return nil, err
	}

	unlocks := make([]func(), 0, len(unique))
	for _, k := range unique {
		sum := sha256.Sum256([]byte(k))
		lp := filepath.Join(baseDir, "atp-"+hex.EncodeToString(sum[:12])+".lock")
		u, err := filelock.Acquire(ctx, lp, 0o600)
		if err != nil {
			for i := len(unlocks) - 1; i >= 0; i-- {
				unlocks[i]()
			}
			return nil, err
		}
		unlocks = append(unlocks, u)
	}
	return func() {
		for i := len(unlocks) - 1; i >= 0; i-- {
			unlocks[i]()
		}
	}, nil
}
