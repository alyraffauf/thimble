// Package xrpcclient provides a strict, size-bounded XRPC JSON client shared
// by thimble's Knot, Spindle, and Tangled AppView integrations.
//
// Unlike atclient.APIClient, Client reads each response body completely (up
// to a byte ceiling) before decoding, rejects trailing data after the JSON
// value, and keeps body read failures (transport errors) distinct from JSON
// decode failures (ErrResponseDecode) so callers can choose different
// fallback behavior for each.
package xrpcclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/bluesky-social/indigo/atproto/atclient"
	"github.com/bluesky-social/indigo/atproto/syntax"
	lexutil "github.com/bluesky-social/indigo/lex/util"
)

// DefaultMaxResponseBytes bounds response bodies when Client.MaxResponseBytes is unset.
const DefaultMaxResponseBytes int64 = 8 << 20

// ErrResponseTooLarge indicates a response body exceeded the configured byte ceiling.
var ErrResponseTooLarge = errors.New("XRPC response exceeded size limit")

// ErrResponseDecode indicates a complete 2xx response body was not exactly one
// JSON value matching the requested output (malformed, truncated, or trailing data).
var ErrResponseDecode = errors.New("XRPC response is not valid JSON")

// Client performs XRPC queries and procedures against Host.
type Client struct {
	// HTTP sends requests; http.DefaultClient when nil.
	HTTP *http.Client
	// Host is the scheme, hostname, and optional port of the XRPC service.
	Host string
	// Auth optionally authenticates each request.
	Auth atclient.AuthMethod
	// MaxResponseBytes bounds every response body; DefaultMaxResponseBytes when <= 0.
	MaxResponseBytes int64
}

var _ lexutil.LexClient = (*Client)(nil)

// Get calls the XRPC query endpoint with params and decodes the response into out.
func (c *Client) Get(ctx context.Context, endpoint syntax.NSID, params map[string]any, out any) error {
	return c.LexDo(ctx, http.MethodGet, "", endpoint.String(), params, nil, out)
}

// Post calls the XRPC procedure endpoint with a JSON body and decodes the response into out.
func (c *Client) Post(ctx context.Context, endpoint syntax.NSID, body, out any) error {
	bodyJSON, err := json.Marshal(body)
	if err != nil {
		return err
	}
	return c.LexDo(ctx, http.MethodPost, "application/json", endpoint.String(), nil, bytes.NewReader(bodyJSON), out)
}

// LexDo implements lexutil.LexClient so generated lexicon helpers use the
// strict bounded decoder.
func (c *Client) LexDo(ctx context.Context, method, inputEncoding, endpoint string, params map[string]any, bodyData, out any) error {
	nsid, err := syntax.ParseNSID(endpoint)
	if err != nil {
		return err
	}

	var body io.Reader
	if bodyData != nil {
		if rr, ok := bodyData.(io.Reader); ok {
			body = rr
		} else {
			encoded, marshalErr := json.Marshal(bodyData)
			if marshalErr != nil {
				return marshalErr
			}
			body = bytes.NewReader(encoded)
			if inputEncoding == "" {
				inputEncoding = "application/json"
			}
		}
	}

	req := atclient.NewAPIRequest(method, nsid, body)
	req.Headers.Set("Accept", "application/json")
	if inputEncoding != "" {
		req.Headers.Set("Content-Type", inputEncoding)
	}
	if params != nil {
		qp, parseErr := atclient.ParseParams(params)
		if parseErr != nil {
			return parseErr
		}
		req.QueryParams = qp
	}

	httpClient := c.HTTP
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	api := atclient.APIClient{Client: httpClient, Host: c.Host, Auth: c.Auth}
	resp, err := api.Do(ctx, req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := ReadBounded(resp.Body, c.maxBytes())
	ok := resp.StatusCode >= 200 && resp.StatusCode < 300
	if !ok {
		var eb atclient.ErrorBody
		if err != nil || json.Unmarshal(raw, &eb) != nil {
			return &atclient.APIError{StatusCode: resp.StatusCode}
		}
		return eb.APIError(resp.StatusCode)
	}
	if err != nil {
		return err
	}
	if out == nil {
		return nil
	}
	if buf, isBuf := out.(*bytes.Buffer); isBuf {
		_, _ = buf.Write(raw)
		return nil
	}
	return DecodeJSON(raw, out)
}

func (c *Client) maxBytes() int64 {
	if c.MaxResponseBytes > 0 {
		return c.MaxResponseBytes
	}
	return DefaultMaxResponseBytes
}

// ReadBounded reads r to EOF, returning ErrResponseTooLarge as soon as more
// than limit bytes arrive. Read failures are returned wrapped, never as
// ErrResponseDecode, so callers can treat them as transport errors.
func ReadBounded(r io.Reader, limit int64) ([]byte, error) {
	if limit <= 0 {
		limit = DefaultMaxResponseBytes
	}
	raw, err := io.ReadAll(io.LimitReader(r, limit+1))
	if int64(len(raw)) > limit {
		return nil, fmt.Errorf("%w (limit %d bytes)", ErrResponseTooLarge, limit)
	}
	if err != nil {
		return nil, fmt.Errorf("read XRPC response body: %w", err)
	}
	return raw, nil
}

// DecodeJSON decodes raw as exactly one JSON value into out, rejecting
// trailing data. Failures wrap ErrResponseDecode.
func DecodeJSON(raw []byte, out any) error {
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("%w: %w", ErrResponseDecode, err)
	}
	return nil
}
