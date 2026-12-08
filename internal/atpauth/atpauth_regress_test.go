package atpauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bluesky-social/indigo/atproto/atclient"
	"github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/identity"
	"github.com/bluesky-social/indigo/atproto/syntax"
)

// fakePDS is an XRPC server whose refresh tokens work exactly once, like a
// real PDS. Presenting a spent refresh token counts as a reuse.
type fakePDS struct {
	srv    *httptest.Server
	did    syntax.DID
	handle syntax.Handle
	// accessUses is how many authenticated calls a new access token allows;
	// 0 means unlimited.
	accessUses int

	mu             sync.Mutex
	seq            int
	access         map[string]int // remaining uses; -1 = unlimited
	liveRefresh    map[string]bool
	spentRefresh   map[string]bool
	reuses         int
	creates        int
	refreshEntered chan struct{}
	refreshGate    chan struct{}
}

func newFakePDS(t *testing.T, accessUses int) *fakePDS {
	t.Helper()
	p := &fakePDS{
		did:          "did:plc:pdsfake1pdsfake1pdsfake1",
		handle:       "bot.example.com",
		accessUses:   accessUses,
		access:       make(map[string]int),
		liveRefresh:  make(map[string]bool),
		spentRefresh: make(map[string]bool),
	}
	p.srv = httptest.NewServer(http.HandlerFunc(p.serve))
	t.Cleanup(p.srv.Close)
	return p
}

func (p *fakePDS) issueLocked(uses int) (string, string) {
	p.seq++
	acc := fmt.Sprintf("acc-%d", p.seq)
	ref := fmt.Sprintf("ref-%d", p.seq)
	p.access[acc] = uses
	p.liveRefresh[ref] = true
	return acc, ref
}

func (p *fakePDS) newAccessUses() int {
	if p.accessUses == 0 {
		return -1
	}
	return p.accessUses
}

// seed issues a session for did whose access token allows uses calls
// (0 = already expired).
func (p *fakePDS) seed(did syntax.DID, uses int) atclient.PasswordSessionData {
	p.mu.Lock()
	defer p.mu.Unlock()
	acc, ref := p.issueLocked(uses)
	return atclient.PasswordSessionData{AccountDID: did, Host: p.srv.URL, AccessToken: acc, RefreshToken: ref}
}

func (p *fakePDS) expireAccess() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for tok := range p.access {
		p.access[tok] = 0
	}
}

// blockRefresh makes the next refreshSession calls signal refreshEntered and
// wait until the returned release function runs.
func (p *fakePDS) blockRefresh() (entered <-chan struct{}, release func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.refreshEntered = make(chan struct{}, 1)
	p.refreshGate = make(chan struct{})
	gate := p.refreshGate
	var once sync.Once
	return p.refreshEntered, func() { once.Do(func() { close(gate) }) }
}

func (p *fakePDS) isLive(refreshToken string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.liveRefresh[refreshToken]
}

func (p *fakePDS) counts() (reuses, creates int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.reuses, p.creates
}

