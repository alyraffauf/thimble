package tangledclient_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alyraffauf/thimble/internal/atpauth"
	"github.com/alyraffauf/thimble/internal/lex"
	"github.com/alyraffauf/thimble/internal/tangledclient"
	"github.com/bluesky-social/indigo/atproto/identity"
	"github.com/bluesky-social/indigo/atproto/syntax"
)

func TestCommentOnPullRequestEndToEndAndSecurityGuards(t *testing.T) {
	const (
		ownerDID   = "did:plc:owner1111111111111111111"
		repoDID    = "did:plc:repo11111111111111111111"
		botDID     = "did:plc:bot111111111111111111111"
		ticketRkey = "3lf4pr1234567"
		patchURI   = "at://" + repoDID + "/" + lex.CollectionPatch + "/3lf4patch1234"
		patchCID   = "bafyreihdwdcefgh4dqkjv67uzcmw7ojee6xedzdetojuzjevtenxquvyku"
		commentCID = "bafyreif2v3v2q7x5k3g7u2v7j7k7l7m7n7o7p7q7r7s7t7u7v7w7x7y7z2"
	)

	var (
		knotCapabilities atomic.Value
		receiptURI       atomic.Value
		receiptCID       atomic.Value
		declaredRepoDID  atomic.Value
		awaitStatus      atomic.Value
		attestedCount    atomic.Int32
		awaitedCount     atomic.Int32
		sawBearer        atomic.Value

		payloadMu     sync.Mutex
		lastCreateReq map[string]any
	)
	knotCapabilities.Store([]string{"knot-social-writes"})
	receiptURI.Store("at://" + repoDID + "/" + lex.CollectionComment + "/3lf4comm12345")
	receiptCID.Store(commentCID)
	declaredRepoDID.Store(repoDID)
	awaitStatus.Store("indexed")
	sawBearer.Store("")

	// 1. Origin knot server.
	knotMux := http.NewServeMux()
	knotMux.HandleFunc("/xrpc/org.tangled.knot.describeKnot", func(w http.ResponseWriter, _ *http.Request) {
		caps, _ := knotCapabilities.Load().([]string)
		_ = json.NewEncoder(w).Encode(map[string]any{"capabilities": caps})
	})
	knotMux.HandleFunc("/xrpc/com.atproto.repo.createRecord", func(w http.ResponseWriter, r *http.Request) {
		sawBearer.Store(r.Header.Get("Authorization"))
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		payloadMu.Lock()
		lastCreateReq = body
		payloadMu.Unlock()

		uri, _ := receiptURI.Load().(string)
		cid, _ := receiptCID.Load().(string)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"uri":    uri,
			"cid":    cid,
			"change": "rev-1",
		})
	})
	knotSrv := httptest.NewServer(knotMux)
	defer knotSrv.Close()

	// 2. Owner PDS + Bot PDS (shared test server).
	pdsMux := http.NewServeMux()
	pdsMux.HandleFunc("/xrpc/com.atproto.repo.getRecord", func(w http.ResponseWriter, _ *http.Request) {
		declRepo, _ := declaredRepoDID.Load().(string)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"uri":   "at://" + ownerDID + "/org.tangled.repo.declaration/widget",
			"cid":   patchCID,
			"value": map[string]any{"$type": "org.tangled.repo.declaration", "repo": declRepo},
		})
	})
	pdsMux.HandleFunc("/xrpc/com.atproto.server.createSession", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"did": botDID, "handle": "bot.example.com", "accessJwt": "acc", "refreshJwt": "ref",
		})
	})
	pdsMux.HandleFunc("/xrpc/com.atproto.server.getServiceAuth", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"token": "jwt-" + r.URL.Query().Get("aud")})
	})
	pdsMux.HandleFunc("/xrpc/com.atproto.repo.putRecord", func(w http.ResponseWriter, _ *http.Request) {
		attestedCount.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"uri": "at://" + botDID + "/org.tangled.graph.attestation/1", "cid": commentCID})
	})
	pdsSrv := httptest.NewServer(pdsMux)
	defer pdsSrv.Close()

	// 3. Bobbin AppView server.
	bobbinMux := http.NewServeMux()
	bobbinMux.HandleFunc("/xrpc/org.tangled.temp.repo.getRepoByName", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"uri":  "at://" + repoDID + "/" + lex.CollectionRepoManifest + "/self",
			"cid":  patchCID,
			"knot": knotSrv.URL,
			"value": map[string]any{
				"$type": lex.CollectionRepoManifest,
				"declaration": map[string]any{
					"owner": ownerDID,
					"name":  "widget",
				},
			},
		})
	})
	bobbinMux.HandleFunc("/xrpc/org.tangled.temp.review.listPatches", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"items": []map[string]any{{
				"uri": patchURI,
				"cid": patchCID,
				"value": map[string]any{
					"$type":     lex.CollectionPatch,
					"ticket":    ticketRkey,
					"base":      map[string]any{"oid": "0123456789abcdef0123456789abcdef01234567"},
					"head":      map[string]any{"oid": "fedcba9876543210fedcba9876543210fedcba98"},
					"createdAt": "2026-12-04T20:01:00Z",
				},
			}},
		})
	})
	bobbinMux.HandleFunc("/xrpc/org.tangled.bobbin.awaitRecord", func(w http.ResponseWriter, _ *http.Request) {
		awaitedCount.Add(1)
		st, _ := awaitStatus.Load().(string)
		_ = json.NewEncoder(w).Encode(map[string]any{"status": st})
	})
	bobbinSrv := httptest.NewServer(bobbinMux)
	defer bobbinSrv.Close()

	ownerID := &identity.Identity{
		DID:      syntax.DID(ownerDID),
		Handle:   syntax.Handle("alice.example.com"),
		Services: map[string]identity.ServiceEndpoint{"atproto_pds": {Type: "AtprotoPersonalDataServer", URL: pdsSrv.URL}},
	}
	botID := &identity.Identity{
		DID:      syntax.DID(botDID),
		Handle:   syntax.Handle("bot.example.com"),
		Services: map[string]identity.ServiceEndpoint{"atproto_pds": {Type: "AtprotoPersonalDataServer", URL: pdsSrv.URL}},
	}
	dir := &fakeDirectory{
		byHandle: map[string]*identity.Identity{"alice.example.com": ownerID, "bot.example.com": botID},
		byDID:    map[string]*identity.Identity{ownerDID: ownerID, botDID: botID},
	}

	authMgr, err := atpauth.NewSessionManager(atpauth.Options{
		DID:              botDID,
		PasswordProvider: func() (string, error) { return "secret", nil },
		StateDir:         t.TempDir(),
		HTTPClient:       pdsSrv.Client(),
		Directory:        dir,
	})
	if err != nil {
		t.Fatalf("NewSessionManager: %v", err)
	}

	cli, err := tangledclient.New(tangledclient.Options{
		AppViewURL:   bobbinSrv.URL,
		HTTPClient:   bobbinSrv.Client(),
		Directory:    dir,
		Auth:         authMgr,
		Attestations: atpauth.NewAttestationQueue(t.TempDir(), func() time.Time { return time.Unix(1700000000, 0).UTC() }),
		Now:          func() time.Time { return time.Unix(1700000000, 0).UTC() },
	})
	if err != nil {
		t.Fatalf("tangledclient.New: %v", err)
	}

	ctx := context.Background()

	// Happy path with pinned repo DID and patch strongRef.
	res, err := cli.CommentOnPullRequest(ctx, "alice.example.com/widget", ticketRkey, "Looks good!", tangledclient.CommentOptions{
		ExpectedRepoDID: repoDID,
		PatchURI:        patchURI,
		PatchCID:        patchCID,
	})
	if err != nil {
		t.Fatalf("CommentOnPullRequest() error = %v", err)
	}
	if res.Rkey != "3lf4comm12345" || len(res.Warnings) != 0 {
		t.Fatalf("unexpected result: %+v", res)
	}
	if got, _ := sawBearer.Load().(string); got != "Bearer jwt-"+repoDID {
		t.Fatalf("knot Authorization = %q, want Bearer jwt-%s", got, repoDID)
	}
	if attestedCount.Load() != 1 || awaitedCount.Load() != 1 {
		t.Fatalf("attested=%d awaited=%d, want 1 and 1", attestedCount.Load(), awaitedCount.Load())
	}

	// Verify exact outbound knot createRecord payload.
	payloadMu.Lock()
	gotRepo, _ := lastCreateReq["repo"].(string)
	gotColl, _ := lastCreateReq["collection"].(string)
	recMap, _ := lastCreateReq["record"].(map[string]any)
	subjMap, _ := recMap["subject"].(map[string]any)
	payloadMu.Unlock()
	if gotRepo != repoDID || gotColl != lex.CollectionComment {
		t.Fatalf("createRecord repo=%q collection=%q", gotRepo, gotColl)
	}
	if subjMap["uri"] != patchURI || subjMap["cid"] != patchCID {
		t.Fatalf("createRecord subject=%v, want (%s, %s)", subjMap, patchURI, patchCID)
	}

	// Security guard 1: ExpectedRepoDID mismatch rejects before touching knot.
	if _, err := cli.CommentOnPullRequest(ctx, "alice.example.com/widget", ticketRkey, "blocked", tangledclient.CommentOptions{
		ExpectedRepoDID: "did:plc:different111111111111111",
	}); err == nil || !strings.Contains(err.Error(), "does not match pinned review target") {
		t.Fatalf("expected pinned target mismatch error, got %v", err)
	}

	// Security guard 2: forged repository declaration claim must be rejected.
	declaredRepoDID.Store("did:plc:attacker1111111111111111")
	if _, err := cli.CommentOnPullRequest(ctx, "alice.example.com/widget", ticketRkey, "blocked", tangledclient.CommentOptions{}); err == nil || !strings.Contains(err.Error(), "owner declaration points to") {
		t.Fatalf("expected repo claim mismatch error, got %v", err)
	}
	declaredRepoDID.Store(repoDID)

	// Security guard 3: knot missing knot-social-writes capability must be rejected.
	knotCapabilities.Store([]string{"other-cap"})
	if _, err := cli.CommentOnPullRequest(ctx, "alice.example.com/widget", ticketRkey, "blocked", tangledclient.CommentOptions{}); err == nil || !strings.Contains(err.Error(), "knot-social-writes") {
		t.Fatalf("expected missing capability error, got %v", err)
	}
	knotCapabilities.Store([]string{"knot-social-writes"})

	// Security guard 4: malformed/tampered knot receipts must be rejected with zero attestation/await side effects.
	baseAttested := attestedCount.Load()
	baseAwaited := awaitedCount.Load()
	badReceipts := []struct {
		name string
		uri  string
		cid  string
	}{
		{"wrong repo", "at://did:plc:other1111111111111111111/" + lex.CollectionComment + "/3lf4bad123456", commentCID},
		{"wrong collection", "at://" + repoDID + "/" + lex.CollectionTicket + "/3lf4bad123456", commentCID},
		{"missing rkey", "at://" + repoDID + "/" + lex.CollectionComment, commentCID},
		{"malformed uri", "not-an-at-uri", commentCID},
		{"invalid cid", "at://" + repoDID + "/" + lex.CollectionComment + "/3lf4bad123456", "not-a-cid"},
	}
	for _, tc := range badReceipts {
		receiptURI.Store(tc.uri)
		receiptCID.Store(tc.cid)
		if _, err := cli.CommentOnPullRequest(ctx, "alice.example.com/widget", ticketRkey, "blocked", tangledclient.CommentOptions{}); err == nil {
			t.Fatalf("receipt case %q: expected error, got nil", tc.name)
		}
	}
	if attestedCount.Load() != baseAttested || awaitedCount.Load() != baseAwaited {
		t.Fatalf("rejected receipts triggered side effects: attested delta=%d awaited delta=%d",
			attestedCount.Load()-baseAttested, awaitedCount.Load()-baseAwaited)
	}

	// Restore valid receipt and verify AwaitRecord "deleted" status surfaces a warning.
	receiptURI.Store("at://" + repoDID + "/" + lex.CollectionComment + "/3lf4comm12345")
	receiptCID.Store(commentCID)
	awaitStatus.Store("deleted")
	resDeleted, err := cli.CommentOnPullRequest(ctx, "alice.example.com/widget", ticketRkey, "ok", tangledclient.CommentOptions{})
	if err != nil {
		t.Fatalf("CommentOnPullRequest with deleted await status errored: %v", err)
	}
	if len(resDeleted.Warnings) == 0 || !strings.Contains(resDeleted.Warnings[0], "deleted") {
		t.Fatalf("expected deleted warning from AwaitRecord, got warnings=%v", resDeleted.Warnings)
	}
}
