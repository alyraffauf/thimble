package tangledclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bluesky-social/indigo/atproto/identity"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"pgregory.net/rapid"

	"github.com/alyraffauf/thimble/internal/atpauth"
	"github.com/alyraffauf/thimble/internal/knot"
	"github.com/alyraffauf/thimble/internal/lex"
)

// --- Fake Tangled world: bot/owner PDS, Bobbin AppView, origin knot, decoy knot ---

const (
	knotOK               int32 = iota // commit now, valid receipt
	knot502AfterCommit                // commit now, respond 502
	knotDelayedCommit502              // commit after commitDelay, respond 502
	knotCommitBadReceipt              // commit now, respond 200 with an invalid receipt CID
	knotRejectBadReceipt              // do not commit, respond 200 with a receipt for another rkey
)

type fakeRecord struct {
	cid       string
	value     map[string]any
	visibleAt time.Time
}

type worldOpts struct {
	allowInsecureLoopback bool
	ownerPDSURL           string // default: the fake PDS
	repoKnotURL           string // default: the fake origin knot
}

type writeWorld struct {
	botDID, ownerDID, repoDID, slug string
	ticketURI, ticketCID            string

	mu           sync.Mutex
	records      map[string]fakeRecord // comment rkey -> record
	writes       []map[string]any      // decoded createRecord/putRecord inputs
	attestations []map[string]any      // PDS putRecord inputs

	writeMode      atomic.Int32
	conflictStatus atomic.Int32 // 409, or 400 with RecordAlreadyExists
	commitDelay    atomic.Int64 // nanoseconds
	appViewGetRec  atomic.Int32 // HTTP status Bobbin returns for com.atproto.repo.getRecord
	declRepo       atomic.Pointer[string]
	mintsRkey      atomic.Bool // knot rejects caller rkeys on createRecord and mints its own

	decoyHits, knotPosts, attestPuts, awaitCalls atomic.Int64

	pds, bobbin, knot, decoy *httptest.Server
	client                   *Client
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

func recordCID(v map[string]any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return makeValidCID(raw)
}

func newWriteWorld(t *testing.T, opts worldOpts) *writeWorld {
	t.Helper()
	w := &writeWorld{
		botDID:    "did:plc:botworld0000000000000000",
		ownerDID:  "did:plc:ownerworld00000000000000",
		repoDID:   "did:plc:repoworld000000000000000",
		slug:      "demo",
		ticketCID: makeValidCID([]byte("world-ticket")),
		records:   make(map[string]fakeRecord),
	}
	w.ticketURI = fmt.Sprintf("at://%s/%s/3k2yihcrp6f2c", w.repoDID, lex.CollectionTicket)
	initDeclRepo := w.repoDID
	w.declRepo.Store(&initDeclRepo)
	w.conflictStatus.Store(http.StatusConflict)
	w.appViewGetRec.Store(http.StatusOK)

	w.pds = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "com.atproto.server.createSession"):
			writeJSON(rw, 200, map[string]any{"did": w.botDID, "handle": "bot.example.com", "accessJwt": "a", "refreshJwt": "r"})
		case strings.HasSuffix(r.URL.Path, "com.atproto.server.getServiceAuth"):
			writeJSON(rw, 200, map[string]any{"token": "service-jwt"})
		case strings.HasSuffix(r.URL.Path, "com.atproto.repo.getRecord"):
			writeJSON(rw, 200, map[string]any{
				"uri":   fmt.Sprintf("at://%s/%s/%s", w.ownerDID, lex.CollectionRepoDeclaration, w.slug),
				"cid":   makeValidCID([]byte("decl")),
				"value": map[string]any{"$type": lex.CollectionRepoDeclaration, "repo": *w.declRepo.Load()},
			})
		case strings.HasSuffix(r.URL.Path, "com.atproto.repo.putRecord"):
			var in map[string]any
			_ = json.NewDecoder(r.Body).Decode(&in)
			w.mu.Lock()
			w.attestations = append(w.attestations, in)
			w.mu.Unlock()
			w.attestPuts.Add(1)
			writeJSON(rw, 200, map[string]any{"uri": "at://x/y/z", "cid": makeValidCID([]byte("att"))})
		default:
			rw.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(w.pds.Close)

	w.decoy = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		w.decoyHits.Add(1)
		writeJSON(rw, 200, knot.Description{DID: w.repoDID, Capabilities: []string{knot.CapabilitySocialWrites}})
	}))
	t.Cleanup(w.decoy.Close)

	w.bobbin = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "org.tangled.repo.getRepoByRepoDid"):
			writeJSON(rw, 200, map[string]any{
				"uri":  fmt.Sprintf("at://%s/%s/self", w.repoDID, lex.CollectionRepoManifest),
				"cid":  makeValidCID([]byte("manifest")),
				"knot": w.decoy.URL, // AppView metadata is never authoritative for writes
				"value": map[string]any{
					"$type":       lex.CollectionRepoManifest,
					"declaration": map[string]any{"owner": w.ownerDID, "name": w.slug},
					"createdAt":   "2026-06-01T12:00:00Z",
				},
			})
		case strings.HasSuffix(r.URL.Path, "org.tangled.bobbin.awaitRecord"):
			w.awaitCalls.Add(1)
			writeJSON(rw, 200, map[string]any{"status": "indexed"})
		case strings.HasSuffix(r.URL.Path, "com.atproto.repo.getRecord"):
			writeJSON(rw, int(w.appViewGetRec.Load()), map[string]any{"error": "InternalServerError"})
		default:
			rw.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(w.bobbin.Close)

	w.knot = httptest.NewServer(http.HandlerFunc(w.serveKnot))
	t.Cleanup(w.knot.Close)

	ownerPDS := w.pds.URL
	if opts.ownerPDSURL != "" {
		ownerPDS = opts.ownerPDSURL
	}
	repoKnot := w.knot.URL
	if opts.repoKnotURL != "" {
		repoKnot = opts.repoKnotURL
	}
	dir := identity.NewMockDirectory()
	dir.Insert(identity.Identity{
		DID: syntax.DID(w.botDID), Handle: "bot.example.com",
		Services: map[string]identity.ServiceEndpoint{"atproto_pds": {Type: "AtprotoPersonalDataServer", URL: w.pds.URL}},
	})
	dir.Insert(identity.Identity{
		DID: syntax.DID(w.ownerDID), Handle: "owner.example.com",
		Services: map[string]identity.ServiceEndpoint{"atproto_pds": {Type: "AtprotoPersonalDataServer", URL: ownerPDS}},
	})
	dir.Insert(identity.Identity{
		DID:      syntax.DID(w.repoDID),
		Services: map[string]identity.ServiceEndpoint{"tangled_knot": {Type: "TangledKnot", URL: repoKnot}},
	})

	authMgr, err := atpauth.NewSessionManager(atpauth.Options{
		Account:          w.botDID,
		PasswordProvider: func() (string, error) { return "app-password", nil },
		StateDir:         t.TempDir(),
		Directory:        dir,
	})
	if err != nil {
		t.Fatalf("NewSessionManager: %v", err)
	}
	w.client, err = New(Options{
		AppViewURL:            w.bobbin.URL,
		Directory:             dir,
		Auth:                  authMgr,
		Attestations:          NewAttestationQueue(t.TempDir(), nil),
		AllowInsecureLoopback: opts.allowInsecureLoopback,
	})
	if err != nil {
		t.Fatalf("tangledclient.New: %v", err)
	}
	w.client.reconcileTimeout = 200 * time.Millisecond
	w.client.reconcilePoll = 10 * time.Millisecond
	return w
}

