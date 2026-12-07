package atpauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bluesky-social/indigo/atproto/atclient"
	"github.com/bluesky-social/indigo/atproto/atcrypto"
	"github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/identity"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"pgregory.net/rapid"
)

type staticDirectory struct {
	ident *identity.Identity
}

func (d *staticDirectory) LookupHandle(_ context.Context, _ syntax.Handle) (*identity.Identity, error) {
	return d.ident, nil
}

func (d *staticDirectory) LookupDID(_ context.Context, _ syntax.DID) (*identity.Identity, error) {
	return d.ident, nil
}

func (d *staticDirectory) Lookup(_ context.Context, _ syntax.AtIdentifier) (*identity.Identity, error) {
	return d.ident, nil
}

func (d *staticDirectory) Purge(_ context.Context, _ syntax.AtIdentifier) error {
	return nil
}

// TestSessionManagerConcurrencyAndDeadlockFreedom verifies that concurrent
// ensureClient, withSessionRetry, GetServiceAuth, PutRecord, Status,
// AccessToken, and Indigo's PasswordAuth refresh callback never deadlock,
// never race under -race, and maintain monotonic session generations.
func TestSessionManagerConcurrencyAndDeadlockFreedom(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		workers := rapid.IntRange(2, 6).Draw(rt, "workers")
		opsPerWorker := rapid.IntRange(2, 6).Draw(rt, "opsPerWorker")
		expireModulo := rapid.IntRange(2, 5).Draw(rt, "expireModulo")
		refreshFailModulo := rapid.IntRange(2, 5).Draw(rt, "refreshFailModulo")
		useStateDir := rapid.Bool().Draw(rt, "useStateDir")

		did := syntax.DID("did:plc:conc1111conc1111conc1111")
		handle := syntax.Handle("bot.example.com")

		var (
			mu            sync.Mutex
			tokenSeq      int
			validTokens   = make(map[string]bool)
			expiredTokens = make(map[string]bool)
			validRefresh  = make(map[string]bool)
			createCount   atomic.Int64
			refreshCount  atomic.Int64
			callSeq       atomic.Int64
		)

		issueTokens := func() (string, string) {
			mu.Lock()
			defer mu.Unlock()
			tokenSeq++
			acc := fmt.Sprintf("acc-%d", tokenSeq)
			ref := fmt.Sprintf("ref-%d", tokenSeq)
			validTokens[acc] = true
			validRefresh[ref] = true
			return acc, ref
		}
		// spendRefresh consumes a refresh token; like a real PDS, each one
		// works exactly once.
		spendRefresh := func(r *http.Request) bool {
			tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			mu.Lock()
			defer mu.Unlock()
			if !validRefresh[tok] {
				return false
			}
			delete(validRefresh, tok)
			return true
		}

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/xrpc/com.atproto.server.createSession":
				createCount.Add(1)
				acc, ref := issueTokens()
				_ = json.NewEncoder(w).Encode(map[string]any{
					"did":        did.String(),
					"handle":     handle.String(),
					"accessJwt":  acc,
					"refreshJwt": ref,
				})
			case "/xrpc/com.atproto.server.refreshSession":
				if !spendRefresh(r) {
					w.WriteHeader(http.StatusBadRequest)
					_ = json.NewEncoder(w).Encode(map[string]any{
						"error":   "ExpiredToken",
						"message": "refresh token already used or unknown",
					})
					return
				}
				n := refreshCount.Add(1)
				if int(n)%refreshFailModulo == 0 {
					w.WriteHeader(http.StatusUnauthorized)
					_ = json.NewEncoder(w).Encode(map[string]any{
						"error":   "ExpiredToken",
						"message": "refresh token expired",
					})
					return
				}
				acc, ref := issueTokens()
				_ = json.NewEncoder(w).Encode(map[string]any{
					"did":        did.String(),
					"handle":     handle.String(),
					"accessJwt":  acc,
					"refreshJwt": ref,
				})
			case "/xrpc/com.atproto.server.getServiceAuth",
				"/xrpc/com.atproto.server.getSession",
				"/xrpc/com.atproto.repo.putRecord":
				n := callSeq.Add(1)
				authHdr := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
				mu.Lock()
				isExpired := expiredTokens[authHdr]
				if !isExpired && int(n)%expireModulo == 0 {
					expiredTokens[authHdr] = true
					isExpired = true
				}
				mu.Unlock()
				if isExpired {
					w.WriteHeader(http.StatusBadRequest)
					_ = json.NewEncoder(w).Encode(map[string]any{
						"error":   "ExpiredToken",
						"message": "token expired",
					})
					return
				}
				switch r.URL.Path {
				case "/xrpc/com.atproto.server.getServiceAuth":
					_ = json.NewEncoder(w).Encode(map[string]any{"token": "svc-jwt-" + authHdr})
				case "/xrpc/com.atproto.server.getSession":
					_ = json.NewEncoder(w).Encode(map[string]any{"did": did.String(), "handle": handle.String()})
				case "/xrpc/com.atproto.repo.putRecord":
					_ = json.NewEncoder(w).Encode(map[string]any{"uri": "at://did/col/rkey", "cid": "bafy1"})
				}
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		stateDir := ""
		if useStateDir {
			stateDir = t.TempDir()
		}
		dir := &staticDirectory{
			ident: &identity.Identity{
				DID:    did,
				Handle: handle,
				Services: map[string]identity.ServiceEndpoint{
					"atproto_pds": {Type: "AtprotoPersonalDataServer", URL: srv.URL},
				},
			},
		}

		mgr, err := NewSessionManager(Options{
			Account:          handle.String(),
			PasswordProvider: func() (string, error) { return "app-pass-secret", nil },
			StateDir:         stateDir,
			HTTPClient:       srv.Client(),
			Directory:        dir,
		})
		if err != nil {
			rt.Fatalf("NewSessionManager: %v", err)
		}

		// Pre-draw deterministic op matrix before launching goroutines (rapid.T is not goroutine-safe).
		opMatrix := make([][]int, workers)
		for w := range workers {
			opMatrix[w] = make([]int, opsPerWorker)
			for j := range opsPerWorker {
				opMatrix[w][j] = rapid.IntRange(0, 5).Draw(rt, fmt.Sprintf("op_%d_%d", w, j))
			}
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		var (
			wg        sync.WaitGroup
			errCh     = make(chan error, workers*opsPerWorker)
			doneCh    = make(chan struct{})
			lastGenMu sync.Mutex
			maxGen    uint64
		)

		for w := range workers {
			ops := opMatrix[w]
			wg.Add(1)
			go func() {
				defer wg.Done()
				for _, op := range ops {
					switch op {
					case 0:
						tok, gerr := mgr.GetServiceAuth(ctx, "did:web:knot.example", "com.atproto.repo.createRecord")
						if gerr == nil && !strings.HasPrefix(tok, "svc-jwt-") {
							errCh <- fmt.Errorf("unexpected service auth token %q", tok)
						}
					case 1:
						_ = mgr.PutRecord(ctx, PutRecordInput{
							Repo:       did.String(),
							Collection: "org.tangled.graph.attestation",
							Rkey:       "rk1",
							Record:     map[string]any{"ok": true},
						})
					case 2:
						st, serr := mgr.Status(ctx)
						if serr != nil {
							errCh <- fmt.Errorf("Status error: %w", serr)
						} else if !st.Configured || !st.EnvManaged {
							errCh <- fmt.Errorf("unexpected Status: %+v", st)
						}
					case 3:
						_, _ = mgr.AccessToken(ctx)
					case 4:
						// Directly exercise ensureClient + manual PasswordAuth refresh callback concurrency.
						client, gen, tok, _, cerr := mgr.ensureClient(ctx, false, 0, "")
						if cerr != nil {
							errCh <- fmt.Errorf("ensureClient: %w", cerr)
							continue
						}
						lastGenMu.Lock()
						if gen > maxGen {
							maxGen = gen
						}
						lastGenMu.Unlock()
						if pa, ok := client.Auth.(*atclient.PasswordAuth); ok {
							// Trigger refresh callback directly via Refresh to exercise m.mu + cache lock order.
							_, refTok := pa.GetTokens()
							_ = pa.Refresh(ctx, client.Client, refTok)
						}
						_ = tok
					case 5:
						// Exercise forced re-login dedup path concurrently.
						_, gen, tok, _, cerr := mgr.ensureClient(ctx, false, 0, "")
						if cerr == nil {
							_, gen2, _, _, rerr := mgr.ensureClient(ctx, true, gen, tok)
							if rerr != nil {
								errCh <- fmt.Errorf("forced ensureClient: %w", rerr)
							} else if gen2 < gen {
								errCh <- fmt.Errorf("generation regressed: %d < %d", gen2, gen)
							}
						}
					}
				}
			}()
		}

		go func() {
			wg.Wait()
			close(doneCh)
		}()

		select {
		case <-doneCh:
		case <-ctx.Done():
			rt.Fatalf("deadlock or timeout detected in concurrent SessionManager test")
		}

		close(errCh)
		for err := range errCh {
			rt.Fatalf("worker failure: %v", err)
		}

		if createCount.Load() == 0 {
			rt.Fatalf("expected at least one createSession call")
		}
		if useStateDir {
			mgr.mu.Lock()
			cached, ok := mgr.loadCachedSessionLocked(srv.URL)
			finalGen := mgr.gen
			mgr.mu.Unlock()
			// createSession ran at least once and always writes the cache.
			if !ok {
				rt.Fatalf("no usable cached session after concurrent run")
			}
			if cached.AccountDID != did || cached.AccessToken == "" || cached.RefreshToken == "" {
				rt.Fatalf("corrupt cached session after concurrent run: %+v", cached)
			}
			if finalGen < maxGen {
				rt.Fatalf("final gen %d < observed maxGen %d", finalGen, maxGen)
			}
		}
	})
}

