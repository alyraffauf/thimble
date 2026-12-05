package e2e_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alyraffauf/thimble/internal/agent"
	"github.com/alyraffauf/thimble/internal/atpauth"
	"github.com/alyraffauf/thimble/internal/config"
	"github.com/alyraffauf/thimble/internal/daemon"
	"github.com/alyraffauf/thimble/internal/lex"
	"github.com/alyraffauf/thimble/internal/store"
	"github.com/alyraffauf/thimble/internal/tangledclient"
	"github.com/alyraffauf/thimble/internal/workspace"
	"github.com/bluesky-social/indigo/atproto/identity"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/bluesky-social/jetstream"
)

const (
	ownerDID    = "did:plc:owner1111111111111111111"
	authorDID   = "did:plc:author111111111111111111"
	collabDID   = "did:plc:collab111111111111111111"
	strangerDID = "did:plc:strang111111111111111111"
	botDID      = "did:plc:bot111111111111111111111"
	repoDID     = "did:plc:repo11111111111111111111"
	forkRepoDID = "did:plc:fork11111111111111111111"

	ownerHandle    = "alice.example.com"
	authorHandle   = "bob.example.com"
	collabHandle   = "collab.example.com"
	strangerHandle = "stranger.example.com"
	botHandle      = "thimble.example.com"
	repoSlug       = "widget"
	ticketRkey     = "3lf4pr1234567"

	cidTicket  = "bafyreihdwdcefgh4dqkjv67uzcmw7ojee6xedzdetojuzjevtenxquvyku"
	cidPatch1  = "bafyreif2v3v2q7x5k3g7u2v7j7k7l7m7n7o7p7q7r7s7t7u7v7w7x7y7z2"
	cidPatch2  = "bafyreig2v3v2q7x5k3g7u2v7j7k7l7m7n7o7p7q7r7s7t7u7v7w7x7y7z2"
	cidComm1   = "bafyreih2v3v2q7x5k3g7u2v7j7k7l7m7n7o7p7q7r7s7t7u7v7w7x7y7z2"
	cidComm2   = "bafyreii2v3v2q7x5k3g7u2v7j7k7l7m7n7o7p7q7r7s7t7u7v7w7x7y7z2"
	cidComm3   = "bafyreij2v3v2q7x5k3g7u2v7j7k7l7m7n7o7p7q7r7s7t7u7v7w7x7y7z2"
	cidComm4   = "bafyreik2v3v2q7x5k3g7u2v7j7k7l7m7n7o7p7q7r7s7t7u7v7w7x7y7z2"
	cidMention = "bafyreil2v3v2q7x5k3g7u2v7j7k7l7m7n7o7p7q7r7s7t7u7v7w7x7y7z2"
)

type fakeDirectory struct {
	byHandle map[string]*identity.Identity
	byDID    map[string]*identity.Identity
}

func (d *fakeDirectory) LookupHandle(_ context.Context, h syntax.Handle) (*identity.Identity, error) {
	if id, ok := d.byHandle[h.String()]; ok {
		return id, nil
	}
	return nil, identity.ErrHandleNotFound
}

func (d *fakeDirectory) LookupDID(_ context.Context, did syntax.DID) (*identity.Identity, error) {
	if id, ok := d.byDID[did.String()]; ok {
		return id, nil
	}
	return nil, identity.ErrDIDNotFound
}

func (d *fakeDirectory) Lookup(ctx context.Context, atid syntax.AtIdentifier) (*identity.Identity, error) {
	if atid.IsDID() {
		did, _ := atid.AsDID()
		return d.LookupDID(ctx, did)
	}
	h, _ := atid.AsHandle()
	return d.LookupHandle(ctx, h)
}

func (d *fakeDirectory) Purge(_ context.Context, _ syntax.AtIdentifier) error { return nil }

type postedKnotRecord struct {
	Bearer     string
	Repo       string
	Collection string
	SubjectURI string
	SubjectCID string
	Body       string
	ReceiptURI string
	ReceiptCID string
	Updated    bool
	SwapRecord string
}

