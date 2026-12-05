package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/alyraffauf/thimble/internal/reviewformat"
	"github.com/alyraffauf/thimble/internal/spindle"
	"github.com/alyraffauf/thimble/internal/tangledclient"
)

type tangledToolbox struct {
	svc        TangledService
	sessionCtx SessionContext
	receipts   []CommentReceipt
}

func newTangledToolbox(svc TangledService, sc SessionContext) *tangledToolbox {
	return &tangledToolbox{
		svc:        svc,
		sessionCtx: sc,
	}
}

func (tb *tangledToolbox) tools() []Tool {
	return []Tool{
		{
			Def: ToolDef{
				Name:        "view_repo",
				Description: "Get repository metadata, label definitions, and latest pipeline if available.",
				InputSchema: objectSchema(map[string]any{
					"repo": strProp("Target repository as owner/repo or repo DID"),
				}, "repo"),
			},
			Handler: tb.viewRepo,
		},
		{
			Def: ToolDef{
				Name:        "view_pull_request",
				Description: "Read a pull request's details, latest patch metadata, and comments by record key.",
				InputSchema: objectSchema(map[string]any{
					"repo": strProp("Target repository as owner/repo or repo DID"),
					"rkey": strProp("Record key of the pull request"),
				}, "repo", "rkey"),
			},
			Handler: tb.viewPullRequest,
		},
		{
			Def: ToolDef{
				Name:        "diff_pull_request",
				Description: "Read the reviewed pull request patch for code review.",
				InputSchema: objectSchema(map[string]any{
					"repo": strProp("Target repository as owner/repo or repo DID"),
					"rkey": strProp("Record key of the pull request"),
				}, "repo", "rkey"),
			},
			Handler: tb.diffPullRequest,
		},
		{
			Def: ToolDef{
				Name:        "list_issues",
				Description: "List issues and their record keys in a repository.",
				InputSchema: objectSchema(map[string]any{
					"repo":   strProp("Target repository as owner/repo or repo DID"),
					"author": strProp("Filter by author DID or handle"),
					"state":  strProp("Filter by item state"),
					"labels": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Exact label names that must all match"},
					"limit":  map[string]any{"type": "integer", "description": "Maximum number of items (1-100, default 50)"},
					"order":  strProp("Sort order (newest or oldest)"),
				}, "repo"),
			},
			Handler: tb.listIssues,
		},
		{
			Def: ToolDef{
				Name:        "view_issue",
				Description: "Read an issue's details and comments by record key.",
				InputSchema: objectSchema(map[string]any{
					"repo": strProp("Target repository as owner/repo or repo DID"),
					"rkey": strProp("Record key of the issue"),
				}, "repo", "rkey"),
			},
			Handler: tb.viewIssue,
		},
		{
			Def: ToolDef{
				Name:        "list_pipelines",
				Description: "List CI pipelines for a repository (newest first).",
				InputSchema: objectSchema(map[string]any{
					"repo":  strProp("Target repository as owner/repo or repo DID"),
					"limit": map[string]any{"type": "integer", "description": "Maximum pipelines to return (default 10, max 30)"},
				}, "repo"),
			},
			Handler: tb.listPipelines,
		},
		{
			Def: ToolDef{
				Name:        "view_pipeline",
				Description: "Get a CI pipeline and its workflow results.",
				InputSchema: objectSchema(map[string]any{
					"repo":        strProp("Target repository as owner/repo or repo DID"),
					"pipeline_id": strProp("Pipeline identifier from list_pipelines"),
				}, "repo", "pipeline_id"),
			},
			Handler: tb.viewPipeline,
		},
		{
			Def: ToolDef{
				Name:        "pipeline_status",
				Description: "Get the latest CI pipeline status for a repository.",
				InputSchema: objectSchema(map[string]any{
					"repo": strProp("Target repository as owner/repo or repo DID"),
				}, "repo"),
			},
			Handler: tb.pipelineStatus,
		},
		{
			Def: ToolDef{
				Name:        "pipeline_logs",
				Description: "Read CI pipeline logs within time and output limits. When output exceeds the tool limit, the tail (most recent lines) is preserved.",
				InputSchema: objectSchema(map[string]any{
					"repo":            strProp("Target repository as owner/repo or repo DID"),
					"pipeline_id":     strProp("Pipeline ID; omit for the latest pipeline"),
					"workflows":       map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional workflow names to include"},
					"max_events":      map[string]any{"type": "integer", "description": "Maximum log events (default 200, max 2000)"},
					"max_bytes":       map[string]any{"type": "integer", "description": "Maximum response bytes (default 24576, max 131072)"},
					"timeout_seconds": map[string]any{"type": "number", "description": "Collection timeout in seconds (default 10, max 30)"},
				}, "repo"),
			},
			Handler: tb.pipelineLogs,
		},
		tb.commentTool(),
	}
}

