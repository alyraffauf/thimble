package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/alyraffauf/thimble/internal/gitcmd"
	"github.com/alyraffauf/thimble/internal/llm"
	"github.com/alyraffauf/thimble/internal/spindle"
	"github.com/alyraffauf/thimble/internal/tangledclient"
)

const (
	defaultListIssuesLimit = 25
	maxListIssuesLimit     = 50
)

type tangledBrowseToolbox struct {
	reader     TangledReader
	sessionCtx SessionContext
}

func newTangledBrowseToolbox(reader TangledReader, sc SessionContext) *tangledBrowseToolbox {
	return &tangledBrowseToolbox{
		reader:     reader,
		sessionCtx: sc,
	}
}

func (tb *tangledBrowseToolbox) tools() []Tool {
	return []Tool{
		{
			Def: llm.ToolDef{
				Name:        "view_repo",
				Description: "Get repository metadata, label definitions, and latest pipeline if available (scoped to the reviewed repository).",
				InputSchema: objectSchema(map[string]any{
					"repo": strProp("Target repository as owner/repo or repo DID"),
				}, "repo"),
			},
			Handler: tb.viewRepo,
		},
		{
			Def: llm.ToolDef{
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
			Def: llm.ToolDef{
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
			Def: llm.ToolDef{
				Name:        "list_issues",
				Description: "List issues and their record keys in a repository.",
				InputSchema: objectSchema(map[string]any{
					"repo":   strProp("Target repository as owner/repo or repo DID"),
					"author": strProp("Filter by author DID or handle"),
					"state":  strProp("Filter by item state"),
					"labels": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Exact label names that must all match"},
					"limit": map[string]any{
						"type":        "integer",
						"description": fmt.Sprintf("Maximum number of items (1-%d, default %d)", maxListIssuesLimit, defaultListIssuesLimit),
					},
					"order": strProp("Sort order (newest or oldest)"),
				}, "repo"),
			},
			Handler: tb.listIssues,
		},
		{
			Def: llm.ToolDef{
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
			Def: llm.ToolDef{
				Name:        "list_pipelines",
				Description: "List CI pipelines for the reviewed repository (newest first).",
				InputSchema: objectSchema(map[string]any{
					"repo":  strProp("Reviewed repository as owner/repo or repo DID"),
					"limit": map[string]any{"type": "integer", "description": "Maximum pipelines to return (default 10, max 30)"},
				}, "repo"),
			},
			Handler: tb.listPipelines,
		},
		{
			Def: llm.ToolDef{
				Name:        "view_pipeline",
				Description: "Get a CI pipeline and its workflow results for the reviewed repository.",
				InputSchema: objectSchema(map[string]any{
					"repo":        strProp("Reviewed repository as owner/repo or repo DID"),
					"pipeline_id": strProp("Pipeline identifier from list_pipelines"),
				}, "repo", "pipeline_id"),
			},
			Handler: tb.viewPipeline,
		},
		{
			Def: llm.ToolDef{
				Name:        "pipeline_status",
				Description: "Get the latest CI pipeline status for the reviewed repository.",
				InputSchema: objectSchema(map[string]any{
					"repo": strProp("Reviewed repository as owner/repo or repo DID"),
				}, "repo"),
			},
			Handler: tb.pipelineStatus,
		},
		{
			Def: llm.ToolDef{
				Name:        "pipeline_logs",
				Description: "Read CI pipeline logs for the reviewed repository within time and output limits. Preserves the tail (most recent lines) when logs exceed limits.",
				InputSchema: objectSchema(map[string]any{
					"repo":            strProp("Reviewed repository as owner/repo or repo DID"),
					"pipeline_id":     strProp("Pipeline ID; omit for the latest pipeline"),
					"workflows":       map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional workflow names to include"},
					"max_events":      map[string]any{"type": "integer", "description": "Maximum log events (default 200, max 2000)"},
					"max_bytes":       map[string]any{"type": "integer", "description": "Maximum response bytes (default 24576, max 131072)"},
					"timeout_seconds": map[string]any{"type": "number", "description": "Collection timeout in seconds (default 10, max 30)"},
				}, "repo"),
			},
			Handler: tb.pipelineLogs,
		},
	}
}

func (tb *tangledBrowseToolbox) viewRepo(ctx context.Context, raw json.RawMessage) (string, error) {
	var in struct {
		Repo string `json:"repo"`
	}
	if err := decodeToolArgs(raw, &in, false); err != nil {
		return "", fmt.Errorf("invalid view_repo arguments: %w", err)
	}
	if err := requireArg("repo", in.Repo); err != nil {
		return "", err
	}
	// view_repo queries the repository's spindle for latest pipeline state;
	// restrict it to the reviewed repository.
	if err := tb.sessionCtx.AllowsRepo(in.Repo); err != nil {
		return "", err
	}
	res, err := tb.reader.ViewRepo(ctx, in.Repo)
	return marshalToolResult(res, err)
}

func (tb *tangledBrowseToolbox) viewPullRequest(ctx context.Context, raw json.RawMessage) (string, error) {
	var in struct {
		Repo string `json:"repo"`
		Rkey string `json:"rkey"`
	}
	if err := decodeToolArgs(raw, &in, false); err != nil {
		return "", fmt.Errorf("invalid view_pull_request arguments: %w", err)
	}
	if err := requireArg("repo", in.Repo); err != nil {
		return "", err
	}
	if err := requireArg("rkey", in.Rkey); err != nil {
		return "", err
	}
	res, err := tb.reader.ViewPullRequest(ctx, in.Repo, in.Rkey)
	if err != nil {
		return "", err
	}
	return marshalToolResult(trimTicketDetailForTool(res, maxToolOutputBytes), nil)
}

func (tb *tangledBrowseToolbox) diffPullRequest(ctx context.Context, raw json.RawMessage) (string, error) {
	var in struct {
		Repo string `json:"repo"`
		Rkey string `json:"rkey"`
	}
	if err := decodeToolArgs(raw, &in, false); err != nil {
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
		}, maxToolOutputBytes), nil)
	}
	res, err := tb.reader.DiffPullRequest(ctx, in.Repo, in.Rkey)
	if err != nil {
		return "", err
	}
	return marshalToolResult(trimPullDiffForTool(res, maxToolOutputBytes), nil)
}