func (w *writeWorld) commentURI(rkey string) string {
	return fmt.Sprintf("at://%s/%s/%s", w.repoDID, lex.CollectionComment, rkey)
}

func (w *writeWorld) serveKnot(rw http.ResponseWriter, r *http.Request) {
	switch {
	case strings.HasSuffix(r.URL.Path, "org.tangled.knot.describeKnot"):
		writeJSON(rw, 200, knot.Description{DID: w.repoDID, Capabilities: []string{knot.CapabilitySocialWrites}})
	case strings.HasSuffix(r.URL.Path, "com.atproto.repo.getRecord"):
		rkey := r.URL.Query().Get("rkey")
		w.mu.Lock()
		rec, ok := w.records[rkey]
		w.mu.Unlock()
		if !ok || time.Now().Before(rec.visibleAt) {
			writeJSON(rw, 404, map[string]any{"error": "RecordNotFound", "message": "no record"})
			return
		}
		writeJSON(rw, 200, map[string]any{"uri": w.commentURI(rkey), "cid": rec.cid, "value": rec.value})
	case strings.HasSuffix(r.URL.Path, "com.atproto.repo.createRecord"), strings.HasSuffix(r.URL.Path, "com.atproto.repo.putRecord"):
		w.knotPosts.Add(1)
		isPut := strings.HasSuffix(r.URL.Path, "putRecord")
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		rkey, _ := in["rkey"].(string)
		record, _ := in["record"].(map[string]any)
		cid := recordCID(record)
		if !isPut && w.mintsRkey.Load() {
			if rkey != "" {
				w.mu.Lock()
				w.writes = append(w.writes, in)
				w.mu.Unlock()
				writeJSON(rw, 400, map[string]any{"error": "InvalidRequest", "message": "this knot mints the record key for org.tangled.feed.comment; please leave rkey out"})
				return
			}
			rkey = knotMintedRkey
		}

		w.mu.Lock()
		w.writes = append(w.writes, in)
		cur, exists := w.records[rkey]
		if !isPut && exists {
			w.mu.Unlock()
			if w.conflictStatus.Load() == http.StatusConflict {
				writeJSON(rw, 409, map[string]any{"error": "Conflict", "message": "record exists"})
			} else {
				writeJSON(rw, 400, map[string]any{"error": "RecordAlreadyExists", "message": "record exists"})
			}
			return
		}
		if isPut && (!exists || time.Now().Before(cur.visibleAt) || cur.cid != in["swapRecord"]) {
			w.mu.Unlock()
			writeJSON(rw, 400, map[string]any{"error": "InvalidSwap", "message": "swap mismatch"})
			return
		}
		mode := w.writeMode.Load()
		commit := func(at time.Time) { w.records[rkey] = fakeRecord{cid: cid, value: record, visibleAt: at} }
		switch mode {
		case knotOK, knot502AfterCommit, knotCommitBadReceipt:
			commit(time.Now())
		case knotDelayedCommit502:
			commit(time.Now().Add(time.Duration(w.commitDelay.Load())))
		}
		w.mu.Unlock()

		switch mode {
		case knotOK:
			writeJSON(rw, 200, map[string]any{"uri": w.commentURI(rkey), "cid": cid, "x-tngl-change": "rev-ok"})
		case knot502AfterCommit, knotDelayedCommit502:
			writeJSON(rw, 502, map[string]any{"error": "BadGateway"})
		case knotCommitBadReceipt:
			writeJSON(rw, 200, map[string]any{"uri": w.commentURI(rkey), "cid": "not-a-cid", "x-tngl-change": "rev-9"})
		case knotRejectBadReceipt:
			writeJSON(rw, 200, map[string]any{"uri": w.commentURI("3k2yihcrp6f2z"), "cid": cid})
		}
	default:
		rw.WriteHeader(http.StatusNotFound)
	}
}

