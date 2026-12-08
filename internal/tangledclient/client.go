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

	comatproto "github.com/bluesky-social/indigo/api/atproto"
	"github.com/bluesky-social/indigo/atproto/atclient"
	"github.com/bluesky-social/indigo/atproto/identity"
	"github.com/bluesky-social/indigo/atproto/syntax"

	"github.com/alyraffauf/thimble/internal/atpauth"
	"github.com/alyraffauf/thimble/internal/atpref"
	"github.com/alyraffauf/thimble/internal/knot"
	"github.com/alyraffauf/thimble/internal/lex"
	"github.com/alyraffauf/thimble/internal/lex/tangled"
	"github.com/alyraffauf/thimble/internal/netpolicy"
	"github.com/alyraffauf/thimble/internal/spindle"
	"github.com/alyraffauf/thimble/internal/xrpcclient"
)

const defaultMaxJSONResponseBytes int64 = 16 << 20

// ErrResponseTooLarge indicates an XRPC JSON response exceeded the configured byte ceiling.
var ErrResponseTooLarge = xrpcclient.ErrResponseTooLarge

// ErrResponseDecode indicates an XRPC 2xx response body was not exactly one
// valid JSON value (malformed, truncated syntax, or trailing data).
var ErrResponseDecode = xrpcclient.ErrResponseDecode

// ErrDestinationBlocked indicates a DID-selected endpoint (owner PDS or
// repository knot) was refused by the outbound network policy.
var ErrDestinationBlocked = netpolicy.ErrDestinationBlocked