// TestOAuthAttemptFinishConcurrencyIdempotency verifies that OAuthAttempt.Finish:
//   - rejects mismatched states with ErrOAuthStateMismatch WITHOUT consuming the attempt,
//   - executes ProcessCallback at most once under concurrent matching-state callbacks,
//   - returns the exact same result to every valid-state caller,
//   - never touches persistent storage when scopes are insufficient or token exchange fails.
func TestOAuthAttemptFinishConcurrencyIdempotency(t *testing.T) {
	t.Parallel()
	// Generate one P-256 key once outside rapid.Check to keep the test super fast.
	privKey, err := atcrypto.GeneratePrivateKeyP256()
	if err != nil {
		t.Fatalf("GeneratePrivateKeyP256: %v", err)
	}
	privMultibase := privKey.Multibase()

	rapid.Check(t, func(rt *rapid.T) {
		nValid := rapid.IntRange(1, 8).Draw(rt, "nValidCallers")
		nInvalid := rapid.IntRange(0, 6).Draw(rt, "nInvalidCallers")
		invalidFirst := rapid.Bool().Draw(rt, "invalidFirst")
		useInsecure := rapid.Bool().Draw(rt, "useInsecure")
		// Mode 0: valid token + full scopes (commit succeeds)
		// Mode 1: valid token + missing scopes (ErrOAuthScopeMismatch, store untouched)
		// Mode 2: token endpoint HTTP 400 (exchange fails, store untouched)
		serverMode := rapid.IntRange(0, 2).Draw(rt, "serverMode")

		did := syntax.DID("did:plc:oauth111oauth111oauth111")
		handle := syntax.Handle("oauth.example.com")
		expectedState := "state-token-exact-123"

		var tokenHits atomic.Int64
		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/.well-known/oauth-protected-resource":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"resource":              srv.URL,
					"authorization_servers": []string{srv.URL},
				})
			case "/.well-known/oauth-authorization-server":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"issuer":                            srv.URL,
					"authorization_endpoint":            srv.URL + "/oauth/authorize",
					"token_endpoint":                    srv.URL + "/oauth/token",
					"dpop_signing_alg_values_supported": []string{"ES256"},
				})
			case "/oauth/token":
				tokenHits.Add(1)
				if serverMode == 2 {
					w.WriteHeader(http.StatusBadRequest)
					_ = json.NewEncoder(w).Encode(map[string]any{
						"error":             "invalid_grant",
						"error_description": "bad code",
					})
					return
				}
				scopes := strings.Join(DefaultScopes(), " ")
				if serverMode == 1 {
					scopes = "atproto"
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token":  "tok-access-1",
					"refresh_token": "tok-refresh-1",
					"token_type":    "DPoP",
					"scope":         scopes,
					"sub":           did.String(),
					"expires_in":    3600,
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		backend := newFaultBackend()
		stateDir := t.TempDir()
		dir := &staticDirectory{
			ident: &identity.Identity{
				DID:    did,
				Handle: handle,
				Services: map[string]identity.ServiceEndpoint{
					"atproto_pds": {Type: "AtprotoPersonalDataServer", URL: srv.URL},
				},
			},
		}
		mgr, err := NewSessionManager(Options{
			StateDir:      stateDir,
			SecretBackend: backend,
			HTTPClient:    srv.Client(),
			Directory:     dir,
		})
		if err != nil {
			rt.Fatalf("NewSessionManager: %v", err)
		}

		// Seed a preexisting account in storage to verify failed/scope-mismatched
		// attempts never clobber existing credentials.
		priorDID := syntax.DID("did:plc:prior111prior111prior111")
		priorPW := atclient.PasswordSessionData{
			AccountDID:   priorDID,
			Host:         srv.URL,
			AccessToken:  "prior-acc",
			RefreshToken: "prior-ref",
		}
		if useInsecure {
			if err := mgr.insecureStore.SavePasswordLogin("prior.example.com", priorPW, true); err != nil {
				rt.Fatalf("seed prior file: %v", err)
			}
		} else {
			if err := mgr.store.SavePasswordLogin(context.Background(), priorPW, "prior.example.com"); err != nil {
				rt.Fatalf("seed prior keyring: %v", err)
			}
		}

		callbackURL := "http://127.0.0.1:43210/callback"
		oauthCfg := oauth.NewLocalhostConfig(callbackURL, DefaultScopes())
		oauthCfg.UserAgent = "thimble"
		staging := newStagingAuthStore()
		_ = staging.SaveAuthRequestInfo(context.Background(), oauth.AuthRequestData{
			State:                   expectedState,
			AuthServerURL:           srv.URL,
			AccountDID:              &did,
			Scopes:                  DefaultScopes(),
			RequestURI:              "urn:ietf:params:oauth:request_uri:test",
			AuthServerTokenEndpoint: srv.URL + "/oauth/token",
			PKCEVerifier:            "verifier-1234567890123456789012345678901234567890",
			DPoPPrivateKeyMultibase: privMultibase,
		})
		app := oauth.NewClientApp(&oauthCfg, staging)
		app.Client = srv.Client()
		app.Resolver.Client = srv.Client()
		app.Dir = dir

		attempt := &OAuthAttempt{
			mgr:         mgr,
			app:         app,
			staging:     staging,
			identifier:  handle.String(),
			callbackURL: callbackURL,
			clientID:    oauthCfg.ClientID,
			state:       expectedState,
			loginURL:    srv.URL + "/oauth/authorize",
			useInsecure: useInsecure,
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		// Optional pre-wave of mismatched state callbacks must fail with ErrOAuthStateMismatch
		// and NOT consume attempt.once.
		if invalidFirst {
			for i := range nInvalid {
				q := url.Values{"state": {fmt.Sprintf("wrong-%d", i)}, "code": {"c"}, "iss": {srv.URL}}
				if ferr := attempt.Finish(ctx, q); !errors.Is(ferr, ErrOAuthStateMismatch) {
					rt.Fatalf("invalid pre-callback got %v, want ErrOAuthStateMismatch", ferr)
				}
			}
			if tokenHits.Load() != 0 {
				rt.Fatalf("mismatched callbacks must not hit token endpoint, got %d hits", tokenHits.Load())
			}
		}

		// Launch concurrent valid + invalid callbacks simultaneously.
		validErrs := make([]error, nValid)
		invalidErrs := make([]error, nInvalid)
		start := make(chan struct{})
		var wg sync.WaitGroup

		for i := range nValid {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				q := url.Values{"state": {expectedState}, "code": {"auth-code-1"}, "iss": {srv.URL}}
				validErrs[idx] = attempt.Finish(ctx, q)
			}(i)
		}
		for i := range nInvalid {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				var badState string
				switch idx % 3 {
				case 0:
					badState = ""
				case 1:
					badState = " " + expectedState + " " // whitespace-padded state must be rejected without consuming once
				default:
					badState = fmt.Sprintf("mismatch-%d", idx)
				}
				q := url.Values{"state": {badState}, "code": {"auth-code-1"}, "iss": {srv.URL}}
				invalidErrs[idx] = attempt.Finish(ctx, q)
			}(i)
		}

		close(start)
		wg.Wait()

		// Every invalid caller MUST get ErrOAuthStateMismatch.
		for i, ierr := range invalidErrs {
			if !errors.Is(ierr, ErrOAuthStateMismatch) {
				rt.Fatalf("invalid caller %d got %v, want ErrOAuthStateMismatch", i, ierr)
			}
		}

		// Token endpoint MUST have been called at most once (and exactly once here since nValid >= 1).
		if hits := tokenHits.Load(); hits != 1 {
			rt.Fatalf("token endpoint called %d times, want exactly 1", hits)
		}

		// Every valid caller MUST observe the exact same error value.
		firstErr := validErrs[0]
		for i := 1; i < len(validErrs); i++ {
			if validErrs[i] != firstErr {
				rt.Fatalf("valid caller %d got %v, caller 0 got %v", i, validErrs[i], firstErr)
			}
		}

		switch serverMode {
		case 0:
			if firstErr != nil {
				rt.Fatalf("expected successful Finish in mode 0, got %v", firstErr)
			}
			// Verify committed to the right store.
			if useInsecure {
				acc, found, active, ferr := mgr.insecureStore.FindAccount()
				if ferr != nil || !found || !active || acc.DID != did.String() || acc.Method != AuthMethodOAuth {
					rt.Fatalf("insecureStore after Finish = (%+v, %v, %v, %v)", acc, found, active, ferr)
				}
			} else {
				acc, aerr := mgr.store.Account("")
				if aerr != nil || acc.DID != did.String() || acc.Method != AuthMethodOAuth {
					rt.Fatalf("keyring store after Finish = (%+v, %v)", acc, aerr)
				}
			}
		case 1:
			if !errors.Is(firstErr, ErrOAuthScopeMismatch) {
				rt.Fatalf("mode 1 expected ErrOAuthScopeMismatch, got %v", firstErr)
			}
			// Prior credentials MUST remain intact!
			if useInsecure {
				acc, found, _, _ := mgr.insecureStore.FindAccount()
				if !found || acc.DID != priorDID.String() {
					rt.Fatalf("scope mismatch clobbered prior insecure credentials: %+v", acc)
				}
			} else {
				acc, aerr := mgr.store.Account("")
				if aerr != nil || acc.DID != priorDID.String() {
					rt.Fatalf("scope mismatch clobbered prior keyring credentials: (%+v, %v)", acc, aerr)
				}
			}
		case 2:
			if firstErr == nil {
				rt.Fatalf("mode 2 expected token exchange error, got nil")
			}
			if useInsecure {
				acc, found, _, _ := mgr.insecureStore.FindAccount()
				if !found || acc.DID != priorDID.String() {
					rt.Fatalf("failed exchange clobbered prior insecure credentials: %+v", acc)
				}
			} else {
				acc, aerr := mgr.store.Account("")
				if aerr != nil || acc.DID != priorDID.String() {
					rt.Fatalf("failed exchange clobbered prior keyring credentials: (%+v, %v)", acc, aerr)
				}
			}
		}
	})
}

