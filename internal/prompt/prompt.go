package prompt

import (
	"fmt"
	"strings"

	"github.com/alyraffauf/thimble/internal/scope"
	"github.com/alyraffauf/thimble/internal/tangledclient"
)

// ReviewInput holds all PR metadata, diff context, and trigger details needed
// to build a review prompt for the review agent.
type ReviewInput struct {
	Trigger           scope.TriggerKind
	RepoTarget        string // "owner/slug" (or repo DID if handle unavailable)
	RepoDID           string
	TicketRkey        string
	TicketURI         string
	DiffBaseURL       string // e.g. "https://tangled.org/owner/repo/pulls/1/0"
	Title             string
	Body              string
	Author            string
	TargetBranch      string
	WorkspaceDir      string
	BaseOID           string
	HeadOID           string
	PreviousHeadOID   string
	DiffStat          string
	DiffPatch         string
	DiffTruncated     bool
	TriggerComment    string
	TriggerActor      string
	PriorComments     []tangledclient.CommentInfo
	ResumedSession    bool
	ExtraSystemPrompt string
}

// Build constructs the prompt sent to the review agent for a PR review or follow-up.
func Build(in ReviewInput) string {
	var b strings.Builder

	if in.ResumedSession {
		b.WriteString("Continuing review on this Tangled pull request.\n")
		b.WriteString("Use the `comment_on_pull_request` tool to post your reply on `" + in.RepoTarget + "` (PR `" + in.TicketRkey + "`). ")
		b.WriteString("Pass ONLY the Markdown review/reply body; `comment_on_pull_request` automatically adds thimble's bot header.\n\n")
	} else {
		b.WriteString("You are an automated code reviewer for a Tangled pull request.\n")
		b.WriteString("Inspect the checked-out repository in your workspace and post a concise, actionable Markdown review using the `comment_on_pull_request` tool.\n\n")
		b.WriteString("Review rules:\n")
		b.WriteString("- Focus on real bugs, edge cases, security issues, concurrency hazards, error handling, and broken assumptions. Skip formatting or style nitpicks.\n")
		if strings.TrimSpace(in.DiffBaseURL) != "" {
			fmt.Fprintf(&b, "- Reference diff lines using Tangled inline comment links: [`path/to/file:24`](<%s#file-path/to/file:R24>) (use `:R<line>` for lines on the new/head side, `:L<line>` for deleted lines on the old/base side). Explain why each issue matters and provide a concrete suggested fix in a fenced code or diff block.\n", strings.TrimSpace(in.DiffBaseURL))
			b.WriteString("- You may post a single summary review comment with inline links, or optionally post separate focused inline comments for individual findings using `comment_on_pull_request`.\n")
		} else {
			b.WriteString("- Reference specific code blocks with `path/to/file:line` (or `path/to/file:start-end`), explain why the issue matters, and provide a concrete suggested fix in a fenced code or diff block.\n")
		}
		b.WriteString("- Read surrounding files in the workspace before commenting so every finding is verified against the actual code.\n")
		b.WriteString("- You may use the read-only Tangled tools (`view_pull_request`, `diff_pull_request`, `list_issues`, `view_issue`, `view_repo`, `list_pipelines`, `view_pipeline`, `pipeline_status`, `pipeline_logs`) to inspect Tangled metadata or CI results if helpful.\n")
		b.WriteString("- Post your final review by calling `comment_on_pull_request` with `repo=\"" + in.RepoTarget + "\"` and `rkey=\"" + in.TicketRkey + "\"`.\n")
		b.WriteString("- Pass ONLY the Markdown review body to `comment_on_pull_request`. Do NOT add your own bot banner, disclaimer, or model signature; `comment_on_pull_request` wraps your comment with thimble's bot header automatically.\n")
		b.WriteString("- If you find no substantive issues, post a brief review comment confirming what you checked.\n\n")
	}

	if extra := strings.TrimSpace(in.ExtraSystemPrompt); extra != "" {
		b.WriteString("Additional repository/reviewer instructions:\n")
		b.WriteString(extra)
		b.WriteString("\n\n")
	}

	fmt.Fprintf(&b, "Pull request metadata:\n")
	fmt.Fprintf(&b, "- Repository: %s (DID: %s)\n", in.RepoTarget, in.RepoDID)
	fmt.Fprintf(&b, "- PR rkey: %s\n", in.TicketRkey)
	fmt.Fprintf(&b, "- Ticket URI: %s\n", in.TicketURI)
	if strings.TrimSpace(in.DiffBaseURL) != "" {
		fmt.Fprintf(&b, "- Tangled diff URL: %s\n", strings.TrimSpace(in.DiffBaseURL))
	}
	if in.Title != "" {
		fmt.Fprintf(&b, "- Title: %s\n", in.Title)
	}
	if in.Author != "" {
		fmt.Fprintf(&b, "- Author: %s\n", in.Author)
	}
	if in.TargetBranch != "" {
		fmt.Fprintf(&b, "- Target branch: %s\n", in.TargetBranch)
	}
	if in.BaseOID != "" {
		fmt.Fprintf(&b, "- Base commit: %s\n", in.BaseOID)
	}
	if in.HeadOID != "" {
		fmt.Fprintf(&b, "- Head commit: %s\n", in.HeadOID)
	}
	if in.PreviousHeadOID != "" && in.PreviousHeadOID != in.HeadOID {
		fmt.Fprintf(&b, "- Previous reviewed head: %s\n", in.PreviousHeadOID)
	}
	if in.WorkspaceDir != "" {
		fmt.Fprintf(&b, "- Checked-out workspace: %s\n", in.WorkspaceDir)
	}
	b.WriteString("\n")

	switch in.Trigger {
	case scope.TriggerMention:
		fmt.Fprintf(&b, "Trigger: @mention by %s.\n", fallback(in.TriggerActor, "unknown"))
		if strings.TrimSpace(in.TriggerComment) != "" {
			b.WriteString("Triggering comment:\n```markdown\n")
			b.WriteString(strings.TrimSpace(in.TriggerComment))
			b.WriteString("\n```\n\n")
		}
		b.WriteString("Address the request or question directly, referencing exact `file:line` locations (or Tangled inline diff links when a Diff URL is shown above) and concrete code suggestions where applicable, and post your reply with `comment_on_pull_request`.\n\n")

	case scope.TriggerNewPatch:
		b.WriteString("Trigger: A new patch round was submitted for this PR. Focus on what changed in this round, check whether prior review issues were resolved, and post your updated review with `comment_on_pull_request`.\n\n")

	default:
		b.WriteString("Trigger: New pull request opened.\n\n")
	}

	if !in.ResumedSession && strings.TrimSpace(in.Body) != "" {
		b.WriteString("PR description:\n```markdown\n")
		b.WriteString(strings.TrimSpace(in.Body))
		b.WriteString("\n```\n\n")
	}

	if !in.ResumedSession && len(in.PriorComments) > 0 {
		b.WriteString("Recent PR discussion (oldest first):\n")
		start := 0
		if len(in.PriorComments) > 15 {
			start = len(in.PriorComments) - 15
		}
		for _, c := range in.PriorComments[start:] {
			fmt.Fprintf(&b, "- [%s] %s:\n  %s\n", c.CreatedAt, fallback(c.EditorDID, "unknown"), indentLines(strings.TrimSpace(c.Body)))
		}
		b.WriteString("\n")
	}

	if in.DiffStat != "" {
		b.WriteString("Diff stat:\n```\n")
		b.WriteString(in.DiffStat)
		b.WriteString("\n```\n\n")
	}

	if in.DiffPatch != "" {
		b.WriteString("Unified diff (base..head):\n```diff\n")
		b.WriteString(in.DiffPatch)
		if !strings.HasSuffix(in.DiffPatch, "\n") {
			b.WriteString("\n")
		}
		b.WriteString("```\n")
		if in.DiffTruncated {
			b.WriteString("\nNote: Diff output was truncated. Inspect the full files directly in the workspace.\n")
		}
	}

	return b.String()
}

func fallback(val, def string) string {
	if strings.TrimSpace(val) == "" {
		return def
	}
	return val
}

func indentLines(s string) string {
	return strings.ReplaceAll(s, "\n", "\n  ")
}
