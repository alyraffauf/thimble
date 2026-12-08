package atpauth

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/bluesky-social/indigo/atproto/atclient"
	"github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"pgregory.net/rapid"

	"github.com/alyraffauf/thimble/internal/secretstore"
)

var errInjectedBackend = errors.New("injected secretstore backend failure")

type faultTarget int

const (
	faultNone faultTarget = iota
	faultAll
	faultIndexOnly
	faultSecretOnly
)

func (ft faultTarget) matches(key string) bool {
	switch ft {
	case faultNone:
		return false
	case faultAll:
		return true
	case faultIndexOnly:
		return key == accountIndexKey
	case faultSecretOnly:
		return key != accountIndexKey
	default:
		return false
	}
}

// faultBackend is an in-memory secretstore.Backend with deterministic per-op,
// per-key fault injection for state-machine testing.
type faultBackend struct {
	mu       sync.Mutex
	entries  map[string]map[string]string
	failGet  faultTarget
	failSet  faultTarget
	failDel  faultTarget
	getCount int
	setCount int
	delCount int
}

func newFaultBackend() *faultBackend {
	return &faultBackend{
		entries: make(map[string]map[string]string),
	}
}

func (b *faultBackend) setFaults(getT, setT, delT faultTarget) {
	b.mu.Lock()
	b.failGet = getT
	b.failSet = setT
	b.failDel = delT
	b.mu.Unlock()
}

func (b *faultBackend) Get(service, user string) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.getCount++
	if b.failGet.matches(user) {
		return "", errInjectedBackend
	}
	svc := b.entries[service]
	if svc == nil {
		return "", secretstore.ErrNotFound
	}
	v, ok := svc[user]
	if !ok {
		return "", secretstore.ErrNotFound
	}
	return v, nil
}

func (b *faultBackend) Set(service, user, value string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.setCount++
	if b.failSet.matches(user) {
		return errInjectedBackend
	}
	if b.entries[service] == nil {
		b.entries[service] = make(map[string]string)
	}
	b.entries[service][user] = value
	return nil
}

func (b *faultBackend) Delete(service, user string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.delCount++
	if b.failDel.matches(user) {
		return errInjectedBackend
	}
	svc := b.entries[service]
	if svc == nil {
		return secretstore.ErrNotFound
	}
	if _, ok := svc[user]; !ok {
		return secretstore.ErrNotFound
	}
	delete(svc, user)
	return nil
}

func (b *faultBackend) rawValue(service, user string) (string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	svc := b.entries[service]
	if svc == nil {
		return "", false
	}
	v, ok := svc[user]
	return v, ok
}

// ---------------------------------------------------------------------------
// 1. KeyringStore State Machine
// ---------------------------------------------------------------------------

// clientIdentity is the OAuth loopback client identity stored inside an
// OAuth secret envelope.
type clientIdentity struct {
	clientID    string
	callbackURL string
}

type keyringModel struct {
	accounts        []Account
	activeDID       string
	oauthSecrets    map[string]oauth.ClientSessionData
	oauthIdentity   map[string]clientIdentity
	passwordSecrets map[string]atclient.PasswordSessionData

	failGet faultTarget
	failSet faultTarget
	failDel faultTarget
}

func newKeyringModel() *keyringModel {
	return &keyringModel{
		accounts:        []Account{},
		oauthSecrets:    make(map[string]oauth.ClientSessionData),
		oauthIdentity:   make(map[string]clientIdentity),
		passwordSecrets: make(map[string]atclient.PasswordSessionData),
	}
}

func (m *keyringModel) indexIdentity(did string) clientIdentity {
	for _, a := range m.accounts {
		if a.DID == did {
			return clientIdentity{clientID: a.ClientID, callbackURL: a.CallbackURL}
		}
	}
	return clientIdentity{}
}

// preservedIdentity is the identity a session-only write keeps: the one in
// the current secret, else the index account's.
func (m *keyringModel) preservedIdentity(did string) clientIdentity {
	if _, ok := m.oauthSecrets[did]; ok {
		if id := m.oauthIdentity[did]; id != (clientIdentity{}) {
			return id
		}
	}
	return m.indexIdentity(did)
}

// effectiveIdentity is what ResolveOAuthClient must return for a listed
// OAuth account: the secret's identity wins over index metadata.
func (m *keyringModel) effectiveIdentity(acc Account) clientIdentity {
	if id := m.oauthIdentity[acc.DID]; id != (clientIdentity{}) {
		return id
	}
	return clientIdentity{clientID: acc.ClientID, callbackURL: acc.CallbackURL}
}

func (m *keyringModel) findIdx(selector string) int {
	if selector == "" {
		selector = m.activeDID
	}
	for i, a := range m.accounts {
		if a.DID == selector || strings.EqualFold(a.Handle, selector) {
			return i
		}
	}
	return -1
}

func (m *keyringModel) upsertIndex(acc Account) {
	for i := range m.accounts {
		if m.accounts[i].DID != acc.DID {
			continue
		}
		if acc.Handle == "" {
			acc.Handle = m.accounts[i].Handle
		}
		if acc.CallbackURL == "" {
			acc.CallbackURL = m.accounts[i].CallbackURL
		}
		if acc.ClientID == "" {
			acc.ClientID = m.accounts[i].ClientID
		}
		m.accounts[i] = acc
		return
	}
	m.accounts = append(m.accounts, acc)
	if m.activeDID == "" {
		m.activeDID = acc.DID
	}
}

func (m *keyringModel) removeFromIndex(did, method string) {
	out := make([]Account, 0, len(m.accounts))
	for _, a := range m.accounts {
		if a.DID == did && a.Method == method {
			continue
		}
		out = append(out, a)
	}
	m.accounts = out
	if m.activeDID == did && len(m.accounts) > 0 {
		m.activeDID = m.accounts[0].DID
	} else if len(m.accounts) == 0 {
		m.activeDID = ""
	}
}

type keyringMachine struct {
	backend *faultBackend
	store   *KeyringStore
	model   *keyringModel
	dids    []syntax.DID
	handles []string
	seq     int
}

func (km *keyringMachine) init(t *rapid.T) {
	km.backend = newFaultBackend()
	km.store = NewKeyringStore(km.backend)
	km.model = newKeyringModel()
	km.dids = []syntax.DID{
		"did:plc:aaaa1111aaaa1111aaaa1111",
		"did:plc:bbbb2222bbbb2222bbbb2222",
		"did:plc:cccc3333cccc3333cccc3333",
		"did:plc:dddd4444dddd4444dddd4444",
	}
	km.handles = []string{"alice.example.com", "bob.example.com", "Carol.Example.COM", "dave.example.com"}
}

