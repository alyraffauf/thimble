package codexauth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/alyraffauf/thimble/internal/secretstore"
)

var errKeyringFault = errors.New("injected codex keyring failure")

type faultKeyring struct {
	mu      sync.Mutex
	entries map[string]map[string]string
	failGet bool
	failSet bool
	failDel bool
}

func newFaultKeyring() *faultKeyring {
	return &faultKeyring{entries: make(map[string]map[string]string)}
}

func (k *faultKeyring) setFaults(g, s, d bool) {
	k.mu.Lock()
	k.failGet = g
	k.failSet = s
	k.failDel = d
	k.mu.Unlock()
}

func (k *faultKeyring) externalSet(service, user, val string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.entries[service] == nil {
		k.entries[service] = make(map[string]string)
	}
	k.entries[service][user] = val
}

func (k *faultKeyring) externalGet(service, user string) (string, bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	svc := k.entries[service]
	if svc == nil {
		return "", false
	}
	v, ok := svc[user]
	return v, ok
}

func (k *faultKeyring) Get(service, user string) (string, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.failGet {
		return "", errKeyringFault
	}
	svc := k.entries[service]
	if svc == nil {
		return "", secretstore.ErrNotFound
	}
	v, ok := svc[user]
	if !ok {
		return "", secretstore.ErrNotFound
	}
	return v, nil
}

func (k *faultKeyring) Set(service, user, value string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.failSet {
		return errKeyringFault
	}
	if k.entries[service] == nil {
		k.entries[service] = make(map[string]string)
	}
	k.entries[service][user] = value
	return nil
}

func (k *faultKeyring) Delete(service, user string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.failDel {
		return errKeyringFault
	}
	svc := k.entries[service]
	if svc == nil {
		return secretstore.ErrNotFound
	}
	if _, ok := svc[user]; !ok {
		return secretstore.ErrNotFound
	}
	delete(svc, user)
	return nil
}

func makeUnsignedJWT(payload map[string]any) string {
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	raw, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	body := base64.RawURLEncoding.EncodeToString(raw)
	return hdr + "." + body + ".sig"
}

type oauthServerMode int

const (
	oauthModeRotate oauthServerMode = iota
	oauthModeOmitMetadata
	oauthModeSwitchAccount
	oauthModeHTTPError
)

// mockCodexOAuthServer is a fake token endpoint that, like the real one,
// accepts each refresh token once: a token must be registered (issued at
// login or by a previous rotation) and is consumed by a successful refresh.
// Presenting a consumed token returns invalid_grant and counts a reuse.
type mockCodexOAuthServer struct {
	srv          *httptest.Server
	mu           sync.Mutex
	mode         oauthServerMode
	nextSeq      int
	calls        atomic.Int64
	reuses       atomic.Int64
	lastRefresh  string
	expiresInSec int
	switchAcctID string
	valid        map[string]bool
	spent        map[string]bool
}

// register marks refreshToken as issued and unspent.
func (m *mockCodexOAuthServer) register(refreshToken string) {
	if refreshToken == "" {
		return
	}
	m.mu.Lock()
	m.valid[refreshToken] = true
	m.mu.Unlock()
}

func (m *mockCodexOAuthServer) reset() {
	m.calls.Store(0)
	m.reuses.Store(0)
	m.mu.Lock()
	m.nextSeq = 0
	m.mode = oauthModeRotate
	m.expiresInSec = 3600
	m.valid = make(map[string]bool)
	m.spent = make(map[string]bool)
	m.mu.Unlock()
}

func newMockCodexOAuthServer() *mockCodexOAuthServer {
	m := &mockCodexOAuthServer{
		mode:         oauthModeRotate,
		expiresInSec: 3600,
		switchAcctID: "acct-switched",
		valid:        make(map[string]bool),
		spent:        make(map[string]bool),
	}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.calls.Add(1)
		_ = r.ParseForm()
		reqRefresh := r.FormValue("refresh_token")

		m.mu.Lock()
		m.lastRefresh = reqRefresh
		mode := m.mode
		m.nextSeq++
		seq := m.nextSeq
		expSec := m.expiresInSec
		switchAcct := m.switchAcctID
		newRefresh := fmt.Sprintf("rt-rot-%d", seq)
		accepted := mode != oauthModeHTTPError && m.valid[reqRefresh]
		if accepted {
			delete(m.valid, reqRefresh)
			m.spent[reqRefresh] = true
			m.valid[newRefresh] = true
		} else if mode != oauthModeHTTPError && m.spent[reqRefresh] {
			m.reuses.Add(1)
		}
		m.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if !accepted {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
			return
		}

		var accessTok string
		switch mode {
		case oauthModeRotate:
			accessTok = makeUnsignedJWT(map[string]any{
				"https://api.openai.com/auth": map[string]any{
					"chatgpt_plan_type":       "plus",
					"chatgpt_account_user_id": fmt.Sprintf("user-%d", seq),
				},
				"https://api.openai.com/profile": map[string]any{
					"email": fmt.Sprintf("Rotated%d@Example.COM", seq),
				},
				"jti": fmt.Sprintf("acc-rot-%d", seq),
			})
		case oauthModeOmitMetadata:
			// Plain opaque access token without JWT claims: fallbackAccountID and prior metadata must be preserved.
			accessTok = fmt.Sprintf("opaque-acc-rot-%d", seq)
		case oauthModeSwitchAccount:
			accessTok = makeUnsignedJWT(map[string]any{
				"https://api.openai.com/auth": map[string]any{
					"chatgpt_account_id": switchAcct,
				},
				"jti": fmt.Sprintf("acc-switch-%d", seq),
			})
		case oauthModeHTTPError:
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  accessTok,
			"refresh_token": newRefresh,
			"expires_in":    expSec,
		})
	}))
	return m
}

