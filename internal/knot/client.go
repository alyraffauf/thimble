package knot

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/bluesky-social/indigo/atproto/atclient"
	"github.com/bluesky-social/indigo/atproto/syntax"

	"github.com/alyraffauf/thimble/internal/atpref"
	"github.com/alyraffauf/thimble/internal/netpolicy"
	"github.com/alyraffauf/thimble/internal/xrpcclient"
)

// CapabilitySocialWrites is advertised by knots that accept native ATProto
// social record writes (such as org.tangled.feed.comment).
const CapabilitySocialWrites = "knot-social-writes"

const defaultMaxResponseBytes int64 = 8 << 20

// ErrDescribeNotSupported indicates the knot does not implement
// org.tangled.knot.describeKnot (for example, legacy knots without social writes).
var ErrDescribeNotSupported = errors.New("knot does not support org.tangled.knot.describeKnot")

// ErrResponseTooLarge indicates a knot HTTP response exceeded the configured byte ceiling.
var ErrResponseTooLarge = xrpcclient.ErrResponseTooLarge

// ErrDestinationBlocked indicates a knot host was refused by the outbound
// network policy (non-public address, insecure scheme, or redirect).
var ErrDestinationBlocked = netpolicy.ErrDestinationBlocked

// Description holds the response from org.tangled.knot.describeKnot.
type Description struct {
	DID          string   `json:"did"`
	Capabilities []string `json:"capabilities"`
}

// SupportsSocialWrites reports whether the knot advertises native social writes.
func (d *Description) SupportsSocialWrites() bool {
	return d != nil && slices.Contains(d.Capabilities, CapabilitySocialWrites)
}

// Receipt is returned by a knot after creating or mutating a repository record.
type Receipt struct {
	URI    string `json:"uri"`
	CID    string `json:"cid"`
	Change string `json:"x-tngl-change,omitempty"`
}

// RecordView holds a record returned by com.atproto.repo.getRecord on a knot.
type RecordView struct {
	URI   string          `json:"uri"`
	CID   string          `json:"cid"`
	Value json.RawMessage `json:"value"`
}

// Options configures a knot Client.
type Options struct {
	HTTPClient       *http.Client
	MaxResponseBytes int64
	// AllowInsecureLoopback permits http:// loopback hosts and disables the
	// public-address dial guard. It exists for tests and local development
	// against loopback fakes and must stay false in production.
	AllowInsecureLoopback bool
}

// Client calls Tangled knot XRPC endpoints, optionally authenticated with a
// PDS-minted service-auth Bearer JWT.
type Client struct {
	api *xrpcclient.Client
}

// New returns an authenticated knot client for host (bare hostname or HTTPS URL).
// Knot calls never follow redirects, and unless opts.AllowInsecureLoopback is
// set they require HTTPS and connect only to public IP addresses.
func New(host, bearerToken string, opts Options) (*Client, error) {
	if strings.TrimSpace(bearerToken) == "" {
		return nil, errors.New("knot bearer token must not be empty")
	}
	normalized, err := normalizeHost(host, opts.AllowInsecureLoopback)
	if err != nil {
		return nil, err
	}
	return &Client{
		api: newXRPCClient(normalized, serviceBearer(bearerToken), opts),
	}, nil
}

// NewPublic returns an unauthenticated knot client for capability probes and
// reads under the same destination policy as New.
func NewPublic(host string, opts Options) (*Client, error) {
	normalized, err := normalizeHost(host, opts.AllowInsecureLoopback)
	if err != nil {
		return nil, err
	}
	return &Client{
		api: newXRPCClient(normalized, nil, opts),
	}, nil
}

// DescribeKnot probes org.tangled.knot.describeKnot. Knots that do not support
// this method return an error wrapping ErrDescribeNotSupported.
func (c *Client) DescribeKnot(ctx context.Context) (*Description, error) {
	var out Description
	err := c.api.Get(ctx, syntax.NSID("org.tangled.knot.describeKnot"), nil, &out)
	if err != nil {
		var apiErr *atclient.APIError
		isNotSupported := errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound &&
			(apiErr.Name == "XRPCNotSupported" || apiErr.Name == "MethodNotFound" || apiErr.Name == "NotFound")
		if isNotSupported {
			return nil, fmt.Errorf("%w: %w", ErrDescribeNotSupported, err)
		}
		return nil, fmt.Errorf("describe knot: %w", err)
	}
	if out.Capabilities == nil {
		return nil, errors.New("knot capability response is missing capabilities")
	}
	return &out, nil
}