func (tb *tangledToolbox) commentTool() Tool {
	switch tb.sessionCtx.ReviewMode {
	case ReviewModeFull:
		findingSchema := map[string]any{
			"type": "object",
			"properties": map[string]any{
				"category": map[string]any{
					"type":        "string",
					"enum":        reviewformat.ValidFindingCategories,
					"description": "Impact category of the finding.",
				},
				"file": strProp("Repo-relative file path (e.g. cache.go or internal/daemon/review.go)."),
				"line": map[string]any{
					"type":        "integer",
					"minimum":     1,
					"description": "1-based line number in the diff (omit only for whole-file findings).",
				},
				"end_line": map[string]any{
					"type":        "integer",
					"minimum":     1,
					"description": "Optional inclusive end line for multi-line findings.",
				},
				"side": map[string]any{
					"type":        "string",
					"enum":        reviewformat.ValidDiffSides,
					"description": "Diff side for line anchor: R for head lines (default) or L for base/deleted lines.",
				},
				"headline": strProp("Short single-line finding summary without Markdown line breaks."),
				"details":  strProp("Markdown explanation of why the issue matters and a concrete fix in a fenced code or diff block. Do not include <details> tags or a Verdict line."),
			},
			"required":             []string{"category", "file", "headline", "details"},
			"additionalProperties": false,
		}

		props := map[string]any{
			"repo":           strProp("Target repository as owner/repo or repo DID"),
			"rkey":           strProp("Record key of the pull request"),
			"review_summary": strProp("1-2 sentences leading with the conclusion or what was checked. Do not include <details> tags or a Verdict line."),
			"findings": map[string]any{
				"type":        "array",
				"items":       findingSchema,
				"description": "Substantive findings for this PR. Pass an empty array [] if there are no substantive findings.",
			},
			"minor_suggestions": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": "Optional non-blocking suggestions (such as missing tests or API clarity improvements). Omit or pass [] if none.",
			},
			"verdict": map[string]any{
				"type":        "string",
				"enum":        reviewformat.ValidVerdicts,
				"description": "Final review verdict chosen from the allowed options. Must be \"Mergeable as-is\" if and only if findings is empty.",
			},
		}
		required := []string{"repo", "rkey", "review_summary", "findings", "verdict"}
		if !tb.sessionCtx.SkipWalkthrough {
			props["walkthrough"] = strProp("Brief dependency-ordered guided reading of the change (1-2 sentence lead plus numbered stops). Do not include <details> tags or a Verdict line.")
			required = append(required, "walkthrough")
		}
		schema := objectSchema(props, required...)
		schema["additionalProperties"] = false
		return Tool{
			Def: ToolDef{
				Name: "comment_on_pull_request",
				Description: "Post a structured pull request review comment. " +
					"Thimble validates all fields and renders the bot header, sibling collapsed <details> sections, Tangled diff links, and bottom verdict automatically.",
				InputSchema: schema,
			},
			Handler: tb.commentOnPullRequest,
		}

	case ReviewModeWalkthrough:
		schema := objectSchema(map[string]any{
			"repo":        strProp("Target repository as owner/repo or repo DID"),
			"rkey":        strProp("Record key of the pull request"),
			"walkthrough": strProp("Dependency-ordered guided reading of the change (1-2 sentence lead plus numbered stops). Do not include <details> tags or a Verdict line."),
		}, "repo", "rkey", "walkthrough")
		schema["additionalProperties"] = false
		return Tool{
			Def: ToolDef{
				Name: "comment_on_pull_request",
				Description: "Post a structured walkthrough comment on the target pull request. " +
					"Thimble validates the walkthrough and wraps it in a collapsed <details> block with its bot header automatically.",
				InputSchema: schema,
			},
			Handler: tb.commentOnPullRequest,
		}

	default:
		return Tool{
			Def: ToolDef{
				Name: "comment_on_pull_request",
				Description: "Post a Markdown comment on the target pull request. " +
					"Thimble automatically adds its bot disclosure/model/commit header, " +
					"so pass only the Markdown body.",
				InputSchema: objectSchema(map[string]any{
					"repo": strProp("Target repository as owner/repo or repo DID"),
					"rkey": strProp("Record key of the pull request"),
					"body": strProp("Markdown review body without bot banner or model signature"),
				}, "repo", "rkey", "body"),
			},
			Handler: tb.commentOnPullRequest,
		}
	}
}

