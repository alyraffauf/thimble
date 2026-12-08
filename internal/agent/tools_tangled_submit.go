package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/alyraffauf/thimble/internal/llm"
	"github.com/alyraffauf/thimble/internal/reviewformat"
	"github.com/alyraffauf/thimble/internal/tangledclient"
)

type tangledSubmitToolbox struct {
	writer     TangledWriter
	sessionCtx SessionContext
	sub        *submissionState
	modelIDFn  func() string
}

func newTangledSubmitToolbox(
	writer TangledWriter,
	sc SessionContext,
	sub *submissionState,
	modelIDFn func() string,
) *tangledSubmitToolbox {
	return &tangledSubmitToolbox{
		writer:     writer,
		sessionCtx: sc,
		sub:        sub,
		modelIDFn:  modelIDFn,
	}
}

func (tb *tangledSubmitToolbox) tool() Tool {
	switch tb.sessionCtx.ReviewMode {
	case ReviewModeFull:
		findingSchema := map[string]any{
			"type": "object",
			"properties": map[string]any{
				"category": map[string]any{
					"type":        "string",
					"enum":        reviewformat.ValidFindingCategories(),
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
					"enum":        reviewformat.ValidDiffSides(),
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
				"enum":        reviewformat.ValidVerdicts(),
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
			Def: llm.ToolDef{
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
			Def: llm.ToolDef{
				Name: "comment_on_pull_request",
				Description: "Post a structured walkthrough comment on the target pull request. " +
					"Thimble validates the walkthrough and wraps it in a collapsed <details> block with its bot header automatically.",
				InputSchema: schema,
			},
			Handler: tb.commentOnPullRequest,
		}

	case ReviewModeRaw:
	}
	return Tool{
		Def: llm.ToolDef{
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

type parsedCommentSubmission struct {
	repo       string
	rkey       string
	body       string
	verdict    reviewformat.Verdict
	structured bool
	findings   []reviewformat.Finding
}

func (tb *tangledSubmitToolbox) parseCommentArgs(raw json.RawMessage) (parsedCommentSubmission, error) {
	switch tb.sessionCtx.ReviewMode {
	case ReviewModeFull:
		var in struct {
			reviewformat.StructuredReview

			Repo string `json:"repo"`
			Rkey string `json:"rkey"`
		}
		if err := decodeToolArgs(raw, &in, true); err != nil {
			return parsedCommentSubmission{}, fmt.Errorf("invalid comment_on_pull_request arguments: %w", err)
		}
		if err := requireArg("repo", in.Repo); err != nil {
			return parsedCommentSubmission{}, err
		}
		if err := requireArg("rkey", in.Rkey); err != nil {
			return parsedCommentSubmission{}, err
		}
		if in.Findings == nil {
			return parsedCommentSubmission{}, errors.New("findings array is required (pass [] when there are no substantive findings)")
		}
		rendered, parsedVerdict, err := reviewformat.RenderReview(in.StructuredReview, reviewformat.RenderOptions{
			RequireWalkthrough: !tb.sessionCtx.SkipWalkthrough,
			SkipWalkthrough:    tb.sessionCtx.SkipWalkthrough,
			DiffBaseURL:        tb.sessionCtx.DiffBaseURL,
		})
		if err != nil {
			return parsedCommentSubmission{}, err
		}
		return parsedCommentSubmission{
			repo:       in.Repo,
			rkey:       in.Rkey,
			body:       rendered,
			verdict:    parsedVerdict,
			structured: true,
			findings:   in.Findings,
		}, nil

	case ReviewModeWalkthrough:
		var in struct {
			Repo        string `json:"repo"`
			Rkey        string `json:"rkey"`
			Walkthrough string `json:"walkthrough"`
		}
		if err := decodeToolArgs(raw, &in, true); err != nil {
			return parsedCommentSubmission{}, fmt.Errorf("invalid comment_on_pull_request arguments: %w", err)
		}
		if err := requireArg("repo", in.Repo); err != nil {
			return parsedCommentSubmission{}, err
		}
		if err := requireArg("rkey", in.Rkey); err != nil {
			return parsedCommentSubmission{}, err
		}
		rendered, err := reviewformat.RenderWalkthrough(in.Walkthrough)
		if err != nil {
			return parsedCommentSubmission{}, err
		}
		return parsedCommentSubmission{
			repo:       in.Repo,
			rkey:       in.Rkey,
			body:       rendered,
			structured: true,
		}, nil

	case ReviewModeRaw:
	}

	var in struct {
		Repo string `json:"repo"`
		Rkey string `json:"rkey"`
		Body string `json:"body"`
	}
	if err := decodeToolArgs(raw, &in, false); err != nil {
		return parsedCommentSubmission{}, fmt.Errorf("invalid comment_on_pull_request arguments: %w", err)
	}
	if err := requireArg("repo", in.Repo); err != nil {
		return parsedCommentSubmission{}, err
	}
	if err := requireArg("rkey", in.Rkey); err != nil {
		return parsedCommentSubmission{}, err
	}
	if err := requireArg("body", in.Body); err != nil {
		return parsedCommentSubmission{}, err
	}
	return parsedCommentSubmission{
		repo: in.Repo,
		rkey: in.Rkey,
		body: in.Body,
	}, nil
}

func (tb *tangledSubmitToolbox) commentOnPullRequest(ctx context.Context, raw json.RawMessage) (string, error) {
	parsed, err := tb.parseCommentArgs(raw)
	if err != nil {
		return "", err
	}

	if !tb.sessionCtx.HasRepoScope() || strings.TrimSpace(tb.sessionCtx.AllowedRkey) == "" {
		return "", errors.New("session context missing required repo/PR scope; refusing to post comment")
	}
	if err = tb.sessionCtx.AllowsTarget(parsed.repo, parsed.rkey); err != nil {
		return "", err
	}

	// Enforce single-submission semantics for the review run.
	switch tb.sub.status {
	case submissionPosted:
		existing := tb.sub.receipt
		return marshalToolResult(&tangledclient.CreatedRecordResult{
			URI:      existing.URI,
			CID:      existing.CID,
			Rkey:     existing.CommentRkey,
			Updated:  existing.Updated,
			Warnings: []string{"comment already posted for this review run; returning existing receipt"},
		}, nil)
	case submissionAmbiguous:
		return "", fmt.Errorf("%w: %w", ErrSubmissionAmbiguous, tb.sub.ambiguous)
	case submissionNone:
	}

	meta := tb.sessionCtx.Meta
	if tb.modelIDFn != nil {
		if m := strings.TrimSpace(tb.modelIDFn()); m != "" {
			meta.ModelID = m
		}
	}
	meta.Verdict = parsed.verdict

	var formatted string
	if parsed.structured {
		formatted = reviewformat.FormatStructured(parsed.body, meta)
	} else {
		formatted = reviewformat.Format(parsed.body, meta)
	}
	opts, err := tb.buildCommentOptions()
	if err != nil {
		return "", err
	}

	created, err := tb.postCommentWithFallback(ctx, parsed.repo, parsed.rkey, formatted, opts)
	if err != nil {
		if errors.Is(err, tangledclient.ErrWriteOutcomeAmbiguous) {
			tb.sub.status = submissionAmbiguous
			tb.sub.ambiguous = err
		}
		return "", err
	}

	tb.sub.status = submissionPosted
	tb.sub.findings = parsed.findings
	tb.sub.receipt = &CommentReceipt{
		URI:         created.URI,
		CID:         created.CID,
		CommentRkey: created.Rkey,
		Updated:     created.Updated,
		Repo:        parsed.repo,
		Rkey:        parsed.rkey,
		ModelID:     meta.ModelID,
		AgentName:   meta.AgentName,
	}

	return marshalToolResult(created, nil)
}

func (tb *tangledSubmitToolbox) buildCommentOptions() (tangledclient.CommentOptions, error) {
	replyURI := strings.TrimSpace(tb.sessionCtx.ReplyToURI)
	replyCID := strings.TrimSpace(tb.sessionCtx.ReplyToCID)
	updateRkey := strings.TrimSpace(tb.sessionCtx.UpdateSummaryRkey)
	if (replyURI != "" || replyCID != "") && (replyURI == "" || replyCID == "") {
		return tangledclient.CommentOptions{}, errors.New("session context has incomplete replyTo reference")
	}

	opts := tangledclient.CommentOptions{
		ExpectedRepoDID: tb.sessionCtx.AllowedRepoDID,
		TicketURI:       tb.sessionCtx.TicketURI,
		TicketCID:       tb.sessionCtx.TicketCID,
	}
	if updateRkey != "" {
		// putRecord preserves replyTo from the existing comment record;
		// ReplyToURI/ReplyToCID stay on SessionContext for fallback creation.
		opts.UpdateRkey = updateRkey
		return opts, nil
	}
	opts.ReplyToURI = replyURI
	opts.ReplyToCID = replyCID
	opts.CreateRkey = tb.sub.createRkey
	return opts, nil
}

func (tb *tangledSubmitToolbox) postCommentWithFallback(
	ctx context.Context,
	repo, rkey, formatted string,
	opts tangledclient.CommentOptions,
) (*tangledclient.CreatedRecordResult, error) {
	created, err := tb.writer.CommentOnPullRequest(ctx, repo, rkey, formatted, opts)
	if err != nil && opts.UpdateRkey != "" && errors.Is(err, tangledclient.ErrSummaryUpdateUnavailable) {
		// Only fall back to creating a new comment on a definite non-committed
		// rejection (missing putRecord OAuth scope, deleted target record, or
		// 4xx knot rejection), never on an ambiguous network/timeout error.
		fallbackOpts := opts
		fallbackOpts.UpdateRkey = ""
		fallbackOpts.ReplyToURI = strings.TrimSpace(tb.sessionCtx.ReplyToURI)
		fallbackOpts.ReplyToCID = strings.TrimSpace(tb.sessionCtx.ReplyToCID)
		if tb.sub.createRkey != opts.UpdateRkey {
			fallbackOpts.CreateRkey = tb.sub.createRkey
		} else {
			fallbackOpts.CreateRkey = ""
		}
		var fallbackErr error
		created, fallbackErr = tb.writer.CommentOnPullRequest(ctx, repo, rkey, formatted, fallbackOpts)
		if fallbackErr == nil {
			created.Warnings = append(created.Warnings, fmt.Sprintf("in-place comment update unavailable (%v); posted new comment instead", err))
			return created, nil
		}
		return nil, fallbackErr
	}
	return created, err
}