func (w *writeWorld) seedComment(rkey string, value map[string]any) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	cid := recordCID(value)
	w.records[rkey] = fakeRecord{cid: cid, value: value}
	return cid
}

func (w *writeWorld) comment(ctx context.Context, body string, opts CommentOptions) (*CreatedRecordResult, error) {
	opts.ExpectedRepoDID = w.repoDID
	opts.TicketURI = w.ticketURI
	opts.TicketCID = w.ticketCID
	return w.client.CommentOnPullRequest(ctx, w.repoDID, "3k2yihcrp6f2c", body, opts)
}

const knotMintedRkey = "3k2yihcrp9mnt"

func TestCreateFallsBackToKnotMintedRkey(t *testing.T) {
	t.Parallel()
	w := newWriteWorld(t, worldOpts{allowInsecureLoopback: true})
	w.mintsRkey.Store(true)
	res, err := w.comment(context.Background(), "review body", CommentOptions{CreateRkey: "3k2yihcrp7ccc"})
	if err != nil {
		t.Fatalf("knot that mints rkeys must still accept the comment: %v", err)
	}
	if res.Rkey != knotMintedRkey || res.URI != w.commentURI(knotMintedRkey) {
		t.Fatalf("result %+v, want knot-minted rkey %s", res, knotMintedRkey)
	}
	w.mu.Lock()
	writes := append([]map[string]any(nil), w.writes...)
	_, committed := w.records[knotMintedRkey]
	w.mu.Unlock()
	if len(writes) != 2 {
		t.Fatalf("knot saw %d createRecord calls, want rejected attempt plus one retry", len(writes))
	}
	if _, hasRkey := writes[1]["rkey"]; hasRkey {
		t.Fatalf("retry still sent rkey: %v", writes[1]["rkey"])
	}
	if !committed || w.attestPuts.Load() != 1 {
		t.Fatalf("committed=%v attestations=%d, want committed and attested once", committed, w.attestPuts.Load())
	}
}

// --- B1: DID-selected endpoints obey the public destination policy ---

func TestPropDIDSelectedEndpointsBlocked(t *testing.T) {
	t.Parallel()
	var targetHits atomic.Int64
	target := httptest.NewTLSServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		targetHits.Add(1)
		writeJSON(rw, 200, map[string]any{})
	}))
	defer target.Close()
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(target.URL, "https://"))
	patchURI := "at://did:plc:repoworld000000000000000/" + lex.CollectionPatch + "/3k2yihcrp6f2c"

	rapid.Check(t, func(rt *rapid.T) {
		host := rapid.SampledFrom([]string{
			"https://127.0.0.1:" + port,
			"https://[::ffff:127.0.0.1]:" + port,
			"https://localhost:" + port,
			"https://[::1]:" + port,
			"http://127.0.0.1:" + port,
			"https://10.255.0.1:" + port,
			"https://[fd00::1]:" + port,
			"https://[64:ff9b::7f00:1]:" + port,
		}).Draw(rt, "did_endpoint")
		path := rapid.SampledFrom([]string{"owner_pds", "read_fallback", "knot_describe", "knot_write"}).Draw(rt, "path")
		before := targetHits.Load()

		var err error
		switch path {
		case "owner_pds":
			w := newWriteWorld(t, worldOpts{ownerPDSURL: host})
			_, err = w.comment(context.Background(), "body", CommentOptions{CreateRkey: genTIDStr(rt, "rk")})
			if w.knotPosts.Load() != 0 {
				rt.Fatalf("knot POSTed despite blocked owner PDS")
			}
		case "read_fallback":
			w := newWriteWorld(t, worldOpts{repoKnotURL: host})
			w.appViewGetRec.Store(http.StatusInternalServerError)
			_, err = w.client.GetPatch(context.Background(), patchURI)
		case "knot_describe":
			w := newWriteWorld(t, worldOpts{})
			_, err = knot.NewPublic(host, w.client.knotOptions())
		case "knot_write":
			w := newWriteWorld(t, worldOpts{})
			_, err = knot.New(host, "service-jwt", w.client.knotOptions())
		}
		if !errors.Is(err, ErrDestinationBlocked) {
			rt.Fatalf("%s via %s: want ErrDestinationBlocked, got %v", path, host, err)
		}
		if got := targetHits.Load() - before; got != 0 {
			rt.Fatalf("%s via %s reached the target %d times", path, host, got)
		}
	})
}