func (m *mockCodexOAuthServer) close() {
	m.srv.Close()
}

func (m *mockCodexOAuthServer) setMode(mode oauthServerMode, expSec int) {
	m.mu.Lock()
	m.mode = mode
	m.expiresInSec = expSec
	m.mu.Unlock()
}

type slotState int

const (
	slotAbsent slotState = iota
	slotValid
	slotCorrupt
	slotDir // used for Codex CLI non-ErrNotExist error testing
)

type storedSlot struct {
	state slotState
	creds Credentials
}

type modelPending struct {
	priorRefreshToken string
	creds             Credentials
}

type codexModel struct {
	keyring storedSlot
	file    storedSlot
	cli     storedSlot

	failGet bool
	failSet bool
	failDel bool

	pending map[string]modelPending
	clock   time.Time

	oauthMode  oauthServerMode
	oauthExp   int
	oauthCalls int64
	nextSeq    int

	// spent holds refresh tokens consumed by a successful rotation.
	spent map[string]bool
	// lost holds spent tokens whose replacement existed only in a pending
	// persist dropped by Reopen; storage legitimately still holds them.
	lost map[string]bool
	// expectedReuses counts refresh attempts the model predicts with a lost
	// token; any other reuse of a spent token is a bug.
	expectedReuses int64
}

type loadedModelRes struct {
	creds   Credentials
	source  string
	lockKey string
}

func (m *codexModel) load(keyringKey, fileKey string) (loadedModelRes, error) {
	var krErr error
	switch {
	case m.failGet:
		krErr = errKeyringFault
	case m.keyring.state == slotValid:
		return loadedModelRes{creds: m.keyring.creds, source: SourceKeyring, lockKey: keyringKey}, nil
	case m.keyring.state == slotCorrupt:
		return loadedModelRes{}, errors.New("corrupt keyring")
	}

	if m.file.state == slotValid {
		return loadedModelRes{creds: m.file.creds, source: SourceFile, lockKey: fileKey}, nil
	}
	if m.file.state == slotCorrupt {
		return loadedModelRes{}, errors.New("corrupt file")
	}

	if krErr != nil {
		return loadedModelRes{}, krErr
	}

	if m.cli.state == slotValid {
		return loadedModelRes{creds: m.cli.creds, source: SourceCodexCLI}, nil
	}
	if m.cli.state == slotCorrupt || m.cli.state == slotDir {
		return loadedModelRes{}, errors.New("corrupt or unreadable codex cli")
	}
	return loadedModelRes{}, ErrNotAuthenticated
}

// dropPending discards pending rotated credentials without persisting them
// (Reopen, Save, Logout). If storage still holds the spent token they
// replaced, a later refresh legitimately presents it, so it is marked lost.
func (m *codexModel) dropPending(lockKey string) {
	if p, ok := m.pending[lockKey]; ok {
		m.lost[p.priorRefreshToken] = true
		delete(m.pending, lockKey)
	}
}

func (m *codexModel) isExpired(c Credentials, skew time.Duration) bool {
	if strings.TrimSpace(c.AccessToken) == "" {
		return true
	}
	if c.ExpiresAt.IsZero() {
		return false
	}
	return !m.clock.Add(skew).Before(c.ExpiresAt)
}

func (m *codexModel) persist(source string, creds Credentials) error {
	switch source {
	case SourceKeyring:
		if m.failSet {
			return errKeyringFault
		}
		m.keyring = storedSlot{state: slotValid, creds: creds}
		return nil
	case SourceFile:
		m.file = storedSlot{state: slotValid, creds: creds}
		return nil
	default:
		return errors.New("not writable")
	}
}

func (m *codexModel) flushPending(res loadedModelRes) (Credentials, bool, error) {
	if res.lockKey == "" {
		return Credentials{}, false, nil
	}
	p, ok := m.pending[res.lockKey]
	if !ok {
		return Credentials{}, false, nil
	}
	if p.priorRefreshToken != "" && res.creds.RefreshToken != p.priorRefreshToken {
		delete(m.pending, res.lockKey)
		return Credentials{}, false, nil
	}
	if err := m.persist(res.source, p.creds); err != nil {
		return Credentials{}, false, err
	}
	delete(m.pending, res.lockKey)
	return p.creds, true, nil
}

