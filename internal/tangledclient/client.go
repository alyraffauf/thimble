package tangledclient

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/alyraffauf/thimble/internal/atpauth"
	"github.com/alyraffauf/thimble/internal/lex"
	"github.com/alyraffauf/thimble/internal/lex/tangled"
	comatproto "github.com/bluesky-social/indigo/api/atproto"
	"github.com/bluesky-social/indigo/atproto/atclient"
	"github.com/bluesky-social/indigo/atproto/identity"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/bluesky-social/indigo/xrpc"
)

// RepoMeta describes a Tangled repository resolved via Bobbin or a knot manifest.
type RepoMeta struct {
	URI            string
	CID            string
	RepoDID        string
	OwnerDID       string
	OwnerHandle    string
	Slug           string
	Name           string
	KnotHost       string
	Spindle        string
	Description    string
	Website        string
	Topics         []string
	DefaultBranch  string
	Visibility     string
	DeclarationURI string
	CreatedAt      string
}

// PatchInfo pairs a validated org.tangled.review.patch record with its AT-URI and CID.
type PatchInfo struct {
	URI   string
	CID   string
	Patch *tangled.ReviewPatch
}

// CommentInfo describes a resolved comment on a PR ticket.
type CommentInfo struct {
	URI       string `json:"uri"`
	CID       string `json:"cid"`
	EditorDID string `json:"editorDid,omitempty"`
	Body      string `json:"body"`
	CreatedAt string `json:"createdAt"`
}

// Client talks to Tangled's Bobbin AppView, repository knots, CI spindles,
// and ATProto identity directories / PDS hosts using bluesky-social/indigo.
type Client struct {
	httpClient   *http.Client
	xrpcClient   *xrpc.Client
	apiClient    *atclient.APIClient
	directory    identity.Directory
	validator    *lex.Validator
	auth         *atpauth.SessionManager
	attestations *atpauth.AttestationQueue
	now          func() time.Time
}

// Options configures a Client.
type Options struct {
	AppViewURL   string
	HTTPClient   *http.Client
	Directory    identity.Directory
	Validator    *lex.Validator
	Auth         *atpauth.SessionManager
	Attestations *atpauth.AttestationQueue
	Now          func() time.Time
}

// New creates a Tangled XRPC, knot, spindle, and ATProto identity client.
func New(opts Options) (*Client, error) {
	appViewURL := cmp.Or(strings.TrimRight(strings.TrimSpace(opts.AppViewURL), "/"), "https://api.tangled.org")
	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	dir := opts.Directory
	if dir == nil {
		dir = identity.DefaultDirectory()
	}
	val := opts.Validator
	if val == nil {
		var err error
		val, err = lex.NewValidator()
		if err != nil {
			return nil, fmt.Errorf("init lexicon validator: %w", err)
		}
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	return &Client{
		httpClient:   httpClient,
		xrpcClient:   &xrpc.Client{Host: appViewURL, Client: httpClient},
		apiClient:    &atclient.APIClient{Host: appViewURL, Client: httpClient},
		directory:    dir,
		validator:    val,
		auth:         opts.Auth,
		attestations: opts.Attestations,
		now:          nowFn,
	}, nil
}

// ResolveAccount resolves an ATProto handle or DID to its canonical DID and handle.
func (c *Client) ResolveAccount(ctx context.Context, raw string) (did string, handle string, err error) {
	clean := strings.TrimPrefix(strings.TrimSpace(raw), "@")
	if clean == "" {
		return "", "", errors.New("empty account identifier")
	}

	atid, err := syntax.ParseAtIdentifier(clean)
	if err != nil {
		return "", "", fmt.Errorf("parse at-identifier %q: %w", raw, err)
	}
	ident, err := c.directory.Lookup(ctx, atid)
	if err != nil {
		return "", "", fmt.Errorf("lookup identity %q: %w", raw, err)
	}
	if !ident.Handle.IsInvalidHandle() {
		handle = ident.Handle.String()
	}
	return ident.DID.String(), handle, nil
}

// ResolveRepoRef resolves a repository specified as a repo DID ("did:...") or
// "owner/repo" (with owner as DID or handle).
func (c *Client) ResolveRepoRef(ctx context.Context, raw string) (RepoMeta, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return RepoMeta{}, errors.New("repository identifier must not be empty")
	}
	if ownerRef, repoName, ok := strings.Cut(trimmed, "/"); ok {
		ownerRef = strings.TrimSpace(ownerRef)
		repoName = strings.TrimSpace(repoName)
		if ownerRef == "" || repoName == "" {
			return RepoMeta{}, fmt.Errorf("repository %q must be a repo DID or owner/repo", raw)
		}
		ownerDID, ownerHandle, err := c.ResolveAccount(ctx, ownerRef)
		if err != nil {
			return RepoMeta{}, fmt.Errorf("resolve repository owner %q: %w", ownerRef, err)
		}
		meta, err := c.GetRepoByName(ctx, ownerDID, repoName)
		if err != nil {
			return RepoMeta{}, err
		}
		if meta.OwnerHandle == "" {
			meta.OwnerHandle = ownerHandle
		}
		return meta, nil
	}
	if strings.HasPrefix(trimmed, "did:") {
		if _, err := syntax.ParseDID(trimmed); err != nil {
			return RepoMeta{}, fmt.Errorf("invalid repository DID %q: %w", trimmed, err)
		}
		meta, err := c.GetRepoByDID(ctx, trimmed)
		if err == nil {
			return meta, nil
		}
		return c.GetRepoManifest(ctx, trimmed)
	}
	return RepoMeta{}, fmt.Errorf("repository %q must be a repo DID or owner/repo", raw)
}

