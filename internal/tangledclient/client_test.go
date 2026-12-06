package tangledclient_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/alyraffauf/thimble/internal/lex"
	"github.com/alyraffauf/thimble/internal/spindle"
	"github.com/alyraffauf/thimble/internal/tangledclient"
	"github.com/bluesky-social/indigo/atproto/identity"
	"github.com/bluesky-social/indigo/atproto/syntax"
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

func TestClientResolvesIdentityAndQueriesBobbin(t *testing.T) {
	const (
		repoDID   = "did:plc:repo11111111111111111111"
		ownerDID  = "did:plc:owner1111111111111111111"
		collabDID = "did:plc:collab111111111111111111"
		otherDID  = "did:plc:other1111111111111111111"
	)

	mux := http.NewServeMux()
	mux.HandleFunc("/xrpc/org.tangled.track.getTicketView", func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("uri"); got != "at://"+repoDID+"/org.tangled.track.ticket/rkey1" {
			t.Errorf("unexpected ticket uri = %q", got)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"uri": "at://" + repoDID + "/org.tangled.track.ticket/rkey1",
			"cid": "bafyreicid1",
			"repo": map[string]any{
				"did":  repoDID,
				"uri":  "at://" + repoDID + "/org.tangled.repo.manifest/self",
				"slug": "thimble",
				"owner": map[string]any{
					"did":    ownerDID,
					"handle": "alice.example.com",
				},
			},
			"author": map[string]any{
				"did":    "did:plc:author111111111111111111",
				"handle": "bob.example.com",
			},
			"title": map[string]any{
				"$type": "org.tangled.markup.markdown#inline",
				"text":  "Add reviewer daemon",
			},
			"state":        "open",
			"targetBranch": "main",
			"createdAt":    "2026-12-04T20:00:00Z",
		})
	})

	mux.HandleFunc("/xrpc/org.tangled.temp.review.listPatches", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"total": 4,
			"items": []map[string]any{
				{
					"uri": "at://" + repoDID + "/org.tangled.review.patch/bafypatch1",
					"cid": "bafypatch1",
					"value": map[string]any{
						"$type":     "org.tangled.review.patch",
						"ticket":    "rkey1",
						"base":      map[string]any{"oid": "0123456789abcdef0123456789abcdef01234567"},
						"head":      map[string]any{"oid": "fedcba9876543210fedcba9876543210fedcba98"},
						"createdAt": "2026-12-04T20:01:00Z",
					},
				},
			},
		})
	})

	mux.HandleFunc("/xrpc/org.tangled.repo.listCollaborators", func(w http.ResponseWriter, r *http.Request) {
		cursor := r.URL.Query().Get("cursor")
		if r.URL.Query().Get("subject") == "did:plc:loop11111111111111111111" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items":  []map[string]any{},
				"cursor": "stuck-cursor",
			})
			return
		}
		if cursor == "" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{
						"subject":        collabDID,
						"addedBy":        ownerDID,
						"createdAt":      "2026-12-04T19:00:00Z",
						"effectiveSince": "2026-12-04T19:00:00Z",
					},
				},
				"cursor": "next-page-should-not-be-needed-for-match",
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": []map[string]any{}})
	})

	mux.HandleFunc("/xrpc/org.tangled.repo.listRecordVersions", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("uri") {
		case "at://" + repoDID + "/org.tangled.feed.comment/nullver":
			_, _ = w.Write([]byte(`{"uri":"at://` + repoDID + `/org.tangled.feed.comment/nullver","versions":[null]}`))
		case "at://" + repoDID + "/org.tangled.feed.comment/goodver":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"uri": "at://" + repoDID + "/org.tangled.feed.comment/goodver",
				"versions": []map[string]any{
					{
						"changeId":  "c1",
						"cid":       validTestCID,
						"createdAt": "2026-12-04T20:00:00Z",
						"editor":    collabDID,
					},
				},
			})
		}
	})

	mux.HandleFunc("/xrpc/org.tangled.temp.repo.getRepoByName", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("name") == "mismatched" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"uri": "at://" + repoDID + "/" + lex.CollectionRepoManifest + "/self",
				"value": map[string]any{
					"$type": lex.CollectionRepoManifest,
					"declaration": map[string]any{
						"owner": otherDID,
						"name":  "mismatched",
					},
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"uri": "at://not-a-did/" + lex.CollectionRepoManifest + "/self",
			"value": map[string]any{
				"$type": lex.CollectionRepoManifest,
			},
		})
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	aliceID := &identity.Identity{
		DID:    syntax.DID(ownerDID),
		Handle: syntax.Handle("alice.example.com"),
	}
	dir := &fakeDirectory{
		byHandle: map[string]*identity.Identity{"alice.example.com": aliceID},
		byDID:    map[string]*identity.Identity{ownerDID: aliceID},
	}

	cli, err := tangledclient.New(tangledclient.Options{
		AppViewURL:            srv.URL,
		HTTPClient:            srv.Client(),
		Directory:             dir,
		AllowInsecureLoopback: true,
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	ctx := context.Background()
	did, handle, err := cli.ResolveAccount(ctx, "@alice.example.com")
	if err != nil {
		t.Fatalf("ResolveAccount() error = %v", err)
	}
	if did != ownerDID || handle != "alice.example.com" {
		t.Fatalf("ResolveAccount() = (%q, %q)", did, handle)
	}

	view, err := cli.GetTicketView(ctx, "at://"+repoDID+"/org.tangled.track.ticket/rkey1")
	if err != nil {
		t.Fatalf("GetTicketView() error = %v", err)
	}
	if view.Author.Did != "did:plc:author111111111111111111" || view.Repo.Slug != "thimble" {
		t.Fatalf("unexpected ticket view: author=%q repo=%q", view.Author.Did, view.Repo.Slug)
	}

	patches, err := cli.ListPatches(ctx, "at://"+repoDID+"/org.tangled.track.ticket/rkey1", 10)
	if err != nil {
		t.Fatalf("ListPatches() error = %v", err)
	}
	if !patches.HasTotal || patches.Total != 4 || len(patches.Items) != 1 || patches.Items[0].Patch.Head.Oid != "fedcba9876543210fedcba9876543210fedcba98" {
		t.Fatalf("unexpected patches: %+v", patches)
	}

	ok, err := cli.IsCollaborator(ctx, repoDID, collabDID)
	if err != nil || !ok {
		t.Fatalf("IsCollaborator(match) = (%v, %v), want (true, nil)", ok, err)
	}
	ok, err = cli.IsCollaborator(ctx, repoDID, otherDID)
	if err != nil || ok {
		t.Fatalf("IsCollaborator(non-match) = (%v, %v), want (false, nil)", ok, err)
	}
	if _, err := cli.IsCollaborator(ctx, "did:plc:loop11111111111111111111", otherDID); err == nil || !strings.Contains(err.Error(), "repeated cursor") {
		t.Fatalf("IsCollaborator(repeated cursor) err = %v, want repeated cursor error", err)
	}

	// Null version entry must error cleanly instead of panicking.
	if _, _, err := cli.GetRecordEditor(ctx, "at://"+repoDID+"/org.tangled.feed.comment/nullver", false); err == nil {
		t.Fatal("expected null version entry to fail")
	}
	editor, cid, err := cli.GetRecordEditor(ctx, "at://"+repoDID+"/org.tangled.feed.comment/goodver", false)
	if err != nil || editor != collabDID || cid != validTestCID {
		t.Fatalf("GetRecordEditor(good) = (%q, %q, %v)", editor, cid, err)
	}

	// Mismatched owner or non-DID repo lookup must be rejected.
	if _, err := cli.GetRepoByName(ctx, ownerDID, "mismatched"); err == nil || !strings.Contains(err.Error(), "returned owner") {
		t.Fatalf("expected owner mismatch error, got %v", err)
	}
	if _, err := cli.GetRepoByName(ctx, ownerDID, "bad-authority"); err == nil {
		t.Fatal("expected non-DID authority to be rejected")
	}
}

func TestPipelineStatusPrecedenceIsOrderIndependent(t *testing.T) {
	const repoDID = "did:plc:repo11111111111111111111"

	var workflows []spindle.Workflow
	spindleSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"pipelines": []spindle.Pipeline{
				{ID: "p1", Repo: repoDID, Workflows: workflows},
			},
			"total": 1,
		})
	}))
	defer spindleSrv.Close()

	bobbinSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"uri": "at://" + repoDID + "/" + lex.CollectionRepoManifest + "/self",
			"value": map[string]any{
				"$type":   lex.CollectionRepoManifest,
				"spindle": spindleSrv.URL,
				"declaration": map[string]any{
					"owner": "did:plc:owner1111111111111111111",
					"name":  "widget",
				},
			},
		})
	}))
	defer bobbinSrv.Close()

	cli, err := tangledclient.New(tangledclient.Options{
		AppViewURL:            bobbinSrv.URL,
		HTTPClient:            bobbinSrv.Client(),
		AllowInsecureLoopback: true,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// Cancelled before failed must still yield "failed".
	workflows = []spindle.Workflow{
		{Name: "a", Status: "cancelled"},
		{Name: "b", Status: "failed"},
	}
	st1, err := cli.PipelineStatus(context.Background(), repoDID)
	if err != nil || st1.Status != "failed" {
		t.Fatalf("PipelineStatus(cancelled, failed) = (%+v, %v), want failed", st1, err)
	}

	// Failed before cancelled also yields "failed".
	workflows = []spindle.Workflow{
		{Name: "b", Status: "failed"},
		{Name: "a", Status: "cancelled"},
	}
	st2, err := cli.PipelineStatus(context.Background(), repoDID)
	if err != nil || st2.Status != "failed" {
		t.Fatalf("PipelineStatus(failed, cancelled) = (%+v, %v), want failed", st2, err)
	}
}
