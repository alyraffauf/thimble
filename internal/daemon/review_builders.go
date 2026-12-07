package daemon

import (
	"fmt"
	"strings"

	"github.com/alyraffauf/thimble/internal/agent"
	"github.com/alyraffauf/thimble/internal/lex/tangled"
	"github.com/alyraffauf/thimble/internal/reviewformat"
	"github.com/alyraffauf/thimble/internal/scope"
	"github.com/alyraffauf/thimble/internal/store"
	"github.com/alyraffauf/thimble/internal/workspace"
)

// The builders below are pure: executeJob performs authorization,
// revalidation, and every network or SQLite call, then hands the fetched
// inputs to these functions to assemble requests and the persisted session.

// forkSourceRepo returns the patch's source repository DID when it differs
// from the PR's target repository (a fork), or "".
func forkSourceRepo(view *tangled.TrackDefs_TicketViewDetailed, patch *tangled.ReviewPatch) string {
	if patch == nil || patch.Source == nil || patch.Source.Repo == "" {
		return ""
	}
	if view != nil && view.Repo != nil && patch.Source.Repo == view.Repo.Did {
		return ""
	}
	return patch.Source.Repo
}

// buildWorkspaceRequest assembles the checkout request for a PR's latest patch.
func buildWorkspaceRequest(view *tangled.TrackDefs_TicketViewDetailed, ticketRkey string, patch *tangled.ReviewPatch, prevSession store.PRSession, targetCloneURL, sourceCloneURL string) workspace.Request {
	req := workspace.Request{
		TicketRkey:     ticketRkey,
		TargetCloneURL: targetCloneURL,
		SourceCloneURL: sourceCloneURL,
		PrevHeadOID:    prevSession.LastReviewedHeadOID,
	}
	if view != nil {
		if view.Repo != nil {
			req.RepoDID = view.Repo.Did
		}
		if view.TargetBranch != nil {
			req.TargetBranch = *view.TargetBranch
		}
	}
	if patch != nil {
		if patch.Source != nil {
			req.SourceBranch = patch.Source.Branch
		}
		if patch.Base != nil {
			req.BaseOID = patch.Base.Oid
		}
		if patch.Head != nil {
			req.HeadOID = patch.Head.Oid
		}
	}
	return req
}

// reviewDiffBaseURL returns the Tangled web URL of the reviewed patch round,
// or "" when the round number or required parts are unknown.
func reviewDiffBaseURL(gitHost, repoTarget, ticketRkey string, round int, roundKnown bool) string {
	host := strings.TrimRight(strings.TrimSpace(gitHost), "/")
	if !roundKnown || host == "" || repoTarget == "" || ticketRkey == "" {
		return ""
	}
	return fmt.Sprintf("%s/%s/pulls/%s/%d", host, repoTarget, ticketRkey, round)
}

func ticketText(view *tangled.TrackDefs_TicketViewDetailed) (title, body string) {
	if view == nil {
		return "", ""
	}
	if view.Title != nil && view.Title.MarkupMarkdown_Inline != nil {
		title = view.Title.MarkupMarkdown_Inline.Text
	}
	if view.Body != nil && view.Body.MarkupMarkdown != nil {
		body = view.Body.MarkupMarkdown.Text
	}
	return title, body
}

func ticketAuthor(view *tangled.TrackDefs_TicketViewDetailed) string {
	if view == nil || view.Author == nil {
		return ""
	}
	if view.Author.Handle != "" {
		return view.Author.Handle
	}
	return view.Author.Did
}

func isWalkthroughJob(job reviewJob) bool {
	return job.Trigger == scope.TriggerMention && job.MentionCommand == scope.CommandWalkthrough
}