func (m *codexModel) refreshAndPersist(res loadedModelRes) (Credentials, error) {
	if res.source == SourceCodexCLI {
		return Credentials{}, errors.New("externally managed codex cli")
	}
	if strings.TrimSpace(res.creds.RefreshToken) == "" {
		return Credentials{}, errors.New("empty refresh token")
	}
	m.oauthCalls++
	m.nextSeq++
	seq := m.nextSeq
	if m.oauthMode == oauthModeHTTPError {
		return Credentials{}, errors.New("oauth error")
	}
	if m.spent[res.creds.RefreshToken] {
		if m.lost[res.creds.RefreshToken] {
			m.expectedReuses++
		}
		return Credentials{}, errors.New("invalid_grant: refresh token already used")
	}
	m.spent[res.creds.RefreshToken] = true

	var refreshed Credentials
	newRefresh := fmt.Sprintf("rt-rot-%d", seq)
	expAt := m.clock.UTC().Add(time.Duration(m.oauthExp) * time.Second)
	switch m.oauthMode {
	case oauthModeRotate:
		refreshed = Credentials{
			AccessToken: makeUnsignedJWT(map[string]any{
				"https://api.openai.com/auth": map[string]any{
					"chatgpt_plan_type":       "plus",
					"chatgpt_account_user_id": fmt.Sprintf("user-%d", seq),
				},
				"https://api.openai.com/profile": map[string]any{
					"email": fmt.Sprintf("Rotated%d@Example.COM", seq),
				},
				"jti": fmt.Sprintf("acc-rot-%d", seq),
			}),
			RefreshToken: newRefresh,
			AccountID:    res.creds.AccountID,
			UserID:       fmt.Sprintf("user-%d", seq),
			Email:        strings.ToLower(fmt.Sprintf("Rotated%d@Example.COM", seq)),
			Plan:         "plus",
			ExpiresAt:    expAt,
		}
	case oauthModeOmitMetadata:
		refreshed = Credentials{
			AccessToken:  fmt.Sprintf("opaque-acc-rot-%d", seq),
			RefreshToken: newRefresh,
			AccountID:    res.creds.AccountID,
			UserID:       res.creds.UserID,
			Email:        res.creds.Email,
			Plan:         res.creds.Plan,
			ExpiresAt:    expAt,
		}
	case oauthModeSwitchAccount:
		refreshed = Credentials{
			AccessToken: makeUnsignedJWT(map[string]any{
				"https://api.openai.com/auth": map[string]any{
					"chatgpt_account_id": "acct-switched",
				},
				"jti": fmt.Sprintf("acc-switch-%d", seq),
			}),
			RefreshToken: newRefresh,
			AccountID:    "acct-switched",
			UserID:       res.creds.UserID,
			Email:        res.creds.Email,
			Plan:         res.creds.Plan,
			ExpiresAt:    expAt,
		}
	case oauthModeHTTPError:
		return Credentials{}, errors.New("oauth error")
	}

	if err := m.persist(res.source, refreshed); err != nil {
		m.pending[res.lockKey] = modelPending{
			priorRefreshToken: res.creds.RefreshToken,
			creds:             refreshed,
		}
		return Credentials{}, err
	}
	delete(m.pending, res.lockKey)
	return refreshed, nil
}

type codexMachine struct {
	testingT *testing.T
	dataDir  string
	cliPath  string
	keyring  *faultKeyring
	oauthSrv *mockCodexOAuthServer
	mgr      *TokenManager
	model    *codexModel
	seq      int
}

func (cm *codexMachine) init(t *testing.T, srv *mockCodexOAuthServer) {
	t.Helper()
	cm.testingT = t
	cm.oauthSrv = srv
	cm.oauthSrv.reset()

	tmp := t.TempDir()
	cm.dataDir = filepath.Join(tmp, "data")
	cm.cliPath = filepath.Join(tmp, "codex-cli", "auth.json")
	cm.keyring = newFaultKeyring()

	clock := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	cm.model = &codexModel{
		pending:   make(map[string]modelPending),
		clock:     clock,
		oauthMode: oauthModeRotate,
		oauthExp:  3600,
		spent:     make(map[string]bool),
		lost:      make(map[string]bool),
	}
	cm.newManager()
}

func (cm *codexMachine) newManager() {
	cm.mgr = NewTokenManager(ManagerOptions{
		DataDir:      cm.dataDir,
		Keyring:      cm.keyring,
		CodexCLIPath: cm.cliPath,
		Endpoints:    Endpoints{TokenURL: cm.oauthSrv.srv.URL},
		HTTPClient:   cm.oauthSrv.srv.Client(),
		Now:          func() time.Time { return cm.model.clock },
	})
}

func (cm *codexMachine) keyringKey() string { return cm.mgr.keyringLockKey() }
func (cm *codexMachine) fileKey() string    { return fileLockKey(cm.mgr.FilePath()) }