func (km *keyringMachine) nextToken(prefix string, large bool) string {
	km.seq++
	tok := prefix + "-" + strings.Repeat("x", 8) + string(rune('a'+(km.seq%26))) + string(rune('0'+(km.seq%10)))
	if large {
		// Force JSON payload > 1024 bytes to exercise gzip compression path.
		tok += "-" + strings.Repeat("compressible-token-segment-", 60)
	}
	return tok
}

func (km *keyringMachine) drawOAuthSession(t *rapid.T, did syntax.DID) oauth.ClientSessionData {
	large := rapid.Bool().Draw(t, "largePayload")
	return oauth.ClientSessionData{ //nolint:gosec // synthetic test OAuth session fixture
		AccountDID:              did,
		SessionID:               "sess",
		HostURL:                 "https://pds.example.com",
		AuthServerURL:           "https://auth.example.com",
		AuthServerTokenEndpoint: "https://auth.example.com/token",
		Scopes:                  DefaultScopes(),
		AccessToken:             km.nextToken("oauth-acc", large),
		RefreshToken:            km.nextToken("oauth-ref", false),
		DPoPAuthServerNonce:     "nonce-a",
		DPoPHostNonce:           "nonce-h",
		DPoPPrivateKeyMultibase: "zKey",
	}
}

func (km *keyringMachine) drawPasswordSession(t *rapid.T, did syntax.DID) atclient.PasswordSessionData {
	large := rapid.Bool().Draw(t, "largePayload")
	return atclient.PasswordSessionData{
		AccountDID:   did,
		Host:         "https://pds.example.com",
		AccessToken:  km.nextToken("pw-acc", large),
		RefreshToken: km.nextToken("pw-ref", false),
	}
}

func (km *keyringMachine) ToggleFaults(t *rapid.T) {
	targets := []faultTarget{faultNone, faultNone, faultNone, faultAll, faultIndexOnly, faultSecretOnly}
	g := rapid.SampledFrom(targets).Draw(t, "failGet")
	s := rapid.SampledFrom(targets).Draw(t, "failSet")
	d := rapid.SampledFrom(targets).Draw(t, "failDel")
	km.backend.setFaults(g, s, d)
	km.model.failGet = g
	km.model.failSet = s
	km.model.failDel = d
}

func (km *keyringMachine) SaveOAuthLogin(t *rapid.T) {
	did := rapid.SampledFrom(km.dids).Draw(t, "did")
	handle := rapid.SampledFrom(append([]string{""}, km.handles...)).Draw(t, "handle")
	cb := rapid.SampledFrom([]string{"http://127.0.0.1:4100/cb", "http://127.0.0.1:4200/cb", ""}).Draw(t, "callbackURL")
	cid := rapid.SampledFrom([]string{"http://localhost?cb=1", "http://localhost?cb=2", ""}).Draw(t, "clientID")
	sess := km.drawOAuthSession(t, did)

	err := km.store.SaveOAuthLogin(context.Background(), sess, handle, cb, cid)

	// Model exact step-by-step backend semantics under fault injection.
	if km.model.failGet.matches(accountIndexKey) {
		if !errors.Is(err, errInjectedBackend) {
			t.Fatalf("SaveOAuthLogin: expected injected get error, got %v", err)
		}
		return
	}
	if km.model.failSet.matches(sessionKey(did.String())) {
		if !errors.Is(err, errInjectedBackend) {
			t.Fatalf("SaveOAuthLogin: expected injected set secret error, got %v", err)
		}
		return
	}
	// The secret carries the new client identity even if the index write
	// below fails, so a later refresh never reuses the old login's client_id.
	km.model.oauthSecrets[did.String()] = sess
	km.model.oauthIdentity[did.String()] = clientIdentity{clientID: cid, callbackURL: cb}
	if km.model.failSet.matches(accountIndexKey) {
		if !errors.Is(err, errInjectedBackend) {
			t.Fatalf("SaveOAuthLogin: expected injected set index error, got %v", err)
		}
		return
	}
	km.model.upsertIndex(Account{
		DID:         did.String(),
		Handle:      handle,
		Method:      AuthMethodOAuth,
		CallbackURL: cb,
		ClientID:    cid,
	})
	km.model.activeDID = did.String()
	if km.model.failDel.matches(passwordKey(did.String())) {
		if !errors.Is(err, errInjectedBackend) {
			t.Fatalf("SaveOAuthLogin: expected injected delete error, got %v", err)
		}
		return
	}
	delete(km.model.passwordSecrets, did.String())
	if err != nil {
		t.Fatalf("SaveOAuthLogin: unexpected error %v", err)
	}
}

func (km *keyringMachine) SavePasswordLogin(t *rapid.T) {
	did := rapid.SampledFrom(km.dids).Draw(t, "did")
	handle := rapid.SampledFrom(append([]string{""}, km.handles...)).Draw(t, "handle")
	sess := km.drawPasswordSession(t, did)

	err := km.store.SavePasswordLogin(context.Background(), sess, handle)

	if km.model.failGet.matches(accountIndexKey) {
		if !errors.Is(err, errInjectedBackend) {
			t.Fatalf("SavePasswordLogin: expected injected get error, got %v", err)
		}
		return
	}
	if km.model.failSet.matches(passwordKey(did.String())) {
		if !errors.Is(err, errInjectedBackend) {
			t.Fatalf("SavePasswordLogin: expected injected set secret error, got %v", err)
		}
		return
	}
	km.model.passwordSecrets[did.String()] = sess
	if km.model.failSet.matches(accountIndexKey) {
		if !errors.Is(err, errInjectedBackend) {
			t.Fatalf("SavePasswordLogin: expected injected set index error, got %v", err)
		}
		return
	}
	km.model.upsertIndex(Account{
		DID:    did.String(),
		Handle: handle,
		Method: AuthMethodPassword,
	})
	km.model.activeDID = did.String()
	if km.model.failDel.matches(sessionKey(did.String())) {
		if !errors.Is(err, errInjectedBackend) {
			t.Fatalf("SavePasswordLogin: expected injected delete error, got %v", err)
		}
		return
	}
	delete(km.model.oauthSecrets, did.String())
	if err != nil {
		t.Fatalf("SavePasswordLogin: unexpected error %v", err)
	}
}