func writeJSON(w http.ResponseWriter, v map[string]string) {
	if err := json.NewEncoder(w).Encode(v); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func writeXRPCError(w http.ResponseWriter, name string) {
	w.WriteHeader(http.StatusBadRequest)
	writeJSON(w, map[string]string{"error": name, "message": name})
}

func (p *fakePDS) serve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	bearer := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	switch r.URL.Path {
	case "/xrpc/com.atproto.server.createSession":
		p.mu.Lock()
		p.creates++
		acc, ref := p.issueLocked(p.newAccessUses())
		p.mu.Unlock()
		writeJSON(w, map[string]string{
			"did": p.did.String(), "handle": p.handle.String(), "accessJwt": acc, "refreshJwt": ref,
		})
	case "/xrpc/com.atproto.server.refreshSession":
		p.mu.Lock()
		entered, gate := p.refreshEntered, p.refreshGate
		p.mu.Unlock()
		if gate != nil {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-gate
		}
		p.mu.Lock()
		switch {
		case p.liveRefresh[bearer]:
			delete(p.liveRefresh, bearer)
			p.spentRefresh[bearer] = true
			acc, ref := p.issueLocked(p.newAccessUses())
			p.mu.Unlock()
			writeJSON(w, map[string]string{
				"did": p.did.String(), "handle": p.handle.String(), "accessJwt": acc, "refreshJwt": ref,
			})
		case p.spentRefresh[bearer]:
			p.reuses++
			p.mu.Unlock()
			writeXRPCError(w, "ExpiredToken")
		default:
			p.mu.Unlock()
			writeXRPCError(w, "InvalidToken")
		}
	case "/xrpc/com.atproto.server.getServiceAuth",
		"/xrpc/com.atproto.server.getSession",
		"/xrpc/com.atproto.repo.putRecord":
		p.mu.Lock()
		remaining, ok := p.access[bearer]
		if ok && remaining > 0 {
			p.access[bearer] = remaining - 1
		}
		p.mu.Unlock()
		if !ok || remaining == 0 {
			writeXRPCError(w, "ExpiredToken")
			return
		}
		switch r.URL.Path {
		case "/xrpc/com.atproto.server.getServiceAuth":
			writeJSON(w, map[string]string{"token": "svc-" + bearer})
		case "/xrpc/com.atproto.server.getSession":
			writeJSON(w, map[string]string{"did": p.did.String(), "handle": p.handle.String()})
		default:
			writeJSON(w, map[string]string{"uri": "at://x/y/z", "cid": "bafy"})
		}
	case "/xrpc/com.atproto.server.deleteSession":
		w.WriteHeader(http.StatusOK)
	default:
		http.NotFound(w, r)
	}
}

func (p *fakePDS) manager(t *testing.T, backend SecretBackend, stateDir string) *SessionManager {
	t.Helper()
	mgr, err := NewSessionManager(Options{
		StateDir:      stateDir,
		SecretBackend: backend,
		HTTPClient:    p.srv.Client(),
		Directory: &staticDirectory{ident: &identity.Identity{
			DID:    p.did,
			Handle: p.handle,
			Services: map[string]identity.ServiceEndpoint{
				"atproto_pds": {Type: "AtprotoPersonalDataServer", URL: p.srv.URL},
			},
		}},
	})
	if err != nil {
		t.Fatalf("NewSessionManager: %v", err)
	}
	return mgr
}

func getServiceAuth(ctx context.Context, m *SessionManager) error {
	_, err := m.GetServiceAuth(ctx, "did:web:knot.example", "sh.tangled.repo.create")
	return err
}

// TestStoredSessionOperationsLockEveryStoreBeforeResolving moves the active
// account from the keyring to the plaintext file while an operation waits on
// the keyring lock. The operation must still hold the file lock while it
// refreshes the file session. AccessToken shares lockActiveAccount but never
// refreshes, so the in-flight check uses the two operations that do.
func TestStoredSessionOperationsLockEveryStoreBeforeResolving(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(context.Context, *SessionManager) error
	}{
		{"GetServiceAuth", getServiceAuth},
		{"Status", func(ctx context.Context, m *SessionManager) error {
			st, err := m.Status(ctx)
			if err == nil && !st.Authenticated {
				return fmt.Errorf("status not authenticated: %+v", st)
			}
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			pds := newFakePDS(t, 0)
			mgr := pds.manager(t, newFaultBackend(), t.TempDir())
			if err := mgr.store.SavePasswordLogin(ctx, pds.seed("did:plc:keyring1keyring1keyring1", -1), "key.example.com"); err != nil {
				t.Fatal(err)
			}

			unlockKeyring, err := acquireResourceLocks(ctx, mgr.keyringLockKey())
			if err != nil {
				t.Fatal(err)
			}
			entered, release := pds.blockRefresh()
			defer release()
			done := make(chan error, 1)
			go func() { done <- tc.run(ctx, mgr) }()
			// Let the operation reach the keyring lock before the selection moves.
			time.Sleep(100 * time.Millisecond)

			fileSession := pds.seed(pds.did, 0) // expired: the call must refresh
			if err = mgr.insecureStore.SavePasswordLogin("file.example.com", fileSession, true); err != nil {
				t.Fatal(err)
			}
			unlockKeyring()

			select {
			case <-entered:
			case opErr := <-done:
				t.Fatalf("operation finished without refreshing: %v", opErr)
			case <-ctx.Done():
				t.Fatal("refresh never started")
			}
			lockCtx, lockCancel := context.WithTimeout(ctx, 200*time.Millisecond)
			unlockFile, lockErr := acquireResourceLocks(lockCtx, mgr.insecureFileLockKey())
			lockCancel()
			if lockErr == nil {
				unlockFile()
				t.Fatal("file-store lock was free while the file session was being refreshed")
			}
			release()
			if err = <-done; err != nil {
				t.Fatalf("operation: %v", err)
			}
			stored, _, err := mgr.insecureStore.GetPasswordSession()
			if err != nil || !pds.isLive(stored.RefreshToken) {
				t.Fatalf("file session after refresh = (%+v, %v), want the live rotated token", stored, err)
			}
		})
	}
}

