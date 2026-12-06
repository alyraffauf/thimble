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
	"sync/atomic"
	"testing"

	"github.com/alyraffauf/thimble/internal/atpauth"
	"github.com/bluesky-social/indigo/atproto/identity"
	"github.com/bluesky-social/indigo/atproto/syntax"
)

type staticDirectory struct {
	ids map[string]*identity.Identity
}

func (d *staticDirectory) LookupHandle(_ context.Context, h syntax.Handle) (*identity.Identity, error) {
	for _, id := range d.ids {
		if id.Handle == h {
			return id, nil
		}
	}
	return nil, identity.ErrHandleNotFound
}

func (d *staticDirectory) LookupDID(_ context.Context, did syntax.DID) (*identity.Identity, error) {
	if id, ok := d.ids[did.String()]; ok {
		return id, nil
	}
	return nil, identity.ErrDIDNotFound
}

func (d *staticDirectory) Lookup(ctx context.Context, atid syntax.AtIdentifier) (*identity.Identity, error) {
	if atid.IsDID() {
		did, _ := atid.AsDID()
		return d.LookupDID(ctx, did)
	}
	h, _ := atid.AsHandle()
	return d.LookupHandle(ctx, h)
}

func (d *staticDirectory) Purge(context.Context, syntax.AtIdentifier) error { return nil }

func TestSessionManagerUnconfigured(t *testing.T) {
	mgr, err := atpauth.NewSessionManager(atpauth.Options{})
	if err != nil {
		t.Fatalf("NewSessionManager: %v", err)
	}
	if mgr.Configured() {
		t.Fatal("expected unconfigured manager")
	}
	if _, err := mgr.GetServiceAuth(context.Background(), "did:plc:repo", "com.atproto.repo.createRecord"); !errors.Is(err, atpauth.ErrNotConfigured) {
		t.Fatalf("GetServiceAuth err = %v, want ErrNotConfigured", err)
	}
	status, err := mgr.Status(context.Background())
	if err != nil || status.Configured || status.Authenticated {
		t.Fatalf("Status = (%+v, %v), want unconfigured", status, err)
	}
}