func (cm *codexMachine) drawCreds(t *rapid.T) Credentials {
	cm.seq++
	acct := rapid.SampledFrom([]string{"acct-a", "acct-b", ""}).Draw(t, "accountID")
	useJWT := rapid.Bool().Draw(t, "embedJWT")
	email := rapid.SampledFrom([]string{"", "dev@example.com"}).Draw(t, "email")
	plan := rapid.SampledFrom([]string{"", "pro", "plus"}).Draw(t, "plan")
	ttl := rapid.SampledFrom([]int{-120, 30, 60, 61, 1800}).Draw(t, "ttlSec")
	exp := cm.model.clock.Add(time.Duration(ttl) * time.Second)
	if rapid.IntRange(0, 5).Draw(t, "zeroExp") == 0 {
		exp = time.Time{}
	}

	var accTok string
	if useJWT {
		jwtAcct := acct
		if jwtAcct == "" {
			jwtAcct = "acct-from-jwt"
		}
		accTok = makeUnsignedJWT(map[string]any{
			"https://api.openai.com/auth": map[string]any{
				"chatgpt_account_id":      jwtAcct,
				"chatgpt_account_user_id": fmt.Sprintf("u-%d", cm.seq),
				"chatgpt_plan_type":       "pro",
			},
			"https://api.openai.com/profile": map[string]any{
				"email": "JWT@Example.com",
			},
			"jti": fmt.Sprintf("tok-%d", cm.seq),
		})
	} else {
		accTok = fmt.Sprintf("acc-%d", cm.seq)
	}
	if rapid.IntRange(0, 8).Draw(t, "emptyAccess") == 0 {
		accTok = ""
	}
	refTok := fmt.Sprintf("rt-%d", cm.seq)
	if rapid.IntRange(0, 6).Draw(t, "emptyRefresh") == 0 {
		refTok = ""
	}
	// Each drawn credential models a fresh login that issued refTok.
	cm.oauthSrv.register(refTok)

	return Credentials{
		AccessToken:  accTok,
		RefreshToken: refTok,
		AccountID:    acct,
		Email:        email,
		Plan:         plan,
		ExpiresAt:    exp,
	}
}

func (cm *codexMachine) Save(t *rapid.T) {
	insecure := rapid.Bool().Draw(t, "insecure")
	creds := cm.drawCreds(t)

	err := cm.mgr.Save(context.Background(), creds, insecure)
	enriched := enrichCredentials(creds)
	if strings.TrimSpace(enriched.AccessToken) == "" || strings.TrimSpace(enriched.AccountID) == "" {
		if err == nil {
			t.Fatalf("Save invalid creds succeeded, expected error")
		}
		return
	}

	if insecure {
		cm.model.file = storedSlot{state: slotValid, creds: enriched}
		cm.model.dropPending(cm.fileKey())
		if cm.model.failDel {
			if !cm.model.failGet && (cm.model.keyring.state == slotValid || cm.model.keyring.state == slotCorrupt) {
				if err == nil {
					t.Fatalf("Save(insecure=true) with undeletable populated keyring expected error")
				}
				return
			}
			// Delete failed, but Get returned fault or absent -> Save ignores error and clears keyring pending.
			cm.model.dropPending(cm.keyringKey())
			if err != nil {
				t.Fatalf("Save(insecure=true) unexpected error when keyring absent/unreadable: %v", err)
			}
			return
		}
		cm.model.keyring = storedSlot{state: slotAbsent}
		cm.model.dropPending(cm.keyringKey())
		if err != nil {
			t.Fatalf("Save(insecure=true): %v", err)
		}
		return
	}

	// insecure == false (keyring)
	if cm.model.failSet {
		if err == nil {
			t.Fatalf("Save(insecure=false) with failSet expected error")
		}
		return
	}
	cm.model.keyring = storedSlot{state: slotValid, creds: enriched}
	cm.model.dropPending(cm.keyringKey())
	cm.model.file = storedSlot{state: slotAbsent}
	cm.model.dropPending(cm.fileKey())
	if err != nil {
		t.Fatalf("Save(insecure=false): %v", err)
	}
}

func (cm *codexMachine) Logout(t *rapid.T) {
	removed, err := cm.mgr.Logout(context.Background())

	var (
		keyringRemoved bool
		fileRemoved    bool
		keyringHasData bool
		keyringErr     bool
	)
	if cm.model.failDel {
		if cm.model.failGet {
			keyringErr = true
		} else if cm.model.keyring.state == slotValid || cm.model.keyring.state == slotCorrupt {
			keyringHasData = true
			keyringErr = true
		}
	} else if cm.model.keyring.state != slotAbsent {
		keyringRemoved = true
		cm.model.keyring = storedSlot{state: slotAbsent}
	}
	cm.model.dropPending(cm.keyringKey())

	if cm.model.file.state != slotAbsent {
		fileRemoved = true
		cm.model.file = storedSlot{state: slotAbsent}
	}
	cm.model.dropPending(cm.fileKey())

	wantRemoved := keyringRemoved || fileRemoved
	if keyringErr && !keyringHasData && fileRemoved {
		keyringErr = false
	}

	if removed != wantRemoved {
		t.Fatalf("Logout() removed=%v, want %v (err=%v)", removed, wantRemoved, err)
	}
	if keyringErr != (err != nil) {
		t.Fatalf("Logout() err=%v, wantErr=%v", err, keyringErr)
	}
}