func TestGuardedOAuthStoreFileRefreshIsCompareAndSwap(t *testing.T) {
	ctx := context.Background()
	mgr, err := NewSessionManager(Options{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	did := syntax.DID("did:plc:filecas1filecas1filecas1")
	session := func(refresh string) oauth.ClientSessionData {
		return oauth.ClientSessionData{AccountDID: did, SessionID: "s", AccessToken: "a-" + refresh, RefreshToken: refresh}
	}
	if err = mgr.insecureStore.SaveOAuthLogin(session("r-current"), "h", "cb", "cid", true); err != nil {
		t.Fatal(err)
	}
	guarded := &guardedOAuthStore{
		mgr: mgr, source: sessionSourceInsecureFile, inner: mgr.insecureStore,
		expectedRefresh: "r-stale", callerHoldsLock: true,
	}
	if err = guarded.SaveSession(ctx, session("r-from-stale")); err != nil {
		t.Fatal(err)
	}
	got, err := mgr.insecureStore.GetSession(ctx, did, "")
	if err != nil || got.RefreshToken != "r-current" {
		t.Fatalf("stale refresh overwrote the file: (%+v, %v)", got, err)
	}
	if guarded.expectedRefresh != "r-stale" {
		t.Fatalf("expectedRefresh advanced to %q without a write", guarded.expectedRefresh)
	}

	guarded.expectedRefresh = "r-current"
	if err = guarded.SaveSession(ctx, session("r-next")); err != nil {
		t.Fatal(err)
	}
	got, err = mgr.insecureStore.GetSession(ctx, did, "")
	if err != nil || got.RefreshToken != "r-next" || guarded.expectedRefresh != "r-next" {
		t.Fatalf("matching refresh = (%+v, %v, expected %q), want r-next", got, err, guarded.expectedRefresh)
	}
}

func TestOAuthClientIdentityTravelsWithSecret(t *testing.T) {
	ctx := context.Background()
	backend := newFaultBackend()
	store := NewKeyringStore(backend)
	did := syntax.DID("did:plc:ident111ident111ident111")
	session := func(refresh string) oauth.ClientSessionData {
		return oauth.ClientSessionData{AccountDID: did, SessionID: "s", AccessToken: "a-" + refresh, RefreshToken: refresh, Scopes: DefaultScopes()}
	}
	if err := store.SaveOAuthLogin(ctx, session("r1"), "h", "http://127.0.0.1:1/cb", "client-1"); err != nil {
		t.Fatal(err)
	}

	// A re-login whose index write fails leaves the old identity in the index.
	backend.setFaults(faultNone, faultIndexOnly, faultNone)
	if err := store.SaveOAuthLogin(ctx, session("r2"), "h", "http://127.0.0.1:2/cb", "client-2"); !errors.Is(err, errInjectedBackend) {
		t.Fatalf("SaveOAuthLogin with index fault: %v", err)
	}
	backend.setFaults(faultNone, faultNone, faultNone)
	account, err := store.Account(did.String())
	if err != nil || account.ClientID != "client-1" {
		t.Fatalf("index account = (%+v, %v), want the old client-1 entry", account, err)
	}
	resolved, err := store.ResolveOAuthClient(account)
	if err != nil || resolved.ClientID != "client-2" || resolved.CallbackURL != "http://127.0.0.1:2/cb" {
		t.Fatalf("ResolveOAuthClient = (%+v, %v), want the identity that minted r2", resolved, err)
	}

	// A refresh keeps the identity stored with the session.
	if applied, refreshErr := store.RefreshSession("r2", session("r3")); !applied || refreshErr != nil {
		t.Fatalf("RefreshSession = (%v, %v)", applied, refreshErr)
	}
	if resolved, resolveErr := store.ResolveOAuthClient(account); resolveErr != nil || resolved.ClientID != "client-2" {
		t.Fatalf("identity after refresh = (%+v, %v), want client-2", resolved, resolveErr)
	}

	// Legacy secrets (raw ClientSessionData, no "v") fall back to the index
	// and are upgraded to the envelope on the next refresh.
	raw, err := json.Marshal(session("legacy")) //nolint:gosec // test marshals OAuth session fixture
	if err != nil {
		t.Fatal(err)
	}
	if err = backend.Set(keyringService, sessionKey(did.String()), string(raw)); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetSession(ctx, did, "")
	if err != nil || got.RefreshToken != "legacy" {
		t.Fatalf("GetSession(legacy) = (%+v, %v)", got, err)
	}
	if resolved, resolveErr := store.ResolveOAuthClient(account); resolveErr != nil || resolved.ClientID != "client-1" {
		t.Fatalf("legacy identity = (%+v, %v), want index client-1", resolved, resolveErr)
	}
	if applied, refreshErr := store.RefreshSession("legacy", session("r4")); !applied || refreshErr != nil {
		t.Fatalf("RefreshSession(legacy) = (%v, %v)", applied, refreshErr)
	}
	stored, _ := backend.rawValue(keyringService, sessionKey(did.String()))
	var env oauthSecretEnvelope
	if err := json.Unmarshal([]byte(stored), &env); err != nil || env.V != oauthSecretVersion || env.ClientID != "client-1" || env.Session.RefreshToken != "r4" {
		t.Fatalf("upgraded secret = %s (%v)", stored, err)
	}
}

func TestKeyringLogoutUnlistsBeforeDeletingSecret(t *testing.T) {
	ctx := context.Background()
	backend := newFaultBackend()
	store := NewKeyringStore(backend)
	did := syntax.DID("did:plc:logout11logout11logout11")
	if err := store.SavePasswordLogin(ctx, atclient.PasswordSessionData{AccountDID: did, AccessToken: "a", RefreshToken: "r"}, "h"); err != nil {
		t.Fatal(err)
	}
	backend.setFaults(faultNone, faultNone, faultSecretOnly)
	if err := store.DeletePasswordSession(ctx, did); !errors.Is(err, errInjectedBackend) {
		t.Fatalf("DeletePasswordSession with delete fault: %v", err)
	}
	backend.setFaults(faultNone, faultNone, faultNone)
	accounts, _, err := store.Accounts()
	if err != nil || len(accounts) != 0 {
		t.Fatalf("accounts after failed secret delete = (%+v, %v), want none listed", accounts, err)
	}
}

func writeCorruptCredentials(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), credentialsDirectoryMode); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{not-json"), credentialsFileMode); err != nil {
		t.Fatal(err)
	}
}

