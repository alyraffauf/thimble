package knot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/bluesky-social/indigo/atproto/atclient"
	"github.com/bluesky-social/indigo/atproto/syntax"
)

// CapabilitySocialWrites is advertised by knots that accept native ATProto
// social record writes (such as org.tangled.feed.comment).
const CapabilitySocialWrites = "knot-social-writes"

// Description holds the response from org.tangled.knot.describeKnot.
type Description struct {
	DID          string   `json:"did"`
	Capabilities []string `json:"capabilities"`
	Legacy       bool     `json:"-"`
}

// SupportsSocialWrites reports whether the knot advertises native social writes.
func (d *Description) SupportsSocialWrites() bool {
	return d != nil && !d.Legacy && slices.Contains(d.Capabilities, CapabilitySocialWrites)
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

// Client calls Tangled knot XRPC endpoints, optionally authenticated with a
// PDS-minted service-auth Bearer JWT.
type Client struct {
	api *atclient.APIClient
}

// New returns an authenticated knot client for host (bare hostname or URL).
func New(host, bearerToken string, httpClient *http.Client) *Client {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	return &Client{
		api: &atclient.APIClient{
			Client: httpClient,
			Host:   normalizeHost(host),
			Auth:   serviceBearer(bearerToken),
		},
	}
}

// NewPublic returns an unauthenticated knot client for capability probes and reads.
func NewPublic(host string, httpClient *http.Client) *Client {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	return &Client{
		api: &atclient.APIClient{
			Client: httpClient,
			Host:   normalizeHost(host),
		},
	}
}

// DescribeKnot probes org.tangled.knot.describeKnot (falling back to legacy
// sh.tangled.knot.version so callers can detect unsupported knots cleanly).
func (c *Client) DescribeKnot(ctx context.Context) (*Description, error) {
	var out Description
	err := c.api.Get(ctx, syntax.NSID("org.tangled.knot.describeKnot"), nil, &out)
	if err != nil {
		var apiErr *atclient.APIError
		isNotSupported := errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound &&
			(apiErr.Name == "XRPCNotSupported" || apiErr.Name == "MethodNotFound" || apiErr.Name == "NotFound")
		if !isNotSupported {
			return nil, fmt.Errorf("describe knot: %w", err)
		}
		if fallbackErr := c.api.Get(ctx, syntax.NSID("sh.tangled.knot.version"), nil, &out); fallbackErr != nil {
			return nil, fmt.Errorf("describe legacy knot: %w", fallbackErr)
		}
		out.Legacy = true
	}
	if out.Capabilities == nil {
		return nil, errors.New("knot capability response is missing capabilities")
	}
	return &out, nil
}

// GetRecord fetches a repository record via com.atproto.repo.getRecord.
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
	return &out, nil
}

// Procedure invokes an XRPC POST procedure on the knot.
func (c *Client) Procedure(ctx context.Context, method string, input, out any) error {
	return c.api.Post(ctx, syntax.NSID(method), input, out)
}

// ValidateReceipt checks that a knot receipt points to the expected repo DID,
// collection, and a syntactically valid CID.
func ValidateReceipt(receipt Receipt, expectedRepoDID, expectedCollection string) error {
	if receipt.URI == "" || receipt.CID == "" {
		return errors.New("knot omitted record receipt URI or CID")
	}
	parsedURI, err := syntax.ParseATURI(receipt.URI)
	if err != nil {
		return fmt.Errorf("knot returned invalid receipt URI %q: %w", receipt.URI, err)
	}
	if parsedURI.Authority().String() != expectedRepoDID ||
		parsedURI.Collection().String() != expectedCollection ||
		parsedURI.RecordKey().String() == "" {
		return fmt.Errorf("knot returned inconsistent receipt URI %q (want repo=%s collection=%s with rkey)", receipt.URI, expectedRepoDID, expectedCollection)
	}
	if _, err := syntax.ParseCID(receipt.CID); err != nil {
		return fmt.Errorf("knot returned invalid receipt CID %q: %w", receipt.CID, err)
	}
	return nil
}

func normalizeHost(host string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(host), "/")
	if strings.HasPrefix(trimmed, "https://") || strings.HasPrefix(trimmed, "http://") {
		return trimmed
	}
	return "https://" + trimmed
}

type serviceBearer string

func (token serviceBearer) DoWithAuth(client *http.Client, req *http.Request, _ syntax.NSID) (*http.Response, error) {
	req.Header.Set("Authorization", "Bearer "+string(token))
	return client.Do(req)
}
