package codexauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

type codexFixture struct {
	srv     *mockCodexOAuthServer
	keyring *faultKeyring
	dataDir string
	clock   *testClock
}

type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func newCodexFixture(t *testing.T) *codexFixture {
	t.Helper()
	t.Setenv(EnvAuthFileVar, "")
	t.Setenv("CODEX_HOME", "")
	srv := newMockCodexOAuthServer()
	t.Cleanup(srv.close)
	return &codexFixture{
		srv:     srv,
		keyring: newFaultKeyring(),
		dataDir: filepath.Join(t.TempDir(), "data"),
		clock:   &testClock{now: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)},
	}
}

func (f *codexFixture) manager() *TokenManager {
	return NewTokenManager(ManagerOptions{
		DataDir:      f.dataDir,
		Keyring:      f.keyring,
		CodexCLIPath: "-",
		Endpoints:    Endpoints{TokenURL: f.srv.srv.URL},
		HTTPClient:   f.srv.srv.Client(),
		Now:          f.clock.Now,
	})
}

func (f *codexFixture) creds(refresh string, ttl time.Duration) Credentials {
	f.srv.register(refresh)
	return Credentials{
		AccessToken:  "acc-" + refresh,
		RefreshToken: refresh,
		AccountID:    "acct-a",
		ExpiresAt:    f.clock.Now().Add(ttl),
	}
}