// buildReviewRequest assembles the runner request from already-fetched inputs.
// The caller sets BuildPrompt, which stays a lazily invoked callback because
// it fetches prior comments only for fresh (non-resumed) sessions.
func buildReviewRequest(job reviewJob, view *tangled.TrackDefs_TicketViewDetailed, prepared workspace.Prepared, prevSession store.PRSession, repoTarget, resumeID, diffBaseURL string) agent.ReviewRequest {
	repoDID := ""
	if view.Repo != nil {
		repoDID = view.Repo.Did
	}
	allowedRepos := []string{repoTarget}
	if repoDID != "" && repoDID != repoTarget {
		allowedRepos = append(allowedRepos, repoDID)
	}

	replyToURI, replyToCID := "", ""
	if job.Trigger == scope.TriggerMention &&
		strings.TrimSpace(job.TriggerCommentURI) != "" &&
		strings.TrimSpace(job.TriggerCommentCID) != "" {
		replyToURI = strings.TrimSpace(job.TriggerCommentURI)
		replyToCID = strings.TrimSpace(job.TriggerCommentCID)
	}

	updateSummaryRkey := ""
	if job.Trigger == scope.TriggerNewPatch {
		updateSummaryRkey = strings.TrimSpace(prevSession.SummaryCommentRkey)
	}

	walkthrough := isWalkthroughJob(job)
	reviewMode := agent.ReviewModeFull
	if walkthrough {
		reviewMode = agent.ReviewModeWalkthrough
	}

	return agent.ReviewRequest{
		WorkspaceDir:         prepared.Dir,
		TicketURI:            view.Uri,
		TicketCID:            view.Cid,
		BaseOID:              prepared.BaseOID,
		HeadOID:              prepared.HeadOID,
		DiffBaseURL:          diffBaseURL,
		PinnedDiff:           prepared.DiffPatch,
		HasPinnedDiff:        prepared.HasPinnedDiff,
		ResumeSessionID:      resumeID,
		SkipConversationSave: walkthrough,
		ReviewMode:           reviewMode,
		SkipWalkthrough:      prepared.IsTrivialDiff(),
		ReplyToURI:           replyToURI,
		ReplyToCID:           replyToCID,
		CreateRkey:           job.CreateRkey,
		UpdateSummaryRkey:    updateSummaryRkey,
		ReviewMeta: reviewformat.Meta{
			HeadOID: prepared.HeadOID,
		},
		AllowedRepoDID: repoDID,
		AllowedRepos:   allowedRepos,
		AllowedRkey:    job.TicketRkey,
	}
}

// buildPRSession returns the PR session row to persist after a successful
// review, or nil when nothing changed. Walkthroughs never persist a session so
// they cannot suppress an automatic review for that head or replace the saved
// full-review conversation and summary pointer.
func buildPRSession(job reviewJob, repoDID string, prepared workspace.Prepared, prevSession store.PRSession, res agent.ReviewResult, runnerKey string) *store.PRSession {
	if isWalkthroughJob(job) {
		return nil
	}

	lastReviewedHead := prevSession.LastReviewedHeadOID
	if prepared.HeadOID != "" {
		lastReviewedHead = prepared.HeadOID
	}

	// Only pass a new summary comment pointer when this run posted or updated
	// a canonical summary; leaving it empty preserves any concurrently updated
	// summary pointer in SQLite.
	newSummaryRkey, newSummaryURI := "", ""
	if job.Trigger != scope.TriggerMention && len(res.PostedComments) > 0 {
		first := res.PostedComments[0]
		if rk := commentRkeyFromReceipt(first); rk != "" {
			newSummaryRkey = rk
			newSummaryURI = first.URI
		}
	}

	if res.SessionID == "" && newSummaryRkey == "" && lastReviewedHead == prevSession.LastReviewedHeadOID {
		return nil
	}
	return &store.PRSession{
		TicketURI:           job.TicketURI,
		RepoDID:             repoDID,
		TicketRkey:          job.TicketRkey,
		SessionID:           res.SessionID,
		WorkspacePath:       prepared.Dir,
		RunnerKey:           runnerKey,
		LastReviewedHeadOID: lastReviewedHead,
		SummaryCommentRkey:  newSummaryRkey,
		SummaryCommentURI:   newSummaryURI,
	}
}