func (km *keyringMachine) SaveSession(t *rapid.T) {
	did := rapid.SampledFrom(km.dids).Draw(t, "did")
	sess := km.drawOAuthSession(t, did)

	err := km.store.SaveSession(context.Background(), sess)
	if km.model.failGet.matches(accountIndexKey) {
		if !errors.Is(err, errInjectedBackend) {
			t.Fatalf("SaveSession: expected injected get error, got %v", err)
		}
		return
	}
	if km.model.failGet.matches(sessionKey(did.String())) {
		if !errors.Is(err, errInjectedBackend) {
			t.Fatalf("SaveSession: expected injected get secret error, got %v", err)
		}
		return
	}
	if km.model.failSet.matches(sessionKey(did.String())) {
		if !errors.Is(err, errInjectedBackend) {
			t.Fatalf("SaveSession: expected injected set secret error, got %v", err)
		}
		return
	}
	km.model.oauthIdentity[did.String()] = km.model.preservedIdentity(did.String())
	km.model.oauthSecrets[did.String()] = sess
	if km.model.failSet.matches(accountIndexKey) {
		if !errors.Is(err, errInjectedBackend) {
			t.Fatalf("SaveSession: expected injected set index error, got %v", err)
		}
		return
	}
	km.model.upsertIndex(Account{DID: did.String(), Method: AuthMethodOAuth})
	if km.model.failDel.matches(passwordKey(did.String())) {
		if !errors.Is(err, errInjectedBackend) {
			t.Fatalf("SaveSession: expected injected delete error, got %v", err)
		}
		return
	}
	delete(km.model.passwordSecrets, did.String())
	if err != nil {
		t.Fatalf("SaveSession: unexpected error %v", err)
	}
}

func (km *keyringMachine) SavePasswordSession(t *rapid.T) {
	did := rapid.SampledFrom(km.dids).Draw(t, "did")
	sess := km.drawPasswordSession(t, did)

	err := km.store.SavePasswordSession(context.Background(), sess)
	if km.model.failGet.matches(accountIndexKey) {
		if !errors.Is(err, errInjectedBackend) {
			t.Fatalf("SavePasswordSession: expected injected get error, got %v", err)
		}
		return
	}
	if km.model.failSet.matches(passwordKey(did.String())) {
		if !errors.Is(err, errInjectedBackend) {
			t.Fatalf("SavePasswordSession: expected injected set secret error, got %v", err)
		}
		return
	}
	km.model.passwordSecrets[did.String()] = sess
	if km.model.failSet.matches(accountIndexKey) {
		if !errors.Is(err, errInjectedBackend) {
			t.Fatalf("SavePasswordSession: expected injected set index error, got %v", err)
		}
		return
	}
	km.model.upsertIndex(Account{DID: did.String(), Method: AuthMethodPassword})
	if km.model.failDel.matches(sessionKey(did.String())) {
		if !errors.Is(err, errInjectedBackend) {
			t.Fatalf("SavePasswordSession: expected injected delete error, got %v", err)
		}
		return
	}
	delete(km.model.oauthSecrets, did.String())
	if err != nil {
		t.Fatalf("SavePasswordSession: unexpected error %v", err)
	}
}

func (km *keyringMachine) RefreshSession(t *rapid.T) {
	did := rapid.SampledFrom(km.dids).Draw(t, "did")
	updated := km.drawOAuthSession(t, did)
	expected := km.drawExpectedRefresh(t, func() (string, bool) {
		cur, ok := km.model.oauthSecrets[did.String()]
		return cur.RefreshToken, ok
	})

	applied, err := km.store.RefreshSession(expected, updated)
	notApplied := func(reason string) {
		if applied || err != nil {
			t.Fatalf("RefreshSession %s: got (%v, %v), want (false, nil)", reason, applied, err)
		}
	}
	injected := func(reason string) {
		if applied || !errors.Is(err, errInjectedBackend) {
			t.Fatalf("RefreshSession %s: got (%v, %v), want injected error", reason, applied, err)
		}
	}
	if km.model.failGet.matches(accountIndexKey) {
		injected("index get fault")
		return
	}
	idx := km.model.findIdx(did.String())
	if idx < 0 || km.model.accounts[idx].Method != AuthMethodOAuth {
		notApplied("non-oauth/missing")
		return
	}
	// The secret is always read so its client identity is carried forward.
	if km.model.failGet.matches(sessionKey(did.String())) {
		injected("secret get fault")
		return
	}
	cur, ok := km.model.oauthSecrets[did.String()]
	if expected != "" && (!ok || cur.RefreshToken != expected) {
		notApplied("CAS mismatch")
		return
	}
	if km.model.failSet.matches(sessionKey(did.String())) {
		injected("set fault")
		return
	}
	km.model.oauthIdentity[did.String()] = km.model.preservedIdentity(did.String())
	km.model.oauthSecrets[did.String()] = updated
	if !applied || err != nil {
		t.Fatalf("RefreshSession: got (%v, %v), want (true, nil)", applied, err)
	}
}

// drawExpectedRefresh picks "", the current stored refresh token (or a
// placeholder when none is stored), or a stale token.
func (km *keyringMachine) drawExpectedRefresh(t *rapid.T, current func() (string, bool)) string {
	switch rapid.IntRange(0, 2).Draw(t, "expectedKind") {
	case 0:
		return ""
	case 1:
		if tok, ok := current(); ok {
			return tok
		}
		return "missing-tok"
	default:
		return "stale-refresh-tok"
	}
}

func (km *keyringMachine) RefreshPasswordSession(t *rapid.T) {
	did := rapid.SampledFrom(km.dids).Draw(t, "did")
	updated := km.drawPasswordSession(t, did)
	expected := km.drawExpectedRefresh(t, func() (string, bool) {
		cur, ok := km.model.passwordSecrets[did.String()]
		return cur.RefreshToken, ok
	})

	applied, err := km.store.RefreshPasswordSession(expected, updated)
	notApplied := func(reason string) {
		if applied || err != nil {
			t.Fatalf("RefreshPasswordSession %s: got (%v, %v), want (false, nil)", reason, applied, err)
		}
	}
	injected := func(reason string) {
		if applied || !errors.Is(err, errInjectedBackend) {
			t.Fatalf("RefreshPasswordSession %s: got (%v, %v), want injected error", reason, applied, err)
		}
	}
	if km.model.failGet.matches(accountIndexKey) {
		injected("index get fault")
		return
	}
	idx := km.model.findIdx(did.String())
	if idx < 0 || km.model.accounts[idx].Method != AuthMethodPassword {
		notApplied("non-password/missing")
		return
	}
	if expected != "" {
		// A backend read failure is an error, not a silent no-op: the caller
		// must keep its expected token because the store was not updated.
		if km.model.failGet.matches(passwordKey(did.String())) {
			injected("secret get fault")
			return
		}
		cur, ok := km.model.passwordSecrets[did.String()]
		if !ok || cur.RefreshToken != expected {
			notApplied("CAS mismatch")
			return
		}
	}
	if km.model.failSet.matches(passwordKey(did.String())) {
		injected("set fault")
		return
	}
	km.model.passwordSecrets[did.String()] = updated
	if !applied || err != nil {
		t.Fatalf("RefreshPasswordSession: got (%v, %v), want (true, nil)", applied, err)
	}
}

