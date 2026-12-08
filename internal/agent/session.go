package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/alyraffauf/thimble/internal/gitcmd"
	"github.com/alyraffauf/thimble/internal/llm"
	"github.com/alyraffauf/thimble/internal/reviewformat"
	"github.com/alyraffauf/thimble/internal/spindle"
	"github.com/alyraffauf/thimble/internal/tangledclient"
)

// TangledReader defines the read-only Tangled and Spindle operations invoked by
// in-process browsing and CI inspection tools.
type TangledReader interface {
	ViewRepo(ctx context.Context, repoRef string) (*tangledclient.RepoView, error)
	ViewPullRequest(ctx context.Context, repoRef, rkey string) (*tangledclient.TicketDetailView, error)
	DiffPullRequest(ctx context.Context, repoRef, rkey string) (*tangledclient.PullDiffView, error)
	ListIssues(ctx context.Context, repoRef string, opts tangledclient.ListItemsOptions) (*tangledclient.TicketListView, error)
	ViewIssue(ctx context.Context, repoRef, rkey string) (*tangledclient.TicketDetailView, error)
	ListPipelines(ctx context.Context, repoRef string, limit int) (*tangledclient.PipelineListView, error)
	ViewPipeline(ctx context.Context, repoRef, pipelineID string) (*spindle.Pipeline, error)
	PipelineStatus(ctx context.Context, repoRef string) (*tangledclient.PipelineStatusView, error)
	CollectPipelineLogs(ctx context.Context, repoRef, pipelineID string, opts spindle.LogCollectionOptions) (*spindle.LogCollectionResult, error)
}

// TangledWriter defines the authenticated PR comment write operation invoked by
// the review submission tool.
type TangledWriter interface {
	CommentOnPullRequest(ctx context.Context, repoRef, rkey, body string, opts tangledclient.CommentOptions) (*tangledclient.CreatedRecordResult, error)
}

// TangledService combines TangledReader and TangledWriter. *tangledclient.Client
// implements this interface.
type TangledService interface {
	TangledReader
	TangledWriter
}

// ToolHandler executes a single tool call with raw JSON object input.
type ToolHandler func(ctx context.Context, input json.RawMessage) (string, error)