func (tb *tangledBrowseToolbox) listIssues(ctx context.Context, raw json.RawMessage) (string, error) {
	var in struct {
		Repo   string   `json:"repo"`
		Author string   `json:"author"`
		State  string   `json:"state"`
		Labels []string `json:"labels"`
		Limit  int      `json:"limit"`
		Order  string   `json:"order"`
	}
	if err := decodeToolArgs(raw, &in, false); err != nil {
		return "", fmt.Errorf("invalid list_issues arguments: %w", err)
	}
	if err := requireArg("repo", in.Repo); err != nil {
		return "", err
	}
	res, err := tb.reader.ListIssues(ctx, in.Repo, tangledclient.ListItemsOptions{
		Author: in.Author,
		State:  in.State,
		Labels: in.Labels,
		Limit:  clampInt(in.Limit, defaultListIssuesLimit, maxListIssuesLimit),
		Order:  in.Order,
	})
	return marshalToolResult(res, err)
}

func (tb *tangledBrowseToolbox) viewIssue(ctx context.Context, raw json.RawMessage) (string, error) {
	var in struct {
		Repo string `json:"repo"`
		Rkey string `json:"rkey"`
	}
	if err := decodeToolArgs(raw, &in, false); err != nil {
		return "", fmt.Errorf("invalid view_issue arguments: %w", err)
	}
	if err := requireArg("repo", in.Repo); err != nil {
		return "", err
	}
	if err := requireArg("rkey", in.Rkey); err != nil {
		return "", err
	}
	res, err := tb.reader.ViewIssue(ctx, in.Repo, in.Rkey)
	if err != nil {
		return "", err
	}
	return marshalToolResult(trimTicketDetailForTool(res, maxToolOutputBytes), nil)
}