func (km *keyringMachine) SelectAccount(t *rapid.T) {
	selectors := []string{"", "unknown.handle"}
	for _, d := range km.dids {
		selectors = append(selectors, d.String())
	}
	for _, h := range km.handles {
		selectors = append(selectors, strings.ToUpper(h), strings.ToLower(h))
	}
	sel := rapid.SampledFrom(selectors).Draw(t, "selector")

	got, err := km.store.SelectAccount(sel)
	if km.model.failGet.matches(accountIndexKey) {
		if !errors.Is(err, errInjectedBackend) {
			t.Fatalf("SelectAccount(%q): expected injected get error, got %v", sel, err)
		}
		return
	}
	idx := km.model.findIdx(sel)
	if idx < 0 {
		if !errors.Is(err, secretstore.ErrNotFound) {
			t.Fatalf("SelectAccount(%q): expected ErrNotFound, got %v", sel, err)
		}
		return
	}
	acc := km.model.accounts[idx]
	if acc.Method == AuthMethodOAuth {
		if km.model.failGet.matches(sessionKey(acc.DID)) {
			if !errors.Is(err, errInjectedBackend) {
				t.Fatalf("SelectAccount(%q): expected injected secret get error, got %v", sel, err)
			}
			return
		}
		if _, ok := km.model.oauthSecrets[acc.DID]; !ok {
			if !errors.Is(err, secretstore.ErrNotFound) {
				t.Fatalf("SelectAccount(%q): expected ErrNotFound for missing oauth secret, got %v", sel, err)
			}
			return
		}
	} else {
		if km.model.failGet.matches(passwordKey(acc.DID)) {
			if !errors.Is(err, errInjectedBackend) {
				t.Fatalf("SelectAccount(%q): expected injected secret get error, got %v", sel, err)
			}
			return
		}
		if _, ok := km.model.passwordSecrets[acc.DID]; !ok {
			if !errors.Is(err, secretstore.ErrNotFound) {
				t.Fatalf("SelectAccount(%q): expected ErrNotFound for missing pw secret, got %v", sel, err)
			}
			return
		}
	}
	if km.model.failSet.matches(accountIndexKey) {
		if !errors.Is(err, errInjectedBackend) {
			t.Fatalf("SelectAccount(%q): expected injected save index error, got %v", sel, err)
		}
		return
	}
	km.model.activeDID = acc.DID
	if err != nil {
		t.Fatalf("SelectAccount(%q): unexpected error %v", sel, err)
	}
	if got != acc {
		t.Fatalf("SelectAccount(%q) = %+v, want %+v", sel, got, acc)
	}
}

func (km *keyringMachine) SetAccountHandle(t *rapid.T) {
	did := rapid.SampledFrom(km.dids).Draw(t, "did")
	handle := rapid.SampledFrom(km.handles).Draw(t, "handle")

	err := km.store.SetAccountHandle(did.String(), handle)
	if km.model.failGet.matches(accountIndexKey) {
		if !errors.Is(err, errInjectedBackend) {
			t.Fatalf("SetAccountHandle: expected injected get error, got %v", err)
		}
		return
	}
	idx := -1
	for i, a := range km.model.accounts {
		if a.DID == did.String() {
			idx = i
			break
		}
	}
	if idx < 0 {
		if !errors.Is(err, secretstore.ErrNotFound) {
			t.Fatalf("SetAccountHandle missing: expected ErrNotFound, got %v", err)
		}
		return
	}
	if km.model.failSet.matches(accountIndexKey) {
		if !errors.Is(err, errInjectedBackend) {
			t.Fatalf("SetAccountHandle: expected injected set error, got %v", err)
		}
		return
	}
	km.model.accounts[idx].Handle = handle
	if err != nil {
		t.Fatalf("SetAccountHandle: unexpected error %v", err)
	}
}

func (km *keyringMachine) SetAccountOAuthClient(t *rapid.T) {
	did := rapid.SampledFrom(km.dids).Draw(t, "did")
	cb := rapid.SampledFrom([]string{"http://127.0.0.1:5000/cb", "http://127.0.0.1:6000/cb"}).Draw(t, "cb")
	cid := rapid.SampledFrom([]string{"http://localhost?id=a", "http://localhost?id=b"}).Draw(t, "cid")

	err := km.store.SetAccountOAuthClient(did.String(), cb, cid)
	if km.model.failGet.matches(accountIndexKey) {
		if !errors.Is(err, errInjectedBackend) {
			t.Fatalf("SetAccountOAuthClient: expected injected get error, got %v", err)
		}
		return
	}
	idx := -1
	for i, a := range km.model.accounts {
		if a.DID == did.String() {
			idx = i
			break
		}
	}
	if idx < 0 {
		if !errors.Is(err, secretstore.ErrNotFound) {
			t.Fatalf("SetAccountOAuthClient missing: expected ErrNotFound, got %v", err)
		}
		return
	}
	if km.model.failSet.matches(accountIndexKey) {
		if !errors.Is(err, errInjectedBackend) {
			t.Fatalf("SetAccountOAuthClient: expected injected set error, got %v", err)
		}
		return
	}
	km.model.accounts[idx].CallbackURL = cb
	km.model.accounts[idx].ClientID = cid
	if err != nil {
		t.Fatalf("SetAccountOAuthClient: unexpected error %v", err)
	}
}

func (km *keyringMachine) DeleteSession(t *rapid.T) {
	did := rapid.SampledFrom(km.dids).Draw(t, "did")
	err := km.store.DeleteSession(context.Background(), did, "")

	if km.model.failGet.matches(accountIndexKey) {
		if !errors.Is(err, errInjectedBackend) {
			t.Fatalf("DeleteSession: expected injected get error, got %v", err)
		}
		return
	}
	idx := km.model.findIdx(did.String())
	if idx < 0 || km.model.accounts[idx].Method != AuthMethodOAuth {
		if err != nil {
			t.Fatalf("DeleteSession non-oauth/missing: expected nil, got %v", err)
		}
		return
	}
	// The index entry goes first so a failure never leaves a listed account
	// without its secret.
	if km.model.failSet.matches(accountIndexKey) {
		if !errors.Is(err, errInjectedBackend) {
			t.Fatalf("DeleteSession: expected injected save index error, got %v", err)
		}
		return
	}
	km.model.removeFromIndex(did.String(), AuthMethodOAuth)
	if km.model.failDel.matches(sessionKey(did.String())) {
		if !errors.Is(err, errInjectedBackend) {
			t.Fatalf("DeleteSession: expected injected delete error, got %v", err)
		}
		return
	}
	delete(km.model.oauthSecrets, did.String())
	delete(km.model.oauthIdentity, did.String())
	if err != nil {
		t.Fatalf("DeleteSession: unexpected error %v", err)
	}
}