func TestSessionManagerLoginCacheRefreshAndConcurrentRelogin(t *testing.T) {
	const botDID = "did:plc:bot111111111111111111111"
	const botHandle = "bot.example.com"

	var (
		createCount  atomic.Int32
		refreshCount atomic.Int32
		allowRefresh atomic.Bool
		rejectToken  atomic.Value
	)
	rejectToken.Store("")

	mux := http.NewServeMux()
	mux.HandleFunc("/xrpc/com.atproto.server.createSession", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Identifier string `json:"identifier"`
			Password   string `json:"password"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Identifier != botDID || body.Password != "app-secret" {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "AuthenticationRequired", "message": "bad creds"})
			return
		}
		n := createCount.Add(1)
		tok := "access-v1"
		if n > 1 {
			tok = "access-v3"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"did":        botDID,
			"handle":     botHandle,
			"accessJwt":  tok,
			"refreshJwt": "refresh-" + tok,
		})
	})

	checkAuth := func(w http.ResponseWriter, r *http.Request) bool {
		auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if bad, _ := rejectToken.Load().(string); bad != "" && auth == bad {
			// Bluesky/ATProto PDSs return HTTP 400 with JSON error="ExpiredToken".
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "ExpiredToken", "message": "Token has expired"})
			return false
		}
		return true
	}

	mux.HandleFunc("/xrpc/com.atproto.server.refreshSession", func(w http.ResponseWriter, r *http.Request) {
		refreshCount.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if !allowRefresh.Load() {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "ExpiredToken", "message": "refresh expired"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"did":        botDID,
			"handle":     botHandle,
			"accessJwt":  "access-v2",
			"refreshJwt": "refresh-v2",
		})
	})
	mux.HandleFunc("/xrpc/com.atproto.server.getServiceAuth", func(w http.ResponseWriter, r *http.Request) {
		if !checkAuth(w, r) {
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token": "svc-" + r.URL.Query().Get("aud") + "-" + r.URL.Query().Get("lxm"),
		})
	})
	mux.HandleFunc("/xrpc/com.atproto.repo.putRecord", func(w http.ResponseWriter, r *http.Request) {
		if !checkAuth(w, r) {
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"uri": "at://" + botDID + "/org.tangled.graph.attestation/1", "cid": "bafy1"})
	})
	mux.HandleFunc("/xrpc/com.atproto.server.getSession", func(w http.ResponseWriter, r *http.Request) {
		if !checkAuth(w, r) {
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"did": botDID, "handle": botHandle})
	})

	pds := httptest.NewServer(mux)
	defer pds.Close()

	dir := &staticDirectory{ids: map[string]*identity.Identity{
		botDID: {
			DID:    syntax.DID(botDID),
			Handle: syntax.Handle(botHandle),
			Services: map[string]identity.ServiceEndpoint{
				"atproto_pds": {Type: "AtprotoPersonalDataServer", URL: pds.URL},
			},
		},
	}}

	stateDir := t.TempDir()
	newMgr := func() *atpauth.SessionManager {
		mgr, err := atpauth.NewSessionManager(atpauth.Options{
			DID:              botDID,
			PasswordProvider: func() (string, error) { return "app-secret", nil },
			StateDir:         stateDir,
			HTTPClient:       pds.Client(),
			Directory:        dir,
		})
		if err != nil {
			t.Fatalf("NewSessionManager: %v", err)
		}
		return mgr
	}

	ctx := context.Background()
	mgr1 := newMgr()
	tok, err := mgr1.GetServiceAuth(ctx, "did:plc:repo1", "com.atproto.repo.createRecord")
	if err != nil || tok != "svc-did:plc:repo1-com.atproto.repo.createRecord" {
		t.Fatalf("GetServiceAuth = (%q, %v)", tok, err)
	}
	if createCount.Load() != 1 {
		t.Fatalf("createSession calls = %d, want 1", createCount.Load())
	}

	// Verify session file was written with 0600 permissions inside stateDir/sessions.
	sessDir := filepath.Join(stateDir, "sessions")
	entries, err := os.ReadDir(sessDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected 1 cached session file in %s, got %v (err=%v)", sessDir, entries, err)
	}
	info, err := os.Stat(filepath.Join(sessDir, entries[0].Name()))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("session file mode = %o, want 0600", info.Mode().Perm())
	}

	// Fresh SessionManager reuses cached session without calling createSession again.
	mgr2 := newMgr()
	status, err := mgr2.Status(ctx)
	if err != nil || !status.Authenticated || status.Handle != botHandle {
		t.Fatalf("Status = (%+v, %v)", status, err)
	}
	if createCount.Load() != 1 {
		t.Fatalf("expected cached session reuse without extra login, createCount=%d", createCount.Load())
	}

	// HTTP 400 ExpiredToken triggers refreshSession first without forcing createSession.
	allowRefresh.Store(true)
	rejectToken.Store("access-v1")
	if err := mgr2.PutRecord(ctx, atpauth.PutRecordInput{
		Repo:       botDID,
		Collection: "org.tangled.graph.attestation",
		Rkey:       "3lf4test12345",
		Record:     map[string]any{"$type": "org.tangled.graph.attestation"},
	}); err != nil {
		t.Fatalf("PutRecord after refresh failed: %v", err)
	}
	if refreshCount.Load() != 1 || createCount.Load() != 1 {
		t.Fatalf("expected 1 refresh and 1 createSession, got refresh=%d create=%d", refreshCount.Load(), createCount.Load())
	}

	// When both access-v2 and refresh fail under concurrent load, only ONE forced re-login occurs.
	allowRefresh.Store(false)
	rejectToken.Store("access-v2")
	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := mgr2.GetServiceAuth(ctx, "did:plc:repo2", "com.atproto.repo.createRecord")
			if err != nil {
				errs <- err
				return
			}
			if got != "svc-did:plc:repo2-com.atproto.repo.createRecord" {
				errs <- errors.New("unexpected token: " + got)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent GetServiceAuth failed: %v", err)
	}
	if createCount.Load() != 2 {
		t.Fatalf("expected single-flight re-login (createCount=2), got %d", createCount.Load())
	}
}

func TestConfigPasswordStatusClassifiesAuthAndNetworkErrors(t *testing.T) {
	const (
		botDID    = "did:plc:bot1234567890abcdefghij"
		botHandle = "bot.example.com"
	)

	var mode atomic.Int32 // 0 = ok, 1 = 401 unauthorized, 2 = 500 server error
	pds := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/xrpc/com.atproto.server.createSession":
			switch mode.Load() {
			case 1:
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "AuthenticationRequired", "message": "invalid password"})
			case 2:
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "InternalServerError", "message": "pds unavailable"})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"did": botDID, "handle": botHandle,
					"accessJwt": "acc-1", "refreshJwt": "ref-1",
				})
			}
		case "/xrpc/com.atproto.server.getSession":
			switch mode.Load() {
			case 1:
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "ExpiredToken", "message": "expired"})
			case 2:
				w.WriteHeader(http.StatusBadGateway)
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{"did": botDID, "handle": botHandle})
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer pds.Close()

	dir := &staticDirectory{ids: map[string]*identity.Identity{
		botDID: {
			DID:      syntax.DID(botDID),
			Handle:   syntax.Handle(botHandle),
			Services: map[string]identity.ServiceEndpoint{"atproto_pds": {Type: "AtprotoPersonalDataServer", URL: pds.URL}},
		},
	}}

	ctx := context.Background()
	newMgr := func(account string, pwFn func() (string, error)) *atpauth.SessionManager {
		mgr, err := atpauth.NewSessionManager(atpauth.Options{
			Account:          account,
			PasswordProvider: pwFn,
			StateDir:         t.TempDir(),
			HTTPClient:       pds.Client(),
			Directory:        dir,
		})
		if err != nil {
			t.Fatalf("NewSessionManager: %v", err)
		}
		return mgr
	}

	// 1. Valid credentials via handle (with leading @) -> Active, EnvManaged=true, CurrentDID & AccessToken work.
	mode.Store(0)
	mgrOK := newMgr("@"+botHandle, func() (string, error) { return "good-pw", nil })
	st, err := mgrOK.Status(ctx)
	if err != nil || !st.Authenticated || !st.EnvManaged || st.Status != atpauth.SessionStatusActive || st.DID != botDID || st.Handle != botHandle {
		t.Fatalf("Status(ok) = (%+v, %v)", st, err)
	}
	if did, err := mgrOK.CurrentDID(ctx); err != nil || did.String() != botDID {
		t.Fatalf("CurrentDID(handle) = (%q, %v), want %s", did, err, botDID)
	}
	if tok, err := mgrOK.AccessToken(ctx); err != nil || tok != "acc-1" {
		t.Fatalf("AccessToken(ok) = (%q, %v), want acc-1", tok, err)
	}

	// 2. 401 -> Expired with nil error (matches tg SessionStatus).
	mode.Store(1)
	mgr401 := newMgr(botDID, func() (string, error) { return "bad-pw", nil })
	st, err = mgr401.Status(ctx)
	if err != nil || !st.Configured || st.Authenticated || !st.EnvManaged || st.Status != atpauth.SessionStatusExpired {
		t.Fatalf("Status(401) = (%+v, %v), want expired with nil err", st, err)
	}

	// 3. 5xx/network -> Unknown with nil error.
	mode.Store(2)
	mgr500 := newMgr(botDID, func() (string, error) { return "good-pw", nil })
	st, err = mgr500.Status(ctx)
	if err != nil || !st.Configured || st.Authenticated || !st.EnvManaged || st.Status != atpauth.SessionStatusUnknown {
		t.Fatalf("Status(500) = (%+v, %v), want unknown with nil err", st, err)
	}

	// 4. Local password provider failure (e.g. missing file) returns real error.
	mgrBadFile := newMgr(botDID, func() (string, error) { return "", errors.New("missing password file") })
	if _, err := mgrBadFile.Status(ctx); err == nil {
		t.Fatalf("expected error when password provider fails")
	}

	// 5. PasswordProvider without Account/DID fails fast.
	if _, err := atpauth.NewSessionManager(atpauth.Options{
		PasswordProvider: func() (string, error) { return "good-pw", nil },
	}); err == nil {
		t.Fatalf("expected error when PasswordProvider is set without Account or DID")
	}
}

func TestResolveEnvAppPassword(t *testing.T) {
	pwFile := filepath.Join(t.TempDir(), "app.pw")
	if err := os.WriteFile(pwFile, []byte("from-file\n"), 0o600); err != nil {
		t.Fatalf("write pw file: %v", err)
	}

	t.Setenv(atpauth.EnvAppPasswordVar, "from-env")
	t.Setenv(atpauth.EnvAppPasswordFileVar, "")
	if pw, err := atpauth.ResolveEnvAppPassword(); err != nil || pw != "from-env" {
		t.Fatalf("ResolveEnvAppPassword(env) = (%q, %v), want from-env", pw, err)
	}

	t.Setenv(atpauth.EnvAppPasswordFileVar, pwFile)
	if pw, err := atpauth.ResolveEnvAppPassword(); err != nil || pw != "from-file" {
		t.Fatalf("ResolveEnvAppPassword(file) = (%q, %v), want from-file", pw, err)
	}

	t.Setenv(atpauth.EnvAppPasswordFileVar, filepath.Join(t.TempDir(), "missing.pw"))
	if _, err := atpauth.ResolveEnvAppPassword(); err == nil {
		t.Fatalf("expected error for missing THIMBLE_APP_PASSWORD_FILE")
	}
}