// GetRepoByName resolves a repository's DID and manifest from an owner DID and slug.
func (c *Client) GetRepoByName(ctx context.Context, ownerDID, name string) (RepoMeta, error) {
	var raw wireRepo
	params := map[string]any{"owner": ownerDID, "name": name}
	if err := c.apiClient.Get(ctx, syntax.NSID("org.tangled.temp.repo.getRepoByName"), params, &raw); err != nil {
		return RepoMeta{}, fmt.Errorf("getRepoByName %s/%s: %w", ownerDID, name, err)
	}
	return decodeWireRepo(raw, ownerDID, name)
}

// GetRepoByDID resolves a repository's full metadata by its repository DID.
func (c *Client) GetRepoByDID(ctx context.Context, repoDID string) (RepoMeta, error) {
	var raw wireRepo
	params := map[string]any{"repoDid": repoDID}
	if err := c.apiClient.Get(ctx, syntax.NSID("org.tangled.repo.getRepoByRepoDid"), params, &raw); err != nil {
		return RepoMeta{}, fmt.Errorf("getRepoByRepoDid %s: %w", repoDID, err)
	}
	return decodeWireRepo(raw, "", "")
}

// GetRepoManifest fetches a repository's org.tangled.repo.manifest/self record
// via Bobbin (falling back to the repo's DID document knot/PDS endpoint).
func (c *Client) GetRepoManifest(ctx context.Context, repoDID string) (RepoMeta, error) {
	out, err := c.getRecord(ctx, lex.CollectionRepoManifest, repoDID, "self")
	if err != nil {
		return RepoMeta{}, fmt.Errorf("get repo manifest %s: %w", repoDID, err)
	}
	manifest, ok := out.Value.Val.(*tangled.RepoManifest)
	if !ok || manifest == nil || manifest.Declaration == nil {
		return RepoMeta{}, fmt.Errorf("unexpected manifest record type %T for %s", out.Value.Val, repoDID)
	}
	decl := manifest.Declaration
	slug := repoSlug(decl.Name)
	return RepoMeta{
		URI:            out.Uri,
		CID:            derefString(out.Cid),
		RepoDID:        repoDID,
		OwnerDID:       decl.Owner,
		Name:           decl.Name,
		Slug:           slug,
		Description:    derefString(manifest.Description),
		Spindle:        derefString(manifest.Spindle),
		Visibility:     derefString(manifest.Visibility),
		DeclarationURI: declarationURI(decl.Owner, slug),
		CreatedAt:      manifest.CreatedAt,
	}, nil
}

// VerifyRepositoryClaim checks on the repository owner's PDS that the
// org.tangled.repo.declaration record points back to meta.RepoDID.
func (c *Client) VerifyRepositoryClaim(ctx context.Context, meta RepoMeta) error {
	if meta.OwnerDID == "" || meta.Slug == "" || meta.RepoDID == "" {
		return errors.New("repository metadata incomplete for declaration verification")
	}
	ownerDID, err := syntax.ParseDID(meta.OwnerDID)
	if err != nil {
		return fmt.Errorf("parse owner DID %q: %w", meta.OwnerDID, err)
	}
	ident, err := c.directory.LookupDID(ctx, ownerDID)
	if err != nil {
		return fmt.Errorf("resolve owner DID %s: %w", meta.OwnerDID, err)
	}
	pdsHost := strings.TrimRight(ident.PDSEndpoint(), "/")
	if pdsHost == "" {
		return fmt.Errorf("owner DID %s has no PDS endpoint", meta.OwnerDID)
	}

	pdsClient := &atclient.APIClient{Host: pdsHost, Client: c.httpClient}
	var rec struct {
		Value json.RawMessage `json:"value"`
	}
	params := map[string]any{
		"repo":       meta.OwnerDID,
		"collection": lex.CollectionRepoDeclaration,
		"rkey":       strings.ToLower(meta.Slug),
	}
	if err := pdsClient.Get(ctx, syntax.NSID("com.atproto.repo.getRecord"), params, &rec); err != nil {
		return fmt.Errorf("verify repository declaration on %s: %w", pdsHost, err)
	}
	var decl struct {
		Repo string `json:"repo"`
	}
	if err := json.Unmarshal(rec.Value, &decl); err != nil {
		return fmt.Errorf("decode repository declaration: %w", err)
	}
	if decl.Repo != meta.RepoDID {
		return fmt.Errorf("owner declaration points to %q, expected %q", decl.Repo, meta.RepoDID)
	}
	return nil
}