// TestOAuthAttemptWhitespacePaddedStateDoesNotConsumeAttempt is a deterministic
// regression test for a bug discovered by TestOAuthAttemptFinishConcurrencyIdempotency:
// MatchesState previously trimmed whitespace before comparing state, allowing a
// whitespace-padded callback to consume OAuthAttempt.once and then fail inside
// ProcessCallback's verbatim state lookup.
func TestOAuthAttemptWhitespacePaddedStateDoesNotConsumeAttempt(t *testing.T) {
	t.Parallel()
	privKey, err := atcrypto.GeneratePrivateKeyP256()
	if err != nil {
		t.Fatalf("GeneratePrivateKeyP256: %v", err)
	}
	did := syntax.DID("did:plc:reg11111reg11111reg11111")
	handle := syntax.Handle("reg.example.com")
	expectedState := "exact-state-value"

	var tokenHits atomic.Int64
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/.well-known/oauth-protected-resource":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"resource":              srv.URL,
				"authorization_servers": []string{srv.URL},
			})
		case "/.well-known/oauth-authorization-server":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                            srv.URL,
				"authorization_endpoint":            srv.URL + "/oauth/authorize",
				"token_endpoint":                    srv.URL + "/oauth/token",
				"dpop_signing_alg_values_supported": []string{"ES256"},
			})
		case "/oauth/token":
			tokenHits.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "tok-a",
				"refresh_token": "tok-r",
				"token_type":    "DPoP",
				"scope":         strings.Join(DefaultScopes(), " "),
				"sub":           did.String(),
				"expires_in":    3600,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dir := &staticDirectory{
		ident: &identity.Identity{
			DID:    did,
			Handle: handle,
			Services: map[string]identity.ServiceEndpoint{
				"atproto_pds": {Type: "AtprotoPersonalDataServer", URL: srv.URL},
			},
		},
	}
	mgr, err := NewSessionManager(Options{
		StateDir:      t.TempDir(),
		SecretBackend: newFaultBackend(),
		HTTPClient:    srv.Client(),
		Directory:     dir,
	})
	if err != nil {
		t.Fatalf("NewSessionManager: %v", err)
	}

	callbackURL := "http://127.0.0.1:43211/callback"
	oauthCfg := oauth.NewLocalhostConfig(callbackURL, DefaultScopes())
	staging := newStagingAuthStore()
	_ = staging.SaveAuthRequestInfo(context.Background(), oauth.AuthRequestData{
		State:                   expectedState,
		AuthServerURL:           srv.URL,
		AccountDID:              &did,
		Scopes:                  DefaultScopes(),
		RequestURI:              "urn:ietf:params:oauth:request_uri:reg",
		AuthServerTokenEndpoint: srv.URL + "/oauth/token",
		PKCEVerifier:            "verifier-1234567890123456789012345678901234567890",
		DPoPPrivateKeyMultibase: privKey.Multibase(),
	})
	app := oauth.NewClientApp(&oauthCfg, staging)
	app.Client = srv.Client()
	app.Resolver.Client = srv.Client()
	app.Dir = dir

	attempt := &OAuthAttempt{
		mgr:         mgr,
		app:         app,
		staging:     staging,
		identifier:  handle.String(),
		callbackURL: callbackURL,
		clientID:    oauthCfg.ClientID,
		state:       expectedState,
		loginURL:    srv.URL + "/oauth/authorize",
	}

	// 1. Whitespace-padded state MUST be rejected as ErrOAuthStateMismatch and NOT consume the attempt.
	padded := url.Values{"state": {" " + expectedState + " "}, "code": {"c1"}, "iss": {srv.URL}}
	if err := attempt.Finish(context.Background(), padded); !errors.Is(err, ErrOAuthStateMismatch) {
		t.Fatalf("padded state Finish err = %v, want ErrOAuthStateMismatch", err)
	}
	if tokenHits.Load() != 0 {
		t.Fatalf("padded state unexpectedly triggered %d token requests", tokenHits.Load())
	}

	// 2. Subsequent exact-state callback MUST still succeed.
	exact := url.Values{"state": {expectedState}, "code": {"c1"}, "iss": {srv.URL}}
	if err := attempt.Finish(context.Background(), exact); err != nil {
		t.Fatalf("exact state Finish after padded rejection failed: %v", err)
	}
	if tokenHits.Load() != 1 {
		t.Fatalf("exact state token requests = %d, want 1", tokenHits.Load())
	}
}
