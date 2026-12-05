package tangledclient

import (
	"context"
	"fmt"
	"strings"

	"github.com/alyraffauf/thimble/internal/spindle"
	"github.com/bluesky-social/indigo/atproto/syntax"
)

// PipelineListView is returned by ListPipelines for MCP callers.
type PipelineListView struct {
	Repo      string             `json:"repo"`
	Pipelines []spindle.Pipeline `json:"pipelines"`
}

// PipelineStatusView summarizes the latest CI pipeline for a repository.
type PipelineStatusView struct {
	Repo     string            `json:"repo"`
	Status   string            `json:"status"`
	Pipeline *spindle.Pipeline `json:"pipeline,omitempty"`
}

// ListPipelines lists CI pipelines configured on repoRef's spindle.
func (c *Client) ListPipelines(ctx context.Context, repoRef string) (*PipelineListView, error) {
	client, repoDID, err := c.spindleForRepo(ctx, repoRef)
	if err != nil {
		return nil, err
	}
	pipelines, err := fetchAllPages(ctx, 0, func(ctx context.Context, cursor string) ([]spindle.Pipeline, string, error) {
		out, err := client.QueryPipelines(ctx, repoDID, cursor)
		if err != nil {
			return nil, "", err
		}
		return out.Pipelines, out.Cursor, nil
	})
	if err != nil {
		return nil, err
	}
	if pipelines == nil {
		pipelines = []spindle.Pipeline{}
	}
	return &PipelineListView{Repo: repoDID, Pipelines: pipelines}, nil
}

// ListPipelinesForCommit queries a bounded set of CI pipelines matching commit
// on repoRef's spindle without scanning the full pipeline history.
func (c *Client) ListPipelinesForCommit(ctx context.Context, repoRef, commit string) (*PipelineListView, error) {
	client, repoDID, err := c.spindleForRepo(ctx, repoRef)
	if err != nil {
		return nil, err
	}
	out, err := client.QueryPipelinesForCommit(ctx, repoDID, commit, 20)
	if err != nil {
		return nil, err
	}
	pipelines := out.Pipelines
	if pipelines == nil {
		pipelines = []spindle.Pipeline{}
	}
	return &PipelineListView{Repo: repoDID, Pipelines: pipelines}, nil
}

// ViewPipeline fetches one CI pipeline by ID and verifies it belongs to repoRef.
func (c *Client) ViewPipeline(ctx context.Context, repoRef, pipelineID string) (*spindle.Pipeline, error) {
	client, repoDID, err := c.spindleForRepo(ctx, repoRef)
	if err != nil {
		return nil, err
	}
	pipeline, err := client.GetPipeline(ctx, repoDID, pipelineID)
	if err != nil {
		return nil, err
	}
	if pipeline == nil {
		return nil, fmt.Errorf("pipeline %q returned an empty response", pipelineID)
	}
	if pipeline.Repo == "" || pipeline.Repo != repoDID {
		return nil, fmt.Errorf("pipeline %q does not belong to repository %s", pipelineID, repoDID)
	}
	return pipeline, nil
}

// PipelineStatus returns the latest CI pipeline and its rolled-up status.
func (c *Client) PipelineStatus(ctx context.Context, repoRef string) (*PipelineStatusView, error) {
	client, repoDID, err := c.spindleForRepo(ctx, repoRef)
	if err != nil {
		return nil, err
	}
	out, err := client.QueryLatestPipeline(ctx, repoDID)
	if err != nil {
		return nil, err
	}
	if len(out.Pipelines) == 0 {
		return &PipelineStatusView{Repo: repoDID, Status: "none"}, nil
	}
	latest := out.Pipelines[0]
	return &PipelineStatusView{
		Repo:     repoDID,
		Status:   summarizePipelineStatus(latest.Workflows),
		Pipeline: &latest,
	}, nil
}

// CollectPipelineLogs streams logs for pipelineID (or the latest pipeline if
// pipelineID is empty) from repoRef's spindle within opts limits.
func (c *Client) CollectPipelineLogs(ctx context.Context, repoRef, pipelineID string, opts spindle.LogCollectionOptions) (*spindle.LogCollectionResult, error) {
	client, repoDID, err := c.spindleForRepo(ctx, repoRef)
	if err != nil {
		return nil, err
	}
	targetID := strings.TrimSpace(pipelineID)
	if targetID == "" {
		out, err := client.QueryLatestPipeline(ctx, repoDID)
		if err != nil {
			return nil, err
		}
		if len(out.Pipelines) == 0 {
			return nil, fmt.Errorf("repository %s has no pipelines", repoDID)
		}
		targetID = out.Pipelines[0].ID
	}
	return client.CollectLogs(ctx, repoDID, targetID, opts)
}

func (c *Client) spindleForRepo(ctx context.Context, repoRef string) (*spindle.Client, string, error) {
	meta, err := c.ResolveRepoRef(ctx, repoRef)
	if err != nil {
		return nil, "", err
	}
	spindleHost := strings.TrimSpace(meta.Spindle)
	if strings.HasPrefix(spindleHost, "did:") {
		parsed, err := syntax.ParseDID(spindleHost)
		if err != nil {
			return nil, "", fmt.Errorf("parse spindle DID %q: %w", spindleHost, err)
		}
		ident, err := c.directory.LookupDID(ctx, parsed)
		if err != nil {
			return nil, "", fmt.Errorf("resolve spindle DID %s: %w", spindleHost, err)
		}
		svc, ok := ident.Services["tangled_spindle"]
		if !ok || svc.Type != "TangledSpindle" || svc.URL == "" {
			return nil, "", fmt.Errorf("spindle DID %s has no TangledSpindle service", spindleHost)
		}
		spindleHost = svc.URL
	}
	if spindleHost == "" {
		return nil, "", fmt.Errorf("pipelines are not configured for repository %s", meta.RepoDID)
	}
	client, err := spindle.New(spindleHost, c.httpClient)
	if err != nil {
		return nil, "", fmt.Errorf("connect spindle %q: %w", spindleHost, err)
	}
	return client, meta.RepoDID, nil
}

func summarizePipelineStatus(workflows []spindle.Workflow) string {
	if len(workflows) == 0 {
		return "unknown"
	}
	hasRunning := false
	hasPending := false
	hasBlocked := false
	hasUnknown := false
	for _, wf := range workflows {
		switch strings.ToLower(strings.TrimSpace(wf.Status)) {
		case "failed", "error", "timed_out", "timeout":
			return "failed"
		case "cancelled", "canceled":
			return "cancelled"
		case "running", "in_progress":
			hasRunning = true
		case "pending", "queued", "waiting":
			hasPending = true
		case "blocked":
			hasBlocked = true
		case "success", "succeeded", "passed", "completed":
		default:
			hasUnknown = true
		}
	}
	if hasRunning {
		return "running"
	}
	if hasPending {
		return "pending"
	}
	if hasBlocked {
		return "blocked"
	}
	if hasUnknown {
		return "unknown"
	}
	return "success"
}