func (c *Client) knotXRPCClient(ctx context.Context, repoDID string) (*xrpc.Client, error) {
	endpoint, err := c.resolveRepoKnotEndpoint(ctx, repoDID)
	if err != nil {
		return nil, err
	}
	return &xrpc.Client{Host: endpoint, Client: c.httpClient}, nil
}

// queryWithKnotFallback runs query against Bobbin and retries it against
// repoDID's knot on failure. If no knot resolves, Bobbin's error is returned.
func queryWithKnotFallback[T any](ctx context.Context, c *Client, repoDID string, query func(*xrpc.Client) (T, error)) (T, error) {
	out, err := query(c.xrpcClient)
	if err == nil {
		return out, nil
	}
	knotClient, kerr := c.knotXRPCClient(ctx, repoDID)
	if kerr != nil {
		return out, err
	}
	out, err = query(knotClient)
	if err != nil {
		return out, fmt.Errorf("from knot: %w", err)
	}
	return out, nil
}

// getRecord fetches a record via Bobbin (falling back to the repo's knot) and
// rejects responses without a value.
func (c *Client) getRecord(ctx context.Context, collection, repoDID, rkey string) (*comatproto.RepoGetRecord_Output, error) {
	out, err := queryWithKnotFallback(ctx, c, repoDID, func(xc *xrpc.Client) (*comatproto.RepoGetRecord_Output, error) {
		return comatproto.RepoGetRecord(ctx, xc, "", collection, repoDID, rkey)
	})
	if err != nil {
		return nil, err
	}
	if out.Value == nil {
		return nil, errors.New("record has empty value")
	}
	return out, nil
}

func (c *Client) resolveRepoKnotEndpoint(ctx context.Context, repoDID string) (string, error) {
	parsed, err := syntax.ParseDID(repoDID)
	if err != nil {
		return "", err
	}
	ident, err := c.directory.LookupDID(ctx, parsed)
	if err != nil {
		return "", err
	}
	if svc, ok := ident.Services["tangled_knot"]; ok && svc.URL != "" {
		return strings.TrimRight(svc.URL, "/"), nil
	}
	if pds := ident.PDSEndpoint(); pds != "" {
		return strings.TrimRight(pds, "/"), nil
	}
	return "", fmt.Errorf("no knot or pds endpoint in DID document for %s", repoDID)
}

type wireRepo struct {
	URI           string `json:"uri"`
	CID           string `json:"cid"`
	Knot          string `json:"knot"`
	DefaultBranch string `json:"defaultBranch"`
	Git           *struct {
		DefaultBranch string `json:"defaultBranch"`
	} `json:"git"`
	Value struct {
		Type        string `json:"$type"`
		Declaration struct {
			Owner string `json:"owner"`
			Name  string `json:"name"`
		} `json:"declaration"`
		Description *string  `json:"description"`
		Website     *string  `json:"website"`
		Spindle     *string  `json:"spindle"`
		Visibility  *string  `json:"visibility"`
		Topics      []string `json:"topics"`
		CreatedAt   string   `json:"createdAt"`
	} `json:"value"`
}

func decodeWireRepo(raw wireRepo, fallbackOwner, fallbackName string) (RepoMeta, error) {
	uri, err := syntax.ParseATURI(raw.URI)
	if err != nil {
		return RepoMeta{}, fmt.Errorf("parse repo uri %q: %w", raw.URI, err)
	}
	ownerDID := cmp.Or(raw.Value.Declaration.Owner, fallbackOwner)
	name := cmp.Or(raw.Value.Declaration.Name, fallbackName)
	slug := repoSlug(name)
	defaultBranch := raw.DefaultBranch
	if raw.Git != nil && raw.Git.DefaultBranch != "" {
		defaultBranch = raw.Git.DefaultBranch
	}
	return RepoMeta{
		URI:            raw.URI,
		CID:            raw.CID,
		RepoDID:        uri.Authority().String(),
		OwnerDID:       ownerDID,
		Name:           name,
		Slug:           slug,
		KnotHost:       raw.Knot,
		DefaultBranch:  defaultBranch,
		Description:    derefString(raw.Value.Description),
		Website:        derefString(raw.Value.Website),
		Spindle:        derefString(raw.Value.Spindle),
		Visibility:     derefString(raw.Value.Visibility),
		Topics:         raw.Value.Topics,
		DeclarationURI: declarationURI(ownerDID, slug),
		CreatedAt:      raw.Value.CreatedAt,
	}, nil
}

func repoSlug(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

// declarationURI returns the owner's org.tangled.repo.declaration AT-URI, or
// "" when either part is unknown so writes refuse unverifiable repositories.
func declarationURI(ownerDID, slug string) string {
	if ownerDID == "" || slug == "" {
		return ""
	}
	return "at://" + ownerDID + "/" + lex.CollectionRepoDeclaration + "/" + slug
}

func derefString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