type storedKnotRecord struct {
	URI   string
	CID   string
	Value map[string]any
}

type patchEntry struct {
	URI        string
	CID        string
	BaseOID    string
	HeadOID    string
	SourceRepo string
	Branch     string
	CreatedAt  string
}

type commentEntry struct {
	URI       string
	CID       string
	EditorDID string
	Body      string
	CreatedAt string
}

// tangledEnv runs a complete local Tangled + ATProto test network: real target
// and fork git repos under a file:// git host, Bobbin AppView, Origin Knot, and
// ATProto PDS HTTP servers.
type tangledEnv struct {
	t *testing.T

	gitHostDir string
	targetDir  string
	forkDir    string
	baseOID    string
	head1OID   string

	bobbinSrv *httptest.Server
	knotSrv   *httptest.Server
	pdsSrv    *httptest.Server
	dir       *fakeDirectory

	failAttest atomic.Bool

	mu            sync.Mutex
	patches       []patchEntry
	comments      []commentEntry
	knotRecords   map[string]storedKnotRecord
	recordEditors map[string]string
	posted        []postedKnotRecord
	attestations  []string
	awaitedURIs   []string
	commentSeq    int
}

func newTangledEnv(t *testing.T) *tangledEnv {
	t.Helper()

	gitHostDir := filepath.Join(t.TempDir(), "githost")
	targetDir := filepath.Join(gitHostDir, ownerHandle, repoSlug)
	forkDir := filepath.Join(gitHostDir, authorHandle, repoSlug)
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(forkDir), 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. Real target repo on main with initial calculator code.
	gitRun(t, targetDir, "init", "-b", "main")
	writeFile(t, filepath.Join(targetDir, "calc.go"), "package calc\n\nfunc Divide(a, b int) int {\n\treturn a / b\n}\n")
	writeFile(t, filepath.Join(targetDir, "README.md"), "# widget\n")
	gitRun(t, targetDir, "add", ".")
	gitRun(t, targetDir, "commit", "-m", "initial widget implementation")
	baseOID := gitRun(t, targetDir, "rev-parse", "HEAD")

	// 2. Real fork repo with PR branch introducing an unchecked zero-divisor bug.
	gitRun(t, gitHostDir, "clone", targetDir, forkDir)
	gitRun(t, forkDir, "checkout", "-b", "add-safe-ratio")
	writeFile(t, filepath.Join(forkDir, "calc.go"), "package calc\n\nfunc Divide(a, b int) int {\n\treturn a / b\n}\n\nfunc Ratio(a, b int) int {\n\treturn (a * 100) / b // bug: panics when b == 0\n}\n")
	gitRun(t, forkDir, "add", "calc.go")
	gitRun(t, forkDir, "commit", "-m", "add Ratio helper")
	head1OID := gitRun(t, forkDir, "rev-parse", "HEAD")

	env := &tangledEnv{
		t:             t,
		gitHostDir:    gitHostDir,
		targetDir:     targetDir,
		forkDir:       forkDir,
		baseOID:       baseOID,
		head1OID:      head1OID,
		knotRecords:   make(map[string]storedKnotRecord),
		recordEditors: make(map[string]string),
	}
	env.patches = []patchEntry{{
		URI:        fmt.Sprintf("at://%s/%s/3lf4patch1111", repoDID, lex.CollectionPatch),
		CID:        cidPatch1,
		BaseOID:    baseOID,
		HeadOID:    head1OID,
		SourceRepo: forkRepoDID,
		Branch:     "add-safe-ratio",
		CreatedAt:  "2026-12-05T09:00:01Z",
	}}
	env.recordEditors[env.patches[0].URI] = authorDID

	env.startServers()
	return env
}