func (tb *tangledBrowseToolbox) listPipelines(ctx context.Context, raw json.RawMessage) (string, error) {
	var in struct {
		Repo  string `json:"repo"`
		Limit int    `json:"limit"`
	}
	if err := decodeToolArgs(raw, &in, false); err != nil {
		return "", fmt.Errorf("invalid list_pipelines arguments: %w", err)
	}
	if err := requireArg("repo", in.Repo); err != nil {
		return "", err
	}
	if err := tb.sessionCtx.AllowsRepo(in.Repo); err != nil {
		return "", err
	}
	limit := clampInt(in.Limit, 10, 30)
	res, err := tb.reader.ListPipelines(ctx, in.Repo, limit)
	if err != nil {
		return "", err
	}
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

func (tb *tangledBrowseToolbox) viewPipeline(ctx context.Context, raw json.RawMessage) (string, error) {
	var in struct {
		Repo       string `json:"repo"`
		PipelineID string `json:"pipeline_id"`
	}
	if err := decodeToolArgs(raw, &in, false); err != nil {
		return "", fmt.Errorf("invalid view_pipeline arguments: %w", err)
	}
	if err := requireArg("repo", in.Repo); err != nil {
		return "", err
	}
	if err := requireArg("pipeline_id", in.PipelineID); err != nil {
		return "", err
	}
	if err := tb.sessionCtx.AllowsRepo(in.Repo); err != nil {
		return "", err
	}
	res, err := tb.reader.ViewPipeline(ctx, in.Repo, in.PipelineID)
	return marshalToolResult(res, err)
}

func (tb *tangledBrowseToolbox) pipelineStatus(ctx context.Context, raw json.RawMessage) (string, error) {
	var in struct {
		Repo string `json:"repo"`
	}
	if err := decodeToolArgs(raw, &in, false); err != nil {
		return "", fmt.Errorf("invalid pipeline_status arguments: %w", err)
	}
	if err := requireArg("repo", in.Repo); err != nil {
		return "", err
	}
	if err := tb.sessionCtx.AllowsRepo(in.Repo); err != nil {
		return "", err
	}
	res, err := tb.reader.PipelineStatus(ctx, in.Repo)
	return marshalToolResult(res, err)
}

func (tb *tangledBrowseToolbox) pipelineLogs(ctx context.Context, raw json.RawMessage) (string, error) {
	var in struct {
		Repo           string   `json:"repo"`
		PipelineID     string   `json:"pipeline_id"`
		Workflows      []string `json:"workflows"`
		MaxEvents      int      `json:"max_events"`
		MaxBytes       int      `json:"max_bytes"`
		TimeoutSeconds float64  `json:"timeout_seconds"`
	}
	if err := decodeToolArgs(raw, &in, false); err != nil {
		return "", fmt.Errorf("invalid pipeline_logs arguments: %w", err)
	}
	if err := requireArg("repo", in.Repo); err != nil {
		return "", err
	}
	if err := tb.sessionCtx.AllowsRepo(in.Repo); err != nil {
		return "", err
	}
	timeout := 10 * time.Second
	if in.TimeoutSeconds > 0 {
		if in.TimeoutSeconds > 30 {
			in.TimeoutSeconds = 30
		}
		timeout = time.Duration(in.TimeoutSeconds * float64(time.Second))
	}
	res, err := tb.reader.CollectPipelineLogs(ctx, in.Repo, in.PipelineID, spindle.LogCollectionOptions{
		Workflows: in.Workflows,
		MaxEvents: clampInt(in.MaxEvents, 200, 2000),
		MaxBytes:  clampInt(in.MaxBytes, 24*1024, 128*1024),
		Tail:      true,
		Timeout:   timeout,
	})
	if err != nil {
		return "", err
	}
	return marshalToolResult(trimPipelineLogsForTool(res, maxToolOutputBytes), nil)
}

func trimTicketDetailForTool(in *tangledclient.TicketDetailView, maxBytes int) *tangledclient.TicketDetailView {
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
	if maxBytes <= 0 {
		return &out
	}
	if raw, err := json.Marshal(&out); err == nil && len(raw) <= maxBytes {
		return &out
	}
	// Drop oldest comments first, then shrink body so JSON stays valid within budget.
	for len(out.Comments) > 0 {
		step := max(len(out.Comments)/4, 1)
		out.Comments = out.Comments[step:]
		if raw, err := json.Marshal(&out); err == nil && len(raw) <= maxBytes {
			return &out
		}
	}
	for budget := len(out.Body) / 2; budget >= 256; budget /= 2 {
		out.Body = truncateText(in.Body, budget)
		if raw, err := json.Marshal(&out); err == nil && len(raw) <= maxBytes {
			return &out
		}
	}
	return &out
}

func trimPullDiffForTool(in *tangledclient.PullDiffView, maxBytes int) *tangledclient.PullDiffView {
	if in == nil {
		return nil
	}
	out := *in
	if maxBytes <= 0 {
		return &out
	}
	if raw, err := json.Marshal(&out); err == nil && len(raw) <= maxBytes {
		return &out
	}

	// Binary search the largest UTF-8-safe prefix of Patch whose JSON-encoded
	// PullDiffView fits within maxBytes (accounting for JSON escaping overhead).
	out.Truncated = true
	lo, hi := 0, len(in.Patch)
	best := ""
	for lo <= hi {
		mid := lo + (hi-lo)/2
		candidate, _ := gitcmd.ClipUTF8WithNotice(in.Patch, mid, "\n... (truncated)")
		out.Patch = candidate
		raw, err := json.Marshal(&out)
		if err == nil && len(raw) <= maxBytes {
			best = candidate
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	out.Patch = best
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
			if out.Events[i].Control != nil {
				c := *out.Events[i].Control
				changed := false
				if len(c.Content) > 1024 {
					c.Content = truncateText(c.Content, 1024)
					changed = true
				}
				if c.Command != nil && len(*c.Command) > 1024 {
					cmd := truncateText(*c.Command, 1024)
					c.Command = &cmd
					changed = true
				}
				if changed {
					out.Events[i].Control = &c
				}
			}
		}
	}

	raw, err := json.Marshal(&out)
	if err != nil || len(raw) <= maxBytes {
		return &out
	}

	total := len(out.Events)
	dropped := 0
	for len(out.Events) > 0 {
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

// marshalToolResult always returns valid JSON bounded to maxToolOutputBytes.
// If the marshaled value still exceeds maxToolOutputBytes after structured
// trimming, it returns a valid JSON truncation envelope rather than slicing
// raw JSON mid-string.
func marshalToolResult(val any, err error) (string, error) {
	if err != nil {
		return "", err
	}
	data, merr := json.Marshal(val)
	if merr != nil {
		return "", fmt.Errorf("encode tool result: %w", merr)
	}
	if len(data) <= maxToolOutputBytes {
		return string(data), nil
	}

	type truncatedEnvelope struct {
		Truncated     bool   `json:"truncated"`
		OriginalBytes int    `json:"original_bytes"`
		Preview       string `json:"preview"`
	}
	env := truncatedEnvelope{
		Truncated:     true,
		OriginalBytes: len(data),
	}
	rawStr := string(data)
	lo, hi := 0, min(len(rawStr), maxToolOutputBytes)
	var best []byte
	for lo <= hi {
		mid := lo + (hi-lo)/2
		env.Preview, _ = gitcmd.ClipUTF8(rawStr, mid)
		encoded, eerr := json.Marshal(env)
		if eerr == nil && len(encoded) <= maxToolOutputBytes {
			best = encoded
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	if len(best) > 0 {
		return string(best), nil
	}
	fallback, err := json.Marshal(truncatedEnvelope{Truncated: true, OriginalBytes: len(data)})
	if err != nil {
		return "", fmt.Errorf("marshal truncated tool result: %w", err)
	}
	return string(fallback), nil
}