func TestDIDSelectedRedirectsRefused(t *testing.T) {
	t.Parallel()
	var targetHits atomic.Int64
	target := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		targetHits.Add(1)
		writeJSON(rw, 200, map[string]any{})
	}))
	defer target.Close()
	redirector := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		http.Redirect(rw, r, target.URL+"/redirected", http.StatusTemporaryRedirect)
	}))
	defer redirector.Close()
	patchURI := "at://did:plc:repoworld000000000000000/" + lex.CollectionPatch + "/3k2yihcrp6f2c"

	cases := map[string]func() error{
		"owner_pds": func() error {
			w := newWriteWorld(t, worldOpts{allowInsecureLoopback: true, ownerPDSURL: redirector.URL})
			_, err := w.comment(context.Background(), "body", CommentOptions{})
			return err
		},
		"knot_describe": func() error {
			w := newWriteWorld(t, worldOpts{allowInsecureLoopback: true, repoKnotURL: redirector.URL})
			_, err := w.comment(context.Background(), "body", CommentOptions{})
			return err
		},
		"read_fallback": func() error {
			w := newWriteWorld(t, worldOpts{allowInsecureLoopback: true, repoKnotURL: redirector.URL})
			w.appViewGetRec.Store(http.StatusBadGateway)
			_, err := w.client.GetPatch(context.Background(), patchURI)
			return err
		},
	}
	for name, run := range cases {
		if err := run(); !errors.Is(err, ErrDestinationBlocked) {
			t.Fatalf("%s: want ErrDestinationBlocked, got %v", name, err)
		}
	}
	if n := targetHits.Load(); n != 0 {
		t.Fatalf("redirect target reached %d times", n)
	}
}

// --- I2: consequential write behavior ---

func TestWriteUsesAuthoritativeKnotNotAppViewDecoy(t *testing.T) {
	t.Parallel()
	w := newWriteWorld(t, worldOpts{allowInsecureLoopback: true})
	res, err := w.comment(context.Background(), "review body", CommentOptions{})
	if err != nil {
		t.Fatalf("comment: %v", err)
	}
	if w.decoyHits.Load() != 0 || w.knotPosts.Load() != 1 {
		t.Fatalf("decoy hits=%d origin knot posts=%d, want 0 and 1", w.decoyHits.Load(), w.knotPosts.Load())
	}
	if !strings.HasPrefix(res.URI, "at://"+w.repoDID+"/") {
		t.Fatalf("unexpected result %+v", res)
	}
}

func TestWriteRejectsForgedOwnerDeclaration(t *testing.T) {
	t.Parallel()
	w := newWriteWorld(t, worldOpts{allowInsecureLoopback: true})
	otherRepo := "did:plc:someotherrepo00000000000"
	w.declRepo.Store(&otherRepo)
	_, err := w.comment(context.Background(), "review body", CommentOptions{})
	if err == nil || !strings.Contains(err.Error(), "owner declaration points to") {
		t.Fatalf("forged declaration: want verification error, got %v", err)
	}
	if w.knotPosts.Load() != 0 || w.attestPuts.Load() != 0 {
		t.Fatalf("forged declaration still wrote: knotPosts=%d attestations=%d", w.knotPosts.Load(), w.attestPuts.Load())
	}
}

func TestWrite502AfterCommitReconcilesOnce(t *testing.T) {
	t.Parallel()
	w := newWriteWorld(t, worldOpts{allowInsecureLoopback: true})
	w.writeMode.Store(knot502AfterCommit)
	rkey := "3k2yihcrp7aaa"
	res, err := w.comment(context.Background(), "review body", CommentOptions{CreateRkey: rkey})
	if err != nil {
		t.Fatalf("502 after commit must reconcile to success: %v", err)
	}
	w.mu.Lock()
	committed := w.records[rkey]
	w.mu.Unlock()
	if res.CID != committed.cid || res.Rkey != rkey {
		t.Fatalf("result %+v does not match committed record %s", res, committed.cid)
	}
	if w.attestPuts.Load() != 1 || w.awaitCalls.Load() != 1 {
		t.Fatalf("attestations=%d awaitRecord=%d, want exactly 1 each", w.attestPuts.Load(), w.awaitCalls.Load())
	}
}