func TestCorruptCredentialsFileDoesNotBlockKeyring(t *testing.T) {
	ctx := context.Background()
	pds := newFakePDS(t, 0)
	backend := newFaultBackend()
	stateDir := t.TempDir()
	mgr := pds.manager(t, backend, stateDir)
	path := mgr.insecureStore.path
	writeCorruptCredentials(t, path)

	if err := mgr.LoginWithPassword(ctx, pds.handle.String(), "app-password", false); err != nil {
		t.Fatalf("keyring login with corrupt credentials file: %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("corrupt credentials file still in place after keyring login: %v", err)
	}
	if q, err := mgr.insecureStore.quarantinedFiles(); err != nil || len(q) != 1 {
		t.Fatalf("quarantined files = (%v, %v), want 1", q, err)
	}
	if _, err := mgr.AccessToken(ctx); err != nil {
		t.Fatalf("AccessToken after keyring login: %v", err)
	}
	fresh := pds.manager(t, backend, stateDir)
	if st, err := fresh.Status(ctx); err != nil || !st.Authenticated {
		t.Fatalf("fresh manager Status = (%+v, %v)", st, err)
	}

	// An explicit keyring selection resolves without reading the file.
	writeCorruptCredentials(t, path)
	if _, err := mgr.AccessToken(ctx); err != nil {
		t.Fatalf("AccessToken with keyring selected and corrupt file: %v", err)
	}

	if err := mgr.LogoutAll(ctx); err != nil {
		t.Fatalf("LogoutAll: %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("LogoutAll left the corrupt credentials file: %v", err)
	}
	if q, err := mgr.insecureStore.quarantinedFiles(); err != nil || len(q) != 0 {
		t.Fatalf("LogoutAll left quarantined files: (%v, %v)", q, err)
	}
	if accounts, _, err := mgr.store.Accounts(); err != nil || len(accounts) != 0 {
		t.Fatalf("keyring accounts after LogoutAll = (%+v, %v)", accounts, err)
	}
	if err := mgr.LogoutAll(ctx); !errors.Is(err, ErrNotAuthenticated) {
		t.Fatalf("second LogoutAll = %v, want ErrNotAuthenticated", err)
	}
}

func TestDeactivateUnreadableFileDoesNotQuarantine(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs POSIX permissions enforced for the current user")
	}
	store, err := newInsecureFileStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SavePasswordLogin("h", atclient.PasswordSessionData{AccountDID: "did:plc:perm1111perm1111perm1111", AccessToken: "a", RefreshToken: "r"}, true); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(store.path, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(store.path, credentialsFileMode) })
	if err := store.setActive(false); err != nil {
		t.Fatalf("setActive(false) on unreadable file: %v", err)
	}
	if _, err := os.Lstat(store.path); err != nil {
		t.Fatalf("unreadable (not corrupt) credentials file was moved: %v", err)
	}
	if q, _ := store.quarantinedFiles(); len(q) != 0 {
		t.Fatalf("unreadable file was quarantined: %v", q)
	}
}