func (km *keyringMachine) DeletePasswordSession(t *rapid.T) {
	did := rapid.SampledFrom(km.dids).Draw(t, "did")
	err := km.store.DeletePasswordSession(context.Background(), did)

	if km.model.failGet.matches(accountIndexKey) {
		if !errors.Is(err, errInjectedBackend) {
			t.Fatalf("DeletePasswordSession: expected injected get error, got %v", err)
		}
		return
	}
	idx := km.model.findIdx(did.String())
	if idx < 0 || km.model.accounts[idx].Method != AuthMethodPassword {
		if err != nil {
			t.Fatalf("DeletePasswordSession non-password/missing: expected nil, got %v", err)
		}
		return
	}
	// The index entry goes first so a failure never leaves a listed account
	// without its secret.
	if km.model.failSet.matches(accountIndexKey) {
		if !errors.Is(err, errInjectedBackend) {
			t.Fatalf("DeletePasswordSession: expected injected save index error, got %v", err)
		}
		return
	}
	km.model.removeFromIndex(did.String(), AuthMethodPassword)
	if km.model.failDel.matches(passwordKey(did.String())) {
		if !errors.Is(err, errInjectedBackend) {
			t.Fatalf("DeletePasswordSession: expected injected delete error, got %v", err)
		}
		return
	}
	delete(km.model.passwordSecrets, did.String())
	if err != nil {
		t.Fatalf("DeletePasswordSession: unexpected error %v", err)
	}
}

func (km *keyringMachine) Reopen(t *rapid.T) {
	km.store = NewKeyringStore(km.backend)
}

func (km *keyringMachine) Check(t *rapid.T) {
	// Temporarily clear faults to inspect persisted state cleanly, then restore.
	savedG, savedS, savedD := km.model.failGet, km.model.failSet, km.model.failDel
	km.backend.setFaults(faultNone, faultNone, faultNone)
	defer km.backend.setFaults(savedG, savedS, savedD)

	accounts, activeDID, err := km.store.Accounts()
	if err != nil {
		t.Fatalf("Accounts(): %v", err)
	}
	if activeDID != km.model.activeDID {
		t.Fatalf("activeDID = %q, want %q", activeDID, km.model.activeDID)
	}
	if !slices.Equal(accounts, km.model.accounts) {
		t.Fatalf("Accounts mismatch:\n got: %+v\nwant: %+v", accounts, km.model.accounts)
	}

	// Default lookup via "" must match activeDID.
	gotDefault, defErr := km.store.Account("")
	defIdx := km.model.findIdx("")
	if defIdx < 0 {
		if !errors.Is(defErr, secretstore.ErrNotFound) {
			t.Fatalf("Account(\"\") err = %v, want ErrNotFound", defErr)
		}
	} else {
		if defErr != nil || gotDefault != km.model.accounts[defIdx] {
			t.Fatalf("Account(\"\") = (%+v, %v), want %+v", gotDefault, defErr, km.model.accounts[defIdx])
		}
	}

	ctx := context.Background()
	for _, did := range km.dids {
		idx := km.model.findIdx(did.String())
		// Check OAuth GetSession
		gotOAuth, oerr := km.store.GetSession(ctx, did, "")
		if idx < 0 || km.model.accounts[idx].Method != AuthMethodOAuth {
			if !errors.Is(oerr, secretstore.ErrNotFound) {
				t.Fatalf("GetSession(%s) err = %v, want ErrNotFound", did, oerr)
			}
		} else {
			acc := km.model.accounts[idx]
			wantOAuth, hasSecret := km.model.oauthSecrets[did.String()]
			if !hasSecret {
				t.Fatalf("listed OAuth account %s has no secret", did)
			}
			if oerr != nil || gotOAuth.AccessToken != wantOAuth.AccessToken || gotOAuth.RefreshToken != wantOAuth.RefreshToken || gotOAuth.AccountDID != wantOAuth.AccountDID {
				t.Fatalf("GetSession(%s) = (%+v, %v), want %+v", did, gotOAuth, oerr, wantOAuth)
			}
			// Refresh must use the identity that minted the stored session,
			// even when an index write failed after the secret was saved.
			resolved, rerr := km.store.ResolveOAuthClient(acc)
			want := km.model.effectiveIdentity(acc)
			if rerr != nil || resolved.ClientID != want.clientID || resolved.CallbackURL != want.callbackURL {
				t.Fatalf("ResolveOAuthClient(%s) = (%+v, %v), want identity %+v", did, resolved, rerr, want)
			}
		}

		// Check Password GetPasswordSession
		gotPW, perr := km.store.GetPasswordSession(ctx, did)
		if idx < 0 || km.model.accounts[idx].Method != AuthMethodPassword {
			if !errors.Is(perr, secretstore.ErrNotFound) {
				t.Fatalf("GetPasswordSession(%s) err = %v, want ErrNotFound", did, perr)
			}
		} else {
			wantPW, hasSecret := km.model.passwordSecrets[did.String()]
			if !hasSecret {
				t.Fatalf("listed password account %s has no secret", did)
			}
			if perr != nil || *gotPW != wantPW {
				t.Fatalf("GetPasswordSession(%s) = (%+v, %v), want %+v", did, gotPW, perr, wantPW)
			}
		}
	}
}

func TestKeyringStoreStateMachine(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		km := &keyringMachine{}
		km.init(rt)
		rt.Repeat(rapid.StateMachineActions(km))
	})
}

// ---------------------------------------------------------------------------
// 2. FileStore (insecureFileStore) State Machine
// ---------------------------------------------------------------------------

type fileStoreState int

const (
	fsAbsent fileStoreState = iota
	fsOAuth
	fsPassword
	fsCorrupt
)

type fileStoreModel struct {
	state       fileStoreState
	handle      string
	active      bool
	callbackURL string
	clientID    string
	oauth       oauth.ClientSessionData
	password    atclient.PasswordSessionData
}

func (m *fileStoreModel) account() Account {
	if m.state == fsOAuth {
		return Account{
			DID:         m.oauth.AccountDID.String(),
			Handle:      m.handle,
			Method:      AuthMethodOAuth,
			CallbackURL: m.callbackURL,
			ClientID:    m.clientID,
		}
	}
	return Account{
		DID:    m.password.AccountDID.String(),
		Handle: m.handle,
		Method: AuthMethodPassword,
	}
}

type fileStoreMachine struct {
	stateDir    string
	store       *insecureFileStore
	model       fileStoreModel
	quarantined int // corrupt files moved aside and not yet removed
	dids        []syntax.DID
	handles     []string
	seq         int
}

