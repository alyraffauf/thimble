package e2e_test

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bluesky-social/indigo/atproto/identity"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/coder/websocket"
	"pgregory.net/rapid"

	"github.com/alyraffauf/thimble/internal/agent"
	"github.com/alyraffauf/thimble/internal/atpauth"
	"github.com/alyraffauf/thimble/internal/config"
	"github.com/alyraffauf/thimble/internal/daemon"
	"github.com/alyraffauf/thimble/internal/lex"
	"github.com/alyraffauf/thimble/internal/llm"
	"github.com/alyraffauf/thimble/internal/metrics"
	"github.com/alyraffauf/thimble/internal/store"
	"github.com/alyraffauf/thimble/internal/tangledclient"
	"github.com/alyraffauf/thimble/internal/workspace"
)

const (
	e2eRepoDID   = "did:web:repo.e2e.test"
	e2eOwnerDID  = "did:web:alice.e2e.test"
	e2eBotDID    = "did:web:bot.e2e.test"
	e2eOwnerHdl  = "alice.e2e.test"
	e2eBotHdl    = "bot.e2e.test"
	e2eRepoSlug  = "demo"
	e2eValidCID1 = "bafyreihdwdcefgh4dqkjv67uzcmw7ojee6xedzdetojuzjevtenxquvyku"
	e2eValidCID2 = "bafyreigdyrzt5sfp7udm7hu76uh7y26nf3efuylqabf3oclgtqy55fbzdi"
	e2eValidCID3 = "bafyreif2pall7dybz7vecqka3zo24irdwabwdi4wc55jznaq75q7eaavvu"
)

// staticDirectory resolves our synthetic e2e DIDs and handles without touching
// the public internet.
type staticDirectory struct {
	pdsURL  string
	knotURL string
}

func (d *staticDirectory) LookupHandle(_ context.Context, h syntax.Handle) (*identity.Identity, error) {
	switch h.String() {
	case e2eOwnerHdl:
		return d.ownerIdent(), nil
	case e2eBotHdl:
		return d.botIdent(), nil
	default:
		return nil, identity.ErrHandleNotFound
	}
}

func (d *staticDirectory) LookupDID(_ context.Context, did syntax.DID) (*identity.Identity, error) {
	switch did.String() {
	case e2eOwnerDID:
		return d.ownerIdent(), nil
	case e2eBotDID:
		return d.botIdent(), nil
	case e2eRepoDID:
		return d.repoIdent(), nil
	default:
		return nil, identity.ErrDIDNotFound
	}
}

func (d *staticDirectory) Lookup(ctx context.Context, a syntax.AtIdentifier) (*identity.Identity, error) {
	if a.IsDID() {
		did, err := a.AsDID()
		if err != nil {
			return nil, err
		}
		return d.LookupDID(ctx, did)
	}
	hdl, err := a.AsHandle()
	if err != nil {
		return nil, err
	}
	return d.LookupHandle(ctx, hdl)
}

func (d *staticDirectory) Purge(context.Context, syntax.AtIdentifier) error { return nil }

func (d *staticDirectory) ownerIdent() *identity.Identity {
	return &identity.Identity{
		DID:    syntax.DID(e2eOwnerDID),
		Handle: syntax.Handle(e2eOwnerHdl),
		Services: map[string]identity.ServiceEndpoint{
			"atproto_pds": {Type: "AtprotoPersonalDataServer", URL: d.pdsURL},
		},
	}
}

func (d *staticDirectory) botIdent() *identity.Identity {
	return &identity.Identity{
		DID:    syntax.DID(e2eBotDID),
		Handle: syntax.Handle(e2eBotHdl),
		Services: map[string]identity.ServiceEndpoint{
			"atproto_pds": {Type: "AtprotoPersonalDataServer", URL: d.pdsURL},
		},
	}
}

func (d *staticDirectory) repoIdent() *identity.Identity {
	return &identity.Identity{
		DID:    syntax.DID(e2eRepoDID),
		Handle: syntax.Handle("handle.invalid"),
		Services: map[string]identity.ServiceEndpoint{
			"tangled_knot": {Type: "TangledKnot", URL: d.knotURL},
		},
	}
}

// localGitRepo hosts a real bare Git repository over HTTP and a working clone
// so workspace.Manager performs authentic git clones, fetches, and worktrees.
type localGitRepo struct {
	bareDir string
	workDir string
	httpSrv *httptest.Server
}

func newLocalGitRepo(tb testing.TB, baseDir string) *localGitRepo {
	tb.Helper()
	gitRoot := filepath.Join(baseDir, "git-http")
	bareDir := filepath.Join(gitRoot, e2eOwnerHdl, e2eRepoSlug)
	workDir := filepath.Join(baseDir, "git-work")
	if err := os.MkdirAll(bareDir, 0o750); err != nil {
		tb.Fatalf("mkdir bare: %v", err)
	}
	if err := os.MkdirAll(workDir, 0o750); err != nil {
		tb.Fatalf("mkdir work: %v", err)
	}
	runGit(tb, bareDir, "init", "--bare", "--initial-branch=main")
	runGit(tb, workDir, "init", "--initial-branch=main")
	runGit(tb, workDir, "config", "user.name", "Alice")
	runGit(tb, workDir, "config", "user.email", "alice@e2e.test")
	runGit(tb, workDir, "remote", "add", "origin", bareDir)

	if err := os.WriteFile(filepath.Join(workDir, "go.mod"), []byte("module demo\n\ngo 1.24\n"), 0o600); err != nil {
		tb.Fatalf("write go.mod: %v", err)
	}
	runGit(tb, workDir, "add", "go.mod")
	runGit(tb, workDir, "commit", "-m", "initial commit")
	runGit(tb, workDir, "push", "origin", "main")
	runGit(tb, bareDir, "update-server-info")

	srv := httptest.NewServer(http.FileServer(http.Dir(gitRoot)))
	tb.Cleanup(srv.Close)

	return &localGitRepo{
		bareDir: bareDir,
		workDir: workDir,
		httpSrv: srv,
	}
}

func (g *localGitRepo) headOID(tb testing.TB) string {
	tb.Helper()
	return strings.TrimSpace(runGit(tb, g.workDir, "rev-parse", "HEAD"))
}