func (tb *tangledToolbox) viewRepo(ctx context.Context, raw json.RawMessage) (string, error) {
	var in struct {
		Repo string `json:"repo"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return "", fmt.Errorf("invalid view_repo arguments: %w", err)
	}
	if err := requireArg("repo", in.Repo); err != nil {
		return "", err
	}
	res, err := tb.svc.ViewRepo(ctx, in.Repo)
	return marshalToolResult(res, err)
}

func (tb *tangledToolbox) viewPullRequest(ctx context.Context, raw json.RawMessage) (string, error) {
	var in struct {
		Repo string `json:"repo"`
		Rkey string `json:"rkey"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return "", fmt.Errorf("invalid view_pull_request arguments: %w", err)
	}
	if err := requireArg("repo", in.Repo); err != nil {
		return "", err
	}
	if err := requireArg("rkey", in.Rkey); err != nil {
		return "", err
	}
	res, err := tb.svc.ViewPullRequest(ctx, in.Repo, in.Rkey)
	if err != nil {
		return "", err
	}
	return marshalToolResult(trimTicketDetailForTool(res), nil)
}

func (tb *tangledToolbox) diffPullRequest(ctx context.Context, raw json.RawMessage) (string, error) {
	var in struct {
		Repo string `json:"repo"`
		Rkey string `json:"rkey"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return "", fmt.Errorf("invalid diff_pull_request arguments: %w", err)
	}
	if err := requireArg("repo", in.Repo); err != nil {
		return "", err
	}
	if err := requireArg("rkey", in.Rkey); err != nil {
		return "", err
	}
	// Pin the diff for the active PR review target so mid-review pushes cannot
	// mix findings from a newer patch round with the reviewed head's metadata.
	if (tb.sessionCtx.HasPinnedDiff || tb.sessionCtx.PinnedDiff != "") && tb.sessionCtx.AllowsTarget(in.Repo, in.Rkey) == nil {
		return marshalToolResult(trimPullDiffForTool(&tangledclient.PullDiffView{
			URI:   tb.sessionCtx.TicketURI,
			CID:   tb.sessionCtx.TicketCID,
			Rkey:  in.Rkey,
			Base:  tb.sessionCtx.BaseOID,
			Head:  tb.sessionCtx.HeadOID,
			Patch: tb.sessionCtx.PinnedDiff,
		}), nil)
	}
	res, err := tb.svc.DiffPullRequest(ctx, in.Repo, in.Rkey)
	if err != nil {
		return "", err
	}
	return marshalToolResult(trimPullDiffForTool(res), nil)
}

func (tb *tangledToolbox) listIssues(ctx context.Context, raw json.RawMessage) (string, error) {
	var in struct {
		Repo   string   `json:"repo"`
		Author string   `json:"author"`
		State  string   `json:"state"`
		Labels []string `json:"labels"`
		Limit  int      `json:"limit"`
		Order  string   `json:"order"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return "", fmt.Errorf("invalid list_issues arguments: %w", err)
	}
	if err := requireArg("repo", in.Repo); err != nil {
		return "", err
	}
	res, err := tb.svc.ListIssues(ctx, in.Repo, tangledclient.ListItemsOptions{
		Author: in.Author,
		State:  in.State,
		Labels: in.Labels,
		Limit:  clampInt(in.Limit, 25, 50),
		Order:  in.Order,
	})
	return marshalToolResult(res, err)
}

func (tb *tangledToolbox) viewIssue(ctx context.Context, raw json.RawMessage) (string, error) {
	var in struct {
		Repo string `json:"repo"`
		Rkey string `json:"rkey"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return "", fmt.Errorf("invalid view_issue arguments: %w", err)
	}
	if err := requireArg("repo", in.Repo); err != nil {
		return "", err
	}
	if err := requireArg("rkey", in.Rkey); err != nil {
		return "", err
	}
	res, err := tb.svc.ViewIssue(ctx, in.Repo, in.Rkey)
	if err != nil {
		return "", err
	}
	return marshalToolResult(trimTicketDetailForTool(res), nil)
}

func (tb *tangledToolbox) listPipelines(ctx context.Context, raw json.RawMessage) (string, error) {
	var in struct {
		Repo  string `json:"repo"`
		Limit int    `json:"limit"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return "", fmt.Errorf("invalid list_pipelines arguments: %w", err)
	}
	if err := requireArg("repo", in.Repo); err != nil {
		return "", err
	}
	res, err := tb.svc.ListPipelines(ctx, in.Repo)
	if err != nil {
		return "", err
	}
	limit := clampInt(in.Limit, 10, 30)
	if res != nil && len(res.Pipelines) > limit {
		return marshalToolResult(map[string]any{
			"repo":      res.Repo,
			"pipelines": res.Pipelines[:limit],
			"total":     len(res.Pipelines),
			"truncated": true,
		}, nil)
	}
	return marshalToolResult(res, nil)
}