// Tool pairs a provider-visible schema with its in-process handler.
type Tool struct {
	Def     llm.ToolDef
	Handler ToolHandler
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

var (
	// ErrNoSubmission is wrapped by NoSubmissionError whenever a review loop
	// finishes without a confirmed PR comment receipt.
	ErrNoSubmission = errors.New("review finished without posting a comment")

	// ErrMaxTurnsWithoutReview is wrapped alongside ErrNoSubmission when the
	// review loop exhausts max_turns without posting any comment.
	ErrMaxTurnsWithoutReview = errors.New("review exhausted max_turns without posting a comment")

	// ErrSubmissionAmbiguous is returned when a comment write returned an
	// ambiguous outcome and subsequent duplicate writes were suppressed.
	ErrSubmissionAmbiguous = errors.New("comment submission outcome is ambiguous; refusing duplicate write")
)

// NoSubmissionError records a terminal review outcome that produced no
// confirmed PR comment receipt, preserving StopReason for diagnosis.
type NoSubmissionError struct {
	StopReason string
	Turns      int
}

func (e *NoSubmissionError) Error() string {
	if e.StopReason == llm.StopMaxTurns {
		return fmt.Sprintf("%s (turns=%d)", ErrMaxTurnsWithoutReview, e.Turns)
	}
	return fmt.Sprintf("%s (stop_reason=%s, turns=%d)", ErrNoSubmission, e.StopReason, e.Turns)
}

func (e *NoSubmissionError) Unwrap() []error {
	if e.StopReason == llm.StopMaxTurns {
		return []error{ErrMaxTurnsWithoutReview, ErrNoSubmission}
	}
	return []error{ErrNoSubmission}
}

// ReviewRequest configures a single PR review turn.
type ReviewRequest struct {
	WorkspaceDir         string
	TicketURI            string
	TicketCID            string
	BaseOID              string
	HeadOID              string
	DiffBaseURL          string
	HasPinnedDiff        bool
	PinnedDiff           string
	ResumeSessionID      string
	SkipConversationSave bool
	ReviewMode           ReviewMode
	SkipWalkthrough      bool
	ReplyToURI           string
	ReplyToCID           string
	UpdateSummaryRkey    string
	CreateRkey           string
	ReviewMeta           reviewformat.Meta
	AllowedRepoDID       string
	AllowedRepos         []string
	AllowedRkey          string
	BuildPrompt          func(resumed bool) string
	// CleanupContext optionally supplies the context for post-review
	// persistence (the conversation save). The daemon passes a factory bound
	// to its shared shutdown deadline so the save never outlasts shutdown;
	// when nil, the save uses a fresh context bounded only by timeout.
	CleanupContext func(timeout time.Duration) (context.Context, context.CancelFunc)
}

// SessionMetadata captures harness and model provenance for a review session.
type SessionMetadata struct {
	AgentName string
	ModelID   string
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
	SessionID       string
	Resumed         bool
	StopReason      string
	Provider        string
	Turns           int
	Usage           llm.Usage
	MetricsRecorded bool
	Metadata        SessionMetadata
	PostedComments  []CommentReceipt
	// PostedFindings are the structured findings of a posted full review.
	PostedFindings []reviewformat.Finding
}

// SessionContext carries review formatting provenance and target PR scoping
// rules enforced by the in-process Tangled tools.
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

// HasRepoScope reports whether at least one allowed repository identifier is
// configured on the session.
func (sc SessionContext) HasRepoScope() bool {
	if strings.TrimSpace(sc.AllowedRepoDID) != "" {
		return true
	}
	for _, allowed := range sc.AllowedRepos {
		if strings.TrimSpace(allowed) != "" {
			return true
		}
	}
	return false
}

// AllowsRepo verifies that repo refers to the reviewed repository assigned to
// this session. It fails closed when no repository scope is configured.
func (sc SessionContext) AllowsRepo(repo string) error {
	repo = strings.TrimSpace(repo)
	if !sc.HasRepoScope() {
		return errors.New("session context missing required repository scope")
	}
	if strings.TrimSpace(sc.AllowedRepoDID) != "" && strings.EqualFold(repo, strings.TrimSpace(sc.AllowedRepoDID)) {
		return nil
	}
	for _, allowed := range sc.AllowedRepos {
		if a := strings.TrimSpace(allowed); a != "" && strings.EqualFold(repo, a) {
			return nil
		}
	}
	return fmt.Errorf("tool is scoped to %v; refusing repo %q", sc.AllowedRepos, repo)
}

// AllowsTarget verifies that a comment_on_pull_request call targets the PR
// assigned to this review session when target scoping is configured.
func (sc SessionContext) AllowsTarget(repo, rkey string) error {
	repo = strings.TrimSpace(repo)
	rkey = strings.TrimSpace(rkey)
	if sc.HasRepoScope() {
		if err := sc.AllowsRepo(repo); err != nil {
			return fmt.Errorf("comment_on_pull_request is scoped to %v; refusing repo %q", sc.AllowedRepos, repo)
		}
	}
	if strings.TrimSpace(sc.AllowedRkey) != "" && rkey != strings.TrimSpace(sc.AllowedRkey) {
		return fmt.Errorf("comment_on_pull_request is scoped to PR %q; refusing rkey %q", sc.AllowedRkey, rkey)
	}
	return nil
}

func truncateText(s string, maxBytes int) string {
	out, _ := gitcmd.ClipUTF8WithNotice(s, maxBytes, "\n... (truncated)")
	return out
}

// decodeToolArgs decodes raw JSON object tool input into dst. When strict is
// true, unknown fields are rejected. Trailing non-whitespace tokens are always
// rejected.
//
//nolint:forbidigo // JSON decoding boundary accepting caller-typed tool argument structs
func decodeToolArgs(raw json.RawMessage, dst any, strict bool) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		trimmed = []byte("{}")
	}
	if trimmed[0] != '{' {
		return errors.New("arguments must be a JSON object")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	if strict {
		dec.DisallowUnknownFields()
	}
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var trailing json.RawMessage
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return errors.New("unexpected trailing JSON data in arguments")
	}
	return nil
}