// RepoMeta describes a Tangled repository resolved via Bobbin or a knot manifest.
type RepoMeta struct {
	URI            string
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

// PatchInfo pairs a validated org.tangled.review.patch record with its AT-URI.
type PatchInfo struct {
	URI   string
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
//
// The operator-configured AppView (apiClient) may be private or self-hosted.
// Hosts selected by DID documents (owner PDS, repository knot) go through
// didHTTPClient instead: HTTPS only, public IPs only, no proxy, no redirects.
type Client struct {
	rawHTTPClient         *http.Client
	didHTTPClient         *http.Client
	apiClient             *xrpcclient.Client
	maxResponseBytes      int64
	directory             identity.Directory
	validator             *lex.Validator
	auth                  *atpauth.SessionManager
	attestations          *AttestationQueue
	now                   func() time.Time
	allowInsecureLoopback bool
	reconcileTimeout      time.Duration
	reconcilePoll         time.Duration
}

// Options configures a Client.
type Options struct {
	AppViewURL       string
	HTTPClient       *http.Client
	Directory        identity.Directory
	Validator        *lex.Validator
	Auth             *atpauth.SessionManager
	Attestations     *AttestationQueue
	Now              func() time.Time
	MaxResponseBytes int64
	// AllowInsecureLoopback lets DID-selected endpoints (owner PDS, knot,
	// spindle) use http:// loopback URLs and private addresses. It exists for
	// tests and local development against loopback fakes and must stay false
	// in production.
	AllowInsecureLoopback bool
}

// New creates a Tangled XRPC, knot, spindle, and ATProto identity client.
func New(opts Options) (*Client, error) {
	appViewURL := cmp.Or(strings.TrimRight(strings.TrimSpace(opts.AppViewURL), "/"), "https://api.tangled.org")
	rawHTTP := opts.HTTPClient
	if rawHTTP == nil {
		rawHTTP = &http.Client{Timeout: 30 * time.Second}
	}
	maxBytes := opts.MaxResponseBytes
	if maxBytes <= 0 {
		maxBytes = defaultMaxJSONResponseBytes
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
		rawHTTPClient:         rawHTTP,
		didHTTPClient:         netpolicy.NewHTTPClient(rawHTTP, opts.AllowInsecureLoopback),
		apiClient:             &xrpcclient.Client{Host: appViewURL, HTTP: rawHTTP, MaxResponseBytes: maxBytes},
		maxResponseBytes:      maxBytes,
		directory:             dir,
		validator:             val,
		auth:                  opts.Auth,
		attestations:          opts.Attestations,
		now:                   nowFn,
		allowInsecureLoopback: opts.AllowInsecureLoopback,
		reconcileTimeout:      reconcileWriteTimeout,
		reconcilePoll:         reconcilePollInterval,
	}, nil
}

// didEndpointClient returns a strict XRPC client for a host taken from a DID
// document, enforcing the DID-selected destination policy.
func (c *Client) didEndpointClient(endpoint string) (*xrpcclient.Client, error) {
	host, err := netpolicy.CheckEndpoint(endpoint, c.allowInsecureLoopback)
	if err != nil {
		return nil, err
	}
	return &xrpcclient.Client{Host: host, HTTP: c.didHTTPClient, MaxResponseBytes: c.maxResponseBytes}, nil
}

// knotOptions configures knot clients for DID-selected knot endpoints; the
// knot package applies the HTTPS, public-IP, and no-redirect policy for both
// knot.New and knot.NewPublic unless AllowInsecureLoopback is set.
func (c *Client) knotOptions() knot.Options {
	return knot.Options{
		HTTPClient:            c.rawHTTPClient,
		AllowInsecureLoopback: c.allowInsecureLoopback,
	}
}

func (c *Client) spindleOptions() spindle.Options {
	return spindle.Options{
		HTTPClient:               c.rawHTTPClient,
		AllowPrivateDestinations: c.allowInsecureLoopback,
	}
}

// ResolveAccount resolves an ATProto handle or DID to its canonical DID and handle.
func (c *Client) ResolveAccount(ctx context.Context, raw string) (did, handle string, err error) {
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

// resolveRepoRef resolves a repository specified as a repo DID ("did:...") or
// "owner/repo" (with owner as DID or handle).
func (c *Client) resolveRepoRef(ctx context.Context, raw string) (RepoMeta, error) {
	ref, err := atpref.ParseRepoRef(raw)
	if err != nil {
		return RepoMeta{}, err
	}
	if ref.IsDID() {
		meta, getErr := c.getRepoByDID(ctx, ref.DID)
		if getErr == nil {
			return meta, nil
		}
		if ctx.Err() != nil {
			return RepoMeta{}, getErr
		}
		manifest, merr := c.GetRepoManifest(ctx, ref.DID)
		if merr != nil {
			return RepoMeta{}, errors.Join(getErr, merr)
		}
		return manifest, nil
	}
	ownerDID, ownerHandle, err := c.ResolveAccount(ctx, ref.Owner)
	if err != nil {
		return RepoMeta{}, fmt.Errorf("resolve repository owner %q: %w", ref.Owner, err)
	}
	meta, err := c.GetRepoByName(ctx, ownerDID, ref.Slug)
	if err != nil {
		return RepoMeta{}, err
	}
	if meta.OwnerHandle == "" {
		meta.OwnerHandle = ownerHandle
	}
	return meta, nil
}

// GetRepoByName resolves a repository's DID and manifest from an owner DID and slug.
func (c *Client) GetRepoByName(ctx context.Context, ownerDID, name string) (RepoMeta, error) {
	var raw wireRepo
	params := map[string]any{"owner": ownerDID, "name": name}
	if err := c.apiClient.Get(ctx, syntax.NSID("org.tangled.temp.repo.getRepoByName"), params, &raw); err != nil {
		return RepoMeta{}, fmt.Errorf("getRepoByName %s/%s: %w", ownerDID, name, err)
	}
	return decodeWireRepo(raw, "", ownerDID, name)
}

// getRepoByDID resolves a repository's full metadata by its repository DID.
func (c *Client) getRepoByDID(ctx context.Context, repoDID string) (RepoMeta, error) {
	var raw wireRepo
	params := map[string]any{"repoDid": repoDID}
	if err := c.apiClient.Get(ctx, syntax.NSID("org.tangled.repo.getRepoByRepoDid"), params, &raw); err != nil {
		return RepoMeta{}, fmt.Errorf("getRepoByRepoDid %s: %w", repoDID, err)
	}
	return decodeWireRepo(raw, repoDID, "", "")
}

// GetRepoManifest fetches a repository's org.tangled.repo.manifest/self record
// via Bobbin (falling back to the repo's DID document knot/PDS endpoint).
func (c *Client) GetRepoManifest(ctx context.Context, repoDID string) (RepoMeta, error) {
	if _, err := syntax.ParseDID(repoDID); err != nil {
		return RepoMeta{}, fmt.Errorf("invalid repo DID %q: %w", repoDID, err)
	}
	out, err := c.getRecord(ctx, lex.CollectionRepoManifest, repoDID, "self")
	if err != nil {
		return RepoMeta{}, fmt.Errorf("get repo manifest %s: %w", repoDID, err)
	}
	parsedURI, err := atpref.ParseATURIWithCollection(out.Uri, lex.CollectionRepoManifest)
	if err != nil {
		return RepoMeta{}, fmt.Errorf("manifest returned invalid URI %q: %w", out.Uri, err)
	}
	if parsedURI.Authority != repoDID || parsedURI.RKey != "self" {
		return RepoMeta{}, fmt.Errorf("manifest returned unexpected URI %q for repo %s", out.Uri, repoDID)
	}
	manifest, ok := out.Value.Val.(*tangled.RepoManifest)
	if !ok || manifest == nil || manifest.Declaration == nil {
		return RepoMeta{}, fmt.Errorf("unexpected manifest record type %T for %s", out.Value.Val, repoDID)
	}
	decl := manifest.Declaration
	slug := repoSlug(decl.Name)
	return RepoMeta{
		URI:            out.Uri,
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

// verifyRepositoryClaim checks on the repository owner's PDS that the
// org.tangled.repo.declaration record points back to meta.RepoDID.
func (c *Client) verifyRepositoryClaim(ctx context.Context, meta RepoMeta) error {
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

	pdsClient, err := c.didEndpointClient(pdsHost)
	if err != nil {
		return fmt.Errorf("owner DID %s PDS endpoint: %w", meta.OwnerDID, err)
	}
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
	// Decode through a map so only the exact "repo" key counts; struct
	// decoding would also bind case-insensitive aliases such as "REPO".
	var decl map[string]json.RawMessage
	var repo string
	if err := json.Unmarshal(rec.Value, &decl); err != nil {
		return fmt.Errorf("decode repository declaration: %w", err)
	}
	if raw, ok := decl["repo"]; ok {
		if err := json.Unmarshal(raw, &repo); err != nil {
			return fmt.Errorf("decode repository declaration repo: %w", err)
		}
	}
	if repo != meta.RepoDID {
		return fmt.Errorf("owner declaration points to %q, expected %q", repo, meta.RepoDID)
	}
	return nil
}

func (c *Client) knotAPIClient(ctx context.Context, repoDID string) (*xrpcclient.Client, error) {
	endpoint, err := c.resolveRepoReadEndpoint(ctx, repoDID)
	if err != nil {
		return nil, err
	}
	return c.didEndpointClient(endpoint)
}

// shouldFallbackToKnot reports whether an AppView error warrants falling back
// to the repository's origin knot (transport and body read errors, 5xx, or
// 404/unsupported method). Cancellation, JSON decode errors (ErrResponseDecode),
// oversized responses, and 4xx request errors do not fall back.
func shouldFallbackToKnot(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var syntaxErr *json.SyntaxError
	var typeErr *json.UnmarshalTypeError
	if errors.Is(err, ErrResponseDecode) || errors.As(err, &syntaxErr) || errors.As(err, &typeErr) || errors.Is(err, ErrResponseTooLarge) {
		return false
	}
	if apiErr, ok := errors.AsType[*atclient.APIError](err); ok {
		if apiErr.StatusCode >= 500 || apiErr.StatusCode == http.StatusNotFound {
			return true
		}
		if apiErr.Name == "XRPCNotSupported" || apiErr.Name == "MethodNotFound" {
			return true
		}
		return false
	}
	return true
}

// queryWithKnotFallback runs query against Bobbin and retries it against
// repoDID's origin knot on transport/5xx/404 errors, preserving both errors
// when fallback fails.
func queryWithKnotFallback[T any](ctx context.Context, c *Client, repoDID string, query func(*xrpcclient.Client) (T, error)) (T, error) {
	out, appErr := query(c.apiClient)
	if appErr == nil || !shouldFallbackToKnot(ctx, appErr) || repoDID == "" {
		return out, appErr
	}
	knotClient, resolveErr := c.knotAPIClient(ctx, repoDID)
	if resolveErr != nil {
		return out, fmt.Errorf("resolve knot fallback: %w (appview: %s)", resolveErr, appErr.Error())
	}
	out, knotErr := query(knotClient)
	if knotErr != nil {
		return out, fmt.Errorf("from knot: %w (appview: %s)", knotErr, appErr.Error())
	}
	return out, nil
}

// getRecord fetches a record via Bobbin (falling back to the repo's knot) and
// rejects responses without a value.
func (c *Client) getRecord(ctx context.Context, collection, repoDID, rkey string) (*comatproto.RepoGetRecord_Output, error) {
	out, err := queryWithKnotFallback(ctx, c, repoDID, func(ac *xrpcclient.Client) (*comatproto.RepoGetRecord_Output, error) {
		return comatproto.RepoGetRecord(ctx, ac, "", collection, repoDID, rkey)
	})
	if err != nil {
		return nil, err
	}
	if out.Value == nil {
		return nil, errors.New("record has empty value")
	}
	return out, nil
}

// resolveRepoReadEndpoint resolves a read endpoint from the repo DID document's
// tangled_knot service (falling back to atproto_pds for reads).
func (c *Client) resolveRepoReadEndpoint(ctx context.Context, repoDID string) (string, error) {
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

// resolveRepoKnotWriteEndpoint resolves the authoritative write endpoint
// exclusively from the pinned repository DID document's tangled_knot service.
// It never trusts AppView metadata or falls back to a PDS endpoint.
func (c *Client) resolveRepoKnotWriteEndpoint(ctx context.Context, repoDID string) (string, error) {
	parsed, err := syntax.ParseDID(repoDID)
	if err != nil {
		return "", fmt.Errorf("invalid repo DID %q: %w", repoDID, err)
	}
	ident, err := c.directory.LookupDID(ctx, parsed)
	if err != nil {
		return "", fmt.Errorf("resolve repo DID %s: %w", repoDID, err)
	}
	svc, ok := ident.Services["tangled_knot"]
	if !ok || strings.TrimSpace(svc.URL) == "" {
		return "", fmt.Errorf("repository DID %s has no tangled_knot service endpoint", repoDID)
	}
	return strings.TrimRight(strings.TrimSpace(svc.URL), "/"), nil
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

func decodeWireRepo(raw wireRepo, expectedRepoDID, expectedOwnerDID, expectedName string) (RepoMeta, error) {
	uri, err := atpref.ParseATURIWithCollection(raw.URI, lex.CollectionRepoManifest)
	if err != nil {
		return RepoMeta{}, fmt.Errorf("invalid repo manifest URI %q: %w", raw.URI, err)
	}
	if uri.RKey != "self" {
		return RepoMeta{}, fmt.Errorf("repo manifest URI %q must have rkey \"self\"", raw.URI)
	}
	if _, err := syntax.ParseDID(uri.Authority); err != nil {
		return RepoMeta{}, fmt.Errorf("repo manifest URI %q authority is not a valid DID: %w", raw.URI, err)
	}
	if expectedRepoDID != "" && uri.Authority != expectedRepoDID {
		return RepoMeta{}, fmt.Errorf("repo lookup returned DID %q, expected %q", uri.Authority, expectedRepoDID)
	}

	declOwner := strings.TrimSpace(raw.Value.Declaration.Owner)
	if expectedOwnerDID != "" && declOwner != "" && declOwner != expectedOwnerDID {
		return RepoMeta{}, fmt.Errorf("repo lookup returned owner %q, expected %q", declOwner, expectedOwnerDID)
	}
	declName := strings.TrimSpace(raw.Value.Declaration.Name)
	if expectedName != "" && declName != "" && repoSlug(declName) != repoSlug(expectedName) {
		return RepoMeta{}, fmt.Errorf("repo lookup returned name %q, expected %q", declName, expectedName)
	}

	ownerDID := cmp.Or(declOwner, expectedOwnerDID)
	name := cmp.Or(declName, expectedName)
	slug := repoSlug(name)
	defaultBranch := raw.DefaultBranch
	if raw.Git != nil && raw.Git.DefaultBranch != "" {
		defaultBranch = raw.Git.DefaultBranch
	}
	return RepoMeta{
		URI:            raw.URI,
		RepoDID:        uri.Authority,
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