// GetRecord fetches a repository record via com.atproto.repo.getRecord and
// verifies that the returned record URI matches the requested repo, collection,
// and rkey.
func (c *Client) GetRecord(ctx context.Context, repoDID, collection, rkey string) (*RecordView, error) {
	var out RecordView
	params := map[string]any{
		"repo":       repoDID,
		"collection": collection,
		"rkey":       rkey,
	}
	if err := c.api.Get(ctx, syntax.NSID("com.atproto.repo.getRecord"), params, &out); err != nil {
		return nil, err
	}
	parsed, err := atpref.ParseATURIWithCollection(out.URI, collection)
	if err != nil {
		return nil, fmt.Errorf("knot getRecord returned invalid URI %q: %w", out.URI, err)
	}
	if parsed.Authority != repoDID || parsed.RKey != rkey {
		return nil, fmt.Errorf("knot getRecord returned URI %q (want at://%s/%s/%s)", out.URI, repoDID, collection, rkey)
	}
	return &out, nil
}

// Procedure invokes an XRPC POST procedure on the knot.
func (c *Client) Procedure(ctx context.Context, method string, input, out any) error {
	return c.api.Post(ctx, syntax.NSID(method), input, out)
}

// ValidateReceipt checks that a knot receipt points to the expected repo DID,
// collection, optional expected rkey, and a syntactically valid CID.
func ValidateReceipt(receipt Receipt, expectedRepoDID, expectedCollection, expectedRkey string) error {
	if receipt.URI == "" || receipt.CID == "" {
		return errors.New("knot omitted record receipt URI or CID")
	}
	parsed, err := atpref.ParseATURIWithCollection(receipt.URI, expectedCollection)
	if err != nil {
		return fmt.Errorf("knot returned invalid receipt URI %q: %w", receipt.URI, err)
	}
	if parsed.Authority != expectedRepoDID {
		return fmt.Errorf("knot returned inconsistent receipt URI %q (want repo=%s collection=%s)", receipt.URI, expectedRepoDID, expectedCollection)
	}
	if expectedRkey != "" && parsed.RKey != expectedRkey {
		return fmt.Errorf("knot returned receipt URI %q (want rkey=%s)", receipt.URI, expectedRkey)
	}
	if _, err := syntax.ParseCID(receipt.CID); err != nil {
		return fmt.Errorf("knot returned invalid receipt CID %q: %w", receipt.CID, err)
	}
	return nil
}

func normalizeHost(raw string, allowInsecureLoopback bool) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if !strings.Contains(trimmed, "://") {
		trimmed = strings.TrimRight(trimmed, "/")
		if trimmed == "" {
			return "", errors.New("knot host must not be empty")
		}
		trimmed = "https://" + trimmed
	}
	normalized, err := netpolicy.CheckEndpoint(trimmed, allowInsecureLoopback)
	if err != nil {
		return "", fmt.Errorf("knot host: %w", err)
	}
	return normalized, nil
}

func newXRPCClient(host string, auth atclient.AuthMethod, opts Options) *xrpcclient.Client {
	return &xrpcclient.Client{
		HTTP:             netpolicy.NewHTTPClient(opts.HTTPClient, opts.AllowInsecureLoopback),
		Host:             host,
		Auth:             auth,
		MaxResponseBytes: cmp.Or(max(opts.MaxResponseBytes, 0), defaultMaxResponseBytes),
	}
}

type serviceBearer string

func (token serviceBearer) DoWithAuth(client *http.Client, req *http.Request, _ syntax.NSID) (*http.Response, error) {
	req.Header.Set("Authorization", "Bearer "+string(token))
	return client.Do(req) //nolint:gosec // client enforces netpolicy safe dialer and redirects; host validated by normalizeHost
}