func (cm *codexMachine) AccessToken(t *rapid.T) {
	gotTok, gotAcct, err := cm.mgr.AccessToken(context.Background())

	loaded, lerr := cm.model.load(cm.keyringKey(), cm.fileKey())
	if lerr != nil {
		if err == nil {
			t.Fatalf("AccessToken: expected load error (%v), got (%q, %q, nil)", lerr, gotTok, gotAcct)
		}
		if errors.Is(lerr, ErrNotAuthenticated) && !errors.Is(err, ErrNotAuthenticated) {
			t.Fatalf("AccessToken: err=%v, want ErrNotAuthenticated", err)
		}
		if !errors.Is(lerr, ErrNotAuthenticated) && errors.Is(err, ErrNotAuthenticated) {
			t.Fatalf("AccessToken swallowed non-NotFound error (%v) as ErrNotAuthenticated", lerr)
		}
		return
	}

	_, hasPend := cm.model.pending[loaded.lockKey]
	if !cm.model.isExpired(loaded.creds, refreshSkew) && !hasPend {
		if err != nil || gotTok != loaded.creds.AccessToken || gotAcct != loaded.creds.AccountID {
			t.Fatalf("AccessToken cache hit = (%q, %q, %v), want (%q, %q, nil)",
				gotTok, gotAcct, err, loaded.creds.AccessToken, loaded.creds.AccountID)
		}
		return
	}

	// Reload under lock (same model state in single-threaded step).
	flushed, ok, ferr := cm.model.flushPending(loaded)
	if ferr != nil {
		if err == nil {
			t.Fatalf("AccessToken expected flush error, got nil")
		}
		return
	}
	if ok && !cm.model.isExpired(flushed, refreshSkew) {
		if err != nil || gotTok != flushed.AccessToken || gotAcct != flushed.AccountID {
			t.Fatalf("AccessToken flushed = (%q, %q, %v), want (%q, %q, nil)",
				gotTok, gotAcct, err, flushed.AccessToken, flushed.AccountID)
		}
		return
	}
	if ok {
		loaded.creds = flushed
	}
	if !cm.model.isExpired(loaded.creds, refreshSkew) {
		if err != nil || gotTok != loaded.creds.AccessToken || gotAcct != loaded.creds.AccountID {
			t.Fatalf("AccessToken unexpired = (%q, %q, %v), want (%q, %q, nil)",
				gotTok, gotAcct, err, loaded.creds.AccessToken, loaded.creds.AccountID)
		}
		return
	}
	next, rerr := cm.model.refreshAndPersist(loaded)
	if rerr != nil {
		if err == nil {
			t.Fatalf("AccessToken expected refresh/persist error (%v), got (%q, %q, nil)", rerr, gotTok, gotAcct)
		}
		return
	}
	if err != nil || gotTok != next.AccessToken || gotAcct != next.AccountID {
		t.Fatalf("AccessToken refreshed = (%q, %q, %v), want (%q, %q, nil)",
			gotTok, gotAcct, err, next.AccessToken, next.AccountID)
	}
}

func (cm *codexMachine) ForceRefresh(t *rapid.T) {
	loaded, lerr := cm.model.load(cm.keyringKey(), cm.fileKey())

	var rejectedTok, rejectedAcct string
	if lerr == nil {
		rejectedTok = rapid.SampledFrom([]string{"", loaded.creds.AccessToken, "older-rejected-tok"}).Draw(t, "rejectedTok")
		rejectedAcct = rapid.SampledFrom([]string{"", loaded.creds.AccountID, "acct-other"}).Draw(t, "rejectedAcct")
	} else {
		rejectedTok = "any-tok"
		rejectedAcct = "acct-a"
	}

	gotTok, gotAcct, err := cm.mgr.ForceRefresh(context.Background(), rejectedTok, rejectedAcct)
	if lerr != nil {
		if err == nil {
			t.Fatalf("ForceRefresh expected load error (%v), got nil", lerr)
		}
		return
	}

	flushed, ok, ferr := cm.model.flushPending(loaded)
	if ferr != nil {
		if err == nil {
			t.Fatalf("ForceRefresh expected flush error, got nil")
		}
		return
	}
	if ok {
		loaded.creds = flushed
	}
	if rejectedAcct != "" && loaded.creds.AccountID != rejectedAcct {
		if !errors.Is(err, ErrAccountChanged) {
			t.Fatalf("ForceRefresh expected ErrAccountChanged (stored %q != %q), got %v",
				loaded.creds.AccountID, rejectedAcct, err)
		}
		return
	}
	if rejectedTok != "" && loaded.creds.AccessToken != rejectedTok && !cm.model.isExpired(loaded.creds, refreshSkew) {
		if err != nil || gotTok != loaded.creds.AccessToken || gotAcct != loaded.creds.AccountID {
			t.Fatalf("ForceRefresh dedup = (%q, %q, %v), want (%q, %q, nil)",
				gotTok, gotAcct, err, loaded.creds.AccessToken, loaded.creds.AccountID)
		}
		return
	}
	next, rerr := cm.model.refreshAndPersist(loaded)
	if rerr != nil {
		if err == nil {
			t.Fatalf("ForceRefresh expected refresh/persist error (%v), got nil", rerr)
		}
		return
	}
	if rejectedAcct != "" && next.AccountID != rejectedAcct {
		if !errors.Is(err, ErrAccountChanged) {
			t.Fatalf("ForceRefresh expected ErrAccountChanged after refresh (%q != %q), got %v",
				next.AccountID, rejectedAcct, err)
		}
		return
	}
	if err != nil || gotTok != next.AccessToken || gotAcct != next.AccountID {
		t.Fatalf("ForceRefresh refreshed = (%q, %q, %v), want (%q, %q, nil)",
			gotTok, gotAcct, err, next.AccessToken, next.AccountID)
	}
}