// paddedPasswordSession returns a session whose encoding, as measured by
// size, is exactly target bytes. Each padding byte adds one encoded byte.
func paddedPasswordSession(tb testing.TB, target int, size func(atclient.PasswordSessionData) int) atclient.PasswordSessionData {
	tb.Helper()
	sess := atclient.PasswordSessionData{AccountDID: "did:plc:size1111size1111size1111", Host: "https://pds.example.com", RefreshToken: "r"}
	base := size(sess)
	if base > target {
		tb.Fatalf("base encoding %d exceeds target %d", base, target)
	}
	sess.AccessToken = strings.Repeat("a", target-base)
	if got := size(sess); got != target {
		tb.Fatalf("padded encoding is %d bytes, want %d", got, target)
	}
	return sess
}

func fileRecordSize(tb testing.TB) func(atclient.PasswordSessionData) int {
	tb.Helper()
	return func(s atclient.PasswordSessionData) int {
		tb.Helper()
		data, err := json.Marshal(credentialRecord{Handle: "h", Session: &s, Active: true})
		if err != nil {
			tb.Fatal(err)
		}
		return len(data)
	}
}

func keyringSecretSize(tb testing.TB) func(atclient.PasswordSessionData) int {
	tb.Helper()
	return func(s atclient.PasswordSessionData) int {
		tb.Helper()
		data, err := json.Marshal(s) //nolint:gosec // test helper measures PasswordSessionData JSON size
		if err != nil {
			tb.Fatal(err)
		}
		return len(data)
	}
}