func (fm *fileStoreMachine) init(t *testing.T, rt *rapid.T) {
	t.Helper()
	fm.stateDir = t.TempDir()
	s, err := newInsecureFileStore(fm.stateDir)
	if err != nil {
		rt.Fatalf("newInsecureFileStore: %v", err)
	}
	fm.store = s
	fm.model = fileStoreModel{state: fsAbsent}
	fm.dids = []syntax.DID{
		"did:plc:file1111file1111file1111",
		"did:plc:file2222file2222file2222",
		"did:plc:file3333file3333file3333",
	}
	fm.handles = []string{"", "one.example.com", "two.example.com"}
}

func (fm *fileStoreMachine) nextTok(prefix string) string {
	fm.seq++
	return prefix + "-" + string(rune('a'+(fm.seq%26))) + string(rune('0'+(fm.seq%10)))
}

func (fm *fileStoreMachine) assertFileModes(t *rapid.T) {
	dirInfo, err := os.Stat(filepath.Dir(fm.store.path))
	if err != nil {
		t.Fatalf("stat credentials dir: %v", err)
	}
	if perm := dirInfo.Mode().Perm(); perm != credentialsDirectoryMode {
		t.Fatalf("credentials dir perm = %04o, want %04o", perm, credentialsDirectoryMode)
	}
	fileInfo, err := os.Stat(fm.store.path)
	if err != nil {
		t.Fatalf("stat credentials file: %v", err)
	}
	if perm := fileInfo.Mode().Perm(); perm != credentialsFileMode {
		t.Fatalf("credentials file perm = %04o, want %04o", perm, credentialsFileMode)
	}
}

func (fm *fileStoreMachine) SavePasswordLogin(t *rapid.T) {
	did := rapid.SampledFrom(fm.dids).Draw(t, "did")
	handle := rapid.SampledFrom(fm.handles).Draw(t, "handle")
	active := rapid.Bool().Draw(t, "active")
	sess := atclient.PasswordSessionData{
		AccountDID:   did,
		Host:         "https://pds.example.com",
		AccessToken:  fm.nextTok("acc"),
		RefreshToken: fm.nextTok("ref"),
	}
	if err := fm.store.SavePasswordLogin(handle, sess, active); err != nil {
		t.Fatalf("SavePasswordLogin: %v", err)
	}
	fm.model = fileStoreModel{
		state:    fsPassword,
		handle:   handle,
		active:   active,
		password: sess,
	}
	fm.assertFileModes(t)
}

func (fm *fileStoreMachine) SaveOAuthLogin(t *rapid.T) {
	did := rapid.SampledFrom(fm.dids).Draw(t, "did")
	handle := rapid.SampledFrom(fm.handles).Draw(t, "handle")
	cb := rapid.SampledFrom([]string{"http://127.0.0.1:4100/cb", ""}).Draw(t, "cb")
	cid := rapid.SampledFrom([]string{"http://localhost?x=1", ""}).Draw(t, "cid")
	active := rapid.Bool().Draw(t, "active")
	sess := oauth.ClientSessionData{
		AccountDID:   did,
		SessionID:    "sess",
		HostURL:      "https://pds.example.com",
		Scopes:       DefaultScopes(),
		AccessToken:  fm.nextTok("oacc"),
		RefreshToken: fm.nextTok("oref"),
	}
	if err := fm.store.SaveOAuthLogin(sess, handle, cb, cid, active); err != nil {
		t.Fatalf("SaveOAuthLogin: %v", err)
	}
	fm.model = fileStoreModel{
		state:       fsOAuth,
		handle:      handle,
		active:      active,
		callbackURL: cb,
		clientID:    cid,
		oauth:       sess,
	}
	fm.assertFileModes(t)
}

func (fm *fileStoreMachine) RefreshPasswordSession(t *rapid.T) {
	did := rapid.SampledFrom(fm.dids).Draw(t, "did")
	updated := atclient.PasswordSessionData{
		AccountDID:   did,
		Host:         "https://pds.example.com",
		AccessToken:  fm.nextTok("acc-new"),
		RefreshToken: fm.nextTok("ref-new"),
	}
	var expected string
	switch rapid.IntRange(0, 2).Draw(t, "expectedMode") {
	case 0:
		expected = ""
	case 1:
		expected = fm.model.password.RefreshToken
	case 2:
		expected = "wrong-refresh-token"
	}

	applied, err := fm.store.RefreshPasswordSession(expected, updated)
	switch fm.model.state {
	case fsAbsent, fsOAuth:
		if applied || err != nil {
			t.Fatalf("RefreshPasswordSession with no password session: got (%v, %v), want (false, nil)", applied, err)
		}
	case fsCorrupt:
		if applied || !errors.Is(err, errCredentialsCorrupt) {
			t.Fatalf("RefreshPasswordSession on corrupt: got (%v, %v), want errCredentialsCorrupt", applied, err)
		}
	case fsPassword:
		want := fm.model.password.AccountDID == updated.AccountDID &&
			(expected == "" || fm.model.password.RefreshToken == expected)
		if applied != want || err != nil {
			t.Fatalf("RefreshPasswordSession: got (%v, %v), want (%v, nil)", applied, err, want)
		}
		if want {
			fm.model.password = updated
		}
	}
}

func (fm *fileStoreMachine) RefreshSession(t *rapid.T) {
	did := rapid.SampledFrom(fm.dids).Draw(t, "did")
	updated := oauth.ClientSessionData{
		AccountDID:   did,
		SessionID:    "sess",
		HostURL:      "https://pds.example.com",
		Scopes:       DefaultScopes(),
		AccessToken:  fm.nextTok("oacc-cas"),
		RefreshToken: fm.nextTok("oref-cas"),
	}
	var expected string
	switch rapid.IntRange(0, 2).Draw(t, "expectedMode") {
	case 0:
		expected = ""
	case 1:
		expected = fm.model.oauth.RefreshToken
	case 2:
		expected = "wrong-refresh-token"
	}

	applied, err := fm.store.RefreshSession(expected, updated)
	switch fm.model.state {
	case fsAbsent, fsPassword:
		if applied || err != nil {
			t.Fatalf("RefreshSession with no OAuth session: got (%v, %v), want (false, nil)", applied, err)
		}
	case fsCorrupt:
		if applied || !errors.Is(err, errCredentialsCorrupt) {
			t.Fatalf("RefreshSession on corrupt: got (%v, %v), want errCredentialsCorrupt", applied, err)
		}
	case fsOAuth:
		want := fm.model.oauth.AccountDID == updated.AccountDID &&
			(expected == "" || fm.model.oauth.RefreshToken == expected)
		if applied != want || err != nil {
			t.Fatalf("RefreshSession: got (%v, %v), want (%v, nil)", applied, err, want)
		}
		if want {
			fm.model.oauth = updated
		}
	}
}

