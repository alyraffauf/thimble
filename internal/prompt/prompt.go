package prompt

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/alyraffauf/thimble/internal/repoconfig"
	"github.com/alyraffauf/thimble/internal/scope"
	"github.com/alyraffauf/thimble/internal/tangledclient"
)

const (
	maxPromptBodyBytes         = 12 * 1024
	maxPriorComments           = 15
	maxPriorCommentBytes       = 2 * 1024
	maxPriorCommentsTotalBytes = 16 * 1024
	maxDiffStatBytes           = 16 * 1024
	maxLinkedIssueBodyBytes    = 3 * 1024
	maxFailingCILogBytes       = 4 * 1024
)

// LinkedIssueContext holds a verified Tangled issue referenced by a PR.
type LinkedIssueContext struct {
	Repo  string
	Rkey  string
	URL   string
	Title string
	State string
	Body  string
}

// FailingWorkflowContext holds a failing Spindle CI workflow for the PR head.
type FailingWorkflowContext struct {
	PipelineID   string
	WorkflowName string
	Status       string
	Error        string
	URL          string
	LogTail      string
}

// ReviewInput holds all PR metadata, diff context, and trigger details needed
// to build a review prompt for the review agent.
type ReviewInput struct {
	Trigger              scope.TriggerKind
	MentionCommand       scope.MentionCommand
	RepoTarget           string // "owner/slug" (or repo DID if handle unavailable)
	RepoDID              string
	TicketRkey           string
	TicketURI            string
	DiffBaseURL          string // e.g. "https://tangled.org/owner/repo/pulls/1/0"
	Title                string
	Body                 string
	Author               string
	TargetBranch         string
	SourceRepo           string // fork repo DID if different from RepoDID
	SourceBranch         string
	WorkspaceDir         string
	BaseOID              string
	HeadOID              string
	PreviousHeadOID      string
	DiffStat             string
	DiffPatch            string
	DiffTruncated        bool
	InterdiffStat        string
	InterdiffPatch       string
	InterdiffTruncated   bool
	InterdiffUnavailable bool
	IgnoredFiles         []string
	RepoInstructions     []repoconfig.InstructionDoc
	PathInstructions     []repoconfig.MatchedPathInstruction
	LinkedIssues         []LinkedIssueContext
	FailingCI            []FailingWorkflowContext
	SkipWalkthrough      bool
	UpdatingSummary      bool
	TriggerActor         string
	PriorComments        []tangledclient.CommentInfo
	ResumedSession       bool
	ExtraSystemPrompt    string
}