func TestAtpCredentialWritersEnforceReaderSizeLimit(t *testing.T) {
	ctx := context.Background()
	prev := atclient.PasswordSessionData{AccountDID: "did:plc:size1111size1111size1111", Host: "https://pds.example.com", AccessToken: "prev", RefreshToken: "prev-r"}

	t.Run("file", func(t *testing.T) {
		dir := t.TempDir()
		store, _ := newInsecureFileStore(dir)
		read := func() atclient.PasswordSessionData {
			reopened, _ := newInsecureFileStore(dir)
			got, _, err := reopened.GetPasswordSession()
			if err != nil {
				t.Fatalf("read back: %v", err)
			}
			return *got
		}
		if err := store.SavePasswordLogin("h", prev, true); err != nil {
			t.Fatal(err)
		}
		atLimit := paddedPasswordSession(t, maxCredentialsFileBytes, fileRecordSize(t))
		if err := store.SavePasswordLogin("h", atLimit, true); err != nil {
			t.Fatalf("write at limit: %v", err)
		}
		if got := read(); got != atLimit {
			t.Fatal("value at the limit did not survive reopen")
		}
		over := paddedPasswordSession(t, maxCredentialsFileBytes+1, fileRecordSize(t))
		if err := store.SavePasswordLogin("h", over, true); !errors.Is(err, errCredentialsTooLarge) {
			t.Fatalf("write over limit = %v, want errCredentialsTooLarge", err)
		}
		if got := read(); got != atLimit {
			t.Fatal("rejected write replaced the previous value")
		}
	})

	t.Run("keyring", func(t *testing.T) {
		backend := newFaultBackend()
		store := NewKeyringStore(backend)
		read := func() atclient.PasswordSessionData {
			got, err := NewKeyringStore(backend).GetPasswordSession(ctx, prev.AccountDID)
			if err != nil {
				t.Fatalf("read back: %v", err)
			}
			return *got
		}
		if err := store.SavePasswordLogin(ctx, prev, "h"); err != nil {
			t.Fatal(err)
		}
		atLimit := paddedPasswordSession(t, maxDecompressedSecretBytes, keyringSecretSize(t))
		if err := store.SavePasswordLogin(ctx, atLimit, "h"); err != nil {
			t.Fatalf("write at limit: %v", err)
		}
		if got := read(); got != atLimit {
			t.Fatal("value at the limit did not survive reopen")
		}
		over := paddedPasswordSession(t, maxDecompressedSecretBytes+1, keyringSecretSize(t))
		if err := store.SavePasswordLogin(ctx, over, "h"); !errors.Is(err, errCredentialsTooLarge) {
			t.Fatalf("write over limit = %v, want errCredentialsTooLarge", err)
		}
		if got := read(); got != atLimit {
			t.Fatal("rejected write replaced the previous value")
		}
	})
}

// FuzzAtpCredentialWriterReaderAgree checks that every session a writer
// accepts reads back unchanged, and that rejections are size rejections.
func FuzzAtpCredentialWriterReaderAgree(f *testing.F) {
	f.Add("tok", uint32(0))
	f.Add("<&> ", uint32(maxCredentialsFileBytes-200))
	f.Add("x", uint32(maxCredentialsFileBytes))
	f.Add("é", uint32(maxDecompressedSecretBytes+10))
	f.Fuzz(func(t *testing.T, token string, padLen uint32) {
		token = strings.ToValidUTF8(token, "")
		pad := strings.Repeat("p", int(padLen%(maxCredentialsFileBytes+4096)))
		sess := atclient.PasswordSessionData{AccountDID: "did:plc:fuzz1111fuzz1111fuzz1111", Host: "https://pds.example.com", AccessToken: token + pad, RefreshToken: "r"}

		dir := t.TempDir()
		fileStore, _ := newInsecureFileStore(dir)
		if err := fileStore.SavePasswordLogin("h", sess, true); err != nil {
			if !errors.Is(err, errCredentialsTooLarge) {
				t.Fatalf("file write: %v", err)
			}
		} else {
			reopened, _ := newInsecureFileStore(dir)
			got, _, err := reopened.GetPasswordSession()
			if err != nil || *got != sess {
				t.Fatalf("file reader rejected an accepted write: %v", err)
			}
		}

		backend := newFaultBackend()
		if err := NewKeyringStore(backend).SavePasswordLogin(context.Background(), sess, "h"); err != nil {
			if !errors.Is(err, errCredentialsTooLarge) {
				t.Fatalf("keyring write: %v", err)
			}
			return
		}
		got, err := NewKeyringStore(backend).GetPasswordSession(context.Background(), sess.AccountDID)
		if err != nil || *got != sess {
			t.Fatalf("keyring reader rejected an accepted write: %v", err)
		}
	})
}

