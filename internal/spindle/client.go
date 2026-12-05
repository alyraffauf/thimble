package spindle

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/bluesky-social/indigo/atproto/atclient"
	"github.com/bluesky-social/indigo/atproto/syntax"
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

// Client queries read-only CI pipeline state and log streams from a Tangled spindle.
type Client struct {
	host       string
	httpClient *http.Client
	api        *atclient.APIClient
}

// New creates a spindle Client for host (either a bare hostname or http(s) URL).
func New(host string, httpClient *http.Client) (*Client, error) {
	normalized, err := normalizeSpindleHost(host)
	if err != nil {
		return nil, err
	}
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	return &Client{
		host:       normalized,
		httpClient: httpClient,
		api: &atclient.APIClient{
			Client: httpClient,
			Host:   normalized,
		},
	}, nil
}

// QueryPipelines returns a page of pipelines for repoDID.
func (c *Client) QueryPipelines(ctx context.Context, repoDID, cursor string) (*QueryPipelinesOutput, error) {
	params := map[string]any{"repo": repoDID, "limit": 250}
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

func normalizeSpindleHost(raw string) (string, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	if trimmed == "" {
		return "", fmt.Errorf("spindle host must not be empty")
	}
	if !strings.Contains(trimmed, "://") {
		trimmed = "https://" + trimmed
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("parse spindle host %q: %w", raw, err)
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "https" && scheme != "http" {
		return "", fmt.Errorf("spindle host must use http or https, got %q", parsed.Scheme)
	}
	if parsed.Host == "" {
		return "", fmt.Errorf("spindle host %q is missing hostname", raw)
	}
	return strings.TrimRight(parsed.String(), "/"), nil
}