func (g *localGitRepo) commitFilesOnBranch(tb testing.TB, branch string, files map[string]string, msg string) string {
	tb.Helper()
	// Create or switch to branch.
	//nolint:gosec // test helper runs fixed git binary
	cmd := exec.CommandContext(tb.Context(), "git", "rev-parse", "--verify", branch)
	cmd.Dir = g.workDir
	if cmd.Run() != nil {
		runGit(tb, g.workDir, "checkout", "-b", branch)
	} else {
		runGit(tb, g.workDir, "checkout", branch)
	}
	for rel, content := range files {
		full := filepath.Join(g.workDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			tb.Fatalf("mkdir file parent: %v", err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			tb.Fatalf("write %s: %v", rel, err)
		}
		runGit(tb, g.workDir, "add", rel)
	}
	runGit(tb, g.workDir, "commit", "-m", msg)
	runGit(tb, g.workDir, "push", "origin", branch)
	runGit(tb, g.bareDir, "update-server-info")
	return g.headOID(tb)
}

func runGit(tb testing.TB, dir string, args ...string) string {
	tb.Helper()
	//nolint:gosec // test helper runs fixed git binary
	cmd := exec.CommandContext(tb.Context(), "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_SYSTEM=/dev/null",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		tb.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
	}
	return string(out)
}

// localPDS implements the subset of ATProto PDS XRPC endpoints used by
// atpauth.SessionManager and tangledclient (createSession, getServiceAuth,
// getRecord for repo declaration, putRecord for attestations).
type localPDS struct {
	srv          *httptest.Server
	outage       atomic.Bool
	mu           sync.Mutex
	attestations map[string]map[string]any
}

func newLocalPDS(tb testing.TB) *localPDS {
	tb.Helper()
	p := &localPDS{attestations: make(map[string]map[string]any)}
	mux := http.NewServeMux()
	mux.HandleFunc("/xrpc/com.atproto.server.createSession", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"did":        e2eBotDID,
			"handle":     e2eBotHdl,
			"accessJwt":  "e2e-access-jwt",
			"refreshJwt": "e2e-refresh-jwt",
		})
	})
	mux.HandleFunc("/xrpc/com.atproto.server.getServiceAuth", func(w http.ResponseWriter, r *http.Request) {
		//nolint:gosec // synthetic test fixture service-auth JWT
		writeJSON(w, http.StatusOK, map[string]any{
			"token": "e2e-service-auth-jwt",
		})
	})
	mux.HandleFunc("/xrpc/com.atproto.repo.getRecord", func(w http.ResponseWriter, r *http.Request) {
		coll := r.URL.Query().Get("collection")
		repo := r.URL.Query().Get("repo")
		rkey := r.URL.Query().Get("rkey")
		if coll == "org.tangled.repo.declaration" && repo == e2eOwnerDID && rkey == e2eRepoSlug {
			writeJSON(w, http.StatusOK, map[string]any{
				"uri": fmt.Sprintf("at://%s/%s/%s", repo, coll, rkey),
				"cid": e2eValidCID1,
				"value": map[string]any{
					"$type": "org.tangled.repo.declaration",
					"repo":  e2eRepoDID,
					"name":  e2eRepoSlug,
				},
			})
			return
		}
		http.NotFound(w, r)
	})
	mux.HandleFunc("/xrpc/com.atproto.repo.putRecord", func(w http.ResponseWriter, r *http.Request) {
		if p.outage.Load() {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "ServiceUnavailable", "message": "simulated PDS outage"})
			return
		}
		var body struct {
			Repo       string         `json:"repo"`
			Collection string         `json:"collection"`
			Rkey       string         `json:"rkey"`
			Record     map[string]any `json:"record"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		uri := fmt.Sprintf("at://%s/%s/%s", body.Repo, body.Collection, body.Rkey)
		p.mu.Lock()
		p.attestations[uri] = body.Record
		p.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{
			"uri": uri,
			"cid": e2eValidCID2,
		})
	})
	p.srv = httptest.NewServer(mux)
	tb.Cleanup(p.srv.Close)
	return p
}

func (p *localPDS) attestationCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.attestations)
}

type storedKnotComment struct {
	URI   string
	CID   string
	Rkey  string
	Value map[string]any
}

// localKnot implements the repository knot XRPC surface for social writes.
type localKnot struct {
	srv         *httptest.Server
	mu          sync.Mutex
	comments    map[string]storedKnotComment
	created     []string // rkeys in createRecord order
	createCount int
	putCount    int
}

func newLocalKnot(tb testing.TB) *localKnot {
	tb.Helper()
	k := &localKnot{comments: make(map[string]storedKnotComment)}
	mux := http.NewServeMux()
	mux.HandleFunc("/xrpc/org.tangled.knot.describeKnot", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"did":          e2eRepoDID,
			"capabilities": []string{"knot-social-writes"},
		})
	})
	mux.HandleFunc("/xrpc/com.atproto.repo.getRecord", func(w http.ResponseWriter, r *http.Request) {
		rkey := r.URL.Query().Get("rkey")
		k.mu.Lock()
		rec, ok := k.comments[rkey]
		k.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"uri":   rec.URI,
			"cid":   rec.CID,
			"value": rec.Value,
		})
	})
	mux.HandleFunc("/xrpc/com.atproto.repo.createRecord", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Repo       string         `json:"repo"`
			Collection string         `json:"collection"`
			Rkey       string         `json:"rkey"`
			Record     map[string]any `json:"record"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		k.mu.Lock()
		k.createCount++
		rkey := body.Rkey
		if rkey == "" {
			rkey = fmt.Sprintf("3lf4auto%05d", k.createCount)
		}
		uri := fmt.Sprintf("at://%s/%s/%s", body.Repo, body.Collection, rkey)
		k.comments[rkey] = storedKnotComment{URI: uri, CID: e2eValidCID1, Rkey: rkey, Value: body.Record}
		k.created = append(k.created, rkey)
		k.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{
			"uri": uri,
			"cid": e2eValidCID1,
		})
	})
	mux.HandleFunc("/xrpc/com.atproto.repo.putRecord", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Repo       string         `json:"repo"`
			Collection string         `json:"collection"`
			Rkey       string         `json:"rkey"`
			Record     map[string]any `json:"record"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		k.mu.Lock()
		k.putCount++
		uri := fmt.Sprintf("at://%s/%s/%s", body.Repo, body.Collection, body.Rkey)
		k.comments[body.Rkey] = storedKnotComment{URI: uri, CID: e2eValidCID3, Rkey: body.Rkey, Value: body.Record}
		k.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{
			"uri": uri,
			"cid": e2eValidCID3,
		})
	})
	k.srv = httptest.NewServer(mux)
	tb.Cleanup(k.srv.Close)
	return k
}

func (k *localKnot) stats() (creates, puts int, all []storedKnotComment) {
	k.mu.Lock()
	defer k.mu.Unlock()
	for _, c := range k.comments {
		all = append(all, c)
	}
	return k.createCount, k.putCount, all
}

// localBobbin implements Bobbin AppView XRPC endpoints for the E2E scenario.
type localBobbin struct {
	srv     *httptest.Server
	knotURL string

	mu         sync.Mutex
	ticketRkey string
	ticketURI  string
	ticketCID  string
	patches    []map[string]any // newest-first
}

func newLocalBobbin(tb testing.TB, knotURL, ticketRkey string) *localBobbin {
	tb.Helper()
	b := &localBobbin{
		knotURL:    knotURL,
		ticketRkey: ticketRkey,
		ticketURI:  fmt.Sprintf("at://%s/%s/%s", e2eRepoDID, lex.CollectionTicket, ticketRkey),
		ticketCID:  e2eValidCID1,
	}
	mux := http.NewServeMux()
	repoPayload := func() map[string]any {
		return map[string]any{
			"uri":           fmt.Sprintf("at://%s/%s/self", e2eRepoDID, lex.CollectionRepoManifest),
			"cid":           e2eValidCID1,
			"knot":          strings.TrimPrefix(strings.TrimPrefix(knotURL, "http://"), "https://"),
			"defaultBranch": "main",
			"value": map[string]any{
				"$type": lex.CollectionRepoManifest,
				"declaration": map[string]any{
					"owner": e2eOwnerDID,
					"name":  e2eRepoSlug,
				},
				"createdAt": "2026-01-01T00:00:00Z",
			},
		}
	}
	mux.HandleFunc("/xrpc/org.tangled.temp.repo.getRepoByName", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, repoPayload())
	})
	mux.HandleFunc("/xrpc/org.tangled.repo.getRepoByRepoDid", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, repoPayload())
	})
	mux.HandleFunc("/xrpc/org.tangled.track.getTicketView", func(w http.ResponseWriter, r *http.Request) {
		b.mu.Lock()
		uri, cid := b.ticketURI, b.ticketCID
		b.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{
			"uri":          uri,
			"cid":          cid,
			"targetBranch": "main",
			"state":        "open",
			"createdAt":    "2026-01-01T00:00:00Z",
			"title":        map[string]any{"$type": "org.tangled.markup.markdown#inline", "text": "E2E PR"},
			"body":         map[string]any{"$type": "org.tangled.markup.markdown", "text": "Adds generated feature"},
			"author": map[string]any{
				"did":    e2eOwnerDID,
				"handle": e2eOwnerHdl,
			},
			"repo": map[string]any{
				"did":  e2eRepoDID,
				"slug": e2eRepoSlug,
				"owner": map[string]any{
					"did":    e2eOwnerDID,
					"handle": e2eOwnerHdl,
				},
			},
		})
	})
	mux.HandleFunc("/xrpc/org.tangled.temp.review.listPatches", func(w http.ResponseWriter, r *http.Request) {
		b.mu.Lock()
		items := make([]map[string]any, len(b.patches))
		copy(items, b.patches)
		b.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{
			"items": items,
			"total": len(items),
		})
	})
	mux.HandleFunc("/xrpc/org.tangled.feed.listComments", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"items": []any{}})
	})
	mux.HandleFunc("/xrpc/org.tangled.repo.listRecordVersions", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"versions": []map[string]any{{
				"editor": e2eOwnerDID,
				"cid":    e2eValidCID1,
			}},
		})
	})
	mux.HandleFunc("/xrpc/org.tangled.bobbin.awaitRecord", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"found": true,
			"uri":   r.URL.Query().Get("uri"),
		})
	})
	b.srv = httptest.NewServer(mux)
	tb.Cleanup(b.srv.Close)
	return b
}

func (b *localBobbin) prependPatch(patchRkey, baseOID, headOID string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	item := map[string]any{
		"uri": fmt.Sprintf("at://%s/%s/%s", e2eRepoDID, lex.CollectionPatch, patchRkey),
		"cid": e2eValidCID2,
		"value": map[string]any{
			"$type":     lex.CollectionPatch,
			"ticket":    b.ticketRkey,
			"base":      map[string]any{"oid": baseOID},
			"head":      map[string]any{"oid": headOID},
			"createdAt": "2026-01-01T00:00:00Z",
		},
	}
	b.patches = append([]map[string]any{item}, b.patches...)
}

// localAnthropic drives authentic multi-turn tool calls:
// Turn 1 -> read_file on the changed file in the real Git worktree;
// Turn 2 -> comment_on_pull_request with schema-compliant structured review;
// Turn 3 -> end_turn.
type localAnthropic struct {
	srv           *httptest.Server
	mu            sync.Mutex
	targetFile    string
	ticketRkey    string
	readContents  []string
	requestCounts int

	// checkoutDir, when set, is stat'ed on every request so the test can
	// prove the review ran inside the worktree the workspace manager reports.
	checkoutDir     string
	checkoutPresent int
	checkoutMissing []string
}

func newLocalAnthropic(tb testing.TB, targetFile, ticketRkey string) *localAnthropic {
	tb.Helper()
	a := &localAnthropic{targetFile: targetFile, ticketRkey: ticketRkey}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model    string `json:"model"`
			Messages []struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"messages"`
			Tools []struct {
				Name        string `json:"name"`
				InputSchema struct {
					Properties map[string]any `json:"properties"`
				} `json:"input_schema"`
			} `json:"tools"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		// Determine if comment_on_pull_request expects walkthrough.
		wantsWalkthrough := false
		for _, tool := range req.Tools {
			if tool.Name == "comment_on_pull_request" {
				if _, ok := tool.InputSchema.Properties["walkthrough"]; ok {
					wantsWalkthrough = true
				}
			}
		}

		// Count tool calls in the active exchange (since the last plain user prompt).
		lastPromptIdx := 0
		for i, m := range req.Messages {
			if m.Role == "user" && !strings.Contains(string(m.Content), `"tool_result"`) {
				lastPromptIdx = i
			}
		}
		activeReads := 0
		activeSubmits := 0
		var latestReadOutput string
		for i := lastPromptIdx + 1; i < len(req.Messages); i++ {
			raw := string(req.Messages[i].Content)
			if req.Messages[i].Role == "assistant" {
				if strings.Contains(raw, `"name":"read_file"`) {
					activeReads++
				}
				if strings.Contains(raw, `"name":"comment_on_pull_request"`) {
					activeSubmits++
				}
			}
			if req.Messages[i].Role == "user" && strings.Contains(raw, `"tool_result"`) && activeReads > 0 && activeSubmits == 0 {
				var blocks []struct {
					Type    string `json:"type"`
					Content string `json:"content"`
				}
				if json.Unmarshal(req.Messages[i].Content, &blocks) == nil {
					for _, blk := range blocks {
						if blk.Type == "tool_result" {
							latestReadOutput = blk.Content
						}
					}
				}
			}
		}

		a.mu.Lock()
		a.requestCounts++
		callNum := a.requestCounts
		if latestReadOutput != "" {
			a.readContents = append(a.readContents, latestReadOutput)
		}
		targetFile := a.targetFile
		ticketRkey := a.ticketRkey
		if a.checkoutDir != "" {
			// The runner is blocked on this request, so the PR worktree must be
			// checked out at checkoutDir with the changed file present.
			if _, err := os.Stat(filepath.Join(a.checkoutDir, targetFile)); err == nil {
				a.checkoutPresent++
			} else {
				a.checkoutMissing = append(a.checkoutMissing, err.Error())
			}
		}
		a.mu.Unlock()

		var resp map[string]any
		switch {
		case activeReads == 0:
			resp = map[string]any{
				"id":          fmt.Sprintf("msg_%d", callNum),
				"type":        "message",
				"role":        "assistant",
				"model":       req.Model,
				"stop_reason": "tool_use",
				"content": []map[string]any{{
					"type":  "tool_use",
					"id":    fmt.Sprintf("toolu_read_%d", callNum),
					"name":  "read_file",
					"input": map[string]any{"path": targetFile, "start_line": 1, "end_line": 50},
				}},
				"usage": map[string]any{"input_tokens": 120, "output_tokens": 25},
			}
		case activeSubmits == 0:
			submitInput := map[string]any{
				"repo":           e2eRepoDID,
				"rkey":           ticketRkey,
				"review_summary": "Verified implementation by reading " + targetFile + " directly from worktree.",
				"findings":       []any{},
				"verdict":        "Mergeable as-is",
			}
			if wantsWalkthrough {
				submitInput["walkthrough"] = "Adds " + targetFile + " and companion test helper.\n\n1. `" + targetFile + "` introduces the generated function."
			}
			resp = map[string]any{
				"id":          fmt.Sprintf("msg_%d", callNum),
				"type":        "message",
				"role":        "assistant",
				"model":       req.Model,
				"stop_reason": "tool_use",
				"content": []map[string]any{{
					"type":  "tool_use",
					"id":    fmt.Sprintf("toolu_submit_%d", callNum),
					"name":  "comment_on_pull_request",
					"input": submitInput,
				}},
				"usage": map[string]any{"input_tokens": 200, "output_tokens": 60},
			}
		default:
			resp = map[string]any{
				"id":          fmt.Sprintf("msg_%d", callNum),
				"type":        "message",
				"role":        "assistant",
				"model":       req.Model,
				"stop_reason": "end_turn",
				"content": []map[string]any{{
					"type": "text",
					"text": "Review posted.",
				}},
				"usage": map[string]any{"input_tokens": 240, "output_tokens": 10},
			}
		}
		writeJSON(w, http.StatusOK, resp)
	})
	a.srv = httptest.NewServer(mux)
	tb.Cleanup(a.srv.Close)
	return a
}

// watchCheckout makes every subsequent request verify dir/targetFile exists.
func (a *localAnthropic) watchCheckout(dir string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.checkoutDir = dir
}

func (a *localAnthropic) checkoutObservations() (present int, missing []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.checkoutPresent, append([]string(nil), a.checkoutMissing...)
}

func (a *localAnthropic) requests() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.requestCounts
}

func (a *localAnthropic) readOutputs() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]string, len(a.readContents))
	copy(out, a.readContents)
	return out
}

// localJetstream serves Jetstream v2 JSON frames over WebSocket at
// /xrpc/network.bsky.jetstream.subscribeEvents and records cursor params.
type localJetstream struct {
	srv         *httptest.Server
	mu          sync.Mutex
	events      []jsStoredEvent
	subs        map[chan jsStoredEvent]struct{}
	seenCursors []uint64
	connects    int
}

type jsStoredEvent struct {
	seq   uint64
	frame []byte
}

func newLocalJetstream(tb testing.TB) *localJetstream {
	tb.Helper()
	j := &localJetstream{
		subs: make(map[chan jsStoredEvent]struct{}),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/xrpc/network.bsky.jetstream.subscribeEvents", func(w http.ResponseWriter, r *http.Request) {
		var cursor uint64
		if raw := r.URL.Query().Get("cursor"); raw != "" {
			if parsed, err := strconv.ParseUint(raw, 10, 64); err == nil {
				cursor = parsed
			}
		}
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
			Subprotocols: []string{"xrpc.v1.json"},
		})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()

		ch := make(chan jsStoredEvent, 32)
		j.mu.Lock()
		j.connects++
		j.seenCursors = append(j.seenCursors, cursor)
		backlog := make([]jsStoredEvent, 0, len(j.events))
		for _, ev := range j.events {
			// Inclusive replay when cursor > 0 (matches real Jetstream v2 live seam).
			if cursor == 0 || ev.seq >= cursor {
				backlog = append(backlog, ev)
			}
		}
		j.subs[ch] = struct{}{}
		j.mu.Unlock()

		defer func() {
			j.mu.Lock()
			delete(j.subs, ch)
			j.mu.Unlock()
		}()

		ctx := r.Context()
		for _, ev := range backlog {
			if err := conn.Write(ctx, websocket.MessageText, ev.frame); err != nil {
				return
			}
		}
		// Keep reading in background to detect client close frames.
		readDone := make(chan struct{})
		go func() {
			defer close(readDone)
			for {
				if _, _, err := conn.Read(ctx); err != nil {
					return
				}
			}
		}()

		for {
			select {
			case <-ctx.Done():
				return
			case <-readDone:
				return
			case ev := <-ch:
				if err := conn.Write(ctx, websocket.MessageText, ev.frame); err != nil {
					return
				}
			}
		}
	})
	j.srv = httptest.NewServer(mux)
	tb.Cleanup(j.srv.Close)
	return j
}

func (j *localJetstream) publishCommit(seq uint64, did, op, collection, rkey, rev, cid string, record map[string]any) {
	const baseUnix = 1735689600
	if seq > math.MaxInt64-baseUnix {
		panic(fmt.Sprintf("seq %d overflows unix timestamp", seq))
	}
	ts := time.Unix(baseUnix+int64(seq), 0).UTC().Format(time.RFC3339Nano)
	payload := map[string]any{
		"$type": "message",
		"payload": map[string]any{
			"$type":       "network.bsky.jetstream.subscribeEvents#commit",
			"seq":         seq,
			"did":         did,
			"time":        ts,
			"witnessedAt": ts,
			"rev":         rev,
			"operation":   op,
			"collection":  collection,
			"rkey":        rkey,
			"cid":         cid,
			"record":      record,
		},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	ev := jsStoredEvent{seq: seq, frame: raw}
	j.mu.Lock()
	j.events = append(j.events, ev)
	for ch := range j.subs {
		select {
		case ch <- ev:
		default:
		}
	}
	j.mu.Unlock()
}

func (j *localJetstream) cursors() []uint64 {
	j.mu.Lock()
	defer j.mu.Unlock()
	out := make([]uint64, len(j.seenCursors))
	copy(out, j.seenCursors)
	return out
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

// fatalfTB is the subset of testing.TB and *rapid.T used by shared builders.
type fatalfTB interface {
	Helper()
	Fatalf(format string, args ...any)
}

// e2eDaemonOptions wires one production daemon.Daemon against the local fakes.
type e2eDaemonOptions struct {
	Store         *store.Store
	Attestations  *tangledclient.AttestationQueue
	DataDir       string
	WorkspacesDir string
	Directory     identity.Directory
	HTTPClient    *http.Client
	AppViewURL    string
	GitHost       string
	JetstreamURL  string
	Validator     *lex.Validator
	Provider      llm.Provider
	// Configure applies scenario-specific settings (agent, mentions, ...) on
	// top of the shared defaults before the runner and daemon are built.
	Configure func(*config.Config)
}

// newE2EDaemon builds the real atpauth -> tangledclient -> agent.Runner ->
// workspace.Manager -> daemon.Daemon stack used by every E2E scenario.
func newE2EDaemon(tb fatalfTB, o e2eDaemonOptions) (*daemon.Daemon, *tangledclient.Client) {
	tb.Helper()
	sessMgr, err := atpauth.NewSessionManager(atpauth.Options{
		Account:          e2eBotDID,
		PasswordProvider: func() (string, error) { return "test-app-password", nil },
		StateDir:         o.DataDir,
		HTTPClient:       o.HTTPClient,
		Directory:        o.Directory,
	})
	if err != nil {
		tb.Fatalf("NewSessionManager: %v", err)
	}
	tc, err := tangledclient.New(tangledclient.Options{
		AppViewURL:            o.AppViewURL,
		HTTPClient:            o.HTTPClient,
		Directory:             o.Directory,
		Validator:             o.Validator,
		Auth:                  sessMgr,
		Attestations:          o.Attestations,
		AllowInsecureLoopback: true,
	})
	if err != nil {
		tb.Fatalf("tangledclient.New: %v", err)
	}

	cfg := config.DefaultConfig()
	cfg.Daemon.DataDir = o.DataDir
	cfg.Daemon.WorkspacesDir = o.WorkspacesDir
	cfg.Daemon.StateDB = filepath.Join(o.DataDir, "thimble.db")
	cfg.Daemon.Concurrency = 1
	cfg.Daemon.ReviewTimeout = 15 * time.Second
	cfg.Daemon.ShutdownTimeout = 5 * time.Second
	cfg.Jetstream.Host = o.JetstreamURL
	cfg.Jetstream.FailoverHosts = nil
	cfg.Jetstream.Zstd = false
	cfg.Tangled.AppViewURL = o.AppViewURL
	cfg.Tangled.GitHost = o.GitHost
	cfg.Scope.Owners = []string{e2eOwnerDID}
	cfg.Triggers.OnNewPR = true
	cfg.Triggers.OnNewPatch = true
	if o.Configure != nil {
		o.Configure(&cfg)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	m := metrics.New("e2e")
	runner, err := agent.NewRunner(agent.RunnerOptions{
		Config:   cfg.Agent,
		Provider: o.Provider,
		Tangled:  tc,
		Store:    o.Store,
		Logger:   logger,
		Metrics:  m,
	})
	if err != nil {
		tb.Fatalf("agent.NewRunner: %v", err)
	}
	ws := workspace.NewManager(o.WorkspacesDir)
	d, err := daemon.New(context.Background(), daemon.Dependencies{
		Config:          cfg,
		Store:           o.Store,
		Tangled:         tc,
		SpindleOpener:   tc,
		Attestations:    tc,
		Workspace:       ws,
		WorktreeCleaner: ws,
		WorkspacePruner: ws,
		Runner:          runner,
		Validator:       o.Validator,
		Logger:          logger,
		Metrics:         m,
	})
	if err != nil {
		tb.Fatalf("daemon.New: %v", err)
	}
	return d, tc
}

// assertPathRemoved fails unless path definitively does not exist. Any other
// stat error, or a successful stat, fails so the check can never pass vacuously.
func assertPathRemoved(tb fatalfTB, path, what string) {
	tb.Helper()
	_, err := os.Stat(path)
	switch {
	case err == nil:
		tb.Fatalf("%s %s still exists after review completed", what, path)
	case !errors.Is(err, fs.ErrNotExist):
		tb.Fatalf("stat %s %s: %v (want ErrNotExist)", what, path, err)
	}
}

func waitUntil(t *rapid.T, timeout time.Duration, desc string, cond func() bool) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out after %v waiting for %s", timeout, desc)
}

// TestE2EPropertyReviewAndRestartInvariants exercises the complete production
// stack end-to-end across Rapid-generated scenarios:
//   - real bare Git repo over HTTP + workspace.Manager mirror/worktree/diff/cleanup
//   - real on-disk SQLite store (cursors, event ledger, PR sessions, conversations)
//   - real atpauth.SessionManager + tangledclient.Client + AttestationQueue
//   - real llm.NewAnthropicProvider + agent.Runner tool loop (read_file + structured submit)
//   - real daemon.Daemon + Jetstream v2 WebSocket subscription + restart cursor continuity
func TestE2EPropertyReviewAndRestartInvariants(t *testing.T) {
	// Keep default `go test -race` fast while honoring explicit -rapid.checks overrides.
	checksExplicit := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "rapid.checks" {
			checksExplicit = true
		}
	})
	if !checksExplicit {
		if f := flag.Lookup("rapid.checks"); f != nil {
			prev := f.Value.String()
			_ = flag.Set("rapid.checks", "8")
			t.Cleanup(func() { _ = flag.Set("rapid.checks", prev) })
		}
	}

	val, err := lex.NewValidator()
	if err != nil {
		t.Fatalf("lex.NewValidator: %v", err)
	}

	rootTmp := t.TempDir()
	iter := 0

	rapid.Check(t, func(rt *rapid.T) {
		iter++
		iterDir := filepath.Join(rootTmp, fmt.Sprintf("iter-%03d", iter))
		dataDir := filepath.Join(iterDir, "data")
		wsDir := filepath.Join(iterDir, "workspaces")
		dbPath := filepath.Join(dataDir, "thimble.db")
		if err := os.MkdirAll(dataDir, 0o700); err != nil {
			rt.Fatalf("mkdir data: %v", err)
		}

		// Generate scenario parameters.
		fileStem := rapid.StringMatching(`[a-z]{3,7}`).Draw(rt, "file_stem")
		fileName := fileStem + ".go"
		token1 := rapid.StringMatching(`[A-Z0-9]{6,10}`).Draw(rt, "token1")
		token2 := rapid.StringMatching(`[A-Z0-9]{6,10}`).Draw(rt, "token2")
		if token2 == token1 {
			token2 += "X"
		}
		nonTrivialDiff := rapid.Bool().Draw(rt, "non_trivial_diff")
		pdsOutageRound1 := rapid.Bool().Draw(rt, "pds_outage_r1")
		hasRound2Patch := rapid.Bool().Draw(rt, "has_round2")
		placeholderEnabled := rapid.Bool().Draw(rt, "placeholder_comment")

		ticketRkey := fmt.Sprintf("3lf4e2e%05d", iter)
		ticketURI := fmt.Sprintf("at://%s/%s/%s", e2eRepoDID, lex.CollectionTicket, ticketRkey)

		// 1. Real Git repository served over HTTP.
		gitRepo := newLocalGitRepo(t, iterDir)
		baseOID := gitRepo.headOID(t)
		round1Files := map[string]string{
			fileName: fmt.Sprintf("package demo\n\n// Token1: %s\nfunc Feature() string { return %q }\n", token1, token1),
		}
		if nonTrivialDiff {
			// Adding a second changed file makes IsTrivialDiff() == false so walkthrough is required & rendered.
			round1Files[fileStem+"_extra.go"] = fmt.Sprintf("package demo\n\nfunc Helper() string { return %q }\n", token1)
		}
		head1OID := gitRepo.commitFilesOnBranch(t, "feat/pr", round1Files, "round 1 commit")

		// 2. Local PDS, Knot, Bobbin, Anthropic, and Jetstream v2 servers.
		pds := newLocalPDS(t)
		pds.outage.Store(pdsOutageRound1)
		knot := newLocalKnot(t)
		bobbin := newLocalBobbin(t, knot.srv.URL, ticketRkey)
		bobbin.prependPatch("3lf4patch0001", baseOID, head1OID)
		anthropic := newLocalAnthropic(t, fileName, ticketRkey)
		// The worktree path the production workspace.Manager uses for this PR.
		checkoutDir := workspace.NewManager(wsDir).CheckoutDir(e2eRepoDID, ticketRkey)
		anthropic.watchCheckout(checkoutDir)
		js := newLocalJetstream(t)

		dir := &staticDirectory{pdsURL: pds.srv.URL, knotURL: knot.srv.URL}
		httpClient := &http.Client{Timeout: 10 * time.Second}

		buildDaemon := func(st *store.Store, attQ *tangledclient.AttestationQueue) (*daemon.Daemon, *tangledclient.Client) {
			return newE2EDaemon(rt, e2eDaemonOptions{
				Store:         st,
				Attestations:  attQ,
				DataDir:       dataDir,
				WorkspacesDir: wsDir,
				Directory:     dir,
				HTTPClient:    httpClient,
				AppViewURL:    bobbin.srv.URL,
				GitHost:       gitRepo.httpSrv.URL,
				JetstreamURL:  js.srv.URL,
				Validator:     val,
				Provider:      llm.NewAnthropicProvider("test-anthropic-key", anthropic.srv.URL, httpClient),
				Configure: func(cfg *config.Config) {
					cfg.Triggers.PlaceholderComment = placeholderEnabled
					cfg.Agent.Provider = config.ProviderAnthropic
					cfg.Agent.Model = "claude-e2e-test"
					cfg.Agent.MaxTurns = 6
					cfg.Agent.MaxTokens = 1024
					cfg.Agent.ResumeSessions = true
				},
			})
		}

		// --- Daemon Run #1 ---
		st1, err := store.Open(context.Background(), dbPath)
		if err != nil {
			rt.Fatalf("open sqlite #1: %v", err)
		}
		attQ1 := tangledclient.NewAttestationQueue(dataDir, time.Now)
		d1, tc1 := buildDaemon(st1, attQ1)

		run1Ctx, run1Cancel := context.WithCancel(context.Background())
		run1Done := make(chan error, 1)
		go func() { run1Done <- d1.Run(run1Ctx) }()

		waitUntil(rt, 5*time.Second, "daemon #1 Jetstream connect", func() bool {
			return len(js.cursors()) >= 1
		})

		// Emit Round-1 PR ticket create event over Jetstream v2. publishTicket
		// always sends the identical commit (rev, CID, rkey, record) so it can
		// be replayed verbatim at a later seq.
		ticketRev := syntax.NewTID(1735689600_001000, 1).String()
		publishTicket := func(seq uint64) {
			js.publishCommit(seq, e2eRepoDID, "create", lex.CollectionTicket, ticketRkey,
				ticketRev, e2eValidCID1, map[string]any{
					"$type":        lex.CollectionTicket,
					"title":        map[string]any{"$type": "org.tangled.markup.markdown#inline", "text": "E2E PR"},
					"body":         map[string]any{"$type": "org.tangled.markup.markdown", "text": "Adds generated feature"},
					"targetBranch": "main",
					"state":        "open",
					"createdAt":    "2026-01-01T00:00:00Z",
				})
		}
		lastSeq := uint64(10)
		publishTicket(lastSeq)

		// Wait until Round-1 comment lands on Knot and SQLite session updates.
		waitUntil(rt, 8*time.Second, "round-1 review completion", func() bool {
			sess, getErr := st1.GetPRSession(context.Background(), ticketURI)
			return getErr == nil && sess.LastReviewedHeadOID == head1OID
		})

		wantPutsR1 := 0
		wantAttestR1 := 1
		if placeholderEnabled {
			wantPutsR1 = 1
			wantAttestR1 = 2
		}
		creates, puts, comments := knot.stats()
		if creates != 1 || puts != wantPutsR1 || len(comments) != 1 {
			rt.Fatalf("after round 1 (placeholder=%v): creates=%d puts=%d len=%d, want 1/%d/1", placeholderEnabled, creates, puts, len(comments), wantPutsR1)
		}
		round1CommentRkey := comments[0].Rkey
		round1CommentBody := extractCommentBody(comments[0].Value)
		// Verify the review ran inside the worktree at checkoutDir.
		if present, missing := anthropic.checkoutObservations(); present == 0 || len(missing) != 0 {
			rt.Fatalf("round 1: checkout %s present on %d LLM requests, missing on %v; want present on all", checkoutDir, present, missing)
		}
		// Verify agent actually read the real generated Git file content.
		reads := anthropic.readOutputs()
		if len(reads) == 0 || !strings.Contains(reads[0], token1) {
			rt.Fatalf("round 1 read_file did not observe real Git token %q; got %v", token1, reads)
		}
		// Verify rendered comment structure & walkthrough toggling.
		commentBody := extractCommentBody(comments[0].Value)
		if !strings.Contains(commentBody, "**Verdict:** Mergeable as-is.") {
			rt.Fatalf("rendered comment missing verdict: %q", commentBody)
		}
		hasWalkthroughSection := strings.Contains(commentBody, "<summary>Walkthrough</summary>")
		if nonTrivialDiff && !hasWalkthroughSection {
			rt.Fatalf("non-trivial diff expected Walkthrough section in comment: %q", commentBody)
		}
		if !nonTrivialDiff && hasWalkthroughSection {
			rt.Fatalf("trivial 1-file diff should omit Walkthrough section, got: %q", commentBody)
		}

		// Verify PDS attestation queue behavior under outage & recovery.
		if pdsOutageRound1 {
			pending, _, pendErr := attQ1.Pending(e2eBotDID)
			if pendErr != nil {
				rt.Fatalf("attQ1.Pending: %v", pendErr)
			}
			if len(pending) != wantAttestR1 {
				rt.Fatalf("expected %d queued attestations during PDS outage, got %d", wantAttestR1, len(pending))
			}
			if got := pds.attestationCount(); got != 0 {
				rt.Fatalf("expected 0 PDS attestations during outage, got %d", got)
			}
			// Recover PDS and drain queued attestations.
			pds.outage.Store(false)
			retried, remaining, _, retryErr := tc1.RetryPendingAttestations(context.Background())
			if retryErr != nil {
				rt.Fatalf("RetryPendingAttestations: %v", retryErr)
			}
			if retried != wantAttestR1 || remaining != 0 {
				rt.Fatalf("RetryPendingAttestations retried=%d remaining=%d, want %d/0", retried, remaining, wantAttestR1)
			}
			pendingAfter, _, afterErr := attQ1.Pending(e2eBotDID)
			if afterErr != nil {
				rt.Fatalf("attQ1.Pending after retry: %v", afterErr)
			}
			if len(pendingAfter) != 0 {
				rt.Fatalf("expected 0 pending attestations after retry, got %d", len(pendingAfter))
			}
			if got := pds.attestationCount(); got != wantAttestR1 {
				rt.Fatalf("expected %d PDS attestations after retry, got %d", wantAttestR1, got)
			}
		} else {
			if got := pds.attestationCount(); got != wantAttestR1 {
				rt.Fatalf("expected %d PDS attestations when healthy, got %d", wantAttestR1, got)
			}
		}

		// Optional Round-2 patch: push real commit #2, update Bobbin, emit patch commit.
		expectedHead := head1OID
		var publishPatch func(seq uint64)
		if hasRound2Patch {
			round2Files := map[string]string{
				fileName: fmt.Sprintf("package demo\n\n// Token2: %s\nfunc Feature() string { return %q }\n", token2, token2),
			}
			head2OID := gitRepo.commitFilesOnBranch(t, "feat/pr", round2Files, "round 2 commit")
			expectedHead = head2OID
			bobbin.prependPatch("3lf4patch0002", baseOID, head2OID)

			lastSeq = 20
			patchRev := syntax.NewTID(1735689600_002000, 1).String()
			publishPatch = func(seq uint64) {
				js.publishCommit(seq, e2eRepoDID, "create", lex.CollectionPatch, "3lf4patch0002",
					patchRev, e2eValidCID2, map[string]any{
						"$type":     lex.CollectionPatch,
						"ticket":    ticketRkey,
						"base":      map[string]any{"oid": baseOID},
						"head":      map[string]any{"oid": head2OID},
						"createdAt": "2026-01-01T00:00:05Z",
					})
			}
			publishPatch(lastSeq)

			waitUntil(rt, 8*time.Second, "round-2 review completion", func() bool {
				sess, getErr := st1.GetPRSession(context.Background(), ticketURI)
				return getErr == nil && sess.LastReviewedHeadOID == head2OID
			})

			wantPutsR2 := 0
			if placeholderEnabled {
				wantPutsR2 = 2
			}
			creates2, puts2, comments2 := knot.stats()
			if creates2 != 2 || puts2 != wantPutsR2 || len(comments2) != 2 {
				rt.Fatalf("after round 2 (placeholder=%v): creates=%d puts=%d len=%d, want 2/%d/2", placeholderEnabled, creates2, puts2, len(comments2), wantPutsR2)
			}
			foundR1Unchanged := false
			for _, c := range comments2 {
				if c.Rkey == round1CommentRkey && extractCommentBody(c.Value) == round1CommentBody {
					foundR1Unchanged = true
				}
			}
			if !foundR1Unchanged {
				rt.Fatalf("round 1 comment %q was modified or missing after round 2", round1CommentRkey)
			}
			reads2 := anthropic.readOutputs()
			if len(reads2) < 2 || !strings.Contains(reads2[len(reads2)-1], token2) {
				rt.Fatalf("round 2 read_file did not observe real Git token2 %q; got %v", token2, reads2)
			}
		}

		// Wait until Jetstream cursor is persisted to SQLite, then stop Daemon #1.
		streamKey := "jetstream-v2-seq:" + js.srv.URL
		waitUntil(rt, 5*time.Second, "SQLite cursor persistence", func() bool {
			cur, curErr := st1.GetCursor(context.Background(), streamKey)
			return curErr == nil && cur.Seq >= lastSeq
		})

		run1Cancel()
		select {
		case runErr := <-run1Done:
			if runErr != nil {
				rt.Fatalf("daemon #1 Run exited with error: %v", runErr)
			}
		case <-time.After(5 * time.Second):
			rt.Fatalf("timed out waiting for daemon #1 graceful shutdown")
		}

		// The worktree observed during the review must be gone afterwards.
		assertPathRemoved(rt, checkoutDir, "PR worktree")
		_ = st1.Close()

		// --- Daemon Run #2 (Restart & Replay Idempotency) ---
		st2, err := store.Open(context.Background(), dbPath)
		if err != nil {
			rt.Fatalf("open sqlite #2: %v", err)
		}
		defer func() { _ = st2.Close() }()
		attQ2 := tangledclient.NewAttestationQueue(dataDir, time.Now)
		d2, _ := buildDaemon(st2, attQ2)

		run2Ctx, run2Cancel := context.WithCancel(context.Background())
		run2Done := make(chan error, 1)
		go func() { run2Done <- d2.Run(run2Ctx) }()

		waitUntil(rt, 5*time.Second, "daemon #2 reconnect with persisted cursor", func() bool {
			return len(js.cursors()) >= 2
		})

		// Re-publish the already-processed commits verbatim (same rev, CID,
		// rkey) at new seqs past the persisted cursor, as a relay would after a
		// reconnect. Daemon #2 must consume them without reviewing again.
		llmRequestsBefore := anthropic.requests()
		replaySeq := lastSeq + 5
		publishTicket(replaySeq)
		if publishPatch != nil {
			replaySeq++
			publishPatch(replaySeq)
		}
		waitUntil(rt, 5*time.Second, "daemon #2 cursor past replayed commits", func() bool {
			cur, curErr := st2.GetCursor(context.Background(), streamKey)
			return curErr == nil && cur.Seq >= replaySeq
		})

		run2Cancel()
		select {
		case runErr := <-run2Done:
			if runErr != nil {
				rt.Fatalf("daemon #2 Run exited with error: %v", runErr)
			}
		case <-time.After(5 * time.Second):
			rt.Fatalf("timed out waiting for daemon #2 graceful shutdown")
		}

		cursors := js.cursors()
		if cursors[1] != lastSeq {
			rt.Fatalf("daemon #2 reconnected with cursor=%d, want persisted seq=%d (all cursors=%v)", cursors[1], lastSeq, cursors)
		}
		// Replay after restart MUST NOT create duplicate comments.
		finalCreates, finalPuts, finalComments := knot.stats()
		wantFinalCreates := 1
		if hasRound2Patch {
			wantFinalCreates = 2
		}
		wantFinalPuts := 0
		if placeholderEnabled {
			wantFinalPuts = wantFinalCreates
		}
		if finalCreates != wantFinalCreates || finalPuts != wantFinalPuts || len(finalComments) != wantFinalCreates {
			rt.Fatalf("after restart replay (placeholder=%v): creates=%d puts=%d len=%d, want %d/%d/%d",
				placeholderEnabled, finalCreates, finalPuts, len(finalComments), wantFinalCreates, wantFinalPuts, wantFinalCreates)
		}
		if got := anthropic.requests(); got != llmRequestsBefore {
			rt.Fatalf("replayed commits triggered %d new LLM requests, want 0", got-llmRequestsBefore)
		}
		sess, err := st2.GetPRSession(context.Background(), ticketURI)
		if err != nil {
			rt.Fatalf("GetPRSession after restart: %v", err)
		}
		if sess.LastReviewedHeadOID != expectedHead {
			rt.Fatalf("LastReviewedHeadOID=%q want %q", sess.LastReviewedHeadOID, expectedHead)
		}
	})
}

func extractCommentBody(val map[string]any) string {
	bodyObj, ok := val["body"].(map[string]any)
	if !ok {
		return ""
	}
	text, _ := bodyObj["text"].(string)
	return text
}