// TestPasswordRefreshPersistsAfterTransientGetFault: a refresh whose persist
// fails on a keyring read must not advance the expected token, so the next
// rotation still replaces the stored (now spent) token with the newest one.
func TestPasswordRefreshPersistsAfterTransientGetFault(t *testing.T) {
	ctx := context.Background()
	pds := newFakePDS(t, 0)
	backend := newFaultBackend()
	mgr := pds.manager(t, backend, t.TempDir())
	if err := mgr.store.SavePasswordLogin(ctx, pds.seed(pds.did, 0), "bot"); err != nil {
		t.Fatal(err)
	}

	var (
		latest string
		out    map[string]any
	)
	err := mgr.doAuthenticated(ctx, func(client *atclient.APIClient) error {
		backend.setFaults(faultSecretOnly, faultNone, faultNone)
		if err := client.Get(ctx, "com.atproto.server.getSession", nil, &out); err != nil {
			return fmt.Errorf("first call: %w", err)
		}
		backend.setFaults(faultNone, faultNone, faultNone)
		pds.expireAccess()
		if err := client.Get(ctx, "com.atproto.server.getSession", nil, &out); err != nil {
			return fmt.Errorf("second call: %w", err)
		}
		pwAuth, ok := client.Auth.(*atclient.PasswordAuth)
		if !ok {
			return fmt.Errorf("unexpected auth type %T", client.Auth)
		}
		_, latest = pwAuth.GetTokens()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	stored, err := mgr.store.GetPasswordSession(ctx, pds.did)
	if err != nil {
		t.Fatal(err)
	}
	if stored.RefreshToken != latest || !pds.isLive(stored.RefreshToken) {
		t.Fatalf("stored refresh token %q, want the newest live token %q", stored.RefreshToken, latest)
	}
}

// TestMultiManagerConcurrentRefreshOneTimeTokens runs two managers over one
// keyring and state directory against a PDS whose access tokens last a single
// call, so most operations rotate the one-time refresh token.
func TestMultiManagerConcurrentRefreshOneTimeTokens(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pds := newFakePDS(t, 1)
	backend := newFaultBackend()
	stateDir := t.TempDir()
	managers := []*SessionManager{pds.manager(t, backend, stateDir), pds.manager(t, backend, stateDir)}
	if err := managers[0].store.SavePasswordLogin(ctx, pds.seed(pds.did, 1), "bot"); err != nil {
		t.Fatal(err)
	}

	const workersPerManager, opsPerWorker = 3, 6
	var wg sync.WaitGroup
	errs := make(chan error, len(managers)*workersPerManager*opsPerWorker)
	for _, mgr := range managers {
		for w := range workersPerManager {
			wg.Go(func() {
				for i := range opsPerWorker {
					var err error
					if (w+i)%3 == 0 {
						_, err = mgr.AccessToken(ctx)
					} else {
						err = getServiceAuth(ctx, mgr)
					}
					if err != nil {
						errs <- err
					}
				}
			})
		}
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent operation: %v", err)
	}
	if reuses, _ := pds.counts(); reuses != 0 {
		t.Fatalf("refresh tokens reused %d times", reuses)
	}

	third := pds.manager(t, backend, stateDir)
	stored, err := third.store.GetPasswordSession(ctx, pds.did)
	if err != nil || !pds.isLive(stored.RefreshToken) {
		t.Fatalf("reopened store = (%+v, %v), want the live newest token", stored, err)
	}
	if err := getServiceAuth(ctx, third); err != nil {
		t.Fatalf("fresh manager: %v", err)
	}
	if reuses, creates := pds.counts(); reuses != 0 || creates != 0 {
		t.Fatalf("after reopen: reuses=%d logins=%d, want 0 and 0", reuses, creates)
	}
}
