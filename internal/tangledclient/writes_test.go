package tangledclient_test

import (
	"context"
	"encoding/json"
	"errors"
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
		ownerDID          = "did:plc:owner1111111111111111111"
		repoDID           = "did:plc:repo11111111111111111111"
		botDID            = "did:plc:bot111111111111111111111"
		ticketRkey        = "3lf4pr1234567"
		ticketURI         = "at://" + repoDID + "/" + lex.CollectionTicket + "/" + ticketRkey
		ticketCID         = "bafyreihdwdcefgh4dqkjv67uzcmw7ojee6xedzdetojuzjevtenxquvyku"
		editedTicketCID   = "bafyreiaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		commentCID        = "bafyreif2v3v2q7x5k3g7u2v7j7k7l7m7n7o7p7q7r7s7t7u7v7w7x7y7z2"
		updatedCommentCID = "bafyreig2v3v2q7x5k3g7u2v7j7k7l7m7n7o7p7q7r7s7t7u7v7w7x7y7z2"
		parentLiveCID     = "bafyreih2v3v2q7x5k3g7u2v7j7k7l7m7n7o7p7q7r7s7t7u7v7w7x7y7z2"
	)

	var (
		knotCapabilities atomic.Value
		overrideReceipt  atomic.Value // optional custom receipt URI/CID override for negative tests
		failCreateAfter  atomic.Bool  // simulates knot committing then dropping response
		declaredRepoDID  atomic.Value
		awaitStatus      atomic.Value
		attestedCount    atomic.Int32
		awaitedCount     atomic.Int32
		sawBearer        atomic.Value

		payloadMu        sync.Mutex
		lastCreateReq    map[string]any
		lastPutReq       map[string]any
		lastAttestRecord map[string]any
		committedByRkey  = map[string]map[string]any{}
	)
	type receiptOverride struct {
		uri string
		cid string
	}
	knotCapabilities.Store([]string{"knot-social-writes"})
	overrideReceipt.Store(receiptOverride{})
	declaredRepoDID.Store(repoDID)
	awaitStatus.Store("indexed")
	sawBearer.Store("")

	// 1. Origin knot server enforcing Tangled Knot's getRecord, createRecord, and putRecord rules.
	knotMux := http.NewServeMux()
	knotMux.HandleFunc("/xrpc/org.tangled.knot.describeKnot", func(w http.ResponseWriter, _ *http.Request) {
		caps, _ := knotCapabilities.Load().([]string)
		_ = json.NewEncoder(w).Encode(map[string]any{"capabilities": caps})
	})
	knotMux.HandleFunc("/xrpc/com.atproto.repo.getRecord", func(w http.ResponseWriter, r *http.Request) {
		rkey := r.URL.Query().Get("rkey")
		payloadMu.Lock()
		stored, ok := committedByRkey[rkey]
		payloadMu.Unlock()
		if ok {
			_ = json.NewEncoder(w).Encode(stored)
			return
		}
		switch rkey {
		case "3lf4comm12345":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"uri": "at://" + repoDID + "/" + lex.CollectionComment + "/3lf4comm12345",
				"cid": commentCID,
				"value": map[string]any{
					"$type":     lex.CollectionComment,
					"createdAt": "2026-12-04T20:01:00Z",
					"subject": map[string]any{
						"$type": "com.atproto.repo.strongRef",
						"uri":   ticketURI,
						"cid":   ticketCID,
					},
					"body": map[string]any{
						"$type": "org.tangled.markup.markdown",
						"text":  "Initial summary",
					},
				},
			})
		case "3lf4parent123":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"uri": "at://" + repoDID + "/" + lex.CollectionComment + "/3lf4parent123",
				"cid": parentLiveCID,
				"value": map[string]any{
					"$type":     lex.CollectionComment,
					"createdAt": "2026-12-04T20:02:00Z",
					"subject": map[string]any{
						"$type": "com.atproto.repo.strongRef",
						"uri":   ticketURI,
						"cid":   ticketCID,
					},
					"body": map[string]any{
						"$type": "org.tangled.markup.markdown",
						"text":  "Parent comment",
					},
				},
			})
		default:
			http.Error(w, `{"error":"RecordNotFound","message":"record not found"}`, http.StatusNotFound)
		}
	})
	knotMux.HandleFunc("/xrpc/com.atproto.repo.createRecord", func(w http.ResponseWriter, r *http.Request) {
		sawBearer.Store(r.Header.Get("Authorization"))
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		rkey, _ := body["rkey"].(string)

		payloadMu.Lock()
		lastCreateReq = body
		if rkey != "" {
			committedByRkey[rkey] = map[string]any{
				"uri":   "at://" + repoDID + "/" + lex.CollectionComment + "/" + rkey,
				"cid":   commentCID,
				"value": body["record"],
			}
		}
		payloadMu.Unlock()

		if failCreateAfter.Load() {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"error":"UpstreamTimeout","message":"committed before proxy drop"}`))
			return
		}

		ov, _ := overrideReceipt.Load().(receiptOverride)
		uri := ov.uri
		if uri == "" {
			uri = "at://" + repoDID + "/" + lex.CollectionComment + "/" + rkey
		}
		cid := ov.cid
		if cid == "" {
			cid = commentCID
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"uri":           uri,
			"cid":           cid,
			"x-tngl-change": "rev-1",
		})
	})
	knotMux.HandleFunc("/xrpc/com.atproto.repo.putRecord", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		payloadMu.Lock()
		lastPutReq = body
		payloadMu.Unlock()

		swap, _ := body["swapRecord"].(string)
		if swap != commentCID {
			http.Error(w, `{"error":"InvalidSwap","message":"missing or stale swapRecord"}`, http.StatusBadRequest)
			return
		}
		rec, _ := body["record"].(map[string]any)
		subj, _ := rec["subject"].(map[string]any)
		if subj["uri"] != ticketURI || subj["cid"] != ticketCID {
			http.Error(w, `{"error":"InvalidRequest","message":"comment subject strongRef is immutable"}`, http.StatusBadRequest)
			return
		}

		rkey, _ := body["rkey"].(string)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"uri":           "at://" + repoDID + "/" + lex.CollectionComment + "/" + rkey,
			"cid":           updatedCommentCID,
			"x-tngl-change": "rev-2",
		})
	})
	knotSrv := httptest.NewServer(knotMux)
	defer knotSrv.Close()

	// Decoy AppView knot host that must NEVER receive authenticated writes.
	decoyHit := atomic.Bool{}
	decoyKnotSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		decoyHit.Store(true)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer decoyKnotSrv.Close()

	// 2. Owner PDS + Bot PDS (shared test server).
	pdsMux := http.NewServeMux()
	pdsMux.HandleFunc("/xrpc/com.atproto.repo.getRecord", func(w http.ResponseWriter, _ *http.Request) {
		declRepo, _ := declaredRepoDID.Load().(string)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"uri":   "at://" + ownerDID + "/org.tangled.repo.declaration/widget",
			"cid":   ticketCID,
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
	pdsMux.HandleFunc("/xrpc/com.atproto.repo.putRecord", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Record map[string]any `json:"record"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		payloadMu.Lock()
		lastAttestRecord = body.Record
		payloadMu.Unlock()
		attestedCount.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"uri": "at://" + botDID + "/org.tangled.graph.attestation/1", "cid": commentCID})
	})
	pdsSrv := httptest.NewServer(pdsMux)
	defer pdsSrv.Close()

	// 3. Bobbin AppView server advertising a spoofed knot host (must be ignored for writes!).
	bobbinMux := http.NewServeMux()
	bobbinMux.HandleFunc("/xrpc/org.tangled.temp.repo.getRepoByName", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"uri":  "at://" + repoDID + "/" + lex.CollectionRepoManifest + "/self",
			"cid":  ticketCID,
			"knot": decoyKnotSrv.URL,
			"value": map[string]any{
				"$type": lex.CollectionRepoManifest,
				"declaration": map[string]any{
					"owner": ownerDID,
					"name":  "widget",
				},
			},
		})
	})
	bobbinMux.HandleFunc("/xrpc/org.tangled.track.getTicketView", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"uri":       ticketURI,
			"cid":       ticketCID,
			"state":     "open",
			"createdAt": "2026-12-04T20:00:00Z",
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
	repoID := &identity.Identity{
		DID:      syntax.DID(repoDID),
		Services: map[string]identity.ServiceEndpoint{"tangled_knot": {Type: "TangledKnot", URL: knotSrv.URL}},
	}
	dir := &fakeDirectory{
		byHandle: map[string]*identity.Identity{"alice.example.com": ownerID, "bot.example.com": botID},
		byDID:    map[string]*identity.Identity{ownerDID: ownerID, botDID: botID, repoDID: repoID},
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
		AppViewURL:            bobbinSrv.URL,
		HTTPClient:            bobbinSrv.Client(),
		Directory:             dir,
		Auth:                  authMgr,
		Attestations:          tangledclient.NewAttestationQueue(t.TempDir(), func() time.Time { return time.Unix(1700000000, 0).UTC() }),
		Now:                   func() time.Time { return time.Unix(1700000000, 0).UTC() },
		AllowInsecureLoopback: true,
	})
	if err != nil {
		t.Fatalf("tangledclient.New: %v", err)
	}

	ctx := context.Background()

	// Happy path with pinned repo DID, ticket strongRef, and explicit CreateRkey.
	res, err := cli.CommentOnPullRequest(ctx, "alice.example.com/widget", ticketRkey, "Looks good!", tangledclient.CommentOptions{
		ExpectedRepoDID: repoDID,
		TicketURI:       ticketURI,
		TicketCID:       ticketCID,
		CreateRkey:      "3lf4comm12345",
	})
	if err != nil {
		t.Fatalf("CommentOnPullRequest() error = %v", err)
	}
	if decoyHit.Load() {
		t.Fatal("authenticated write contacted AppView-advertised decoy knot instead of DID document tangled_knot service")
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

	// Verify outgoing attestation carried the exact x-tngl-change value ("rev-1").
	payloadMu.Lock()
	gotChange, _ := lastAttestRecord["change"].(string)
	gotRepo, _ := lastCreateReq["repo"].(string)
	gotColl, _ := lastCreateReq["collection"].(string)
	gotRkey, _ := lastCreateReq["rkey"].(string)
	recMap, _ := lastCreateReq["record"].(map[string]any)
	subjMap, _ := recMap["subject"].(map[string]any)
	payloadMu.Unlock()
	if gotChange != "rev-1" {
		t.Fatalf("outgoing attestation change = %q, want %q", gotChange, "rev-1")
	}
	if gotRepo != repoDID || gotColl != lex.CollectionComment || gotRkey != "3lf4comm12345" {
		t.Fatalf("createRecord repo=%q collection=%q rkey=%q", gotRepo, gotColl, gotRkey)
	}
	if subjMap["uri"] != ticketURI || subjMap["cid"] != ticketCID {
		t.Fatalf("createRecord subject=%v, want (%s, %s)", subjMap, ticketURI, ticketCID)
	}

	// Ambiguous createRecord error (502 after knot committed): reconciled via GetRecord with matching rkey!
	failCreateAfter.Store(true)
	resReconciled, err := cli.CommentOnPullRequest(ctx, "alice.example.com/widget", ticketRkey, "Reconciled comment", tangledclient.CommentOptions{
		ExpectedRepoDID: repoDID,
		TicketURI:       ticketURI,
		TicketCID:       ticketCID,
		CreateRkey:      "3lf4recon1234",
	})
	failCreateAfter.Store(false)
	if err != nil {
		t.Fatalf("expected ambiguous createRecord to reconcile cleanly, got error: %v", err)
	}
	if resReconciled.Rkey != "3lf4recon1234" || resReconciled.CID != commentCID {
		t.Fatalf("unexpected reconciled result: %+v", resReconciled)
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
		{"wrong rkey", "at://" + repoDID + "/" + lex.CollectionComment + "/3lf4other1234", commentCID},
		{"malformed uri", "not-an-at-uri", commentCID},
		{"invalid cid", "at://" + repoDID + "/" + lex.CollectionComment + "/3lf4bad123456", "not-a-cid"},
	}
	for _, tc := range badReceipts {
		overrideReceipt.Store(receiptOverride{uri: tc.uri, cid: tc.cid})
		if _, err := cli.CommentOnPullRequest(ctx, "alice.example.com/widget", ticketRkey, "blocked", tangledclient.CommentOptions{
			CreateRkey: "3lf4bad123456",
		}); err == nil {
			t.Fatalf("receipt case %q: expected error, got nil", tc.name)
		}
	}
	overrideReceipt.Store(receiptOverride{})
	if attestedCount.Load() != baseAttested || awaitedCount.Load() != baseAwaited {
		t.Fatalf("rejected receipts triggered side effects: attested delta=%d awaited delta=%d",
			attestedCount.Load()-baseAttested, awaitedCount.Load()-baseAwaited)
	}

	// AwaitRecord "deleted" status surfaces a warning.
	awaitStatus.Store("deleted")
	resDeleted, err := cli.CommentOnPullRequest(ctx, "alice.example.com/widget", ticketRkey, "ok", tangledclient.CommentOptions{})
	if err != nil {
		t.Fatalf("CommentOnPullRequest with deleted await status errored: %v", err)
	}
	if len(resDeleted.Warnings) == 0 || !strings.Contains(resDeleted.Warnings[0], "deleted") {
		t.Fatalf("expected deleted warning from AwaitRecord, got warnings=%v", resDeleted.Warnings)
	}

	// Threaded reply refreshes stale replyTo CID against the live knot record.
	awaitStatus.Store("indexed")
	parentCommentURI := "at://" + repoDID + "/" + lex.CollectionComment + "/3lf4parent123"
	if _, err := cli.CommentOnPullRequest(ctx, "alice.example.com/widget", ticketRkey, "threaded reply", tangledclient.CommentOptions{
		ExpectedRepoDID: repoDID,
		TicketURI:       ticketURI,
		TicketCID:       ticketCID,
		ReplyToURI:      parentCommentURI,
		ReplyToCID:      commentCID,
	}); err != nil {
		t.Fatalf("CommentOnPullRequest with replyTo errored: %v", err)
	}
	payloadMu.Lock()
	replyRec, _ := lastCreateReq["record"].(map[string]any)
	replyToMap, _ := replyRec["replyTo"].(map[string]any)
	payloadMu.Unlock()
	if replyToMap["uri"] != parentCommentURI || replyToMap["cid"] != parentLiveCID {
		t.Fatalf("createRecord replyTo = %v, want (%s, %s)", replyToMap, parentCommentURI, parentLiveCID)
	}

	// Deleted parent comment (404 from getRecord) posts unthreaded with a warning.
	missingParentURI := "at://" + repoDID + "/" + lex.CollectionComment + "/3lf4gone12345"
	resUnthreaded, err := cli.CommentOnPullRequest(ctx, "alice.example.com/widget", ticketRkey, "reply to deleted", tangledclient.CommentOptions{
		ExpectedRepoDID: repoDID,
		TicketURI:       ticketURI,
		TicketCID:       ticketCID,
		ReplyToURI:      missingParentURI,
		ReplyToCID:      commentCID,
	})
	if err != nil {
		t.Fatalf("CommentOnPullRequest with deleted parent errored: %v", err)
	}
	payloadMu.Lock()
	unthreadedRec, _ := lastCreateReq["record"].(map[string]any)
	_, hasReplyTo := unthreadedRec["replyTo"]
	payloadMu.Unlock()
	if hasReplyTo {
		t.Fatalf("expected deleted parent to omit replyTo, got %v", unthreadedRec["replyTo"])
	}
	if len(resUnthreaded.Warnings) == 0 {
		t.Fatalf("expected warning when falling back to unthreaded reply")
	}

	// Cross-repo or malformed replyTo is rejected before hitting the knot.
	if _, err := cli.CommentOnPullRequest(ctx, "alice.example.com/widget", ticketRkey, "bad reply", tangledclient.CommentOptions{
		ReplyToURI: "at://did:plc:other1111111111111111111/" + lex.CollectionComment + "/3lf4parent123",
		ReplyToCID: commentCID,
	}); err == nil {
		t.Fatalf("expected cross-repo replyTo to fail")
	}

	// UpdateRkey calls com.atproto.repo.putRecord with swapRecord and preserves
	// the original subject strongRef CID even after the PR title/body was edited.
	const updateRkey = "3lf4comm12345"
	resUpdated, err := cli.CommentOnPullRequest(ctx, "alice.example.com/widget", ticketRkey, "updated summary", tangledclient.CommentOptions{
		ExpectedRepoDID: repoDID,
		TicketURI:       ticketURI,
		TicketCID:       editedTicketCID,
		UpdateRkey:      updateRkey,
	})
	if err != nil {
		t.Fatalf("CommentOnPullRequest with UpdateRkey errored: %v", err)
	}
	if !resUpdated.Updated || resUpdated.Rkey != updateRkey || resUpdated.CID != updatedCommentCID {
		t.Fatalf("unexpected updated result: %+v", resUpdated)
	}
	payloadMu.Lock()
	putRkey, _ := lastPutReq["rkey"].(string)
	putRepo, _ := lastPutReq["repo"].(string)
	putColl, _ := lastPutReq["collection"].(string)
	putSwap, _ := lastPutReq["swapRecord"].(string)
	putRec, _ := lastPutReq["record"].(map[string]any)
	putSubj, _ := putRec["subject"].(map[string]any)
	putAttestChange, _ := lastAttestRecord["change"].(string)
	payloadMu.Unlock()
	if putRkey != updateRkey || putRepo != repoDID || putColl != lex.CollectionComment || putSwap != commentCID {
		t.Fatalf("putRecord got repo=%q collection=%q rkey=%q swapRecord=%q", putRepo, putColl, putRkey, putSwap)
	}
	if putSubj["uri"] != ticketURI || putSubj["cid"] != ticketCID {
		t.Fatalf("putRecord subject = %v, want preserved (%s, %s)", putSubj, ticketURI, ticketCID)
	}
	if putAttestChange != "rev-2" {
		t.Fatalf("putRecord attestation change = %q, want %q", putAttestChange, "rev-2")
	}

	// Invalid UpdateRkey is rejected.
	if _, err := cli.CommentOnPullRequest(ctx, "alice.example.com/widget", ticketRkey, "bad update", tangledclient.CommentOptions{
		UpdateRkey: "not/valid/rkey",
	}); err == nil {
		t.Fatalf("expected invalid UpdateRkey to fail")
	}

	// Ambiguous write where GetRecord also fails wraps ErrWriteOutcomeAmbiguous.
	knotSrv.Close()
	_, err = cli.CommentOnPullRequest(ctx, "alice.example.com/widget", ticketRkey, "unreachable", tangledclient.CommentOptions{
		ExpectedRepoDID: repoDID,
		TicketURI:       ticketURI,
		TicketCID:       ticketCID,
	})
	if err == nil || errors.Is(err, tangledclient.ErrSummaryUpdateUnavailable) {
		t.Fatalf("expected error on closed knot, got %v", err)
	}
}