func (cm *codexMachine) ExternalRotate(t *rapid.T) {
	// Simulates another process or fresh login updating keyring/file with a newer RefreshToken
	// while pendingPersist may still hold an older rotation (tests CAS guard!).
	targetKeyring := rapid.Bool().Draw(t, "targetKeyring")
	cm.seq++
	fresh := Credentials{
		AccessToken:  fmt.Sprintf("ext-acc-%d", cm.seq),
		RefreshToken: fmt.Sprintf("ext-rt-%d", cm.seq),
		AccountID:    rapid.SampledFrom([]string{"acct-a", "acct-b"}).Draw(t, "extAcct"),
		Email:        "ext@example.com",
		Plan:         "pro",
		ExpiresAt:    cm.model.clock.Add(time.Duration(rapid.SampledFrom([]int{-10, 1800}).Draw(t, "extTTL")) * time.Second),
	}
	cm.oauthSrv.register(fresh.RefreshToken)
	raw, err := json.Marshal(fresh) //nolint:gosec // test marshals Credentials fixture
	if err != nil {
		t.Fatalf("marshal fresh: %v", err)
	}
	if targetKeyring {
		cm.keyring.externalSet(keyringService, keyringAccount, string(raw))
		cm.model.keyring = storedSlot{state: slotValid, creds: fresh}
	} else {
		if err := writeCredentialsFile(cm.mgr.FilePath(), fresh); err != nil {
			t.Fatalf("external write file: %v", err)
		}
		cm.model.file = storedSlot{state: slotValid, creds: fresh}
	}
}

func (cm *codexMachine) MutateCodexCLI(t *rapid.T) {
	action := rapid.IntRange(0, 3).Draw(t, "cliAction")
	_ = os.RemoveAll(cm.cliPath)
	switch action {
	case 0:
		cm.model.cli = storedSlot{state: slotAbsent}
	case 1:
		cm.seq++
		ttl := rapid.SampledFrom([]int{-30, 1800}).Draw(t, "cliTTL")
		exp := cm.model.clock.Add(time.Duration(ttl) * time.Second)
		jwt := makeUnsignedJWT(map[string]any{
			"https://api.openai.com/auth": map[string]any{
				"chatgpt_account_id": "acct-cli",
				"chatgpt_plan_type":  "plus",
			},
			"exp": float64(exp.Unix()),
			"jti": fmt.Sprintf("cli-%d", cm.seq),
		})
		payload := map[string]any{
			"tokens": map[string]any{
				"access_token":  jwt,
				"refresh_token": fmt.Sprintf("cli-rt-%d", cm.seq),
				"account_id":    "acct-cli",
			},
		}
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal cli payload: %v", err)
		}
		if err := os.MkdirAll(filepath.Dir(cm.cliPath), 0o700); err != nil {
			t.Fatalf("mkdir cli dir: %v", err)
		}
		if err := os.WriteFile(cm.cliPath, raw, 0o600); err != nil {
			t.Fatalf("write cli file: %v", err)
		}
		cm.model.cli = storedSlot{
			state: slotValid,
			creds: enrichCredentials(Credentials{
				AccessToken:  jwt,
				RefreshToken: fmt.Sprintf("cli-rt-%d", cm.seq),
				AccountID:    "acct-cli",
			}),
		}
	case 2:
		// Corrupt JSON -> non-os.ErrNotExist error MUST surface, not be swallowed!
		if err := os.MkdirAll(filepath.Dir(cm.cliPath), 0o700); err != nil {
			t.Fatalf("mkdir cli dir: %v", err)
		}
		bad := rapid.SampledFrom([]string{"{broken-json", `{"tokens":{}}`, `{"tokens":{"access_token":"no-acct"}}`}).Draw(t, "cliBad")
		if err := os.WriteFile(cm.cliPath, []byte(bad), 0o600); err != nil {
			t.Fatalf("write bad cli file: %v", err)
		}
		cm.model.cli = storedSlot{state: slotCorrupt}
	case 3:
		// Directory at cliPath -> read error (non-os.ErrNotExist) MUST surface!
		if err := os.MkdirAll(cm.cliPath, 0o700); err != nil {
			t.Fatalf("mkdir cliPath as dir: %v", err)
		}
		cm.model.cli = storedSlot{state: slotDir}
	}
}

