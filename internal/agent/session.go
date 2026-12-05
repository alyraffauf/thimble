package agent

import (
	"context"
	"fmt"
	"strings"

	"github.com/alyraffauf/thimble/internal/reviewformat"
	"github.com/alyraffauf/thimble/internal/spindle"
	"github.com/alyraffauf/thimble/internal/tangledclient"
)

// TangledService defines the Tangled operations invoked by in-process review
// tools. *tangledclient.Client implements this interface.
type TangledService interface {
	ViewRepo(ctx context.Context, repoRef string) (*tangledclient.RepoView, error)
	ViewPullRequest(ctx context.Context, repoRef, rkey string) (*tangledclient.TicketDetailView, error)
	DiffPullRequest(ctx context.Context, repoRef, rkey string) (*tangledclient.PullDiffView, error)
	ListIssues(ctx context.Context, repoRef string, opts tangledclient.ListItemsOptions) (*tangledclient.TicketListView, error)
	ViewIssue(ctx context.Context, repoRef, rkey string) (*tangledclient.TicketDetailView, error)
	ListPipelines(ctx context.Context, repoRef string) (*tangledclient.PipelineListView, error)
	ViewPipeline(ctx context.Context, repoRef, pipelineID string) (*spindle.Pipeline, error)
	PipelineStatus(ctx context.Context, repoRef string) (*tangledclient.PipelineStatusView, error)
	CollectPipelineLogs(ctx context.Context, repoRef, pipelineID string, opts spindle.LogCollectionOptions) (*spindle.LogCollectionResult, error)
	CommentOnPullRequest(ctx context.Context, repoRef, rkey, body string, opts tangledclient.CommentOptions) (*tangledclient.CreatedRecordResult, error)
}

// ReviewMode controls the structured comment_on_pull_request schema and
// template validation enforced during a review session.
type ReviewMode string

const (
	// ReviewModeRaw accepts a plain Markdown body (used by low-level tests).
	ReviewModeRaw ReviewMode = ""
	// ReviewModeFull enforces the structured full-review schema (walkthrough,
	// review_summary, typed findings, minor_suggestions, and verdict enum).
	ReviewModeFull ReviewMode = "full"
	// ReviewModeWalkthrough enforces the structured walkthrough-only schema.
	ReviewModeWalkthrough ReviewMode = "walkthrough"
)

// ReviewRequest configures a single PR review turn.
type ReviewRequest struct {
	WorkspaceDir      string
	TicketURI         string
	TicketCID         string
	BaseOID           string
	HeadOID           string
	DiffBaseURL       string
	HasPinnedDiff     bool
	PinnedDiff        string
	ResumeSessionID   string
	ReadOnlySession   bool
	ReviewMode        ReviewMode
	SkipWalkthrough   bool
	ReplyToURI        string
	ReplyToCID        string
	UpdateSummaryRkey string
	ReviewMeta        reviewformat.Meta
	AllowedRepoDID    string
	AllowedRepos      []string
	AllowedRkey       string
	BuildPrompt       func(resumed bool) string
}

// SessionMetadata captures harness and model provenance for a review session.
type SessionMetadata struct {
	AgentName    string
	AgentVersion string
	ModelID      string
}

// CommentReceipt records a PR comment posted or updated during a review session.
type CommentReceipt struct {
	URI         string `json:"uri"`
	CID         string `json:"cid"`
	CommentRkey string `json:"comment_rkey,omitempty"`
	Updated     bool   `json:"updated,omitempty"`
	Repo        string `json:"repo"`
	Rkey        string `json:"rkey"`
	ModelID     string `json:"model_id,omitempty"`
	AgentName   string `json:"agent_name,omitempty"`
}

// ReviewResult contains the outcome of a completed review turn.
type ReviewResult struct {
	SessionID      string
	Resumed        bool
	StopReason     string
	OutputText     string
	Metadata       SessionMetadata
	PostedComments []CommentReceipt
}

// SessionContext carries review formatting provenance and target PR scoping
// rules enforced by the in-process comment_on_pull_request and diff_pull_request tools.
type SessionContext struct {
	Meta              reviewformat.Meta
	AllowedRepoDID    string
	AllowedRepos      []string
	AllowedRkey       string
	TicketURI         string
	TicketCID         string
	BaseOID           string
	HeadOID           string
	DiffBaseURL       string
	HasPinnedDiff     bool
	PinnedDiff        string
	ReviewMode        ReviewMode
	SkipWalkthrough   bool
	ReplyToURI        string
	ReplyToCID        string
	UpdateSummaryRkey string
}

// AllowsTarget verifies that a comment_on_pull_request call targets the PR
// assigned to this review session when target scoping is configured.
func (sc SessionContext) AllowsTarget(repo, rkey string) error {
	repo = strings.TrimSpace(repo)
	rkey = strings.TrimSpace(rkey)
	if len(sc.AllowedRepos) > 0 || strings.TrimSpace(sc.AllowedRepoDID) != "" {
		matched := false
		if strings.TrimSpace(sc.AllowedRepoDID) != "" && strings.EqualFold(repo, strings.TrimSpace(sc.AllowedRepoDID)) {
			matched = true
		}
		for _, allowed := range sc.AllowedRepos {
			if strings.EqualFold(repo, strings.TrimSpace(allowed)) {
				matched = true
				break
			}
		}
		if !matched {
			return fmt.Errorf("comment_on_pull_request is scoped to %v; refusing repo %q", sc.AllowedRepos, repo)
		}
	}
	if strings.TrimSpace(sc.AllowedRkey) != "" && rkey != strings.TrimSpace(sc.AllowedRkey) {
		return fmt.Errorf("comment_on_pull_request is scoped to PR %q; refusing rkey %q", sc.AllowedRkey, rkey)
	}
	return nil
}