func (e *tangledEnv) startServers() {
	// Origin Knot server enforcing Tangled Knot's getRecord and putRecord contract.
	knotMux := http.NewServeMux()
	knotMux.HandleFunc("/xrpc/org.tangled.knot.describeKnot", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"capabilities": []string{"knot-social-writes"}})
	})
	knotMux.HandleFunc("/xrpc/com.atproto.repo.getRecord", func(w http.ResponseWriter, r *http.Request) {
		repo := r.URL.Query().Get("repo")
		collection := r.URL.Query().Get("collection")
		rkey := r.URL.Query().Get("rkey")
		uri := fmt.Sprintf("at://%s/%s/%s", repo, collection, rkey)
		e.mu.Lock()
		rec, ok := e.knotRecords[uri]
		e.mu.Unlock()
		if !ok {
			http.Error(w, `{"error":"RecordNotFound","message":"record not found"}`, http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"uri":   rec.URI,
			"cid":   rec.CID,
			"value": rec.Value,
		})
	})
	knotMux.HandleFunc("/xrpc/com.atproto.repo.createRecord", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Repo       string         `json:"repo"`
			Collection string         `json:"collection"`
			Record     map[string]any `json:"record"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		subj, _ := body.Record["subject"].(map[string]any)
		subjURI, _ := subj["uri"].(string)
		subjCID, _ := subj["cid"].(string)
		md, _ := body.Record["body"].(map[string]any)
		text, _ := md["text"].(string)

		receiptCIDs := []string{cidComm1, cidComm2, cidComm3, cidComm4}
		e.mu.Lock()
		e.commentSeq++
		seq := e.commentSeq
		rcid := receiptCIDs[(seq-1)%len(receiptCIDs)]
		ruri := fmt.Sprintf("at://%s/%s/3lf4botcomm%02d", body.Repo, body.Collection, seq)
		e.posted = append(e.posted, postedKnotRecord{
			Bearer:     r.Header.Get("Authorization"),
			Repo:       body.Repo,
			Collection: body.Collection,
			SubjectURI: subjURI,
			SubjectCID: subjCID,
			Body:       text,
			ReceiptURI: ruri,
			ReceiptCID: rcid,
		})
		e.knotRecords[ruri] = storedKnotRecord{
			URI:   ruri,
			CID:   rcid,
			Value: body.Record,
		}
		e.comments = append(e.comments, commentEntry{
			URI:       ruri,
			CID:       rcid,
			EditorDID: botDID,
			Body:      text,
			CreatedAt: "2026-12-05T09:05:00Z",
		})
		e.mu.Unlock()

		_ = json.NewEncoder(w).Encode(map[string]any{
			"uri":    ruri,
			"cid":    rcid,
			"change": fmt.Sprintf("rev-%d", seq),
		})
	})
	knotMux.HandleFunc("/xrpc/com.atproto.repo.putRecord", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Repo       string         `json:"repo"`
			Collection string         `json:"collection"`
			Rkey       string         `json:"rkey"`
			SwapRecord string         `json:"swapRecord"`
			Record     map[string]any `json:"record"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		ruri := fmt.Sprintf("at://%s/%s/%s", body.Repo, body.Collection, body.Rkey)

		e.mu.Lock()
		existing, ok := e.knotRecords[ruri]
		if !ok {
			e.mu.Unlock()
			http.Error(w, `{"error":"RecordNotFound","message":"record not found"}`, http.StatusNotFound)
			return
		}
		if body.SwapRecord == "" || body.SwapRecord != existing.CID {
			e.mu.Unlock()
			http.Error(w, `{"error":"InvalidSwap","message":"missing or mismatched swapRecord"}`, http.StatusBadRequest)
			return
		}
		oldSubj, _ := existing.Value["subject"].(map[string]any)
		newSubj, _ := body.Record["subject"].(map[string]any)
		if oldSubj["uri"] != newSubj["uri"] || oldSubj["cid"] != newSubj["cid"] {
			e.mu.Unlock()
			http.Error(w, `{"error":"InvalidRequest","message":"subject strongRef is immutable"}`, http.StatusBadRequest)
			return
		}

		subjURI, _ := newSubj["uri"].(string)
		subjCID, _ := newSubj["cid"].(string)
		md, _ := body.Record["body"].(map[string]any)
		text, _ := md["text"].(string)

		receiptCIDs := []string{cidComm1, cidComm2, cidComm3, cidComm4}
		e.commentSeq++
		seq := e.commentSeq
		rcid := receiptCIDs[(seq-1)%len(receiptCIDs)]
		if rcid == existing.CID {
			rcid = receiptCIDs[seq%len(receiptCIDs)]
		}
		e.knotRecords[ruri] = storedKnotRecord{
			URI:   ruri,
			CID:   rcid,
			Value: body.Record,
		}
		e.posted = append(e.posted, postedKnotRecord{
			Bearer:     r.Header.Get("Authorization"),
			Repo:       body.Repo,
			Collection: body.Collection,
			SubjectURI: subjURI,
			SubjectCID: subjCID,
			Body:       text,
			ReceiptURI: ruri,
			ReceiptCID: rcid,
			Updated:    true,
			SwapRecord: body.SwapRecord,
		})
		for i := range e.comments {
			if e.comments[i].URI == ruri {
				e.comments[i].CID = rcid
				e.comments[i].Body = text
			}
		}
		e.mu.Unlock()

		_ = json.NewEncoder(w).Encode(map[string]any{
			"uri":    ruri,
			"cid":    rcid,
			"change": fmt.Sprintf("rev-%d", seq),
		})
	})
	e.knotSrv = httptest.NewServer(knotMux)

	// ATProto PDS server (shared by owner declaration checks and bot auth/attestations).
	pdsMux := http.NewServeMux()
	pdsMux.HandleFunc("/xrpc/com.atproto.repo.getRecord", func(w http.ResponseWriter, r *http.Request) {
		repo := r.URL.Query().Get("repo")
		collection := r.URL.Query().Get("collection")
		if collection == lex.CollectionRepoDeclaration {
			declTarget := repoDID
			if repo == authorDID {
				declTarget = forkRepoDID
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"uri":   fmt.Sprintf("at://%s/%s/%s", repo, collection, repoSlug),
				"cid":   cidTicket,
				"value": map[string]any{"$type": collection, "repo": declTarget},
			})
			return
		}
		http.NotFound(w, r)
	})
	pdsMux.HandleFunc("/xrpc/com.atproto.server.createSession", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"did":        botDID,
			"handle":     botHandle,
			"accessJwt":  "e2e-access-jwt",
			"refreshJwt": "e2e-refresh-jwt",
		})
	})
	pdsMux.HandleFunc("/xrpc/com.atproto.server.getServiceAuth", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token": "svc-jwt-" + r.URL.Query().Get("aud"),
		})
	})
	pdsMux.HandleFunc("/xrpc/com.atproto.repo.putRecord", func(w http.ResponseWriter, r *http.Request) {
		if e.failAttest.Load() {
			http.Error(w, `{"error":"InternalServerError","message":"pds temporarily unavailable"}`, http.StatusInternalServerError)
			return
		}
		var body struct {
			Rkey   string         `json:"rkey"`
			Record map[string]any `json:"record"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		subj, _ := body.Record["subject"].(map[string]any)
		uri, _ := subj["uri"].(string)
		e.mu.Lock()
		e.attestations = append(e.attestations, uri)
		e.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"uri": "at://" + botDID + "/org.tangled.graph.attestation/" + body.Rkey,
			"cid": cidTicket,
		})
	})
	e.pdsSrv = httptest.NewServer(pdsMux)

	// Bobbin AppView server.
	bobbinMux := http.NewServeMux()
	bobbinMux.HandleFunc("/xrpc/org.tangled.temp.repo.getRepoByName", func(w http.ResponseWriter, r *http.Request) {
		owner := r.URL.Query().Get("owner")
		did := repoDID
		if owner == authorDID {
			did = forkRepoDID
		}
		_ = json.NewEncoder(w).Encode(e.wireRepoJSON(did, owner))
	})
	bobbinMux.HandleFunc("/xrpc/org.tangled.repo.getRepoByRepoDid", func(w http.ResponseWriter, r *http.Request) {
		did := r.URL.Query().Get("repoDid")
		owner := ownerDID
		if did == forkRepoDID {
			owner = authorDID
		}
		_ = json.NewEncoder(w).Encode(e.wireRepoJSON(did, owner))
	})
	bobbinMux.HandleFunc("/xrpc/com.atproto.repo.getRecord", func(w http.ResponseWriter, r *http.Request) {
		repo := r.URL.Query().Get("repo")
		if r.URL.Query().Get("collection") == lex.CollectionRepoManifest {
			owner := ownerDID
			if repo == forkRepoDID {
				owner = authorDID
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"uri": fmt.Sprintf("at://%s/%s/self", repo, lex.CollectionRepoManifest),
				"cid": cidTicket,
				"value": map[string]any{
					"$type": lex.CollectionRepoManifest,
					"declaration": map[string]any{
						"owner": owner,
						"name":  repoSlug,
					},
					"createdAt": "2026-12-01T00:00:00Z",
				},
			})
			return
		}
		http.NotFound(w, r)
	})
	bobbinMux.HandleFunc("/xrpc/org.tangled.track.getTicketView", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"uri": e.ticketURI(),
			"cid": cidTicket,
			"repo": map[string]any{
				"did":  repoDID,
				"uri":  fmt.Sprintf("at://%s/%s/self", repoDID, lex.CollectionRepoManifest),
				"slug": repoSlug,
				"owner": map[string]any{
					"did":    ownerDID,
					"handle": ownerHandle,
				},
			},
			"author": map[string]any{
				"did":    authorDID,
				"handle": authorHandle,
			},
			"title": map[string]any{
				"$type": "org.tangled.markup.markdown#inline",
				"text":  "Add Ratio helper to calc",
			},
			"body": map[string]any{
				"$type": "org.tangled.markup.markdown",
				"text":  "Adds a percentage Ratio helper function.",
			},
			"state":        "open",
			"targetBranch": "main",
			"createdAt":    "2026-12-05T09:00:00Z",
		})
	})
	bobbinMux.HandleFunc("/xrpc/org.tangled.temp.review.listPatches", func(w http.ResponseWriter, _ *http.Request) {
		e.mu.Lock()
		items := make([]map[string]any, 0, len(e.patches))
		// Return newest-first, matching Bobbin's desc ordering.
		for i := len(e.patches) - 1; i >= 0; i-- {
			p := e.patches[i]
			items = append(items, map[string]any{
				"uri": p.URI,
				"cid": p.CID,
				"value": map[string]any{
					"$type":     lex.CollectionPatch,
					"ticket":    ticketRkey,
					"base":      map[string]any{"oid": p.BaseOID},
					"head":      map[string]any{"oid": p.HeadOID},
					"source":    map[string]any{"repo": p.SourceRepo, "branch": p.Branch},
					"createdAt": p.CreatedAt,
				},
			})
		}
		e.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
	})
	bobbinMux.HandleFunc("/xrpc/org.tangled.feed.listComments", func(w http.ResponseWriter, _ *http.Request) {
		e.mu.Lock()
		items := make([]map[string]any, 0, len(e.comments))
		for _, c := range e.comments {
			items = append(items, map[string]any{
				"uri":    c.URI,
				"cid":    c.CID,
				"editor": c.EditorDID,
				"body": map[string]any{
					"$type": "org.tangled.markup.markdown",
					"text":  c.Body,
				},
				"createdAt": c.CreatedAt,
			})
		}
		e.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
	})
	bobbinMux.HandleFunc("/xrpc/org.tangled.repo.listCollaborators", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"items": []map[string]any{{"subject": collabDID}},
		})
	})
	bobbinMux.HandleFunc("/xrpc/org.tangled.repo.listRecordVersions", func(w http.ResponseWriter, r *http.Request) {
		uri := r.URL.Query().Get("uri")
		e.mu.Lock()
		editor := e.recordEditors[uri]
		e.mu.Unlock()
		if editor == "" {
			http.Error(w, `{"error":"NotFound"}`, http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"versions": []map[string]any{{"editor": editor}},
		})
	})
	bobbinMux.HandleFunc("/xrpc/org.tangled.bobbin.awaitRecord", func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		e.awaitedURIs = append(e.awaitedURIs, r.URL.Query().Get("uri"))
		e.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "indexed"})
	})
	bobbinMux.HandleFunc("/xrpc/org.tangled.label.listDefinitions", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
	})
	bobbinMux.HandleFunc("/xrpc/org.tangled.feed.countStars", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"count": 42})
	})
	e.bobbinSrv = httptest.NewServer(bobbinMux)

	// In-memory ATProto identity directory mapping all test handles & DIDs to local PDS/Knot.
	mkID := func(did, handle string) *identity.Identity {
		return &identity.Identity{
			DID:    syntax.DID(did),
			Handle: syntax.Handle(handle),
			Services: map[string]identity.ServiceEndpoint{
				"atproto_pds": {Type: "AtprotoPersonalDataServer", URL: e.pdsSrv.URL},
			},
		}
	}
	identities := []*identity.Identity{
		mkID(ownerDID, ownerHandle),
		mkID(authorDID, authorHandle),
		mkID(collabDID, collabHandle),
		mkID(strangerDID, strangerHandle),
		mkID(botDID, botHandle),
	}
	e.dir = &fakeDirectory{
		byHandle: make(map[string]*identity.Identity, len(identities)),
		byDID:    make(map[string]*identity.Identity, len(identities)),
	}
	for _, id := range identities {
		e.dir.byHandle[id.Handle.String()] = id
		e.dir.byDID[id.DID.String()] = id
	}
}

func (e *tangledEnv) close() {
	e.bobbinSrv.Close()
	e.knotSrv.Close()
	e.pdsSrv.Close()
}

func (e *tangledEnv) wireRepoJSON(did, owner string) map[string]any {
	return map[string]any{
		"uri":           fmt.Sprintf("at://%s/%s/self", did, lex.CollectionRepoManifest),
		"cid":           cidTicket,
		"knot":          e.knotSrv.URL,
		"defaultBranch": "main",
		"value": map[string]any{
			"$type": lex.CollectionRepoManifest,
			"declaration": map[string]any{
				"owner": owner,
				"name":  repoSlug,
			},
			"createdAt": "2026-12-01T00:00:00Z",
		},
	}
}

func (e *tangledEnv) ticketURI() string {
	return fmt.Sprintf("at://%s/%s/%s", repoDID, lex.CollectionTicket, ticketRkey)
}

func (e *tangledEnv) gitHostURL() string {
	return "file://" + e.gitHostDir
}

func (e *tangledEnv) commitToFork(relPath, content, msg string) string {
	e.t.Helper()
	writeFile(e.t, filepath.Join(e.forkDir, relPath), content)
	gitRun(e.t, e.forkDir, "add", relPath)
	gitRun(e.t, e.forkDir, "commit", "-m", msg)
	return gitRun(e.t, e.forkDir, "rev-parse", "HEAD")
}

func (e *tangledEnv) addPatchRound(rkey, cid, headOID string) patchEntry {
	p := patchEntry{
		URI:        fmt.Sprintf("at://%s/%s/%s", repoDID, lex.CollectionPatch, rkey),
		CID:        cid,
		BaseOID:    e.baseOID,
		HeadOID:    headOID,
		SourceRepo: forkRepoDID,
		Branch:     "add-safe-ratio",
		CreatedAt:  "2026-12-05T09:10:00Z",
	}
	e.mu.Lock()
	e.patches = append(e.patches, p)
	e.recordEditors[p.URI] = authorDID
	e.mu.Unlock()
	return p
}

func (e *tangledEnv) recordCommentEditor(rkey, editorDID string) {
	uri := fmt.Sprintf("at://%s/%s/%s", repoDID, lex.CollectionComment, rkey)
	e.mu.Lock()
	e.recordEditors[uri] = editorDID
	e.mu.Unlock()
}

func (e *tangledEnv) snapshotPosted() []postedKnotRecord {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]postedKnotRecord, len(e.posted))
	copy(out, e.posted)
	return out
}

func (e *tangledEnv) snapshotAttestations() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]string, len(e.attestations))
	copy(out, e.attestations)
	return out
}

func (e *tangledEnv) buildStack(ctx context.Context, dataDir string, agentCfg config.AgentConfig, provider agent.Provider, mutate ...func(*config.Config)) (*daemon.Daemon, *store.Store, *tangledclient.Client) {
	e.t.Helper()

	cfg := config.DefaultConfig()
	cfg.Daemon.DataDir = dataDir
	cfg.Daemon.StateDB = filepath.Join(dataDir, "thimble.db")
	cfg.Daemon.WorkspacesDir = filepath.Join(dataDir, "workspaces")
	cfg.Daemon.Concurrency = 2
	cfg.Daemon.ReviewTimeout = 2 * time.Minute
	cfg.Tangled.AppViewURL = e.bobbinSrv.URL
	cfg.Tangled.GitHost = e.gitHostURL()
	cfg.Scope.Owners = []string{ownerHandle}
	cfg.Triggers.OnNewPR = true
	cfg.Triggers.OnNewPatch = true
	cfg.Mentions.Enabled = true
	cfg.Mentions.Accounts = []string{botHandle}
	cfg.Mentions.Scope = config.MentionScopeConfigured
	cfg.Mentions.AllowedCallers = config.CallersCollaborators
	cfg.Agent = agentCfg
	for _, fn := range mutate {
		fn(&cfg)
	}

	st, err := store.Open(ctx, cfg.Daemon.StateDB)
	if err != nil {
		e.t.Fatalf("store.Open: %v", err)
	}

	authMgr, err := atpauth.NewSessionManager(atpauth.Options{
		DID:              botDID,
		PasswordProvider: func() (string, error) { return "e2e-app-password", nil },
		StateDir:         filepath.Join(dataDir, "auth"),
		HTTPClient:       e.pdsSrv.Client(),
		Directory:        e.dir,
	})
	if err != nil {
		_ = st.Close()
		e.t.Fatalf("atpauth.NewSessionManager: %v", err)
	}

	tclient, err := tangledclient.New(tangledclient.Options{
		AppViewURL:   cfg.Tangled.AppViewURL,
		HTTPClient:   e.bobbinSrv.Client(),
		Directory:    e.dir,
		Auth:         authMgr,
		Attestations: atpauth.NewAttestationQueue(filepath.Join(dataDir, "attestations"), nil),
	})
	if err != nil {
		_ = st.Close()
		e.t.Fatalf("tangledclient.New: %v", err)
	}

	runner, err := agent.NewRunner(agent.RunnerOptions{
		Config:   cfg.Agent,
		Provider: provider,
		Tangled:  tclient,
		Store:    st,
		Version:  "0.2.0-e2e",
	})
	if err != nil {
		_ = st.Close()
		e.t.Fatalf("agent.NewRunner: %v", err)
	}

	d, err := daemon.New(ctx, daemon.Dependencies{
		Config:    cfg,
		Store:     st,
		Tangled:   tclient,
		Workspace: workspace.NewManager(cfg.Daemon.WorkspacesDir),
		Runner:    runner,
	})
	if err != nil {
		_ = st.Close()
		e.t.Fatalf("daemon.New: %v", err)
	}
	return d, st, tclient
}

func makeCommitEvent(collection, rkey, cid string, record map[string]any) *jetstream.Event {
	return &jetstream.Event{
		DID:  repoDID,
		Kind: jetstream.KindCommit,
		Commit: &jetstream.Commit{
			Operation:  jetstream.OpCreate,
			Collection: collection,
			Rkey:       rkey,
			CID:        cid,
			Record:     record,
		},
	}
}

func gitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}
