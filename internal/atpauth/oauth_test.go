package atpauth_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/alyraffauf/thimble/internal/atpauth"
	"github.com/bluesky-social/indigo/atproto/atclient"
	"github.com/bluesky-social/indigo/atproto/atcrypto"
	"github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/identity"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/zalando/go-keyring"
	"pgregory.net/rapid"
)

type memSecretBackend struct {
	mu    sync.Mutex
	items map[string]string
}

func newMemSecretBackend() *memSecretBackend {
	return &memSecretBackend{items: make(map[string]string)}
}

func (m *memSecretBackend) Get(service, user string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	val, ok := m.items[service+"\x00"+user]
	if !ok {
		return "", keyring.ErrNotFound
	}
	return val, nil
}

func (m *memSecretBackend) Set(service, user, password string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.items[service+"\x00"+user] = password
	return nil
}

func (m *memSecretBackend) Delete(service, user string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := service + "\x00" + user
	if _, ok := m.items[key]; !ok {
		return keyring.ErrNotFound
	}
	delete(m.items, key)
	return nil
}

func TestKeyringAndInsecureFilePasswordLoginSwitchAndLogout(t *testing.T) {
	const (
		did1    = "did:plc:acct1111111111111111111"
		handle1 = "one.example.com"
		did2    = "did:plc:acct2222222222222222222"
		handle2 = "two.example.com"
	)

	mux := http.NewServeMux()
	mux.HandleFunc("/xrpc/com.atproto.server.createSession", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Identifier string `json:"identifier"`
			Password   string `json:"password"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch body.Identifier {
		case did1, handle1:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"did": did1, "handle": handle1, "accessJwt": "acc-1", "refreshJwt": "ref-1",
			})
		case did2, handle2:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"did": did2, "handle": handle2, "accessJwt": "acc-2", "refreshJwt": "ref-2",
			})
		default:
			w.WriteHeader(http.StatusUnauthorized)
		}
	})
	mux.HandleFunc("/xrpc/com.atproto.server.getSession", func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Authorization") {
		case "Bearer acc-1":
			_ = json.NewEncoder(w).Encode(map[string]any{"did": did1, "handle": handle1})
		case "Bearer acc-2":
			_ = json.NewEncoder(w).Encode(map[string]any{"did": did2, "handle": handle2})
		default:
			w.WriteHeader(http.StatusUnauthorized)
		}
	})
	mux.HandleFunc("/xrpc/com.atproto.server.getServiceAuth", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"token": "jwt-" + r.Header.Get("Authorization")})
	})
	mux.HandleFunc("/xrpc/com.atproto.server.deleteSession", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	pds := httptest.NewServer(mux)
	defer pds.Close()

	dir := &staticDirectory{ids: map[string]*identity.Identity{
		did1: {
			DID:      syntax.DID(did1),
			Handle:   syntax.Handle(handle1),
			Services: map[string]identity.ServiceEndpoint{"atproto_pds": {Type: "AtprotoPersonalDataServer", URL: pds.URL}},
		},
		did2: {
			DID:      syntax.DID(did2),
			Handle:   syntax.Handle(handle2),
			Services: map[string]identity.ServiceEndpoint{"atproto_pds": {Type: "AtprotoPersonalDataServer", URL: pds.URL}},
		},
	}}

	backend := newMemSecretBackend()
	stateDir := t.TempDir()
	if err := os.Chmod(stateDir, 0o755); err != nil {
		t.Fatalf("chmod stateDir: %v", err)
	}
	mgr, err := atpauth.NewSessionManager(atpauth.Options{
		StateDir:      stateDir,
		SecretBackend: backend,
		HTTPClient:    pds.Client(),
		Directory:     dir,
	})
	if err != nil {
		t.Fatalf("NewSessionManager: %v", err)
	}

	ctx := context.Background()
	if err := mgr.LoginWithPassword(ctx, handle1, "pw1", false); err != nil {
		t.Fatalf("LoginWithPassword(keyring): %v", err)
	}
	if err := mgr.LoginWithPassword(ctx, handle2, "pw2", true); err != nil {
		t.Fatalf("LoginWithPassword(insecure): %v", err)
	}

	// Verify insecure credentials file was written with 0600 inside 0700 auth/
	// directory without mutating stateDir permissions.
	authDir := filepath.Join(stateDir, "auth")
	if info, err := os.Stat(authDir); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("auth dir mode = %v (err=%v), want 0700", info, err)
	}
	if info, err := os.Stat(stateDir); err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("stateDir mode = %o (err=%v), want unchanged 0755", info.Mode().Perm(), err)
	}
	credPath := filepath.Join(authDir, "credentials.json")
	info, err := os.Stat(credPath)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("credentials.json mode = %v (err=%v), want 0600", info, err)
	}

	accounts, activeDID, err := mgr.Accounts()
	if err != nil || len(accounts) != 2 || activeDID != did2 {
		t.Fatalf("Accounts = (%+v, active=%q, err=%v)", accounts, activeDID, err)
	}

	// Status, AccessToken, ResolveHandle, and GetServiceAuth should use active account (did2, insecure file).
	st, err := mgr.Status(ctx)
	if err != nil || !st.Authenticated || st.DID != did2 || st.Status != atpauth.SessionStatusActive || st.Method != atpauth.AuthMethodPassword {
		t.Fatalf("Status(did2) = (%+v, %v)", st, err)
	}
	accessTok, err := mgr.AccessToken(ctx)
	if err != nil || accessTok != "acc-2" {
		t.Fatalf("AccessToken(did2) = (%q, %v), want acc-2", accessTok, err)
	}
	if got := mgr.ResolveHandle(ctx, did2); got != handle2 {
		t.Fatalf("ResolveHandle(did2) = %q, want %q", got, handle2)
	}
	tok, err := mgr.GetServiceAuth(ctx, "did:plc:repo", "com.atproto.repo.createRecord")
	if err != nil || !strings.Contains(tok, "acc-2") {
		t.Fatalf("GetServiceAuth(did2) = (%q, %v)", tok, err)
	}

	// Switch back to keyring account (did1).
	if _, err := mgr.SelectAccount(ctx, handle1); err != nil {
		t.Fatalf("SelectAccount(handle1): %v", err)
	}
	gotDID, err := mgr.CurrentDID(ctx)
	if err != nil || gotDID.String() != did1 {
		t.Fatalf("CurrentDID = (%q, %v), want %s", gotDID, err, did1)
	}

	// Re-logging the SAME DID with --insecure must make the file store win over keyring.
	if err := mgr.LoginWithPassword(ctx, handle1, "pw1", true); err != nil {
		t.Fatalf("LoginWithPassword(same DID --insecure): %v", err)
	}
	if _, err := os.Stat(credPath); err != nil {
		t.Fatalf("expected credentials.json to exist after --insecure relogin: %v", err)
	}
	if err := mgr.Logout(ctx); err != nil {
		t.Fatalf("Logout(insecure same DID): %v", err)
	}
	if _, err := os.Stat(credPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected Logout to target active --insecure credentials.json, stat err = %v", err)
	}

	// LogoutAll clears remaining keyring account cleanly.
	if err := mgr.LogoutAll(ctx); err != nil {
		t.Fatalf("LogoutAll: %v", err)
	}
	if mgr.Configured() {
		t.Fatal("expected unconfigured manager after LogoutAll")
	}

	// Corrupt credentials.json must surface an explicit error from Status rather
	// than looking like a logged-out account.
	if err := os.WriteFile(credPath, []byte("{not-json"), 0o600); err != nil {
		t.Fatalf("write corrupt credentials: %v", err)
	}
	if _, err := mgr.Status(ctx); err == nil {
		t.Fatal("expected Status() to return an error for corrupt credentials.json")
	}
}

func TestKeyringOAuthSessionResumeScopeValidationAndCompression(t *testing.T) {
	const (
		did    = "did:plc:oauth111111111111111111"
		handle = "oauth.example.com"
	)

	backend := newMemSecretBackend()
	store := atpauth.NewKeyringStore(backend)
	ctx := context.Background()

	// Seed a large (>1024 bytes) OAuth session to exercise gzip+base64 secret compression.
	dpopKey, err := atcrypto.GeneratePrivateKeyP256()
	if err != nil {
		t.Fatalf("GeneratePrivateKeyP256: %v", err)
	}
	bigToken := strings.Repeat("a", 1500)
	baseSession := oauth.ClientSessionData{
		AccountDID:              syntax.DID(did),
		HostURL:                 "https://pds.example.com",
		AccessToken:             bigToken,
		DPoPPrivateKeyMultibase: dpopKey.Multibase(),
		Scopes:                  atpauth.DefaultScopes(),
	}
	if err := store.SaveSession(ctx, baseSession); err != nil {
		t.Fatalf("SaveSession: %v", err)
	}
	if err := store.SetAccountHandle(did, handle); err != nil {
		t.Fatalf("SetAccountHandle: %v", err)
	}

	// Verify compressed storage prefix was applied in the backend.
	raw, err := backend.Get("io.github.alyraffauf.thimble", "oauth:"+did)
	if err != nil || !strings.HasPrefix(raw, "gzip:") {
		t.Fatalf("expected gzip-compressed keyring secret, got prefix %q (err=%v)", raw[:min(10, len(raw))], err)
	}

	// Missing CallbackURL/ClientID must fail with an actionable client-identity error.
	mgr, err := atpauth.NewSessionManager(atpauth.Options{
		SecretBackend: backend,
	})
	if err != nil {
		t.Fatalf("NewSessionManager: %v", err)
	}
	if _, err := mgr.AccessToken(ctx); err == nil || !strings.Contains(err.Error(), "missing the login client identity") {
		t.Fatalf("AccessToken without client identity err = %v", err)
	}

	// Persist loopback client identity; now resume succeeds.
	callbackURL := "http://127.0.0.1:43210/callback"
	cfg := oauth.NewLocalhostConfig(callbackURL, atpauth.DefaultScopes())
	if err := store.SetAccountOAuthClient(did, callbackURL, cfg.ClientID); err != nil {
		t.Fatalf("SetAccountOAuthClient: %v", err)
	}
	gotDID, err := mgr.CurrentDID(ctx)
	if err != nil || gotDID.String() != did {
		t.Fatalf("CurrentDID with persisted client identity = (%q, %v)", gotDID, err)
	}

	// Replace session with missing required scopes.
	stale := baseSession
	stale.Scopes = []string{"atproto"}
	if err := store.SaveSession(ctx, stale); err != nil {
		t.Fatalf("SaveSession(stale): %v", err)
	}
	// Read-only OAuthSessionHasScope and CurrentDID must NOT delete stored credentials.
	if has, isOAuth, err := mgr.OAuthSessionHasScope(ctx, atpauth.ScopePutRecord); err != nil || !isOAuth || has {
		t.Fatalf("OAuthSessionHasScope(stale) = (%v, %v, %v), want (false, true, nil)", has, isOAuth, err)
	}
	if _, err := mgr.CurrentDID(ctx); !errors.Is(err, atpauth.ErrOAuthScopeMismatch) {
		t.Fatalf("CurrentDID(stale scopes) err = %v, want ErrOAuthScopeMismatch", err)
	}
	if _, err := store.GetSession(ctx, syntax.DID(did), ""); err != nil {
		t.Fatalf("read-only CurrentDID unexpectedly deleted session: %v", err)
	}

	// Locked AccessToken path invalidates the stale session under the write lock.
	if _, err := mgr.AccessToken(ctx); !errors.Is(err, atpauth.ErrOAuthScopeMismatch) {
		t.Fatalf("AccessToken(stale scopes) err = %v, want ErrOAuthScopeMismatch", err)
	}
	if _, err := store.GetSession(ctx, syntax.DID(did), ""); !errors.Is(err, keyring.ErrNotFound) {
		t.Fatalf("expected stale OAuth session to be deleted by locked AccessToken, got err = %v", err)
	}
}

func TestKeyringStoreAccountStateMachineProperty(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		backend := newMemSecretBackend()
		store := atpauth.NewKeyringStore(backend)
		ctx := context.Background()

		dids := []string{
			"did:plc:aaaaaaaaaaaaaaaaaaaaaaaa",
			"did:plc:bbbbbbbbbbbbbbbbbbbbbbbb",
			"did:plc:cccccccccccccccccccccccc",
		}
		modelMethod := map[string]string{}
		activeDID := ""

		steps := rapid.IntRange(1, 30).Draw(t, "steps")
		for i := 0; i < steps; i++ {
			did := rapid.SampledFrom(dids).Draw(t, "did")
			op := rapid.IntRange(0, 4).Draw(t, "op")
			switch op {
			case 0: // Save OAuth session
				err := store.SaveSession(ctx, oauth.ClientSessionData{
					AccountDID:  syntax.DID(did),
					HostURL:     "https://pds.example.com",
					AccessToken: "tok",
					Scopes:      atpauth.DefaultScopes(),
				})
				if err != nil {
					t.Fatalf("SaveSession: %v", err)
				}
				modelMethod[did] = atpauth.AuthMethodOAuth
				if activeDID == "" {
					activeDID = did
				}
			case 1: // Save password session
				err := store.SavePasswordSession(ctx, atclient.PasswordSessionData{
					AccountDID:   syntax.DID(did),
					Host:         "https://pds.example.com",
					AccessToken:  "acc",
					RefreshToken: "ref",
				})
				if err != nil {
					t.Fatalf("SavePasswordSession: %v", err)
				}
				modelMethod[did] = atpauth.AuthMethodPassword
				if activeDID == "" {
					activeDID = did
				}
			case 2: // Select account
				_, err := store.SelectAccount(did)
				if _, ok := modelMethod[did]; ok {
					if err != nil {
						t.Fatalf("SelectAccount(%s) failed unexpectedly: %v", did, err)
					}
					activeDID = did
				} else if !errors.Is(err, keyring.ErrNotFound) {
					t.Fatalf("SelectAccount(%s) err = %v, want ErrNotFound", did, err)
				}
			case 3: // Delete OAuth session
				if err := store.DeleteSession(ctx, syntax.DID(did), ""); err != nil {
					t.Fatalf("DeleteSession: %v", err)
				}
				if modelMethod[did] == atpauth.AuthMethodOAuth {
					delete(modelMethod, did)
				}
			case 4: // Delete password session
				if err := store.DeletePasswordSession(ctx, syntax.DID(did)); err != nil {
					t.Fatalf("DeletePasswordSession: %v", err)
				}
				if modelMethod[did] == atpauth.AuthMethodPassword {
					delete(modelMethod, did)
				}
			}

			accounts, gotActive, err := store.Accounts()
			if err != nil {
				t.Fatalf("Accounts: %v", err)
			}
			if len(accounts) != len(modelMethod) {
				t.Fatalf("account count = %d, want %d (%+v vs %+v)", len(accounts), len(modelMethod), accounts, modelMethod)
			}
			for _, acct := range accounts {
				if modelMethod[acct.DID] != acct.Method {
					t.Fatalf("account %s method = %q, want %q", acct.DID, acct.Method, modelMethod[acct.DID])
				}
			}
			if len(modelMethod) == 0 && gotActive != "" {
				t.Fatalf("got activeDID %q with 0 accounts", gotActive)
			}
			if len(modelMethod) > 0 {
				if _, ok := modelMethod[gotActive]; !ok {
					t.Fatalf("activeDID %q not in stored accounts %+v", gotActive, modelMethod)
				}
				activeDID = gotActive
			} else {
				activeDID = ""
			}
		}
	})
}

func TestOAuthPreUpgradeScopesPreserveSession(t *testing.T) {
	ctx := context.Background()
	const did = "did:plc:upgrade1111111111111111"

	backend := newMemSecretBackend()
	store := atpauth.NewKeyringStore(backend)

	dpopKey, err := atcrypto.GeneratePrivateKeyP256()
	if err != nil {
		t.Fatalf("GeneratePrivateKeyP256: %v", err)
	}

	// Save a pre-upgrade OAuth session with baseline RequiredScopes (no ScopePutRecord).
	if err := store.SaveSession(ctx, oauth.ClientSessionData{
		AccountDID:              syntax.DID(did),
		SessionID:               "pre-upgrade-sess",
		HostURL:                 "https://pds.example.com",
		AuthServerURL:           "https://pds.example.com",
		AuthServerTokenEndpoint: "https://pds.example.com/oauth/token",
		Scopes:                  atpauth.RequiredScopes(),
		AccessToken:             "acc-pre-upgrade",
		RefreshToken:            "ref-pre-upgrade",
		DPoPPrivateKeyMultibase: dpopKey.Multibase(),
	}); err != nil {
		t.Fatalf("SaveSession: %v", err)
	}
	callbackURL := "http://127.0.0.1:43211/callback"
	oauthCfg := oauth.NewLocalhostConfig(callbackURL, atpauth.RequiredScopes())
	if err := store.SetAccountOAuthClient(did, callbackURL, oauthCfg.ClientID); err != nil {
		t.Fatalf("SetAccountOAuthClient: %v", err)
	}

	mgr, err := atpauth.NewSessionManager(atpauth.Options{
		DID:           did,
		SecretBackend: backend,
	})
	if err != nil {
		t.Fatalf("NewSessionManager: %v", err)
	}

	// Resuming the pre-upgrade session must succeed without deleting credentials.
	if gotDID, err := mgr.CurrentDID(ctx); err != nil || gotDID.String() != did {
		t.Fatalf("CurrentDID(pre-upgrade) = (%q, %v), want (%q, nil)", gotDID, err, did)
	}

	// Optional ScopePutRecord is absent, but session stays intact on disk.
	hasPut, isOAuth, err := mgr.OAuthSessionHasScope(ctx, atpauth.ScopePutRecord)
	if err != nil {
		t.Fatalf("OAuthSessionHasScope(ScopePutRecord): %v", err)
	}
	if !isOAuth || hasPut {
		t.Fatalf("OAuthSessionHasScope(ScopePutRecord) = (%v, %v), want (false, true)", hasPut, isOAuth)
	}
	hasCreate, isOAuth, err := mgr.OAuthSessionHasScope(ctx, "rpc:com.atproto.repo.createRecord?aud=*")
	if err != nil {
		t.Fatalf("OAuthSessionHasScope(createRecord): %v", err)
	}
	if !isOAuth || !hasCreate {
		t.Fatalf("OAuthSessionHasScope(createRecord) = (%v, %v), want (true, true)", hasCreate, isOAuth)
	}
	// Stored session must NOT have been deleted.
	if _, err := store.GetSession(ctx, syntax.DID(did), ""); err != nil {
		t.Fatalf("pre-upgrade OAuth session was unexpectedly deleted: %v", err)
	}
}