func (fm *fileStoreMachine) SaveSession(t *rapid.T) {
	did := rapid.SampledFrom(fm.dids).Draw(t, "did")
	updated := oauth.ClientSessionData{
		AccountDID:   did,
		SessionID:    "sess",
		HostURL:      "https://pds.example.com",
		Scopes:       DefaultScopes(),
		AccessToken:  fm.nextTok("oacc-new"),
		RefreshToken: fm.nextTok("oref-new"),
	}
	err := fm.store.SaveSession(context.Background(), updated)
	switch fm.model.state {
	case fsAbsent:
		if !errors.Is(err, secretstore.ErrNotFound) {
			t.Fatalf("SaveSession on absent: err = %v, want ErrNotFound", err)
		}
	case fsCorrupt:
		if !errors.Is(err, errCredentialsCorrupt) {
			t.Fatalf("SaveSession on corrupt: err = %v, want errCredentialsCorrupt", err)
		}
	case fsPassword:
		if err != nil {
			t.Fatalf("SaveSession on password: err = %v, want nil", err)
		}
	case fsOAuth:
		if err != nil {
			t.Fatalf("SaveSession: %v", err)
		}
		if fm.model.oauth.AccountDID == updated.AccountDID {
			fm.model.oauth = updated
		}
	}
}

func (fm *fileStoreMachine) SetActive(t *rapid.T) {
	active := rapid.Bool().Draw(t, "active")
	err := fm.store.setActive(active)
	switch fm.model.state {
	case fsAbsent:
		if active {
			if !errors.Is(err, secretstore.ErrNotFound) {
				t.Fatalf("setActive(true) on absent: err = %v, want ErrNotFound", err)
			}
		} else if err != nil {
			t.Fatalf("setActive(false) on absent: err = %v, want nil", err)
		}
	case fsCorrupt:
		switch {
		case active:
			if !errors.Is(err, errCredentialsCorrupt) {
				t.Fatalf("setActive(true) on corrupt: err = %v, want errCredentialsCorrupt", err)
			}
		case err != nil:
			t.Fatalf("setActive(false) on corrupt: err = %v, want nil", err)
		default:
			// Deactivating moves the corrupt file aside so it cannot block
			// keyring logins.
			fm.model = fileStoreModel{state: fsAbsent}
			fm.quarantined++
		}
	case fsOAuth, fsPassword:
		if err != nil {
			t.Fatalf("setActive(%v): %v", active, err)
		}
		fm.model.active = active
	}
}

func (fm *fileStoreMachine) DeletePasswordSession(t *rapid.T) {
	if err := fm.store.DeletePasswordSession(); err != nil {
		t.Fatalf("DeletePasswordSession: %v", err)
	}
	fm.model = fileStoreModel{state: fsAbsent}
}

func (fm *fileStoreMachine) DeleteSession(t *rapid.T) {
	did := rapid.SampledFrom(fm.dids).Draw(t, "did")
	err := fm.store.DeleteSession(context.Background(), did, "")
	switch fm.model.state {
	case fsAbsent:
		if err != nil {
			t.Fatalf("DeleteSession on absent: err = %v, want nil", err)
		}
	case fsCorrupt:
		if err != nil {
			t.Fatalf("DeleteSession on corrupt: err = %v, want nil (file removed)", err)
		}
		fm.model = fileStoreModel{state: fsAbsent}
	case fsPassword:
		if err != nil {
			t.Fatalf("DeleteSession on password: err = %v, want nil", err)
		}
	case fsOAuth:
		if err != nil {
			t.Fatalf("DeleteSession: %v", err)
		}
		if fm.model.oauth.AccountDID == did {
			fm.model = fileStoreModel{state: fsAbsent}
		}
	}
}

func (fm *fileStoreMachine) InjectCorruptFile(t *rapid.T) {
	if err := os.MkdirAll(filepath.Dir(fm.store.path), credentialsDirectoryMode); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	payload := rapid.SampledFrom([]string{
		"{not-json",
		`{"handle":"empty-session"}`,
		strings.Repeat("a", maxCredentialsFileBytes+16),
	}).Draw(t, "corruptPayload")
	if err := os.WriteFile(fm.store.path, []byte(payload), credentialsFileMode); err != nil {
		t.Fatalf("write corrupt file: %v", err)
	}
	fm.model = fileStoreModel{state: fsCorrupt}
}

func (fm *fileStoreMachine) RemoveCorrupt(t *rapid.T) {
	removed, err := fm.store.removeCorrupt()
	if err != nil {
		t.Fatalf("removeCorrupt: %v", err)
	}
	want := fm.model.state == fsCorrupt || fm.quarantined > 0
	if removed != want {
		t.Fatalf("removeCorrupt removed = %v, want %v", removed, want)
	}
	if fm.model.state == fsCorrupt {
		fm.model = fileStoreModel{state: fsAbsent}
	}
	fm.quarantined = 0
}

func (fm *fileStoreMachine) Reopen(t *rapid.T) {
	s, err := newInsecureFileStore(fm.stateDir)
	if err != nil {
		t.Fatalf("reopen newInsecureFileStore: %v", err)
	}
	fm.store = s
}

