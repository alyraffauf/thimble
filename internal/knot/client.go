package knot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/alyraffauf/thimble/internal/atpref"
	"github.com/bluesky-social/indigo/atproto/atclient"
	"github.com/bluesky-social/indigo/atproto/syntax"
)

// CapabilitySocialWrites is advertised by knots that accept native ATProto
// social record writes (such as org.tangled.feed.comment).
const CapabilitySocialWrites = "knot-social-writes"

const defaultMaxResponseBytes int64 = 8 << 20

// ErrDescribeNotSupported indicates the knot does not implement
// org.tangled.knot.describeKnot (for example, legacy knots without social writes).
var ErrDescribeNotSupported = errors.New("knot does not support org.tangled.knot.describeKnot")

// ErrResponseTooLarge indicates a knot HTTP response exceeded the configured byte ceiling.
var ErrResponseTooLarge = errors.New("knot response exceeded size limit")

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
	HTTPClient            *http.Client
	MaxResponseBytes      int64
	AllowInsecureLoopback bool
}

// Client calls Tangled knot XRPC endpoints, optionally authenticated with a
// PDS-minted service-auth Bearer JWT.
type Client struct {
	api *atclient.APIClient
}

// New returns an authenticated knot client for host (bare hostname or HTTPS URL).
// Authenticated knot calls always disable HTTP redirects and require HTTPS unless
// opts.AllowInsecureLoopback is set for a loopback test host.
func New(host, bearerToken string, opts Options) (*Client, error) {
	if strings.TrimSpace(bearerToken) == "" {
		return nil, errors.New("knot bearer token must not be empty")
	}
	normalized, err := normalizeHost(host, opts.AllowInsecureLoopback)
	if err != nil {
		return nil, err
	}
	return &Client{
		api: &atclient.APIClient{
			Client: wrapHTTPClient(opts.HTTPClient, opts.MaxResponseBytes),
			Host:   normalized,
			Auth:   serviceBearer(bearerToken),
		},
	}, nil
}

// NewPublic returns an unauthenticated knot client for capability probes and reads.
func NewPublic(host string, opts Options) (*Client, error) {
	normalized, err := normalizeHost(host, opts.AllowInsecureLoopback)
	if err != nil {
		return nil, err
	}
	return &Client{
		api: &atclient.APIClient{
			Client: wrapHTTPClient(opts.HTTPClient, opts.MaxResponseBytes),
			Host:   normalized,
		},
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
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("parse knot host %q: %w", raw, err)
	}
	if parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", fmt.Errorf("knot host %q must not contain credentials, query, or fragment", raw)
	}
	if parsed.Host == "" || parsed.Hostname() == "" {
		return "", fmt.Errorf("knot host %q is missing hostname", raw)
	}
	scheme := strings.ToLower(parsed.Scheme)
	switch scheme {
	case "https":
		return strings.TrimRight(parsed.String(), "/"), nil
	case "http":
		if allowInsecureLoopback && isLoopbackHost(parsed.Hostname()) {
			return strings.TrimRight(parsed.String(), "/"), nil
		}
		return "", fmt.Errorf("knot host %q must use https", raw)
	default:
		return "", fmt.Errorf("knot host %q must use https, got %q", raw, parsed.Scheme)
	}
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func wrapHTTPClient(base *http.Client, maxBytes int64) *http.Client {
	if maxBytes <= 0 {
		maxBytes = defaultMaxResponseBytes
	}
	var cloned http.Client
	if base != nil {
		cloned = *base
	} else {
		cloned = http.Client{Timeout: 30 * time.Second}
	}
	rt := cloned.Transport
	if rt == nil {
		rt = http.DefaultTransport
	}
	cloned.Transport = &limitBodyTransport{base: rt, maxBytes: maxBytes}
	cloned.CheckRedirect = func(*http.Request, []*http.Request) error {
		return errors.New("HTTP redirects are disabled for knot requests")
	}
	return &cloned
}

type limitBodyTransport struct {
	base     http.RoundTripper
	maxBytes int64
}

func (t *limitBodyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil || resp == nil || resp.Body == nil {
		return resp, err
	}
	resp.Body = &boundedReadCloser{
		rc:        resp.Body,
		remaining: t.maxBytes,
	}
	return resp, nil
}

type boundedReadCloser struct {
	rc        io.ReadCloser
	remaining int64
}

func (b *boundedReadCloser) Read(p []byte) (int, error) {
	if b.remaining <= 0 {
		var probe [1]byte
		n, err := b.rc.Read(probe[:])
		if n > 0 {
			return 0, ErrResponseTooLarge
		}
		if err != nil {
			return 0, err
		}
		return 0, io.EOF
	}
	if int64(len(p)) > b.remaining {
		p = p[:b.remaining]
	}
	n, err := b.rc.Read(p)
	b.remaining -= int64(n)
	return n, err
}

func (b *boundedReadCloser) Close() error {
	return b.rc.Close()
}

type serviceBearer string

func (token serviceBearer) DoWithAuth(client *http.Client, req *http.Request, _ syntax.NSID) (*http.Response, error) {
	req.Header.Set("Authorization", "Bearer "+string(token))
	return client.Do(req)
}
