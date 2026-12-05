package tangledclient_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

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
	mux := http.NewServeMux()
	mux.HandleFunc("/xrpc/org.tangled.track.getTicketView", func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("uri"); got != "at://did:plc:repo1/org.tangled.track.ticket/rkey1" {
			t.Errorf("unexpected ticket uri = %q", got)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"uri": "at://did:plc:repo1/org.tangled.track.ticket/rkey1",
			"cid": "bafyreicid1",
			"repo": map[string]any{
				"did":  "did:plc:repo1",
				"uri":  "at://did:plc:repo1/org.tangled.repo.manifest/self",
				"slug": "thimble",
				"owner": map[string]any{
					"did":    "did:plc:owner1",
					"handle": "alice.example.com",
				},
			},
			"author": map[string]any{
				"did":    "did:plc:author1",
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

	mux.HandleFunc("/xrpc/org.tangled.temp.review.listPatches", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"items": []map[string]any{
				{
					"uri": "at://did:plc:repo1/org.tangled.review.patch/bafypatch1",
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
		_ = json.NewEncoder(w).Encode(map[string]any{
			"items": []map[string]any{
				{
					"subject":        "did:plc:collab1",
					"addedBy":        "did:plc:owner1",
					"createdAt":      "2026-12-04T19:00:00Z",
					"effectiveSince": "2026-12-04T19:00:00Z",
				},
			},
		})
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	aliceID := &identity.Identity{
		DID:    syntax.DID("did:plc:owner1"),
		Handle: syntax.Handle("alice.example.com"),
	}
	dir := &fakeDirectory{
		byHandle: map[string]*identity.Identity{"alice.example.com": aliceID},
		byDID:    map[string]*identity.Identity{"did:plc:owner1": aliceID},
	}

	cli, err := tangledclient.New(tangledclient.Options{
		AppViewURL: srv.URL,
		HTTPClient: srv.Client(),
		Directory:  dir,
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	ctx := context.Background()
	did, handle, err := cli.ResolveAccount(ctx, "@alice.example.com")
	if err != nil {
		t.Fatalf("ResolveAccount() error = %v", err)
	}
	if did != "did:plc:owner1" || handle != "alice.example.com" {
		t.Fatalf("ResolveAccount() = (%q, %q)", did, handle)
	}

	view, err := cli.GetTicketView(ctx, "at://did:plc:repo1/org.tangled.track.ticket/rkey1")
	if err != nil {
		t.Fatalf("GetTicketView() error = %v", err)
	}
	if view.Author.Did != "did:plc:author1" || view.Repo.Slug != "thimble" {
		t.Fatalf("unexpected ticket view: author=%q repo=%q", view.Author.Did, view.Repo.Slug)
	}

	patches, err := cli.ListPatches(ctx, "at://did:plc:repo1/org.tangled.track.ticket/rkey1", 10)
	if err != nil {
		t.Fatalf("ListPatches() error = %v", err)
	}
	if len(patches) != 1 || patches[0].Patch.Head.Oid != "fedcba9876543210fedcba9876543210fedcba98" {
		t.Fatalf("unexpected patches: %+v", patches)
	}

	collabs, err := cli.ListCollaborators(ctx, "did:plc:repo1")
	if err != nil {
		t.Fatalf("ListCollaborators() error = %v", err)
	}
	if _, ok := collabs["did:plc:collab1"]; !ok {
		t.Fatalf("expected did:plc:collab1 in %v", collabs)
	}
}