func TestWriteTamperedReceiptWithoutCommitIsNotAttested(t *testing.T) {
	t.Parallel()
	w := newWriteWorld(t, worldOpts{allowInsecureLoopback: true})
	w.writeMode.Store(knotRejectBadReceipt)
	_, err := w.comment(context.Background(), "review body", CommentOptions{CreateRkey: "3k2yihcrp7bbb"})
	if !errors.Is(err, ErrWriteOutcomeAmbiguous) {
		t.Fatalf("tampered receipt: want ErrWriteOutcomeAmbiguous, got %v", err)
	}
	if w.attestPuts.Load() != 0 || w.awaitCalls.Load() != 0 {
		t.Fatalf("tampered receipt attested=%d awaited=%d, want 0 and 0", w.attestPuts.Load(), w.awaitCalls.Load())
	}
}

func TestUpdateCommentPreservesSubjectReplyAndSwapsPriorCID(t *testing.T) {
	t.Parallel()
	w := newWriteWorld(t, worldOpts{allowInsecureLoopback: true})
	rkey := "3k2yihcrp7ccc"
	reply := map[string]any{"$type": "com.atproto.repo.strongRef", "uri": w.commentURI("3k2yihcrp7ddd"), "cid": makeValidCID([]byte("parent"))}
	subject := map[string]any{"$type": "com.atproto.repo.strongRef", "uri": w.ticketURI, "cid": w.ticketCID}
	prior := w.seedComment(rkey, map[string]any{
		"$type":     lex.CollectionComment,
		"subject":   subject,
		"replyTo":   reply,
		"body":      map[string]any{"$type": "org.tangled.markup.markdown", "text": "old summary"},
		"createdAt": "2026-01-01T00:00:00Z",
	})
	res, err := w.comment(context.Background(), "new summary", CommentOptions{UpdateRkey: rkey})
	if err != nil || !res.Updated {
		t.Fatalf("update: %+v %v", res, err)
	}
	w.mu.Lock()
	in := w.writes[len(w.writes)-1]
	w.mu.Unlock()
	rec, ok := in["record"].(map[string]any)
	if !ok {
		t.Fatalf("record = %T, want map[string]any", in["record"])
	}
	if in["swapRecord"] != prior {
		t.Fatalf("swapRecord=%v want prior CID %s", in["swapRecord"], prior)
	}
	if fmt.Sprint(rec["subject"]) != fmt.Sprint(subject) || fmt.Sprint(rec["replyTo"]) != fmt.Sprint(reply) {
		t.Fatalf("update dropped subject/replyTo: subject=%v replyTo=%v", rec["subject"], rec["replyTo"])
	}
	bodyMap, ok := rec["body"].(map[string]any)
	if !ok || rec["createdAt"] != "2026-01-01T00:00:00Z" || bodyMap["text"] != "new summary" {
		t.Fatalf("update record = %v", rec)
	}
}

// --- B2: ambiguous writes stay ambiguous until the knot is definitive ---

func TestDelayedCommitCreateStaysAmbiguousThenRetryReconciles(t *testing.T) {
	t.Parallel()
	for _, conflict := range []int32{http.StatusConflict, http.StatusBadRequest} {
		w := newWriteWorld(t, worldOpts{allowInsecureLoopback: true})
		w.conflictStatus.Store(conflict)
		w.commitDelay.Store(int64(400 * time.Millisecond)) // longer than reconcileTimeout (200ms)
		w.writeMode.Store(knotDelayedCommit502)
		rkey := "3k2yihcrp7eee"

		_, err := w.comment(context.Background(), "review body", CommentOptions{CreateRkey: rkey})
		if !errors.Is(err, ErrWriteOutcomeAmbiguous) {
			t.Fatalf("conflict=%d: unconfirmed write must stay ambiguous, got %v", conflict, err)
		}
		if w.attestPuts.Load() != 0 {
			t.Fatalf("ambiguous write was attested")
		}
		time.Sleep(450 * time.Millisecond) // the knot commits late

		w.writeMode.Store(knotOK)
		res, err := w.comment(context.Background(), "review body", CommentOptions{CreateRkey: rkey})
		if err != nil {
			t.Fatalf("conflict=%d: retry with same rkey must reconcile to success, got %v", conflict, err)
		}
		w.mu.Lock()
		committed := w.records[rkey]
		n := len(w.records)
		w.mu.Unlock()
		if n != 1 || res.CID != committed.cid || w.attestPuts.Load() != 1 || w.awaitCalls.Load() != 1 {
			t.Fatalf("conflict=%d: records=%d res=%+v attest=%d await=%d", conflict, n, res, w.attestPuts.Load(), w.awaitCalls.Load())
		}
	}
}

