package tangledclient

import (
	"context"
	"fmt"
	"strings"

	"github.com/bluesky-social/indigo/atproto/syntax"

	"github.com/alyraffauf/thimble/internal/spindle"
)

const (
	defaultPipelineListLimit = 30
	maxPipelineListLimit     = 250
)

// PipelineListView is returned by ListPipelines for callers.
type PipelineListView struct {
	Repo       string             `json:"repo"`
	Pipelines  []spindle.Pipeline `json:"pipelines"`
	Total      int                `json:"total,omitempty"`
	NextCursor string             `json:"nextCursor,omitempty"`
}

// PipelineStatusView summarizes the latest CI pipeline for a repository.
type PipelineStatusView struct {
	Repo     string            `json:"repo"`
	Status   string            `json:"status"`
	Pipeline *spindle.Pipeline `json:"pipeline,omitempty"`
}

// RepoSpindle holds an operation-local resolved Spindle client bound to one
// repository DID so multi-step CI operations avoid re-resolving repository
// metadata and Spindle DID documents repeatedly.
type RepoSpindle struct {
	RepoDID string
	client  *spindle.Client
}

// OpenRepoSpindle resolves repoRef and its configured Spindle once for reuse
// across multiple CI queries within one operation.
func (c *Client) OpenRepoSpindle(ctx context.Context, repoRef string) (*RepoSpindle, error) {
	meta, err := c.resolveRepoRef(ctx, repoRef)
	if err != nil {
		return nil, err
	}
	return c.spindleForMeta(ctx, meta)
}

// ListPipelinesForCommit queries a bounded set of CI pipelines matching commit.
func (s *RepoSpindle) ListPipelinesForCommit(ctx context.Context, commit string) (*PipelineListView, error) {
	out, err := s.client.QueryPipelinesForCommit(ctx, s.RepoDID, commit, 20)
	if err != nil {
		return nil, err
	}
	pipelines := out.Pipelines
	if pipelines == nil {
		pipelines = []spindle.Pipeline{}
	}
	return &PipelineListView{
		Repo:       s.RepoDID,
		Pipelines:  pipelines,
		Total:      out.Total,
		NextCursor: out.Cursor,
	}, nil
}

// PipelineStatus returns the latest CI pipeline and its deterministic rolled-up status.
func (s *RepoSpindle) PipelineStatus(ctx context.Context) (*PipelineStatusView, error) {
	out, err := s.client.QueryLatestPipeline(ctx, s.RepoDID)
	if err != nil {
		return nil, err
	}
	if len(out.Pipelines) == 0 {
		return &PipelineStatusView{Repo: s.RepoDID, Status: "none"}, nil
	}
	latest := out.Pipelines[0]
	return &PipelineStatusView{
		Repo:     s.RepoDID,
		Status:   summarizePipelineStatus(latest.Workflows),
		Pipeline: &latest,
	}, nil
}

// CollectLogs streams logs for pipelineID (or latest pipeline when empty).
func (s *RepoSpindle) CollectLogs(ctx context.Context, pipelineID string, opts spindle.LogCollectionOptions) (*spindle.LogCollectionResult, error) {
	targetID := strings.TrimSpace(pipelineID)
	if targetID == "" {
		out, err := s.client.QueryLatestPipeline(ctx, s.RepoDID)
		if err != nil {
			return nil, err
		}
		if len(out.Pipelines) == 0 {
			return nil, fmt.Errorf("repository %s has no pipelines", s.RepoDID)
		}
		targetID = out.Pipelines[0].ID
	}
	return s.client.CollectLogs(ctx, s.RepoDID, targetID, opts)
}

// ListPipelines lists up to limit CI pipelines configured on repoRef's spindle.
func (c *Client) ListPipelines(ctx context.Context, repoRef string, limit int) (*PipelineListView, error) {
	if limit <= 0 {
		limit = defaultPipelineListLimit
	}
	if limit > maxPipelineListLimit {
		limit = maxPipelineListLimit
	}
	rs, err := c.OpenRepoSpindle(ctx, repoRef)
	if err != nil {
		return nil, err
	}
	var (
		pipelines  = make([]spindle.Pipeline, 0, limit)
		total      int
		nextCursor string
		cursor     string
		seen       = make(map[string]struct{})
	)
	for page := 0; page < maxPaginationPages && len(pipelines) < limit; page++ {
		remaining := limit - len(pipelines)
		out, qerr := rs.client.QueryPipelines(ctx, rs.RepoDID, cursor, remaining)
		if qerr != nil {
			return nil, qerr
		}
		if out.Total > total {
			total = out.Total
		}
		if len(out.Pipelines) > remaining {
			pipelines = append(pipelines, out.Pipelines[:remaining]...)
			nextCursor = out.Cursor
			break
		}
		pipelines = append(pipelines, out.Pipelines...)
		nextCursor = out.Cursor
		if out.Cursor == "" || len(pipelines) >= limit {
			break
		}
		if _, dup := seen[out.Cursor]; dup {
			return nil, fmt.Errorf("pagination repeated cursor %q", out.Cursor)
		}
		seen[out.Cursor] = struct{}{}
		cursor = out.Cursor
	}
	return &PipelineListView{
		Repo:       rs.RepoDID,
		Pipelines:  pipelines,
		Total:      total,
		NextCursor: nextCursor,
	}, nil
}