func (cm *codexMachine) SetKeyringFaults(t *rapid.T) {
	g := rapid.IntRange(0, 3).Draw(t, "failGet") == 0
	s := rapid.IntRange(0, 2).Draw(t, "failSet") == 0
	d := rapid.IntRange(0, 3).Draw(t, "failDel") == 0
	cm.keyring.setFaults(g, s, d)
	cm.model.failGet = g
	cm.model.failSet = s
	cm.model.failDel = d
}

func (cm *codexMachine) SetOAuthMode(t *rapid.T) {
	mode := rapid.SampledFrom([]oauthServerMode{
		oauthModeRotate,
		oauthModeRotate,
		oauthModeOmitMetadata,
		oauthModeSwitchAccount,
		oauthModeHTTPError,
	}).Draw(t, "oauthMode")
	expSec := rapid.SampledFrom([]int{30, 3600}).Draw(t, "oauthExpSec")
	cm.oauthSrv.setMode(mode, expSec)
	cm.model.oauthMode = mode
	cm.model.oauthExp = expSec
}

func (cm *codexMachine) AdvanceClock(t *rapid.T) {
	delta := rapid.SampledFrom([]int{1, 30, 59, 60, 61, 600, 3600}).Draw(t, "deltaSec")
	cm.model.clock = cm.model.clock.Add(time.Duration(delta) * time.Second)
}

func (cm *codexMachine) Reopen(t *rapid.T) {
	// Reopening drops in-memory pendingPersist, while preserving keyring, file,
	// and CLI state.
	for key := range cm.model.pending {
		cm.model.dropPending(key)
	}
	cm.newManager()
}

func (cm *codexMachine) Check(t *rapid.T) {
	// 1. Exact OAuth HTTP call count verifies cache hits, dedup, and pending-flush-without-re-exchange.
	if gotCalls := cm.oauthSrv.calls.Load(); gotCalls != cm.model.oauthCalls {
		t.Fatalf("OAuth server call count = %d, want %d", gotCalls, cm.model.oauthCalls)
	}
	// Spent refresh tokens are only ever presented after Reopen dropped the
	// pending credentials that replaced them.
	if got := cm.oauthSrv.reuses.Load(); got != cm.model.expectedReuses {
		t.Fatalf("OAuth server saw %d spent refresh-token reuses, want %d (only after Reopen lost pending credentials)", got, cm.model.expectedReuses)
	}

	// 2. Status() must be read-only (0 extra OAuth calls) and match model exactly.
	st, err := cm.mgr.Status()
	if cm.oauthSrv.calls.Load() != cm.model.oauthCalls {
		t.Fatalf("Status() triggered OAuth HTTP call")
	}
	loaded, lerr := cm.model.load(cm.keyringKey(), cm.fileKey())
	if lerr != nil {
		if errors.Is(lerr, ErrNotAuthenticated) {
			if err != nil || st.Authenticated {
				t.Fatalf("Status() on unauthenticated = (%+v, %v), want Authenticated=false, nil", st, err)
			}
		} else if err == nil {
			t.Fatalf("Status() swallowed error (%v), returned (%+v, nil)", lerr, st)
		}
	} else {
		if err != nil {
			t.Fatalf("Status() unexpected error: %v", err)
		}
		wantExpired := cm.model.isExpired(loaded.creds, 0)
		if !st.Authenticated || st.Source != loaded.source || st.AccountID != loaded.creds.AccountID ||
			st.Email != loaded.creds.Email || st.Plan != loaded.creds.Plan || st.Expired != wantExpired ||
			!st.ExpiresAt.Equal(loaded.creds.ExpiresAt) {
			t.Fatalf("Status() mismatch:\n got: %+v\nwant: source=%q acct=%q email=%q plan=%q exp=%v expired=%v",
				st, loaded.source, loaded.creds.AccountID, loaded.creds.Email, loaded.creds.Plan, loaded.creds.ExpiresAt, wantExpired)
		}
	}

	// 3. Direct storage inspection verifies pendingPersist CAS guard never overwrote a newer RefreshToken.
	raw, exists := cm.keyring.externalGet(keyringService, keyringAccount)
	switch cm.model.keyring.state {
	case slotAbsent:
		if exists {
			t.Fatalf("keyring unexpectedly populated: %q", raw)
		}
	case slotValid:
		if !exists {
			t.Fatalf("keyring unexpectedly empty")
		}
		parsed, _, perr := parseAuthJSON([]byte(raw))
		if perr != nil || parsed.RefreshToken != cm.model.keyring.creds.RefreshToken || parsed.AccessToken != cm.model.keyring.creds.AccessToken {
			t.Fatalf("keyring storage diverged from model:\n got: (%+v, %v)\nwant: %+v", parsed, perr, cm.model.keyring.creds)
		}
	case slotCorrupt, slotDir:
		// Corrupt or directory states are validated via load errors above.
	}
}