func TestDelayedCommitUpdateStaysAmbiguousThenRetrySucceeds(t *testing.T) {
	t.Parallel()
	w := newWriteWorld(t, worldOpts{allowInsecureLoopback: true})
	rkey := "3k2yihcrp7fff"
	w.seedComment(rkey, map[string]any{
		"$type":     lex.CollectionComment,
		"subject":   map[string]any{"$type": "com.atproto.repo.strongRef", "uri": w.ticketURI, "cid": w.ticketCID},
		"body":      map[string]any{"$type": "org.tangled.markup.markdown", "text": "old"},
		"createdAt": "2026-01-01T00:00:00Z",
	})
	w.commitDelay.Store(int64(400 * time.Millisecond))
	w.writeMode.Store(knotDelayedCommit502)
	_, err := w.comment(context.Background(), "new", CommentOptions{UpdateRkey: rkey})
	if !errors.Is(err, ErrWriteOutcomeAmbiguous) || errors.Is(err, ErrSummaryUpdateUnavailable) {
		t.Fatalf("old CID still visible must stay ambiguous (and never allow create fallback), got %v", err)
	}
	time.Sleep(450 * time.Millisecond)
	w.writeMode.Store(knotOK)
	res, err := w.comment(context.Background(), "new", CommentOptions{UpdateRkey: rkey})
	if err != nil || !res.Updated {
		t.Fatalf("retry update: %+v %v", res, err)
	}
}

func TestCommitWithinReconcileWindowIsConfirmed(t *testing.T) {
	t.Parallel()
	w := newWriteWorld(t, worldOpts{allowInsecureLoopback: true})
	w.commitDelay.Store(int64(40 * time.Millisecond)) // shorter than reconcileTimeout
	w.writeMode.Store(knotDelayedCommit502)
	if _, err := w.comment(context.Background(), "review body", CommentOptions{CreateRkey: "3k2yihcrp7ggg"}); err != nil {
		t.Fatalf("polling should confirm a commit inside the window: %v", err)
	}
	if w.attestPuts.Load() != 1 || w.awaitCalls.Load() != 1 {
		t.Fatalf("attest=%d await=%d", w.attestPuts.Load(), w.awaitCalls.Load())
	}
}

func TestInvalid2xxReceiptWithCommittedRecordIsAttestedOnce(t *testing.T) {
	t.Parallel()
	w := newWriteWorld(t, worldOpts{allowInsecureLoopback: true})
	w.writeMode.Store(knotCommitBadReceipt)
	rkey := "3k2yihcrp7hhh"
	res, err := w.comment(context.Background(), "review body", CommentOptions{CreateRkey: rkey})
	if err != nil {
		t.Fatalf("invalid receipt for committed record must reconcile: %v", err)
	}
	w.mu.Lock()
	committed := w.records[rkey]
	atts := append([]map[string]any(nil), w.attestations...)
	w.mu.Unlock()
	if res.CID != committed.cid || w.attestPuts.Load() != 1 || w.awaitCalls.Load() != 1 {
		t.Fatalf("res=%+v committed=%s attest=%d await=%d", res, committed.cid, w.attestPuts.Load(), w.awaitCalls.Load())
	}
	rec, ok := atts[0]["record"].(map[string]any)
	if !ok {
		t.Fatalf("attestation record = %T, want map[string]any", atts[0]["record"])
	}
	subj, ok := rec["subject"].(map[string]any)
	if !ok {
		t.Fatalf("attestation subject = %T, want map[string]any", rec["subject"])
	}
	if subj["cid"] != committed.cid || subj["uri"] != w.commentURI(rkey) || rec["change"] != "rev-9" {
		t.Fatalf("attestation must use the reconciled CID and keep the receipt's change: %v", rec)
	}
}

// --- I8 / I6: AppView decode failures vs transport failures ---

func TestAppViewDecodeFailureDoesNotFallBackButTransportDoes(t *testing.T) {
	t.Parallel()
	const repoDID = "did:plc:repoappview00000000000000"
	patchURI := fmt.Sprintf("at://%s/%s/3k2yihcrp6f2c", repoDID, lex.CollectionPatch)
	patchJSON, err := json.Marshal(map[string]any{
		"uri": patchURI,
		"cid": makeValidCID([]byte("p")),
		"value": map[string]any{
			"$type": lex.CollectionPatch, "ticket": "3k2yihcrp6f2c", "createdAt": "2026-06-01T12:00:00Z",
			"base": map[string]any{"oid": strings.Repeat("1", 40)}, "head": map[string]any{"oid": strings.Repeat("2", 40)},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var mode atomic.Int32 // 0: honest length, truncated JSON; 1: Content-Length promises more than sent
	var knotHits atomic.Int64
	bobbin := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		body := patchJSON[:len(patchJSON)/2]
		if mode.Load() == 0 {
			rw.Header().Set("Content-Type", "application/json")
			rw.Header().Set("Content-Length", strconv.Itoa(len(body)))
			_, _ = rw.Write(body)
			return
		}
		hijacker, ok := rw.(http.Hijacker)
		if !ok {
			return
		}
		conn, buf, hijackErr := hijacker.Hijack()
		if hijackErr != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = fmt.Fprintf(buf, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n", len(patchJSON))
		_, _ = buf.Write(body)
		_ = buf.Flush()
	}))
	defer bobbin.Close()
	knotSrv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		knotHits.Add(1)
		rw.Header().Set("Content-Type", "application/json")
		_, _ = rw.Write(patchJSON)
	}))
	defer knotSrv.Close()
	dir := identity.NewMockDirectory()
	dir.Insert(identity.Identity{DID: syntax.DID(repoDID), Services: map[string]identity.ServiceEndpoint{"tangled_knot": {Type: "TangledKnot", URL: knotSrv.URL}}})
	client, err := New(Options{AppViewURL: bobbin.URL, Directory: dir, AllowInsecureLoopback: true})
	if err != nil {
		t.Fatal(err)
	}

	mode.Store(0)
	if _, getErr := client.GetPatch(context.Background(), patchURI); !errors.Is(getErr, ErrResponseDecode) || knotHits.Load() != 0 {
		t.Fatalf("truncated JSON syntax: want ErrResponseDecode without fallback, got %v (knot hits %d)", getErr, knotHits.Load())
	}
	mode.Store(1)
	patch, err := client.GetPatch(context.Background(), patchURI)
	if err != nil || patch == nil || knotHits.Load() != 1 {
		t.Fatalf("short body (transport): want knot fallback success, got %+v %v (knot hits %d)", patch, err, knotHits.Load())
	}
}