// ListPipelinesForCommit queries a bounded set of CI pipelines matching commit
// on repoRef's spindle without scanning the full pipeline history.
func (c *Client) ListPipelinesForCommit(ctx context.Context, repoRef, commit string) (*PipelineListView, error) {
	rs, err := c.OpenRepoSpindle(ctx, repoRef)
	if err != nil {
		return nil, err
	}
	return rs.ListPipelinesForCommit(ctx, commit)
}

// ViewPipeline fetches one CI pipeline by ID and verifies it belongs to repoRef.
func (c *Client) ViewPipeline(ctx context.Context, repoRef, pipelineID string) (*spindle.Pipeline, error) {
	rs, err := c.OpenRepoSpindle(ctx, repoRef)
	if err != nil {
		return nil, err
	}
	pipeline, err := rs.client.GetPipeline(ctx, rs.RepoDID, pipelineID)
	if err != nil {
		return nil, err
	}
	if pipeline == nil {
		return nil, fmt.Errorf("pipeline %q returned an empty response", pipelineID)
	}
	if pipeline.Repo == "" || pipeline.Repo != rs.RepoDID {
		return nil, fmt.Errorf("pipeline %q does not belong to repository %s", pipelineID, rs.RepoDID)
	}
	return pipeline, nil
}

// PipelineStatus returns the latest CI pipeline and its rolled-up status.
func (c *Client) PipelineStatus(ctx context.Context, repoRef string) (*PipelineStatusView, error) {
	rs, err := c.OpenRepoSpindle(ctx, repoRef)
	if err != nil {
		return nil, err
	}
	return rs.PipelineStatus(ctx)
}

// CollectPipelineLogs streams logs for pipelineID (or the latest pipeline if
// pipelineID is empty) from repoRef's spindle within opts limits.
func (c *Client) CollectPipelineLogs(ctx context.Context, repoRef, pipelineID string, opts spindle.LogCollectionOptions) (*spindle.LogCollectionResult, error) {
	rs, err := c.OpenRepoSpindle(ctx, repoRef)
	if err != nil {
		return nil, err
	}
	return rs.CollectLogs(ctx, pipelineID, opts)
}

func (c *Client) spindleForMeta(ctx context.Context, meta RepoMeta) (*RepoSpindle, error) {
	spindleHost := strings.TrimSpace(meta.Spindle)
	if strings.HasPrefix(spindleHost, "did:") {
		parsed, err := syntax.ParseDID(spindleHost)
		if err != nil {
			return nil, fmt.Errorf("parse spindle DID %q: %w", spindleHost, err)
		}
		ident, err := c.directory.LookupDID(ctx, parsed)
		if err != nil {
			return nil, fmt.Errorf("resolve spindle DID %s: %w", spindleHost, err)
		}
		svc, ok := ident.Services["tangled_spindle"]
		if !ok || svc.Type != "TangledSpindle" || svc.URL == "" {
			return nil, fmt.Errorf("spindle DID %s has no TangledSpindle service", spindleHost)
		}
		spindleHost = svc.URL
	}
	if spindleHost == "" {
		return nil, fmt.Errorf("pipelines are not configured for repository %s", meta.RepoDID)
	}
	client, err := spindle.New(spindleHost, c.spindleOptions())
	if err != nil {
		return nil, fmt.Errorf("connect spindle %q: %w", spindleHost, err)
	}
	return &RepoSpindle{RepoDID: meta.RepoDID, client: client}, nil
}

// summarizePipelineStatus computes an order-independent pipeline rollup with
// explicit precedence: failed > cancelled > running > pending > blocked > unknown > success.
func summarizePipelineStatus(workflows []spindle.Workflow) string {
	if len(workflows) == 0 {
		return "unknown"
	}
	var (
		hasFailed    bool
		hasCancelled bool
		hasRunning   bool
		hasPending   bool
		hasBlocked   bool
		hasUnknown   bool
	)
	for _, wf := range workflows {
		switch strings.ToLower(strings.TrimSpace(wf.Status)) {
		case "failed", "error", "timed_out", "timeout":
			hasFailed = true
		case "cancelled", "canceled":
			hasCancelled = true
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
	switch {
	case hasFailed:
		return "failed"
	case hasCancelled:
		return "cancelled"
	case hasRunning:
		return "running"
	case hasPending:
		return "pending"
	case hasBlocked:
		return "blocked"
	case hasUnknown:
		return "unknown"
	default:
		return "success"
	}
}