func (tb *tangledToolbox) viewPipeline(ctx context.Context, raw json.RawMessage) (string, error) {
	var in struct {
		Repo       string `json:"repo"`
		PipelineID string `json:"pipeline_id"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return "", fmt.Errorf("invalid view_pipeline arguments: %w", err)
	}
	if err := requireArg("repo", in.Repo); err != nil {
		return "", err
	}
	if err := requireArg("pipeline_id", in.PipelineID); err != nil {
		return "", err
	}
	res, err := tb.svc.ViewPipeline(ctx, in.Repo, in.PipelineID)
	return marshalToolResult(res, err)
}

func (tb *tangledToolbox) pipelineStatus(ctx context.Context, raw json.RawMessage) (string, error) {
	var in struct {
		Repo string `json:"repo"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return "", fmt.Errorf("invalid pipeline_status arguments: %w", err)
	}
	if err := requireArg("repo", in.Repo); err != nil {
		return "", err
	}
	res, err := tb.svc.PipelineStatus(ctx, in.Repo)
	return marshalToolResult(res, err)
}

func (tb *tangledToolbox) pipelineLogs(ctx context.Context, raw json.RawMessage) (string, error) {
	var in struct {
		Repo           string   `json:"repo"`
		PipelineID     string   `json:"pipeline_id"`
		Workflows      []string `json:"workflows"`
		MaxEvents      int      `json:"max_events"`
		MaxBytes       int      `json:"max_bytes"`
		TimeoutSeconds float64  `json:"timeout_seconds"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return "", fmt.Errorf("invalid pipeline_logs arguments: %w", err)
	}
	if err := requireArg("repo", in.Repo); err != nil {
		return "", err
	}
	timeout := 10 * time.Second
	if in.TimeoutSeconds > 0 {
		if in.TimeoutSeconds > 30 {
			in.TimeoutSeconds = 30
		}
		timeout = time.Duration(in.TimeoutSeconds * float64(time.Second))
	}
	res, err := tb.svc.CollectPipelineLogs(ctx, in.Repo, in.PipelineID, spindle.LogCollectionOptions{
		Workflows: in.Workflows,
		MaxEvents: clampInt(in.MaxEvents, 200, 2000),
		MaxBytes:  clampInt(in.MaxBytes, 24*1024, 128*1024),
		Timeout:   timeout,
	})
	if err != nil {
		return "", err
	}
	return marshalToolResult(trimPipelineLogsForTool(res, maxToolOutputBytes), nil)
}

func decodeStrictJSON(raw json.RawMessage, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	return nil
}

func (tb *tangledToolbox) commentOnPullRequest(ctx context.Context, raw json.RawMessage) (string, error) {
	var (
		repo    string
		rkey    string
		body    string
		verdict reviewformat.Verdict
	)

	switch tb.sessionCtx.ReviewMode {
	case ReviewModeFull:
		var in struct {
			Repo             string                 `json:"repo"`
			Rkey             string                 `json:"rkey"`
			Walkthrough      string                 `json:"walkthrough"`
			ReviewSummary    string                 `json:"review_summary"`
			Findings         []reviewformat.Finding `json:"findings"`
			MinorSuggestions []string               `json:"minor_suggestions"`
			Verdict          reviewformat.Verdict   `json:"verdict"`
		}
		if err := decodeStrictJSON(raw, &in); err != nil {
			return "", fmt.Errorf("invalid comment_on_pull_request arguments: %w", err)
		}
		if err := requireArg("repo", in.Repo); err != nil {
			return "", err
		}
		if err := requireArg("rkey", in.Rkey); err != nil {
			return "", err
		}
		if in.Findings == nil {
			return "", errors.New("findings array is required (pass [] when there are no substantive findings)")
		}
		rendered, err := reviewformat.RenderReview(reviewformat.StructuredReview{
			Walkthrough:      in.Walkthrough,
			ReviewSummary:    in.ReviewSummary,
			Findings:         in.Findings,
			MinorSuggestions: in.MinorSuggestions,
			Verdict:          in.Verdict,
		}, reviewformat.RenderOptions{
			RequireWalkthrough: !tb.sessionCtx.SkipWalkthrough,
			SkipWalkthrough:    tb.sessionCtx.SkipWalkthrough,
			DiffBaseURL:        tb.sessionCtx.DiffBaseURL,
		})
		if err != nil {
			return "", err
		}
		parsedVerdict, err := reviewformat.ParseVerdict(string(in.Verdict))
		if err != nil {
			return "", err
		}
		repo = in.Repo
		rkey = in.Rkey
		body = rendered
		verdict = parsedVerdict

	case ReviewModeWalkthrough:
		var in struct {
			Repo        string `json:"repo"`
			Rkey        string `json:"rkey"`
			Walkthrough string `json:"walkthrough"`
		}
		if err := decodeStrictJSON(raw, &in); err != nil {
			return "", fmt.Errorf("invalid comment_on_pull_request arguments: %w", err)
		}
		if err := requireArg("repo", in.Repo); err != nil {
			return "", err
		}
		if err := requireArg("rkey", in.Rkey); err != nil {
			return "", err
		}
		rendered, err := reviewformat.RenderWalkthrough(in.Walkthrough)
		if err != nil {
			return "", err
		}
		repo = in.Repo
		rkey = in.Rkey
		body = rendered

	default:
		var in struct {
			Repo string `json:"repo"`
			Rkey string `json:"rkey"`
			Body string `json:"body"`
		}
		if err := json.Unmarshal(raw, &in); err != nil {
			return "", fmt.Errorf("invalid comment_on_pull_request arguments: %w", err)
		}
		if err := requireArg("repo", in.Repo); err != nil {
			return "", err
		}
		if err := requireArg("rkey", in.Rkey); err != nil {
			return "", err
		}
		if err := requireArg("body", in.Body); err != nil {
			return "", err
		}
		repo = in.Repo
		rkey = in.Rkey
		body = in.Body
	}

	hasRepoScope := strings.TrimSpace(tb.sessionCtx.AllowedRepoDID) != "" || len(tb.sessionCtx.AllowedRepos) > 0
	if !hasRepoScope || strings.TrimSpace(tb.sessionCtx.AllowedRkey) == "" {
		return "", errors.New("session context missing required repo/PR scope; refusing to post comment")
	}
	if err := tb.sessionCtx.AllowsTarget(repo, rkey); err != nil {
		return "", err
	}

	// One final review/command submission per run: if the model already posted
	// a comment during this turn, return its existing receipt instead of
	// creating a duplicate comment or corrupting the summary pointer.
	if len(tb.receipts) > 0 {
		existing := tb.receipts[0]
		return marshalToolResult(&tangledclient.CreatedRecordResult{
			URI:      existing.URI,
			CID:      existing.CID,
			Rkey:     existing.CommentRkey,
			Updated:  existing.Updated,
			Warnings: []string{"comment already posted for this review run; returning existing receipt"},
		}, nil)
	}

	meta := tb.sessionCtx.Meta
	meta.Verdict = verdict

	formatted := reviewformat.Format(body, meta)
	replyURI := strings.TrimSpace(tb.sessionCtx.ReplyToURI)
	replyCID := strings.TrimSpace(tb.sessionCtx.ReplyToCID)
	updateRkey := strings.TrimSpace(tb.sessionCtx.UpdateSummaryRkey)
	if (replyURI != "" || replyCID != "") && (replyURI == "" || replyCID == "") {
		return "", errors.New("session context has incomplete replyTo reference")
	}
	if replyURI != "" && updateRkey != "" {
		return "", errors.New("session context cannot specify both ReplyToURI and UpdateSummaryRkey")
	}

	opts := tangledclient.CommentOptions{
		ExpectedRepoDID: tb.sessionCtx.AllowedRepoDID,
		TicketURI:       tb.sessionCtx.TicketURI,
		TicketCID:       tb.sessionCtx.TicketCID,
		ReplyToURI:      replyURI,
		ReplyToCID:      replyCID,
		UpdateRkey:      updateRkey,
	}

	created, err := tb.svc.CommentOnPullRequest(ctx, repo, rkey, formatted, opts)
	if err != nil && opts.UpdateRkey != "" && errors.Is(err, tangledclient.ErrSummaryUpdateUnavailable) {
		// Only fall back to creating a new comment on a definite non-committed
		// rejection (missing putRecord OAuth scope, deleted summary record, or
		// 4xx knot rejection), never on an ambiguous network/timeout error.
		fallbackOpts := opts
		fallbackOpts.UpdateRkey = ""
		var fallbackErr error
		created, fallbackErr = tb.svc.CommentOnPullRequest(ctx, repo, rkey, formatted, fallbackOpts)
		if fallbackErr == nil {
			created.Warnings = append(created.Warnings, fmt.Sprintf("in-place summary update unavailable (%v); posted new comment instead", err))
			err = nil
		} else {
			err = fallbackErr
		}
	}
	if err != nil {
		return "", err
	}

	tb.receipts = append(tb.receipts, CommentReceipt{
		URI:         created.URI,
		CID:         created.CID,
		CommentRkey: created.Rkey,
		Updated:     created.Updated,
		Repo:        repo,
		Rkey:        rkey,
		ModelID:     meta.ModelID,
		AgentName:   meta.AgentName,
	})

	return marshalToolResult(created, nil)
}

func trimTicketDetailForTool(in *tangledclient.TicketDetailView) *tangledclient.TicketDetailView {
	if in == nil {
		return nil
	}
	out := *in
	out.Body = truncateText(out.Body, 12*1024)
	if len(in.Comments) > 0 {
		const (
			maxComments        = 30
			maxCommentBodySize = 2 * 1024
		)
		start := 0
		if len(in.Comments) > maxComments {
			start = len(in.Comments) - maxComments
		}
		trimmed := make([]tangledclient.CommentInfo, 0, len(in.Comments)-start)
		for _, c := range in.Comments[start:] {
			c.Body = truncateText(c.Body, maxCommentBodySize)
			trimmed = append(trimmed, c)
		}
		out.Comments = trimmed
	}
	return &out
}

func trimPullDiffForTool(in *tangledclient.PullDiffView) *tangledclient.PullDiffView {
	if in == nil {
		return nil
	}
	out := *in
	// Reserve headroom for JSON wrapper fields and escaping so the result stays valid JSON.
	out.Patch = truncateText(out.Patch, maxToolOutputBytes-4096)
	return &out
}

// trimPipelineLogsForTool keeps the tail of CI log events when serialized JSON
// would exceed maxBytes, since build and test failures appear at the end.
func trimPipelineLogsForTool(in *spindle.LogCollectionResult, maxBytes int) *spindle.LogCollectionResult {
	if in == nil || maxBytes <= 0 {
		return in
	}
	out := *in
	if len(in.Events) > 0 {
		out.Events = make([]spindle.PipelineLogEvent, len(in.Events))
		copy(out.Events, in.Events)
		for i := range out.Events {
			if out.Events[i].Data != nil && len(out.Events[i].Data.Content) > 1024 {
				d := *out.Events[i].Data
				d.Content = truncateText(d.Content, 1024)
				out.Events[i].Data = &d
			}
		}
	}

	raw, err := json.Marshal(&out)
	if err != nil || len(raw) <= maxBytes {
		return &out
	}

	total := len(out.Events)
	dropped := 0
	for len(out.Events) > 1 {
		// Drop from the front in chunks to converge quickly while keeping the tail.
		step := max(len(out.Events)/4, 1)
		out.Events = out.Events[step:]
		dropped += step
		out.EventCount = len(out.Events)
		out.Truncated = true
		out.Description = fmt.Sprintf("omitted %d earliest of %d log events to fit tool output limit (tail preserved)", dropped, total)
		if raw, err := json.Marshal(&out); err == nil && len(raw) <= maxBytes {
			return &out
		}
	}
	return &out
}

func objectSchema(props map[string]any, required ...string) map[string]any {
	schema := map[string]any{
		"type":       "object",
		"properties": props,
	}
	if len(required) > 0 {
		schema["required"] = required
	}
	return schema
}

func strProp(desc string) map[string]any {
	return map[string]any{
		"type":        "string",
		"description": desc,
	}
}

func requireArg(name, val string) error {
	if strings.TrimSpace(val) == "" {
		return errors.New(name + " is required")
	}
	return nil
}

func marshalToolResult(val any, err error) (string, error) {
	if err != nil {
		return "", err
	}
	data, merr := json.Marshal(val)
	if merr != nil {
		return "", fmt.Errorf("encode tool result: %w", merr)
	}
	return truncateText(string(data), maxToolOutputBytes), nil
}