func TestAppViewPaddedResponsesRejected(t *testing.T) {
	t.Parallel()
	ticketURI := "at://did:plc:repopadded000000000000000/" + lex.CollectionTicket + "/3k2yihcrp6f2c"
	valid, err := json.Marshal(map[string]any{
		"uri": ticketURI, "cid": makeValidCID([]byte("t")), "createdAt": "2026-06-01T12:00:00Z", "state": "open",
		"title": map[string]any{"$type": "org.tangled.markup.markdown#inline", "text": "PR"},
	})
	if err != nil {
		t.Fatal(err)
	}
	const limit = 4096
	for _, chunked := range []bool{false, true} {
		for _, padded := range []bool{false, true} {
			body := append(bytes.Clone(valid), "{}"...)
			want := ErrResponseDecode
			if padded {
				body = append(append(bytes.Clone(valid), bytes.Repeat([]byte(" "), limit)...), "{}"...)
				want = ErrResponseTooLarge
			}
			srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
				rw.Header().Set("Content-Type", "application/json")
				if !chunked {
					rw.Header().Set("Content-Length", strconv.Itoa(len(body)))
					_, _ = rw.Write(body)
					return
				}
				_, _ = rw.Write(body[:len(body)/2])
				if flusher, ok := rw.(http.Flusher); ok {
					flusher.Flush()
				}
				_, _ = rw.Write(body[len(body)/2:])
			}))
			dir := identity.NewMockDirectory()
			client, err := New(Options{AppViewURL: srv.URL, Directory: dir, MaxResponseBytes: limit})
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.GetTicketView(context.Background(), ticketURI)
			srv.Close()
			if !errors.Is(err, want) {
				t.Fatalf("chunked=%v padded=%v: want %v, got %v", chunked, padded, want, err)
			}
		}
	}
}

// --- I9: GetPatch validates the returned URI and the ticket record key ---

func TestGetPatchValidatesURIAndTicket(t *testing.T) {
	t.Parallel()
	const repoDID = "did:plc:repogetpatch0000000000000"
	patchURI := fmt.Sprintf("at://%s/%s/3k2yihcrp6f2c", repoDID, lex.CollectionPatch)
	var reply atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		writeJSON(rw, 200, reply.Load())
	}))
	defer srv.Close()
	dir := identity.NewMockDirectory()
	client, err := New(Options{AppViewURL: srv.URL, Directory: dir})
	if err != nil {
		t.Fatal(err)
	}
	record := func(uri, ticket string) map[string]any {
		return map[string]any{"uri": uri, "cid": makeValidCID([]byte("p")), "value": map[string]any{
			"$type": lex.CollectionPatch, "ticket": ticket, "createdAt": "2026-06-01T12:00:00Z",
			"base": map[string]any{"oid": strings.Repeat("a", 40)}, "head": map[string]any{"oid": strings.Repeat("b", 40)},
		}}
	}

	reply.Store(record(patchURI, "3k2yihcrp6f2c"))
	if p, err := client.GetPatch(context.Background(), patchURI); err != nil || p.Ticket != "3k2yihcrp6f2c" || p.Base.Oid != strings.Repeat("a", 40) || p.Head.Oid != strings.Repeat("b", 40) {
		t.Fatalf("valid patch: %+v %v", p, err)
	}
	reply.Store(record(patchURI, fmt.Sprintf("at://%s/%s/3k2yihcrp6f2c", repoDID, lex.CollectionTicket)))
	if _, err := client.GetPatch(context.Background(), patchURI); err == nil || !strings.Contains(err.Error(), "ticket record key") {
		t.Fatalf("full AT-URI ticket must be rejected, got %v", err)
	}
	for _, other := range []string{
		fmt.Sprintf("at://%s/%s/3k2yihcrp6f2d", repoDID, lex.CollectionPatch),
		fmt.Sprintf("at://did:plc:someoneelse00000000000000/%s/3k2yihcrp6f2c", lex.CollectionPatch),
		fmt.Sprintf("at://%s/%s/3k2yihcrp6f2c", repoDID, lex.CollectionComment),
	} {
		reply.Store(record(other, "3k2yihcrp6f2c"))
		if _, err := client.GetPatch(context.Background(), patchURI); !errors.Is(err, ErrRecordURIMismatch) {
			t.Fatalf("returned uri %s: want ErrRecordURIMismatch, got %v", other, err)
		}
	}
}