func TestCodexTokenManagerStateMachine(t *testing.T) {
	t.Setenv(EnvAuthFileVar, "")
	t.Setenv("CODEX_HOME", "")

	srv := newMockCodexOAuthServer()
	defer srv.close()

	rapid.Check(t, func(rt *rapid.T) {
		cm := &codexMachine{}
		cm.init(t, srv)
		rt.Repeat(rapid.StateMachineActions(cm))
	})
}

func TestCodexJWTClaimsAndPKCEProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		// 1. Independent SHA-256 S256 oracle for StartPKCE.
		ep := Endpoints{
			AuthorizeURL: "https://auth.example.test/oauth/authorize",
			RedirectURI:  "http://127.0.0.1:9999/cb",
		}
		ch, err := StartPKCE(ep)
		if err != nil {
			rt.Fatalf("StartPKCE: %v", err)
		}
		u, err := url.Parse(ch.AuthorizeURL)
		if err != nil {
			rt.Fatalf("parse AuthorizeURL: %v", err)
		}
		q := u.Query()
		sum := sha256.Sum256([]byte(ch.Verifier))
		wantChallenge := base64.RawURLEncoding.EncodeToString(sum[:])
		if q.Get("code_challenge") != wantChallenge || q.Get("code_challenge_method") != "S256" || q.Get("state") != ch.State {
			rt.Fatalf("PKCE challenge mismatch: query=%v verifier=%q", q, ch.Verifier)
		}

		// 2. Differential oracle for ExtractClaims precedence (accessToken > idToken, padded & unpadded).
		accAcct := rapid.SampledFrom([]string{"", "acct-access"}).Draw(rt, "accAcct")
		idAcct := rapid.SampledFrom([]string{"", "acct-id"}).Draw(rt, "idAcct")
		accEmail := rapid.SampledFrom([]string{"", "Access@Example.COM"}).Draw(rt, "accEmail")
		idEmail := rapid.SampledFrom([]string{"", "ID@Example.COM"}).Draw(rt, "idEmail")
		accSub := rapid.SampledFrom([]string{"", "sub-access"}).Draw(rt, "accSub")
		idUser := rapid.SampledFrom([]string{"", "uid-id"}).Draw(rt, "idUser")
		accExp := rapid.SampledFrom([]int64{0, 1800000000}).Draw(rt, "accExp")
		idExp := rapid.SampledFrom([]int64{0, 1900000000}).Draw(rt, "idExp")
		padded := rapid.Bool().Draw(rt, "paddedBase64")

		encodeJWT := func(p map[string]any) string {
			raw, _ := json.Marshal(p)
			enc := base64.RawURLEncoding.EncodeToString(raw)
			if padded {
				enc = base64.URLEncoding.EncodeToString(raw)
			}
			return "hdr." + enc + ".sig"
		}

		accessJWT := encodeJWT(map[string]any{
			"https://api.openai.com/auth": map[string]any{
				"chatgpt_account_id": accAcct,
			},
			"email": accEmail,
			"sub":   accSub,
			"exp":   float64(accExp),
		})
		idJWT := encodeJWT(map[string]any{
			"https://api.openai.com/auth": map[string]any{
				"chatgpt_account_id":      idAcct,
				"chatgpt_account_user_id": idUser,
			},
			"https://api.openai.com/profile": map[string]any{
				"email": idEmail,
			},
			"exp": float64(idExp),
		})

		got := ExtractClaims(accessJWT, idJWT)
		wantAcct := accAcct
		if wantAcct == "" {
			wantAcct = idAcct
		}
		wantUser := accSub
		if wantUser == "" {
			wantUser = idUser
		}
		wantEmail := strings.ToLower(accEmail)
		if wantEmail == "" {
			wantEmail = strings.ToLower(idEmail)
		}
		var wantExp time.Time
		if accExp > 0 {
			wantExp = time.Unix(accExp, 0).UTC()
		} else if idExp > 0 {
			wantExp = time.Unix(idExp, 0).UTC()
		}

		if got.AccountID != wantAcct || got.UserID != wantUser || got.Email != wantEmail || !got.ExpiresAt.Equal(wantExp) {
			rt.Fatalf("ExtractClaims = %+v, want acct=%q user=%q email=%q exp=%v",
				got, wantAcct, wantUser, wantEmail, wantExp)
		}
	})
}
