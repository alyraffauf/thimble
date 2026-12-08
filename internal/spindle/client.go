package spindle

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/bluesky-social/indigo/atproto/syntax"

	"github.com/alyraffauf/thimble/internal/netpolicy"
	"github.com/alyraffauf/thimble/internal/xrpcclient"
)

const (
	nsidQueryPipelines syntax.NSID = "org.tangled.ci.queryPipelines"
	nsidGetPipeline    syntax.NSID = "org.tangled.ci.getPipeline"
	nsidSubscribeLogs  syntax.NSID = "org.tangled.ci.subscribePipelineLogs"
)

// Workflow represents one workflow result inside a Tangled CI pipeline.
type Workflow struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Status     string `json:"status"`
	Error      string `json:"error,omitempty"`
	StartedAt  string `json:"startedAt,omitempty"`
	FinishedAt string `json:"finishedAt,omitempty"`
}

// Pipeline represents a CI pipeline returned by a Tangled spindle.
type Pipeline struct {
	ID         string         `json:"id"`
	Commit     string         `json:"commit"`
	CreatedAt  string         `json:"createdAt,omitempty"`
	Repo       string         `json:"repo,omitempty"`
	SourceRepo string         `json:"sourceRepo,omitempty"`
	Trigger    map[string]any `json:"trigger,omitempty"`
	Workflows  []Workflow     `json:"workflows"`
}

// QueryPipelinesOutput holds one page of pipelines from org.tangled.ci.queryPipelines.
type QueryPipelinesOutput struct {
	Pipelines []Pipeline `json:"pipelines"`
	Cursor    string     `json:"cursor,omitempty"`
	Total     int        `json:"total"`
}

// Options configures a spindle Client.
type Options struct {
	HTTPClient               *http.Client
	AllowPrivateDestinations bool
	MaxResponseBytes         int64
}

// Client queries read-only CI pipeline state and log streams from a Tangled spindle.
type Client struct {
	host       string
	httpClient *http.Client
	api        *xrpcclient.Client
}

// New creates a spindle Client for host (either a bare hostname or URL).
// Unless opts.AllowPrivateDestinations is set, host must use https and resolve
// exclusively to public IP addresses for both HTTP and WebSocket connections.
func New(host string, opts Options) (*Client, error) {
	normalized, err := normalizeSpindleHost(host, opts.AllowPrivateDestinations)
	if err != nil {
		return nil, err
	}
	httpClient := buildHTTPClient(opts)
	return &Client{
		host:       normalized,
		httpClient: httpClient,
		api: &xrpcclient.Client{
			HTTP:             httpClient,
			Host:             normalized,
			MaxResponseBytes: cmp.Or(max(opts.MaxResponseBytes, 0), defaultMaxResponseBytes),
		},
	}, nil
}

// QueryPipelines returns a bounded page of pipelines for repoDID.
func (c *Client) QueryPipelines(ctx context.Context, repoDID, cursor string, limit int) (*QueryPipelinesOutput, error) {
	if limit <= 0 || limit > 250 {
		limit = 250
	}
	params := map[string]any{"repo": repoDID, "limit": limit}
	if cursor != "" {
		params["cursor"] = cursor
	}
	var out QueryPipelinesOutput
	if err := c.api.Get(ctx, nsidQueryPipelines, params, &out); err != nil {
		return nil, fmt.Errorf("query pipelines for %q: %w", repoDID, err)
	}
	return &out, nil
}

// QueryPipelinesForCommit returns a bounded page of pipelines filtered to commit
// on repoDID using Spindle's commits query parameter.
func (c *Client) QueryPipelinesForCommit(ctx context.Context, repoDID, commit string, limit int) (*QueryPipelinesOutput, error) {
	if limit <= 0 || limit > 250 {
		limit = 20
	}
	params := map[string]any{
		"repo":  repoDID,
		"limit": limit,
	}
	if sha := strings.TrimSpace(commit); sha != "" {
		params["commits"] = []string{sha}
	}
	var out QueryPipelinesOutput
	if err := c.api.Get(ctx, nsidQueryPipelines, params, &out); err != nil {
		return nil, fmt.Errorf("query pipelines for %q commit %q: %w", repoDID, commit, err)
	}
	return &out, nil
}

// QueryLatestPipeline returns the most recent pipeline for repoDID.
func (c *Client) QueryLatestPipeline(ctx context.Context, repoDID string) (*QueryPipelinesOutput, error) {
	var out QueryPipelinesOutput
	if err := c.api.Get(ctx, nsidQueryPipelines, map[string]any{"repo": repoDID, "limit": 1}, &out); err != nil {
		return nil, fmt.Errorf("query latest pipeline for %q: %w", repoDID, err)
	}
	return &out, nil
}

// GetPipeline fetches a single pipeline by ID, scoped to repoDID.
func (c *Client) GetPipeline(ctx context.Context, repoDID, pipelineID string) (*Pipeline, error) {
	params := map[string]any{"pipeline": pipelineID}
	if repoDID != "" {
		params["repo"] = repoDID
	}
	var pipeline Pipeline
	if err := c.api.Get(ctx, nsidGetPipeline, params, &pipeline); err != nil {
		return nil, fmt.Errorf("get pipeline %q: %w", pipelineID, err)
	}
	return &pipeline, nil
}

func normalizeSpindleHost(raw string, allowPrivate bool) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if !strings.Contains(trimmed, "://") {
		trimmed = strings.TrimRight(trimmed, "/")
		if trimmed == "" {
			return "", errors.New("spindle host must not be empty")
		}
		trimmed = "https://" + trimmed
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("parse spindle host %q: %w", raw, err)
	}
	if parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", fmt.Errorf("spindle host %q must not contain credentials, query, or fragment", raw)
	}
	scheme := strings.ToLower(parsed.Scheme)
	switch scheme {
	case "https":
	case "http":
		if !allowPrivate {
			return "", fmt.Errorf("%w: spindle host %q must use https", ErrDestinationBlocked, raw)
		}
	default:
		return "", fmt.Errorf("spindle host must use https, got %q", parsed.Scheme)
	}
	if parsed.Host == "" || parsed.Hostname() == "" {
		return "", fmt.Errorf("spindle host %q is missing hostname", raw)
	}
	if !allowPrivate && netpolicy.IsDisallowedHostname(parsed.Hostname()) {
		return "", fmt.Errorf("%w: spindle host %q is not a public host", ErrDestinationBlocked, parsed.Hostname())
	}
	return strings.TrimRight(parsed.String(), "/"), nil
}