// --- I3: bounded retry batches rotate past persistent failures ---

func TestPropRetryBatchesDoNotStarveGoodEntries(t *testing.T) {
	t.Parallel()
	const actor = "did:plc:actorstarve0000000000000"
	rapid.Check(t, func(rt *rapid.T) {
		nBad := rapid.IntRange(2, 6).Draw(rt, "n_bad")
		nGood := rapid.IntRange(1, 6).Draw(rt, "n_good")
		k := rapid.IntRange(1, nBad-1).Draw(rt, "batch")
		badFirst := rapid.Bool().Draw(rt, "bad_first")

		clock := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
		q := NewAttestationQueue(t.TempDir(), func() time.Time { clock = clock.Add(time.Millisecond); return clock })
		putter := newFaultPutter()
		putter.failNext = func(int, atpauth.PutRecordInput) error { return errors.New("pds down") }
		bad := map[string]bool{}
		for i := range nBad + nGood {
			isBad := (i < nBad) == badFirst
			if !badFirst {
				isBad = i >= nGood
			}
			uri := fmt.Sprintf("at://did:plc:repoaaaaaaaaaaaaaaaaaaaa/org.tangled.feed.comment/%s", genTIDStr(rt, "subj"))
			if err := q.QueueAndSubmit(context.Background(), putter, actor, uri, makeValidCID([]byte(uri)), ""); !errors.Is(err, ErrAttestationQueued) {
				rt.Fatalf("queue entry %d: %v", i, err)
			}
			if isBad {
				bad[putter.calls[len(putter.calls)-1].Rkey] = true
			}
		}
		putter.failNext = func(_ int, in atpauth.PutRecordInput) error {
			if bad[in.Rkey] {
				return errors.New("persistent rejection")
			}
			return nil
		}
		batches := (nBad + nGood + k - 1) / k
		for range batches {
			if _, _, _, err := q.RetryPendingBatch(context.Background(), putter, actor, k); err != nil {
				rt.Fatalf("RetryPendingBatch: %v", err)
			}
		}
		items, _, _ := q.Pending(actor)
		if len(items) != nBad {
			rt.Fatalf("after %d batches of %d: %d entries pending, want only the %d failing ones", batches, k, len(items), nBad)
		}
		for _, it := range items {
			if !bad[it.Rkey] {
				rt.Fatalf("good entry %s starved behind failing entries", it.Rkey)
			}
		}
	})
}

func TestRetryBatchCancellationStopsBeforeDecodingMore(t *testing.T) {
	t.Parallel()
	const actor = "did:plc:actorcancel0000000000000"
	q := NewAttestationQueue(t.TempDir(), func() time.Time { return time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC) })
	putter := newFaultPutter()
	putter.failNext = func(int, atpauth.PutRecordInput) error { return errors.New("pds down") }
	uri := "at://did:plc:repoaaaaaaaaaaaaaaaaaaaa/org.tangled.feed.comment/3k2yihcrp6f2c"
	if err := q.QueueAndSubmit(context.Background(), putter, actor, uri, makeValidCID([]byte("c")), ""); !errors.Is(err, ErrAttestationQueued) {
		t.Fatal(err)
	}
	// Corrupt files sorting after the valid entry ("3..." < "z...").
	for _, name := range []string{"zz-corrupt-1.json", "zz-corrupt-2.json"} {
		if err := writeFile(q.actorDir(actor), name, "{not json"); err != nil {
			t.Fatal(err)
		}
	}

	pre, cancel := context.WithCancel(context.Background())
	cancel()
	calls := len(putter.calls)
	_, remaining, warnings, err := q.RetryPendingBatch(pre, putter, actor, 0)
	if !errors.Is(err, context.Canceled) || len(warnings) != 0 || len(putter.calls) != calls || remaining != 3 {
		t.Fatalf("pre-canceled: err=%v warnings=%v calls=%d remaining=%d", err, warnings, len(putter.calls)-calls, remaining)
	}

	ctx, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	putter.failNext = func(int, atpauth.PutRecordInput) error { cancel2(); return nil }
	retried, _, warnings, err := q.RetryPendingBatch(ctx, putter, actor, 0)
	if !errors.Is(err, context.Canceled) || retried != 1 || len(warnings) != 0 {
		t.Fatalf("cancel during first submit: retried=%d warnings=%v err=%v (later files must not be decoded)", retried, warnings, err)
	}
}

func writeFile(dir, name, content string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600)
}