func (fm *fileStoreMachine) Check(t *rapid.T) {
	quarantined, qerr := fm.store.quarantinedFiles()
	if qerr != nil || len(quarantined) != fm.quarantined {
		t.Fatalf("quarantinedFiles = (%v, %v), want %d files", quarantined, qerr, fm.quarantined)
	}
	acc, found, active, err := fm.store.FindAccount()
	switch fm.model.state {
	case fsAbsent:
		if err != nil || found || active {
			t.Fatalf("FindAccount on absent = (%+v, %v, %v, %v)", acc, found, active, err)
		}
	case fsCorrupt:
		if !errors.Is(err, errCredentialsCorrupt) || found {
			t.Fatalf("FindAccount on corrupt = (%+v, %v, %v, %v), want errCredentialsCorrupt", acc, found, active, err)
		}
	case fsOAuth, fsPassword:
		if err != nil || !found || active != fm.model.active || acc != fm.model.account() {
			t.Fatalf("FindAccount = (%+v, %v, %v, %v), want (%+v, true, %v, nil)",
				acc, found, active, err, fm.model.account(), fm.model.active)
		}
	}

	pw, handle, pwErr := fm.store.GetPasswordSession()
	switch fm.model.state {
	case fsAbsent, fsOAuth:
		if !errors.Is(pwErr, secretstore.ErrNotFound) {
			t.Fatalf("GetPasswordSession err = %v, want ErrNotFound", pwErr)
		}
	case fsCorrupt:
		if !errors.Is(pwErr, errCredentialsCorrupt) {
			t.Fatalf("GetPasswordSession on corrupt err = %v, want errCredentialsCorrupt", pwErr)
		}
	case fsPassword:
		if pwErr != nil || handle != fm.model.handle || *pw != fm.model.password {
			t.Fatalf("GetPasswordSession = (%+v, %q, %v), want (%+v, %q, nil)",
				pw, handle, pwErr, fm.model.password, fm.model.handle)
		}
	}

	ctx := context.Background()
	for _, did := range fm.dids {
		sess, oerr := fm.store.GetSession(ctx, did, "")
		switch fm.model.state {
		case fsCorrupt:
			if !errors.Is(oerr, errCredentialsCorrupt) {
				t.Fatalf("GetSession(%s) on corrupt err = %v, want errCredentialsCorrupt", did, oerr)
			}
		case fsOAuth:
			if did == fm.model.oauth.AccountDID {
				if oerr != nil || sess.AccessToken != fm.model.oauth.AccessToken || sess.RefreshToken != fm.model.oauth.RefreshToken {
					t.Fatalf("GetSession(%s) = (%+v, %v), want %+v", did, sess, oerr, fm.model.oauth)
				}
			} else if !errors.Is(oerr, secretstore.ErrNotFound) {
				t.Fatalf("GetSession(%s) wrong did err = %v, want ErrNotFound", did, oerr)
			}
		case fsAbsent, fsPassword:
			if !errors.Is(oerr, secretstore.ErrNotFound) {
				t.Fatalf("GetSession(%s) err = %v, want ErrNotFound", did, oerr)
			}
		}
	}
}

func TestFileStoreStateMachine(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		fm := &fileStoreMachine{}
		fm.init(t, rt)
		rt.Repeat(rapid.StateMachineActions(fm))
	})
}

// ---------------------------------------------------------------------------
// 3. SessionCache State Machine
// ---------------------------------------------------------------------------

type cacheFileKind int

const (
	cacheAbsent cacheFileKind = iota
	cacheValid
	cacheCorrupt
)

type cacheEntry struct {
	kind cacheFileKind
	data atclient.PasswordSessionData
}

type sessionCacheMachine struct {
	stateDir string
	mgr      *SessionManager
	files    map[string]cacheEntry // keyed by DID string
	dids     []syntax.DID
	hosts    []string
	seq      int
}

func (cm *sessionCacheMachine) init(t *testing.T, rt *rapid.T) {
	t.Helper()
	cm.stateDir = t.TempDir()
	cm.files = make(map[string]cacheEntry)
	cm.dids = []syntax.DID{
		"did:plc:cache111cache111cache111",
		"did:plc:cache222cache222cache222",
	}
	cm.hosts = []string{"https://pds1.example.com", "https://pds2.example.com"}
	cm.reopenMgr(rt, cm.dids[0])
}

func (cm *sessionCacheMachine) reopenMgr(t *rapid.T, did syntax.DID) {
	m, err := NewSessionManager(Options{
		DID:      did.String(),
		StateDir: cm.stateDir,
	})
	if err != nil {
		t.Fatalf("NewSessionManager: %v", err)
	}
	cm.mgr = m
}

func (cm *sessionCacheMachine) Save(t *rapid.T) {
	did := rapid.SampledFrom(cm.dids).Draw(t, "did")
	host := rapid.SampledFrom([]string{
		cm.hosts[0],
		cm.hosts[0] + "/",
		cm.hosts[1],
		cm.hosts[1] + "///",
	}).Draw(t, "host")
	cm.seq++
	accTok := rapid.SampledFrom([]string{"", "acc-" + string(rune('a'+(cm.seq%26)))}).Draw(t, "accessToken")
	refTok := rapid.SampledFrom([]string{"", "ref-" + string(rune('a'+(cm.seq%26)))}).Draw(t, "refreshToken")
	data := atclient.PasswordSessionData{
		AccountDID:   did,
		Host:         host,
		AccessToken:  accTok,
		RefreshToken: refTok,
	}
	if err := cm.mgr.saveCachedSessionLocked(data); err != nil {
		t.Fatalf("saveCachedSessionLocked: %v", err)
	}
	cm.files[did.String()] = cacheEntry{kind: cacheValid, data: data}

	p := cm.mgr.sessionFilePathForDID(did.String())
	if info, err := os.Stat(p); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("cached session file stat/perm = (%v, %v), want 0600", info, err)
	}
}

func (cm *sessionCacheMachine) Clear(t *rapid.T) {
	did := rapid.SampledFrom(cm.dids).Draw(t, "did")
	p := cm.mgr.sessionFilePathForDID(did.String())
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("remove cache file: %v", err)
	}
	delete(cm.files, did.String())
}

func (cm *sessionCacheMachine) InjectCorrupt(t *rapid.T) {
	did := rapid.SampledFrom(cm.dids).Draw(t, "did")
	p := cm.mgr.sessionFilePathForDID(did.String())
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatalf("mkdir sessions: %v", err)
	}
	body := rapid.SampledFrom([]string{
		"{bad-json",
		strings.Repeat("z", maxCachedSessionBytes+32),
		`{"account_did":"did:plc:other","host":"https://pds1.example.com","access_token":"a","refresh_token":"r"}`,
	}).Draw(t, "badCachePayload")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatalf("write corrupt cache: %v", err)
	}
	cm.files[did.String()] = cacheEntry{kind: cacheCorrupt}
}

func (cm *sessionCacheMachine) Reopen(t *rapid.T) {
	did := rapid.SampledFrom(cm.dids).Draw(t, "did")
	cm.reopenMgr(t, did)
}

func (cm *sessionCacheMachine) Check(t *rapid.T) {
	for _, did := range cm.dids {
		cm.mgr.did = did
		entry := cm.files[did.String()]
		for _, host := range cm.hosts {
			got, ok := cm.mgr.loadCachedSessionLocked(host)
			wantOK := entry.kind == cacheValid &&
				entry.data.AccountDID == did &&
				strings.TrimRight(entry.data.Host, "/") == host &&
				entry.data.AccessToken != "" &&
				entry.data.RefreshToken != ""
			if ok != wantOK {
				t.Fatalf("loadCachedSessionLocked(did=%s, host=%s) ok=%v, want %v (entry=%+v)",
					did, host, ok, wantOK, entry)
			}
			if wantOK && got != entry.data {
				t.Fatalf("loadCachedSessionLocked mismatch: got %+v, want %+v", got, entry.data)
			}
		}
	}
}

func TestSessionCacheStateMachine(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		cm := &sessionCacheMachine{}
		cm.init(t, rt)
		rt.Repeat(rapid.StateMachineActions(cm))
	})
}