func storedKeyringCreds(t *testing.T, k *faultKeyring) Credentials {
	t.Helper()
	raw, ok := k.externalGet(keyringService, keyringAccount)
	if !ok {
		t.Fatal("keyring entry missing")
	}
	creds, _, err := parseAuthJSON([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	return creds
}

// B4: after a keyring write failure, the rotated credentials are held in
// memory. If they are themselves near expiry when flushed, the next refresh
// must use their (unspent) refresh token, not the spent one still in res.
func TestAccessTokenRefreshesWithFlushedTokenAfterPersistFailure(t *testing.T) {
	f := newCodexFixture(t)
	ctx := context.Background()
	mgr := f.manager()
	if err := mgr.Save(ctx, f.creds("rt-login", -time.Minute), false); err != nil {
		t.Fatal(err)
	}
	// Rotated tokens expire in 30s, inside the 60s refresh skew.
	f.srv.setMode(oauthModeRotate, 30)

	f.keyring.setFaults(false, true, false)
	if _, _, err := mgr.AccessToken(ctx); err == nil {
		t.Fatal("AccessToken succeeded despite keyring write failure")
	}
	f.keyring.setFaults(false, false, false)

	tok, _, err := mgr.AccessToken(ctx)
	if err != nil {
		t.Fatalf("AccessToken after recovery: %v", err)
	}
	if reuses := f.srv.reuses.Load(); reuses != 0 {
		t.Fatalf("spent refresh token presented %d times", reuses)
	}
	stored := storedKeyringCreds(t, f.keyring)
	if stored.AccessToken != tok || stored.RefreshToken != "rt-rot-2" {
		t.Fatalf("stored = %+v, want second rotation returned to caller (%q)", stored, tok)
	}
}

// B5: the new account is only known after the old refresh token was spent,
// so the switched credentials are persisted even though ForceRefresh
// reports ErrAccountChanged.
func TestForceRefreshPersistsSwitchedAccountBeforeReportingChange(t *testing.T) {
	f := newCodexFixture(t)
	ctx := context.Background()
	mgr := f.manager()
	if err := mgr.Save(ctx, f.creds("rt-login", time.Hour), false); err != nil {
		t.Fatal(err)
	}
	f.srv.setMode(oauthModeSwitchAccount, 3600)

	_, _, err := mgr.ForceRefresh(ctx, "acc-rt-login", "acct-a")
	if !errors.Is(err, ErrAccountChanged) {
		t.Fatalf("ForceRefresh err = %v, want ErrAccountChanged", err)
	}
	stored := storedKeyringCreds(t, f.keyring)
	if stored.AccountID != "acct-switched" || stored.RefreshToken != "rt-rot-1" {
		t.Fatalf("stored = %+v, want switched account with unspent rotated token", stored)
	}
	// The persisted credentials keep working without a new login.
	f.srv.setMode(oauthModeRotate, 3600)
	if _, acct, err := mgr.ForceRefresh(ctx, stored.AccessToken, "acct-switched"); err != nil || acct != "acct-switched" {
		t.Fatalf("ForceRefresh with switched account = (%q, %v)", acct, err)
	}
	if reuses := f.srv.reuses.Load(); reuses != 0 {
		t.Fatalf("spent refresh token presented %d times", reuses)
	}
}

// B2: a refresh must hold every writable source's lock, even when the
// active source is the read-only Codex CLI file or the keyring, so a
// concurrent Save/Logout cannot switch sources underneath it.
func TestRefreshWaitsForAllWritableSourceLocks(t *testing.T) {
	for _, tc := range []struct {
		name string
		// onlyFileLock holds just the insecure file's lock, as a concurrent
		// refresh of the file source does; otherwise every writable lock is
		// held, as Save and Logout do.
		onlyFileLock bool
		setup        func(t *testing.T, f *codexFixture, mgr *TokenManager, cliPath string)
	}{
		{"cli to file", false, func(t *testing.T, f *codexFixture, _ *TokenManager, cliPath string) {
			t.Helper()
			raw, err := json.Marshal(map[string]any{"tokens": map[string]any{
				"access_token": "cli-acc", "refresh_token": "cli-rt", "account_id": "acct-cli",
			}})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(cliPath), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(cliPath, raw, 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"keyring to file", true, func(t *testing.T, f *codexFixture, mgr *TokenManager, _ string) {
			t.Helper()
			if err := mgr.Save(context.Background(), f.creds("rt-keyring", -time.Minute), false); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCodexFixture(t)
			ctx := context.Background()
			cliPath := filepath.Join(t.TempDir(), "cli", "auth.json")
			mgr := NewTokenManager(ManagerOptions{
				DataDir:      f.dataDir,
				Keyring:      f.keyring,
				CodexCLIPath: cliPath,
				Endpoints:    Endpoints{TokenURL: f.srv.srv.URL},
				HTTPClient:   f.srv.srv.Client(),
				Now:          f.clock.Now,
			})
			tc.setup(t, f, mgr, cliPath)

			held := mgr.writableLockKeys()
			if tc.onlyFileLock {
				held = []string{fileLockKey(mgr.FilePath())}
			}
			unlock, err := acquireResourceLocks(ctx, held...)
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				_, _, refreshErr := mgr.ForceRefresh(ctx, "", "")
				done <- refreshErr
			}()
			select {
			case refreshErr := <-done:
				unlock()
				t.Fatalf("ForceRefresh finished (%v) while another writer held the source locks", refreshErr)
			case <-time.After(200 * time.Millisecond):
			}

			// While locked, the writer moves credentials to the insecure file.
			_ = f.keyring.Delete(keyringService, keyringAccount) // may already be absent
			if err = writeCredentialsFile(mgr.FilePath(), f.creds("rt-file", -time.Minute)); err != nil {
				t.Fatal(err)
			}
			unlock()

			if err = <-done; err != nil {
				t.Fatalf("ForceRefresh after source switch: %v", err)
			}
			got, _, err := readAuthFile(mgr.FilePath())
			if err != nil {
				t.Fatal(err)
			}
			if got.RefreshToken != "rt-rot-1" {
				t.Fatalf("file holds %q, want rotation of the file credentials", got.RefreshToken)
			}
			if f.srv.calls.Load() != 1 || f.srv.reuses.Load() != 0 {
				t.Fatalf("oauth calls=%d reuses=%d, want 1 and 0", f.srv.calls.Load(), f.srv.reuses.Load())
			}
		})
	}
}

func fileEncodingSize(c Credentials) int {
	raw, err := json.MarshalIndent(c, "", "  ") //nolint:gosec // test helper measures Credentials JSON size
	if err != nil {
		panic(err)
	}
	return len(raw) + 1
}

func keyringEncodingSize(c Credentials) int {
	raw, err := json.Marshal(c) //nolint:gosec // test helper measures Credentials JSON size
	if err != nil {
		panic(err)
	}
	return len(raw)
}

// paddedCreds returns credentials whose encoding (as measured by size) is
// exactly target bytes, padding the opaque ID token.
func paddedCreds(t *testing.T, target int, size func(Credentials) int) Credentials {
	t.Helper()
	c := Credentials{AccessToken: "acc", RefreshToken: "rt-pad", AccountID: "acct-a", IDToken: "x"}
	c.IDToken += strings.Repeat("x", target-size(c))
	if got := size(c); got != target {
		t.Fatalf("padded encoding is %d bytes, want %d", got, target)
	}
	return c
}

// B8: writers refuse credentials their reader would reject, and a refused
// write leaves the previous credentials intact.
func TestCredentialWritersEnforceReaderSizeLimit(t *testing.T) {
	ctx := context.Background()
	t.Run("insecure file", func(t *testing.T) {
		f := newCodexFixture(t)
		mgr := f.manager()
		atLimit := paddedCreds(t, maxAuthFileBytes, fileEncodingSize)
		if err := mgr.Save(ctx, atLimit, true); err != nil {
			t.Fatalf("Save at limit: %v", err)
		}
		if st, err := f.manager().Status(); err != nil || !st.Authenticated {
			t.Fatalf("reopen after limit-size save: %+v, %v", st, err)
		}
		over := atLimit
		over.IDToken += "x"
		over.RefreshToken = "rt-over"
		if err := mgr.Save(ctx, over, true); !errors.Is(err, errCredentialsTooLarge) {
			t.Fatalf("Save over limit err = %v, want errCredentialsTooLarge", err)
		}
		got, _, err := readAuthFile(mgr.FilePath())
		if err != nil || got.RefreshToken != "rt-pad" {
			t.Fatalf("previous file credentials not preserved: %+v, %v", got, err)
		}
	})
	t.Run("keyring", func(t *testing.T) {
		f := newCodexFixture(t)
		mgr := f.manager()
		atLimit := paddedCreds(t, maxAuthFileBytes, keyringEncodingSize)
		if err := mgr.Save(ctx, atLimit, false); err != nil {
			t.Fatalf("Save at limit: %v", err)
		}
		if st, err := f.manager().Status(); err != nil || !st.Authenticated {
			t.Fatalf("reopen after limit-size save: %+v, %v", st, err)
		}
		over := atLimit
		over.IDToken += "x"
		over.RefreshToken = "rt-over"
		if err := mgr.Save(ctx, over, false); !errors.Is(err, errCredentialsTooLarge) {
			t.Fatalf("Save over limit err = %v, want errCredentialsTooLarge", err)
		}
		if got := storedKeyringCreds(t, f.keyring); got.RefreshToken != "rt-pad" {
			t.Fatalf("previous keyring credentials not preserved: %+v", got)
		}
	})
	t.Run("env file", func(t *testing.T) {
		f := newCodexFixture(t)
		envPath := filepath.Join(t.TempDir(), "env-auth.json")
		atLimit := paddedCreds(t, maxAuthFileBytes, fileEncodingSize)
		if err := writeCredentialsFile(envPath, atLimit); err != nil {
			t.Fatalf("write at limit: %v", err)
		}
		t.Setenv(EnvAuthFileVar, envPath)
		if st, err := f.manager().Status(); err != nil || !st.Authenticated || st.Source != SourceEnvFile {
			t.Fatalf("env file at limit unreadable: %+v, %v", st, err)
		}
		over := atLimit
		over.IDToken += "x"
		if err := writeCredentialsFile(envPath, over); !errors.Is(err, errCredentialsTooLarge) {
			t.Fatalf("write over limit err = %v", err)
		}
		if got, _, err := readAuthFile(envPath); err != nil || got.IDToken != atLimit.IDToken {
			t.Fatalf("previous env file not preserved: %v", err)
		}
	})
}

// B8: whatever the file and keyring writers accept, the reader accepts.
func FuzzCredentialWriterReaderAgree(f *testing.F) {
	f.Add("acc", "rt", "acct", "id", "me@example.com", 0)
	f.Add("", "rt", "acct", "", "", 1)
	f.Add("acc", "", "acct", strings.Repeat("z", 1000), "", 300000)
	dir := f.TempDir()
	f.Fuzz(func(t *testing.T, access, refresh, account, idToken, email string, pad int) {
		if pad < 0 || pad > 2*maxAuthFileBytes {
			pad = 0
		}
		creds := Credentials{
			AccessToken:  access,
			RefreshToken: refresh,
			AccountID:    account,
			IDToken:      idToken + strings.Repeat("p", pad),
			Email:        email,
		}
		path := filepath.Join(dir, "auth.json")
		_ = os.Remove(path)
		fileErr := writeCredentialsFile(path, creds)
		keyringRaw, keyringErr := marshalKeyringCredentials(creds)
		if (fileErr != nil) != (keyringErr != nil) && !errors.Is(fileErr, errCredentialsTooLarge) && !errors.Is(keyringErr, errCredentialsTooLarge) {
			t.Fatalf("writers disagree: file=%v keyring=%v", fileErr, keyringErr)
		}
		// Save only stores credentials with an access token and account.
		storable := strings.TrimSpace(enrichCredentials(creds).AccessToken) != "" && strings.TrimSpace(enrichCredentials(creds).AccountID) != ""
		if !storable {
			return
		}
		if fileErr == nil {
			got, _, err := readAuthFile(path)
			if err != nil {
				t.Fatalf("file writer accepted %d-byte credentials the reader rejects: %v", len(creds.IDToken), err)
			}
			if utf8.ValidString(access+refresh+account) && (got.AccessToken != access || got.RefreshToken != refresh) {
				t.Fatalf("file round trip changed tokens")
			}
		}
		if keyringErr == nil {
			if _, _, err := parseAuthJSON(keyringRaw); err != nil {
				t.Fatalf("keyring writer accepted credentials the reader rejects: %v", err)
			}
		}
	})
}

// I8: two managers sharing one keyring and data dir refresh concurrently with
// one-time refresh tokens; no token is ever presented twice, and a fresh
// manager loads the newest credentials without a new login.
func TestMultiManagerConcurrentRefreshOneTimeTokens(t *testing.T) {
	for _, insecure := range []bool{false, true} {
		t.Run(fmt.Sprintf("insecure=%v", insecure), func(t *testing.T) {
			f := newCodexFixture(t)
			ctx := context.Background()
			if err := f.manager().Save(ctx, f.creds("rt-login", -time.Minute), insecure); err != nil {
				t.Fatal(err)
			}
			// Rotated tokens land inside the refresh skew, so every call refreshes.
			f.srv.setMode(oauthModeRotate, 30)

			managers := []*TokenManager{f.manager(), f.manager()}
			var wg sync.WaitGroup
			errs := make(chan error, 64)
			for i, mgr := range managers {
				for j := range 8 {
					wg.Go(func() {
						var err error
						if (i+j)%2 == 0 {
							_, _, err = mgr.AccessToken(ctx)
						} else {
							_, _, err = mgr.ForceRefresh(ctx, "", "acct-a")
						}
						if err != nil {
							errs <- err
						}
					})
				}
			}
			wg.Wait()
			close(errs)
			for err := range errs {
				t.Errorf("concurrent refresh: %v", err)
			}
			if reuses := f.srv.reuses.Load(); reuses != 0 {
				t.Fatalf("spent refresh tokens presented %d times", reuses)
			}

			// A third manager reopens storage and refreshes once more without login.
			fresh := f.manager()
			if _, _, err := fresh.ForceRefresh(ctx, "", "acct-a"); err != nil {
				t.Fatalf("fresh manager refresh: %v", err)
			}
			if reuses := f.srv.reuses.Load(); reuses != 0 {
				t.Fatalf("fresh manager presented a spent token (%d reuses)", reuses)
			}
		})
	}
}

// I8: THIMBLE_CODEX_AUTH_FILE overrides the keyring and insecure file, and
// refreshes rotate that file in place under its own lock.
func TestEnvAuthFileOverrideSource(t *testing.T) {
	f := newCodexFixture(t)
	ctx := context.Background()
	mgr := f.manager()
	if err := mgr.Save(ctx, f.creds("rt-keyring", time.Hour), false); err != nil {
		t.Fatal(err)
	}
	envPath := filepath.Join(t.TempDir(), "mounted", "auth.json")
	if err := writeCredentialsFile(envPath, f.creds("rt-env", -time.Minute)); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvAuthFileVar, envPath)

	st, err := mgr.Status()
	if err != nil || st.Source != SourceEnvFile {
		t.Fatalf("Status = %+v, %v; want env-file source", st, err)
	}
	if keys := mgr.writableLockKeys(); len(keys) != 1 || keys[0] != fileLockKey(envPath) {
		t.Fatalf("writable lock keys = %q, want only the env file", keys)
	}
	if _, _, err = mgr.AccessToken(ctx); err != nil {
		t.Fatalf("AccessToken from env file: %v", err)
	}
	got, _, err := readAuthFile(envPath)
	if err != nil || got.RefreshToken != "rt-rot-1" {
		t.Fatalf("env file after refresh = %+v, %v", got, err)
	}
	if kr := storedKeyringCreds(t, f.keyring); kr.RefreshToken != "rt-keyring" {
		t.Fatalf("keyring modified by env-file refresh: %+v", kr)
	}

	// A missing override is an error, never a silent fallback to the keyring.
	t.Setenv(EnvAuthFileVar, filepath.Join(t.TempDir(), "missing.json"))
	if _, _, err = mgr.AccessToken(ctx); err == nil || !strings.Contains(err.Error(), EnvAuthFileVar) {
		t.Fatalf("AccessToken with missing override err = %v", err)
	}
}