// Build constructs the prompt sent to the review agent for a PR review or follow-up.
func Build(in ReviewInput) string {
	var b strings.Builder

	isFullReview := in.Trigger != scope.TriggerMention || in.MentionCommand == scope.CommandReview
	wantsWalkthrough := in.MentionCommand == scope.CommandWalkthrough ||
		(isFullReview && !in.SkipWalkthrough)

	if in.ResumedSession {
		b.WriteString("Continuing review on this Tangled pull request.\n")
		b.WriteString("Use the `comment_on_pull_request` tool to post your reply on `" + in.RepoTarget + "` (PR `" + in.TicketRkey + "`). ")
		b.WriteString("Pass ONLY the Markdown review or reply body; `comment_on_pull_request` adds thimble's bot header automatically.\n\n")
	} else {
		b.WriteString("Review this Tangled pull request in the checked-out workspace and post your review using `comment_on_pull_request`.\n\n")
		b.WriteString("Review rules:\n")
		b.WriteString("- Focus on real bugs, edge cases, security issues, concurrency hazards, error handling, and broken assumptions. Skip formatting or style nitpicks.\n")
		if strings.TrimSpace(in.DiffBaseURL) != "" {
			fmt.Fprintf(&b, "- Label each substantive finding with Bug, Security, Concurrency, Edge case, or Correctness and link diff lines with Tangled inline links: [`path/to/file:24`](<%s#file-path/to/file:R24>) (`:R<line>` for head lines, `:L<line>` for deleted base lines). Explain why each issue matters and give a concrete fix in a fenced code or diff block.\n", strings.TrimSpace(in.DiffBaseURL))
		} else {
			b.WriteString("- Label each substantive finding with Bug, Security, Concurrency, Edge case, or Correctness, reference exact locations with `path/to/file:line` (or `path/to/file:start-end`), explain why each issue matters, and give a concrete fix in a fenced code or diff block.\n")
		}
		if isFullReview {
			if wantsWalkthrough {
				b.WriteString("- Start with a collapsed `<details><summary>Walkthrough</summary>` block (closed by default, blank line after `</summary>` and blank line after `</details>`) giving a brief dependency-ordered guided reading of the change.\n")
			} else if in.SkipWalkthrough {
				b.WriteString("- This is a small change; skip the walkthrough and keep your review concise.\n")
			}
			b.WriteString("- Wrap your review summary and substantive findings in a sibling collapsed `<details><summary>Review (N findings)</summary>` block (closed by default, blank line after `</summary>` and blank line after `</details>`; use `Review (1 finding)` for 1 or `Review (0 findings)` when none, stating what you checked).\n")
			b.WriteString("- If you have optional non-blocking suggestions (such as missing tests or API clarity improvements), put them in a sibling collapsed `<details><summary>Minor suggestions (M)</summary>` block right after the Review block (with a blank line after `</details>`).\n")
			b.WriteString("- End outside all `<details>` blocks (after a blank line) with a visible Verdict using one of `**Verdict: Do not merge**`, `**Verdict: Needs changes**`, `**Verdict: Mergeable with fixes**`, or `**Verdict: Mergeable as-is**`, followed by one brief sentence explaining why.\n")
		}
		b.WriteString("- Write plainly and directly: short sentences, active voice, present tense, no em dashes, no filler or canned praise.\n")
		b.WriteString("- Read surrounding files in the workspace to verify every claim against the code. You may also use the read-only Tangled tools (`view_pull_request`, `diff_pull_request`, `list_issues`, `view_issue`, `view_repo`, `list_pipelines`, `view_pipeline`, `pipeline_status`, `pipeline_logs`) for Tangled metadata or CI results.\n")
		b.WriteString("- Post by calling `comment_on_pull_request` with `repo=\"" + in.RepoTarget + "\"` and `rkey=\"" + in.TicketRkey + "\"`. Pass ONLY the Markdown body (no bot banner or model signature).\n\n")
	}

	if extra := strings.TrimSpace(in.ExtraSystemPrompt); extra != "" {
		b.WriteString("Additional reviewer instructions:\n")
		b.WriteString(extra)
		b.WriteString("\n\n")
	}

	if len(in.RepoInstructions) > 0 {
		b.WriteString("Repository instructions (loaded from target branch; follow these rules when reviewing this PR):\n\n")
		for _, doc := range in.RepoInstructions {
			fmt.Fprintf(&b, "### %s\n```markdown\n%s\n```\n", doc.Path, doc.Content)
			if doc.Truncated {
				b.WriteString("(truncated to fit prompt budget; if you inspect more, use `git_show` on the base commit rather than PR head files)\n")
			}
			b.WriteString("\n")
		}
	}

	if len(in.PathInstructions) > 0 {
		b.WriteString("Path-specific review rules (from base commit `.thimble.toml`):\n")
		for _, rule := range in.PathInstructions {
			fmt.Fprintf(&b, "- Pattern `%s` (matched: %s): %s\n", rule.Pattern, strings.Join(rule.MatchedFiles, ", "), rule.Instructions)
		}
		b.WriteString("\n")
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
	if strings.TrimSpace(in.SourceBranch) != "" {
		fmt.Fprintf(&b, "- Source branch: %s\n", strings.TrimSpace(in.SourceBranch))
	}
	if strings.TrimSpace(in.SourceRepo) != "" {
		fmt.Fprintf(&b, "- Source repository (fork): %s\n", strings.TrimSpace(in.SourceRepo))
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
	if len(in.IgnoredFiles) > 0 {
		fmt.Fprintf(&b, "- Ignored files (excluded by `.thimble.toml` `ignore_paths`, %d): %s\n", len(in.IgnoredFiles), strings.Join(in.IgnoredFiles, ", "))
	}
	b.WriteString("\n")

	switch in.Trigger {
	case scope.TriggerMention:
		fmt.Fprintf(&b, "Trigger: @mention command by %s.\n", fallback(in.TriggerActor, "unknown"))
		switch in.MentionCommand {
		case scope.CommandWalkthrough:
			b.WriteString("Command: `@thimble walkthrough`. Produce a clear, dependency-ordered walkthrough of this PR inside `<details><summary>Walkthrough</summary>` (with a blank line after `</summary>`) and post it with `comment_on_pull_request`. Do not include a Review block or Verdict.\n\n")
		default:
			if wantsWalkthrough {
				b.WriteString("Command: `@thimble review`. Perform a fresh full review of the current head using sibling collapsed Walkthrough, Review (N findings), and optional Minor suggestions (M) blocks followed by a visible Verdict, and post it with `comment_on_pull_request`.\n\n")
			} else {
				b.WriteString("Command: `@thimble review`. Perform a fresh full review of the current head (skip the walkthrough since the diff is small) using a collapsed Review (N findings) block, optional Minor suggestions (M) block, and visible Verdict, and post it with `comment_on_pull_request`.\n\n")
			}
		}

	case scope.TriggerNewPatch:
		b.WriteString("Trigger: A new patch round was submitted for this PR. Focus on what changed since the previous reviewed head and verify whether prior review issues were resolved. ")
		if in.UpdatingSummary {
			b.WriteString("Your existing summary comment will be updated in place, so write a complete, current review for the latest head. ")
		}
		if wantsWalkthrough {
			b.WriteString("Use sibling collapsed Walkthrough, Review (N findings), and optional Minor suggestions (M) blocks followed by a visible Verdict, ")
		} else {
			b.WriteString("Skip the walkthrough since the diff is small; use a collapsed Review (N findings) block, optional Minor suggestions (M) block, and visible Verdict, ")
		}
		b.WriteString("and post via `comment_on_pull_request`.\n\n")

	default:
		b.WriteString("Trigger: New pull request opened.\n\n")
	}

	if !in.ResumedSession && strings.TrimSpace(in.Body) != "" {
		b.WriteString("PR description:\n```markdown\n")
		b.WriteString(truncateUTF8(strings.TrimSpace(in.Body), maxPromptBodyBytes))
		b.WriteString("\n```\n\n")
	}

	if len(in.LinkedIssues) > 0 {
		b.WriteString("Linked issues (verified on Tangled; check whether this PR satisfies them and reference them with these exact URLs):\n")
		for _, issue := range in.LinkedIssues {
			fmt.Fprintf(&b, "- [%s#%s](<%s>): %s (state: %s)\n", issue.Repo, issue.Rkey, issue.URL, fallback(issue.Title, "untitled"), fallback(issue.State, "unknown"))
			if body := strings.TrimSpace(issue.Body); body != "" {
				b.WriteString("  ```markdown\n  ")
				b.WriteString(indentLines(truncateUTF8(body, maxLinkedIssueBodyBytes)))
				b.WriteString("\n  ```\n")
			}
		}
		b.WriteString("\n")
	}

	if len(in.FailingCI) > 0 {
		b.WriteString("Failing Spindle CI checks for the reviewed head commit (diagnose these failures and link the workflow URLs):\n")
		for _, wf := range in.FailingCI {
			fmt.Fprintf(&b, "- Workflow [%s](<%s>) (pipeline `%s`, status `%s`)", wf.WorkflowName, wf.URL, wf.PipelineID, wf.Status)
			if strings.TrimSpace(wf.Error) != "" {
				fmt.Fprintf(&b, ": %s", strings.TrimSpace(wf.Error))
			}
			b.WriteString("\n")
			if tail := strings.TrimSpace(wf.LogTail); tail != "" {
				b.WriteString("  ```text\n  ")
				b.WriteString(indentLines(truncateUTF8(tail, maxFailingCILogBytes)))
				b.WriteString("\n  ```\n")
			}
		}
		b.WriteString("\n")
	}

	if !in.ResumedSession && len(in.PriorComments) > 0 {
		start := 0
		if len(in.PriorComments) > maxPriorComments {
			start = len(in.PriorComments) - maxPriorComments
		}
		recent := in.PriorComments[start:]
		// Keep the most recent comments that fit within the total byte budget.
		selected := make([]string, 0, len(recent))
		totalBytes := 0
		for i := len(recent) - 1; i >= 0; i-- {
			c := recent[i]
			trimmed := truncateUTF8(strings.TrimSpace(c.Body), maxPriorCommentBytes)
			entry := fmt.Sprintf("- [%s] %s:\n  %s\n", c.CreatedAt, fallback(c.EditorDID, "unknown"), indentLines(trimmed))
			if len(selected) > 0 && totalBytes+len(entry) > maxPriorCommentsTotalBytes {
				break
			}
			selected = append(selected, entry)
			totalBytes += len(entry)
		}
		if len(selected) > 0 {
			b.WriteString("Recent PR discussion (oldest first):\n")
			if len(selected) < len(in.PriorComments) {
				fmt.Fprintf(&b, "(showing latest %d of %d comments; call view_pull_request if you need earlier context)\n", len(selected), len(in.PriorComments))
			}
			for i := len(selected) - 1; i >= 0; i-- {
				b.WriteString(selected[i])
			}
			b.WriteString("\n")
		}
	}

	if in.InterdiffStat != "" || in.InterdiffPatch != "" {
		b.WriteString("Incremental changes since previous reviewed head")
		if in.PreviousHeadOID != "" && in.HeadOID != "" {
			fmt.Fprintf(&b, " (%s..%s)", shortSHA(in.PreviousHeadOID), shortSHA(in.HeadOID))
		}
		b.WriteString(":\n")
		if in.InterdiffStat != "" {
			b.WriteString("```\n")
			b.WriteString(truncateUTF8(in.InterdiffStat, maxDiffStatBytes))
			b.WriteString("\n```\n")
		}
		if in.InterdiffPatch != "" {
			b.WriteString("```diff\n")
			b.WriteString(in.InterdiffPatch)
			if !strings.HasSuffix(in.InterdiffPatch, "\n") {
				b.WriteString("\n")
			}
			b.WriteString("```\n")
			if in.InterdiffTruncated {
				b.WriteString("Note: Interdiff output was truncated. Inspect full files in the workspace.\n")
			}
		}
		b.WriteString("\n")
	} else if in.InterdiffUnavailable && in.PreviousHeadOID != "" && in.PreviousHeadOID != in.HeadOID {
		fmt.Fprintf(&b, "Note: Incremental interdiff from previous reviewed head (%s) to %s is unavailable (previous commit could not be fetched). Review the full base..head diff below.\n\n", shortSHA(in.PreviousHeadOID), shortSHA(in.HeadOID))
	}

	if in.DiffStat != "" {
		b.WriteString("Diff stat (base..head):\n```\n")
		b.WriteString(truncateUTF8(in.DiffStat, maxDiffStatBytes))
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

func shortSHA(oid string) string {
	oid = strings.TrimSpace(oid)
	if len(oid) > 7 {
		return oid[:7]
	}
	return oid
}

func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "\n... (truncated)"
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
