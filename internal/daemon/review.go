package daemon

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/alyraffauf/thimble/internal/agent"
	"github.com/alyraffauf/thimble/internal/lex/tangled"
	"github.com/alyraffauf/thimble/internal/prompt"
	"github.com/alyraffauf/thimble/internal/reviewformat"
	"github.com/alyraffauf/thimble/internal/scope"
	"github.com/alyraffauf/thimble/internal/store"
	"github.com/alyraffauf/thimble/internal/tangledclient"
	"github.com/alyraffauf/thimble/internal/workspace"
	"github.com/bluesky-social/indigo/atproto/syntax"
)

type jobOutcome int

const (
	outcomeCompleted jobOutcome = iota
	outcomeSkipped
	outcomePaused
)

type pauseAction struct {
	ticketURI  string
	repoDID    string
	ticketRkey string
	repoTarget string
	paused     bool
	command    scope.MentionCommand
	confirmMsg string
	opts       tangledclient.CommentOptions
}

type jobResult struct {
	outcome jobOutcome
	session *store.PRSession
	pause   *pauseAction
}

func (d *Daemon) enqueueJob(ctx, jobCtx context.Context, job reviewJob, batch *cursorBatch) eventOutcome {
	if !d.sched.canAdmit(job.TicketURI) {
		d.metrics.IncReviewQueueRejected()
		d.logger.Warn("review queue full; deferring event for replay",
			"ticket_uri", job.TicketURI,
			"event_key", job.EventKey,
		)
		return eventRetryable
	}

	claimed, err := d.store.ClaimEvent(ctx, job.EventKey, string(job.Trigger), job.TicketURI)
	if err != nil {
		d.logger.Error("failed to claim review event", "event_key", job.EventKey, "err", err)
		return eventRetryable
	}
	if !claimed {
		d.logger.Debug("event already claimed or completed", "event_key", job.EventKey)
		return eventIgnored
	}

	if !d.sched.admit(jobCtx, d, job, batch) {
		d.metrics.IncReviewQueueRejected()
		_ = d.store.FailEvent(context.Background(), job.EventKey, errQueueFull)
		d.logger.Warn("review queue full after claim; deferring event for replay",
			"ticket_uri", job.TicketURI,
			"event_key", job.EventKey,
		)
		return eventRetryable
	}
	return eventQueued
}

func (d *Daemon) processQueuedJob(item queuedJob) {
	defer d.sched.wg.Done()
	aborted := false
	defer func() {
		d.sched.finishBatchUnit(d, item.batchEntry, aborted)
	}()

	job := item.job
	if d.draining.Load() || item.ctx.Err() != nil {
		aborted = true
		_ = d.store.FailEvent(context.Background(), job.EventKey, context.Canceled)
		return
	}

	// Acquire the cross-process PR file lock before consuming a global review
	// worker slot so contention with a manual `thimble review` does not starve
	// unrelated PRs. Hold the PR lock through the final SQLite commit.
	unlockPR, err := acquirePRFileLock(item.ctx, d.prLockDir(), job.TicketURI)
	if err != nil {
		aborted = item.ctx.Err() != nil || d.draining.Load()
		d.logger.Error("failed to acquire PR lock", "ticket_uri", job.TicketURI, "event_key", job.EventKey, "err", err)
		_ = d.store.FailEvent(context.Background(), job.EventKey, err)
		return
	}
	defer unlockPR()

	select {
	case d.sched.sem <- struct{}{}:
		d.metrics.IncReviewsInFlight()
		defer func() {
			d.metrics.DecReviewsInFlight()
			<-d.sched.sem
		}()
	case <-item.ctx.Done():
		aborted = true
		_ = d.store.FailEvent(context.Background(), job.EventKey, item.ctx.Err())
		return
	}

	if d.draining.Load() || item.ctx.Err() != nil {
		aborted = true
		_ = d.store.FailEvent(context.Background(), job.EventKey, context.Canceled)
		return
	}

	runCtx, cancel := context.WithTimeout(item.ctx, d.cfg.Daemon.ReviewTimeout)
	defer cancel()

	d.logger.Info("starting PR review",
		"trigger", job.Trigger,
		"ticket_uri", job.TicketURI,
		"event_key", job.EventKey,
	)

	outcome, err := d.executeAndPersistLocked(runCtx, job, true)
	if err != nil {
		aborted = item.ctx.Err() != nil || d.draining.Load()
		d.logger.Error("PR review failed",
			"ticket_uri", job.TicketURI,
			"event_key", job.EventKey,
			"err", err,
		)
		return
	}
	d.logger.Info("completed PR job",
		"ticket_uri", job.TicketURI,
		"event_key", job.EventKey,
		"outcome", outcomeString(outcome),
	)
}

// runLockedJob acquires the cross-process PR lock and executes + persists a
// job while holding that lock through the SQLite commit.
func (d *Daemon) runLockedJob(ctx context.Context, job reviewJob, persistEvent bool) (jobOutcome, error) {
	unlockPR, err := acquirePRFileLock(ctx, d.prLockDir(), job.TicketURI)
	if err != nil {
		return outcomeSkipped, fmt.Errorf("acquire PR lock: %w", err)
	}
	defer unlockPR()
	return d.executeAndPersistLocked(ctx, job, persistEvent)
}

func (d *Daemon) executeAndPersistLocked(ctx context.Context, job reviewJob, persistEvent bool) (jobOutcome, error) {
	start := time.Now()
	trigger := jobTriggerLabel(job)

	res, err := d.executeJob(ctx, job)
	if err != nil {
		if persistEvent {
			_ = d.store.FailEvent(context.Background(), job.EventKey, err)
		}
		d.metrics.ObserveReview(trigger, "error", time.Since(start))
		return outcomeSkipped, err
	}

	switch res.outcome {
	case outcomePaused:
		if res.pause == nil {
			d.metrics.ObserveReview(trigger, "error", time.Since(start))
			return outcomeSkipped, errors.New("pause outcome missing transition details")
		}
		if persistEvent {
			if err := d.store.CompleteEventWithPause(
				context.Background(),
				job.EventKey,
				res.pause.ticketURI,
				res.pause.repoDID,
				res.pause.ticketRkey,
				res.pause.paused,
			); err != nil {
				_ = d.store.FailEvent(context.Background(), job.EventKey, err)
				d.metrics.ObserveReview(trigger, "error", time.Since(start))
				return outcomeSkipped, fmt.Errorf("persist pause state and complete event: %w", err)
			}
		} else {
			if err := d.store.SetPRPaused(
				context.Background(),
				res.pause.ticketURI,
				res.pause.repoDID,
				res.pause.ticketRkey,
				res.pause.paused,
			); err != nil {
				d.metrics.ObserveReview(trigger, "error", time.Since(start))
				return outcomeSkipped, fmt.Errorf("update PR pause state: %w", err)
			}
		}
		d.logger.Info("updated PR automatic review pause state",
			"ticket_uri", res.pause.ticketURI,
			"paused", res.pause.paused,
		)
		// Deliver the confirmation comment independently after the local state
		// transition is durably committed, retrying once with the same stable
		// CreateRkey so confirmation hiccups never roll back or re-apply state.
		d.deliverPauseConfirmation(ctx, res.pause)
		d.metrics.ObserveReview(trigger, outcomeString(outcomePaused), time.Since(start))
		return outcomePaused, nil

	case outcomeSkipped, outcomeCompleted:
		if persistEvent {
			if err := d.store.CompleteEventWithSession(context.Background(), job.EventKey, res.session); err != nil {
				_ = d.store.FailEvent(context.Background(), job.EventKey, err)
				d.metrics.ObserveReview(trigger, "error", time.Since(start))
				return outcomeSkipped, fmt.Errorf("persist review state and mark event completed: %w", err)
			}
		} else if res.session != nil {
			if err := d.store.UpsertPRSession(context.Background(), *res.session); err != nil {
				d.metrics.ObserveReview(trigger, "error", time.Since(start))
				return outcomeSkipped, fmt.Errorf("persist review session: %w", err)
			}
		}
		d.metrics.ObserveReview(trigger, outcomeString(res.outcome), time.Since(start))
		return res.outcome, nil

	default:
		d.metrics.ObserveReview(trigger, "error", time.Since(start))
		return outcomeSkipped, fmt.Errorf("unexpected job outcome %d", res.outcome)
	}
}

func jobTriggerLabel(job reviewJob) string {
	if job.Manual {
		return "manual"
	}
	if s := strings.TrimSpace(string(job.Trigger)); s != "" {
		return s
	}
	return "unknown"
}

func (d *Daemon) deliverPauseConfirmation(ctx context.Context, p *pauseAction) {
	const maxAttempts = 2
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		_, err := d.tangled.CommentOnPullRequest(ctx, p.repoTarget, p.ticketRkey, p.confirmMsg, p.opts)
		if err == nil {
			d.metrics.IncCommentPosted("pause_confirmation")
			return
		}
		lastErr = err
		if errors.Is(err, tangledclient.ErrWriteOutcomeAmbiguous) || ctx.Err() != nil {
			break
		}
		if attempt+1 < maxAttempts {
			select {
			case <-ctx.Done():
				return
			case <-time.After(500 * time.Millisecond):
			}
		}
	}
	if lastErr != nil {
		d.logger.Warn("pause state committed but confirmation comment failed",
			"ticket_uri", p.ticketURI,
			"command", p.command,
			"err", lastErr,
		)
	}
}

func (d *Daemon) executeJob(ctx context.Context, job reviewJob) (jobResult, error) {
	view, err := d.tangled.GetTicketView(ctx, job.TicketURI)
	if err != nil {
		if errors.Is(err, tangledclient.ErrRecordNotFound) {
			d.logger.Info("skipping job for deleted ticket", "ticket_uri", job.TicketURI)
			return jobResult{outcome: outcomeSkipped}, nil
		}
		return jobResult{}, fmt.Errorf("fetch ticket view: %w", err)
	}
	if view == nil || view.Repo == nil || view.Repo.Owner == nil {
		d.logger.Warn("skipping ticket missing repository metadata", "ticket_uri", job.TicketURI)
		return jobResult{outcome: outcomeSkipped}, nil
	}

	// Re-check live target branch and open state before executing automatic work
	// so queued triggers on closed/merged PRs do not publish stale reviews.
	if !job.Manual && (job.Trigger == scope.TriggerNewPR || job.Trigger == scope.TriggerNewPatch) {
		if view.TargetBranch == nil || strings.TrimSpace(*view.TargetBranch) == "" {
			d.logger.Info("skipping automatic trigger for ticket without target branch", "ticket_uri", job.TicketURI)
			return jobResult{outcome: outcomeSkipped}, nil
		}
		if view.State != nil && *view.State != "open" {
			d.logger.Info("skipping automatic trigger for non-open PR",
				"ticket_uri", job.TicketURI,
				"state", *view.State,
			)
			return jobResult{outcome: outcomeSkipped}, nil
		}
	}

	repoTarget := formatRepoTarget(view.Repo)

	// Revalidate queued mention commands against live records before execution.
	if job.Trigger == scope.TriggerMention {
		if strings.TrimSpace(job.TriggerCommentURI) != "" {
			active, rerr := d.revalidateCommentCommand(ctx, &job, view)
			if rerr != nil {
				return jobResult{}, fmt.Errorf("revalidate comment command: %w", rerr)
			}
			if !active {
				d.logger.Info("skipping superseded or unauthorized @mention comment command",
					"ticket_uri", job.TicketURI,
					"comment_uri", job.TriggerCommentURI,
					"command", job.MentionCommand,
				)
				return jobResult{outcome: outcomeSkipped}, nil
			}
		} else {
			active, rerr := d.revalidateTicketBodyCommand(ctx, &job, view)
			if rerr != nil {
				return jobResult{}, fmt.Errorf("revalidate ticket body command: %w", rerr)
			}
			if !active {
				d.logger.Info("skipping superseded or unauthorized @mention ticket command",
					"ticket_uri", job.TicketURI,
					"command", job.MentionCommand,
				)
				return jobResult{outcome: outcomeSkipped}, nil
			}
		}

		switch job.MentionCommand {
		case scope.CommandPause, scope.CommandResume:
			paused := job.MentionCommand == scope.CommandPause
			msg := "Resumed automatic reviews on this PR."
			if paused {
				msg = "Paused automatic reviews on this PR. Mention me with `resume` to re-enable, or `review` to run a review on demand."
			}
			return jobResult{
				outcome: outcomePaused,
				pause: &pauseAction{
					ticketURI:  job.TicketURI,
					repoDID:    view.Repo.Did,
					ticketRkey: job.TicketRkey,
					repoTarget: repoTarget,
					paused:     paused,
					command:    job.MentionCommand,
					confirmMsg: msg,
					opts: tangledclient.CommentOptions{
						ExpectedRepoDID: view.Repo.Did,
						TicketURI:       view.Uri,
						TicketCID:       view.Cid,
						ReplyToURI:      strings.TrimSpace(job.TriggerCommentURI),
						ReplyToCID:      strings.TrimSpace(job.TriggerCommentCID),
						CreateRkey:      job.CreateRkey,
					},
				},
			}, nil
		case scope.CommandReview, scope.CommandWalkthrough:
		default:
			d.logger.Debug("ignoring unrecognized mention command",
				"ticket_uri", job.TicketURI,
				"command", job.MentionCommand,
			)
			return jobResult{outcome: outcomeSkipped}, nil
		}
	}

	var prevSession store.PRSession
	saved, serr := d.store.GetPRSession(ctx, job.TicketURI)
	switch {
	case serr == nil:
		prevSession = saved
	case errors.Is(serr, store.ErrNotFound):
	default:
		return jobResult{}, fmt.Errorf("load PR session: %w", serr)
	}

	if !job.Manual &&
		(job.Trigger == scope.TriggerNewPR || job.Trigger == scope.TriggerNewPatch) &&
		prevSession.Paused {
		d.logger.Info("skipping automatic review for paused PR",
			"trigger", job.Trigger,
			"ticket_uri", job.TicketURI,
		)
		return jobResult{outcome: outcomeSkipped}, nil
	}

	patchInfo, patchRound, roundKnown, superseded, err := d.resolveLatestPatch(ctx, job)
	if err != nil {
		return jobResult{}, fmt.Errorf("resolve patch for %q: %w", job.TicketURI, err)
	}
	if superseded {
		d.logger.Info("skipping superseded patch event",
			"ticket_uri", job.TicketURI,
			"patch_uri", job.PatchURI,
		)
		return jobResult{outcome: outcomeSkipped}, nil
	}

	targetCloneURL := d.repoCloneURL(view.Repo.Did, view.Repo.Owner.Handle, view.Repo.Slug)

	sourceCloneURL := ""
	sourceBranch := ""
	if patchInfo.Patch != nil && patchInfo.Patch.Source != nil {
		sourceBranch = patchInfo.Patch.Source.Branch
		if patchInfo.Patch.Source.Repo != "" && patchInfo.Patch.Source.Repo != view.Repo.Did {
			sourceCloneURL = d.cloneURLForRepoDID(ctx, patchInfo.Patch.Source.Repo)
		}
	}

	baseOID := ""
	headOID := ""
	if patchInfo.Patch != nil {
		if patchInfo.Patch.Base != nil {
			baseOID = patchInfo.Patch.Base.Oid
		}
		if patchInfo.Patch.Head != nil {
			headOID = patchInfo.Patch.Head.Oid
		}
	}
	targetBranch := ""
	if view.TargetBranch != nil {
		targetBranch = *view.TargetBranch
	}

	if !job.Manual &&
		(job.Trigger == scope.TriggerNewPatch || job.Trigger == scope.TriggerNewPR) &&
		headOID != "" &&
		prevSession.LastReviewedHeadOID == headOID {
		d.logger.Info("skipping duplicate automatic trigger for already-reviewed head",
			"trigger", job.Trigger,
			"ticket_uri", job.TicketURI,
			"head_oid", headOID,
		)
		return jobResult{outcome: outcomeSkipped}, nil
	}

	prepStart := time.Now()
	prepared, err := d.workspace.Prepare(ctx, workspace.Request{
		RepoDID:        view.Repo.Did,
		TicketRkey:     job.TicketRkey,
		TargetCloneURL: targetCloneURL,
		SourceCloneURL: sourceCloneURL,
		SourceBranch:   sourceBranch,
		BaseOID:        baseOID,
		HeadOID:        headOID,
		PrevHeadOID:    prevSession.LastReviewedHeadOID,
		TargetBranch:   targetBranch,
	})
	d.metrics.ObserveWorkspacePrepare(time.Since(prepStart), err == nil)
	if err != nil {
		return jobResult{}, fmt.Errorf("prepare workspace: %w", err)
	}
	releaseActiveDir := d.sched.markActiveDir(prepared.Dir)
	defer releaseActiveDir()
	if d.worktreeCleaner != nil {
		repoDID := view.Repo.Did
		ticketRkey := job.TicketRkey
		defer func() {
			cleanCtx, cancelClean := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
			defer cancelClean()
			if cerr := d.worktreeCleaner.RemoveWorktree(cleanCtx, repoDID, ticketRkey); cerr != nil {
				d.logger.Warn("remove completed PR worktree failed",
					"repo_did", repoDID,
					"ticket_rkey", ticketRkey,
					"err", cerr,
				)
			}
		}()
	}

	if headOID != "" && !strings.EqualFold(strings.TrimSpace(prepared.HeadOID), strings.TrimSpace(headOID)) {
		return jobResult{}, fmt.Errorf("prepared workspace head %q does not match requested patch head %q", prepared.HeadOID, headOID)
	}
	if prepared.RepoConfigError != "" {
		d.logger.Warn("ignoring invalid .thimble.toml on base commit",
			"ticket_uri", job.TicketURI,
			"err", prepared.RepoConfigError,
		)
	}
	if len(prepared.RepoPolicyWarnings) > 0 {
		d.logger.Warn("repository review policy applied partially; some instructions or ignore rules may be missing",
			"ticket_uri", job.TicketURI,
			"warnings", prepared.RepoPolicyWarnings,
		)
	}

	isWalkthrough := job.Trigger == scope.TriggerMention && job.MentionCommand == scope.CommandWalkthrough
	runnerKey := d.reviewRunnerKey()
	resumeID := ""
	prevHeadOID := prevSession.LastReviewedHeadOID
	if d.cfg.Agent.ResumeSessions &&
		job.MentionCommand != scope.CommandReview &&
		prevSession.RunnerKey == runnerKey &&
		prevSession.WorkspacePath == prepared.Dir &&
		prevSession.SessionID != "" {
		resumeID = prevSession.SessionID
	}

	title := ""
	if view.Title != nil && view.Title.MarkupMarkdown_Inline != nil {
		title = view.Title.MarkupMarkdown_Inline.Text
	}
	body := ""
	if view.Body != nil && view.Body.MarkupMarkdown != nil {
		body = view.Body.MarkupMarkdown.Text
	}
	author := ""
	if view.Author != nil {
		if view.Author.Handle != "" {
			author = view.Author.Handle
		} else {
			author = view.Author.Did
		}
	}
	triggerActor := job.TriggerActor
	if triggerActor != "" {
		if _, handle, err := d.tangled.ResolveAccount(ctx, triggerActor); err == nil && handle != "" {
			triggerActor = handle
		}
	}

	allowedRepos := []string{repoTarget}
	if view.Repo.Did != "" && view.Repo.Did != repoTarget {
		allowedRepos = append(allowedRepos, view.Repo.Did)
	}

	diffBaseURL := ""
	if roundKnown && strings.TrimSpace(d.cfg.Tangled.GitHost) != "" && repoTarget != "" && job.TicketRkey != "" {
		diffBaseURL = fmt.Sprintf(
			"%s/%s/pulls/%s/%d",
			strings.TrimRight(strings.TrimSpace(d.cfg.Tangled.GitHost), "/"),
			repoTarget,
			job.TicketRkey,
			patchRound,
		)
	}

	sourceRepo := ""
	if patchInfo.Patch != nil && patchInfo.Patch.Source != nil &&
		patchInfo.Patch.Source.Repo != "" && patchInfo.Patch.Source.Repo != view.Repo.Did {
		sourceRepo = patchInfo.Patch.Source.Repo
	}

	linkedIssues := d.collectLinkedIssues(ctx, title, body, repoTarget, job.TicketURI, job.TicketRkey)
	failingCI := d.collectFailingCI(ctx, repoTarget, prepared.HeadOID, sourceBranch, targetBranch)

	replyToURI := ""
	replyToCID := ""
	if job.Trigger == scope.TriggerMention &&
		strings.TrimSpace(job.TriggerCommentURI) != "" &&
		strings.TrimSpace(job.TriggerCommentCID) != "" {
		replyToURI = strings.TrimSpace(job.TriggerCommentURI)
		replyToCID = strings.TrimSpace(job.TriggerCommentCID)
	}

	updateSummaryRkey := ""
	if job.Trigger == scope.TriggerNewPatch && strings.TrimSpace(prevSession.SummaryCommentRkey) != "" {
		updateSummaryRkey = strings.TrimSpace(prevSession.SummaryCommentRkey)
	}

	skipWalkthrough := prepared.IsTrivialDiff()
	reviewMode := agent.ReviewModeFull
	if isWalkthrough {
		reviewMode = agent.ReviewModeWalkthrough
	}

	res, err := d.runner.RunReview(ctx, agent.ReviewRequest{
		WorkspaceDir:         prepared.Dir,
		TicketURI:            view.Uri,
		TicketCID:            view.Cid,
		BaseOID:              prepared.BaseOID,
		HeadOID:              prepared.HeadOID,
		DiffBaseURL:          diffBaseURL,
		PinnedDiff:           prepared.DiffPatch,
		HasPinnedDiff:        prepared.HasPinnedDiff,
		ResumeSessionID:      resumeID,
		SkipConversationSave: isWalkthrough,
		ReviewMode:           reviewMode,
		SkipWalkthrough:      skipWalkthrough,
		ReplyToURI:           replyToURI,
		ReplyToCID:           replyToCID,
		CreateRkey:           job.CreateRkey,
		UpdateSummaryRkey:    updateSummaryRkey,
		ReviewMeta: reviewformat.Meta{
			HeadOID: prepared.HeadOID,
		},
		AllowedRepoDID: view.Repo.Did,
		AllowedRepos:   allowedRepos,
		AllowedRkey:    job.TicketRkey,
		BuildPrompt: func(resumed bool) string {
			var promptComments []prompt.Comment
			if !resumed {
				if priorComments, cerr := d.tangled.ListComments(ctx, job.TicketURI, 50); cerr == nil {
					promptComments = make([]prompt.Comment, 0, len(priorComments))
					for _, c := range priorComments {
						promptComments = append(promptComments, prompt.Comment{
							EditorDID: c.EditorDID,
							Body:      c.Body,
							CreatedAt: c.CreatedAt,
						})
					}
				} else {
					d.logger.Debug("failed to fetch prior PR comments for prompt", "ticket_uri", job.TicketURI, "err", cerr)
				}
			}
			return prompt.Build(prompt.ReviewInput{
				Trigger:              job.Trigger,
				MentionCommand:       job.MentionCommand,
				RepoTarget:           repoTarget,
				RepoDID:              view.Repo.Did,
				TicketRkey:           job.TicketRkey,
				TicketURI:            job.TicketURI,
				DiffBaseURL:          diffBaseURL,
				Title:                title,
				Body:                 body,
				Author:               author,
				TargetBranch:         targetBranch,
				SourceRepo:           sourceRepo,
				SourceBranch:         sourceBranch,
				WorkspaceDir:         prepared.Dir,
				BaseOID:              prepared.BaseOID,
				PolicyOID:            prepared.PolicyOID,
				HeadOID:              prepared.HeadOID,
				PreviousHeadOID:      prevHeadOID,
				DiffStat:             prepared.DiffStat,
				DiffPatch:            prepared.DiffPatch,
				DiffTruncated:        prepared.DiffTruncated,
				InterdiffStat:        prepared.InterdiffStat,
				InterdiffPatch:       prepared.InterdiffPatch,
				InterdiffTruncated:   prepared.InterdiffTruncated,
				InterdiffUnavailable: prepared.InterdiffUnavailable,
				IgnoredFiles:         prepared.IgnoredFiles,
				RepoInstructions:     prepared.RepoInstructions,
				PathInstructions:     prepared.PathInstructions,
				LinkedIssues:         linkedIssues,
				FailingCI:            failingCI,
				SkipWalkthrough:      skipWalkthrough,
				UpdatingSummary:      updateSummaryRkey != "",
				TriggerActor:         triggerActor,
				PriorComments:        promptComments,
				ResumedSession:       resumed,
			})
		},
	})
	d.recordReviewSessionMetrics(res)
	if err != nil {
		return jobResult{}, fmt.Errorf("run review: %w", err)
	}

	if len(res.PostedComments) == 0 {
		return jobResult{}, fmt.Errorf("review finished without posting a comment: %w", agent.ErrNoSubmission)
	}

	uris := make([]string, 0, len(res.PostedComments))
	for _, c := range res.PostedComments {
		if c.Updated {
			d.metrics.IncCommentPosted("updated")
		} else {
			d.metrics.IncCommentPosted("created")
		}
		if c.URI != "" {
			uris = append(uris, c.URI)
		}
	}
	d.logger.Info("posted PR review comments",
		"ticket_uri", job.TicketURI,
		"comments_posted", len(res.PostedComments),
		"comment_uris", uris,
		"model", res.Metadata.ModelID,
		"harness", res.Metadata.AgentName,
		"resumed", res.Resumed,
	)

	// Keep walkthroughs separate from completed full reviews so a walkthrough
	// never suppresses an automatic review for that head or replaces the saved
	// full-review conversation and summary pointer.
	if isWalkthrough {
		return jobResult{outcome: outcomeCompleted}, nil
	}

	lastReviewedHead := prevSession.LastReviewedHeadOID
	if prepared.HeadOID != "" {
		lastReviewedHead = prepared.HeadOID
	}

	// Only pass a new summary comment pointer when this run posted/updated a
	// canonical summary; leaving them empty preserves any concurrently updated
	// summary pointer in SQLite.
	newSummaryRkey := ""
	newSummaryURI := ""
	if job.Trigger != scope.TriggerMention {
		first := res.PostedComments[0]
		if rk := commentRkeyFromReceipt(first); rk != "" {
			newSummaryRkey = rk
			newSummaryURI = first.URI
		}
	}

	var sess *store.PRSession
	if res.SessionID != "" || newSummaryRkey != "" || lastReviewedHead != prevSession.LastReviewedHeadOID {
		sess = &store.PRSession{
			TicketURI:           job.TicketURI,
			RepoDID:             view.Repo.Did,
			TicketRkey:          job.TicketRkey,
			SessionID:           res.SessionID,
			WorkspacePath:       prepared.Dir,
			RunnerKey:           runnerKey,
			LastReviewedHeadOID: lastReviewedHead,
			SummaryCommentRkey:  newSummaryRkey,
			SummaryCommentURI:   newSummaryURI,
		}
	}
	return jobResult{outcome: outcomeCompleted, session: sess}, nil
}

// revalidateCommentCommand fetches the live comment record by URI, verifies the
// command is still present, and if the CID changed, re-authorizes the new
// version's editor before adopting the newer CID.
func (d *Daemon) revalidateCommentCommand(ctx context.Context, job *reviewJob, view *tangled.TrackDefs_TicketViewDetailed) (bool, error) {
	live, err := d.tangled.GetCommentByURI(ctx, job.TriggerCommentURI)
	if err != nil {
		if errors.Is(err, tangledclient.ErrRecordNotFound) {
			return false, nil
		}
		return false, err
	}
	if live == nil {
		return false, nil
	}

	liveCmd := scope.ParseMentionCommand(live.Body, d.matcher.MentionHandles())
	if liveCmd != job.MentionCommand {
		return false, nil
	}

	liveCID := strings.TrimSpace(live.CID)
	if job.TriggerCommentCID != "" && liveCID != "" && liveCID != job.TriggerCommentCID {
		editorDID := strings.TrimSpace(live.EditorDID)
		if editorDID == "" {
			ed, edCID, eerr := d.tangled.GetRecordEditor(ctx, job.TriggerCommentURI, false)
			if eerr != nil {
				return false, fmt.Errorf("resolve editor for updated comment %q: %w", job.TriggerCommentURI, eerr)
			}
			if ed == "" || (edCID != "" && edCID != liveCID) {
				return false, fmt.Errorf("updated comment %q editor CID %q does not match live CID %q", job.TriggerCommentURI, edCID, liveCID)
			}
			editorDID = ed
		}
		mentionDIDs, mentionHandles := scope.ExtractMentions(&tangled.MarkupMarkdown{Text: live.Body})
		allowed, aerr := d.authorizeMentionActor(ctx, view, editorDID, mentionDIDs, mentionHandles)
		if aerr != nil {
			return false, aerr
		}
		if !allowed {
			return false, nil
		}
		job.TriggerCommentCID = liveCID
		job.TriggerActor = editorDID
	} else if liveCID != "" {
		job.TriggerCommentCID = liveCID
	}
	return true, nil
}

// revalidateTicketBodyCommand verifies that a queued ticket-body command is
// still present on the live ticket, and re-authorizes the editor if the ticket
// CID changed between ingestion and execution.
func (d *Daemon) revalidateTicketBodyCommand(ctx context.Context, job *reviewJob, view *tangled.TrackDefs_TicketViewDetailed) (bool, error) {
	var bodyMD *tangled.MarkupMarkdown
	if view.Body != nil {
		bodyMD = view.Body.MarkupMarkdown
	}
	if bodyMD == nil {
		return false, nil
	}
	liveCmd := scope.ParseMentionCommand(bodyMD.Text, d.matcher.MentionHandles())
	if liveCmd != job.MentionCommand {
		return false, nil
	}

	liveCID := strings.TrimSpace(view.Cid)
	if job.TriggerTicketCID != "" && liveCID != "" && liveCID != job.TriggerTicketCID {
		ed, edCID, err := d.tangled.GetRecordEditor(ctx, job.TicketURI, false)
		if err != nil {
			return false, fmt.Errorf("resolve editor for updated ticket %q: %w", job.TicketURI, err)
		}
		if ed == "" || (edCID != "" && edCID != liveCID) {
			return false, fmt.Errorf("updated ticket %q editor CID %q does not match live CID %q", job.TicketURI, edCID, liveCID)
		}
		mentionDIDs, mentionHandles := scope.ExtractMentions(bodyMD)
		allowed, aerr := d.authorizeMentionActor(ctx, view, ed, mentionDIDs, mentionHandles)
		if aerr != nil {
			return false, aerr
		}
		if !allowed {
			return false, nil
		}
		job.TriggerActor = ed
	}
	return true, nil
}

func (d *Daemon) authorizeMentionActor(ctx context.Context, view *tangled.TrackDefs_TicketViewDetailed, actorDID string, mentionDIDs, mentionHandles []string) (bool, error) {
	prAuthorDID := ""
	if view.Author != nil {
		prAuthorDID = view.Author.Did
	}
	facts := scope.EventFacts{
		Kind:             scope.EventComment,
		RepoDID:          view.Repo.Did,
		OwnerDID:         view.Repo.Owner.Did,
		RepoSlug:         view.Repo.Slug,
		PRAuthorDID:      prAuthorDID,
		ActorDID:         actorDID,
		MentionedDIDs:    mentionDIDs,
		MentionedHandles: mentionHandles,
	}
	dec := d.matcher.Evaluate(facts)
	if dec.NeedsCollaborator {
		isCollab, err := d.checkCollaborator(ctx, view.Repo.Did, view.Repo.Owner.Did, actorDID)
		if err != nil {
			return false, err
		}
		facts.ActorIsCollaborator = isCollab
		facts.CollaboratorKnown = true
		dec = d.matcher.Evaluate(facts)
	}
	return dec.ShouldReview, nil
}

func commentRkeyFromReceipt(c agent.CommentReceipt) string {
	if rk := strings.TrimSpace(c.CommentRkey); rk != "" {
		return rk
	}
	if parsed, err := syntax.ParseATURI(strings.TrimSpace(c.URI)); err == nil {
		return parsed.RecordKey().String()
	}
	return ""
}

func (d *Daemon) reviewRunnerKey() string {
	return fmt.Sprintf("native:%s:%s", d.cfg.Agent.Provider, d.cfg.Agent.Model)
}

const patchPageLimit = 50

func (d *Daemon) resolveLatestPatch(ctx context.Context, job reviewJob) (info tangledclient.PatchInfo, round int, roundKnown bool, superseded bool, err error) {
	if job.Patch != nil {
		list, lerr := d.tangled.ListPatches(ctx, job.TicketURI, patchPageLimit)
		if lerr != nil {
			return tangledclient.PatchInfo{}, 0, false, false, fmt.Errorf("confirm latest patch: %w", lerr)
		}
		if list == nil || len(list.Items) == 0 {
			return tangledclient.PatchInfo{}, 0, false, false, fmt.Errorf("patch %q not yet listed for %q", job.PatchURI, job.TicketURI)
		}
		if matchesPatch(list.Items[0], job.PatchURI, job.Patch) {
			round, roundKnown = latestPatchRound(list)
			return tangledclient.PatchInfo{URI: job.PatchURI, Patch: job.Patch}, round, roundKnown, false, nil
		}
		for i := 1; i < len(list.Items); i++ {
			if matchesPatch(list.Items[i], job.PatchURI, job.Patch) {
				return tangledclient.PatchInfo{}, 0, false, true, nil
			}
		}
		if len(list.Items) >= patchPageLimit {
			// Patch is older than the newest full page of patches.
			return tangledclient.PatchInfo{}, 0, false, true, nil
		}
		return tangledclient.PatchInfo{}, 0, false, false, fmt.Errorf("patch %q not confirmed in latest patch list for %q", job.PatchURI, job.TicketURI)
	}

	// Newly created PR tickets may have their initial patch record written a
	// moment after the ticket itself; retry briefly before giving up.
	var lastErr error
	attempts := 1
	if job.Trigger == scope.TriggerNewPR {
		attempts = 4
	}
	for i := 0; i < attempts; i++ {
		list, lerr := d.tangled.ListPatches(ctx, job.TicketURI, patchPageLimit)
		if lerr == nil && list != nil && len(list.Items) > 0 {
			round, roundKnown = latestPatchRound(list)
			return list.Items[0], round, roundKnown, false, nil
		}
		lastErr = lerr
		if i+1 < attempts {
			select {
			case <-ctx.Done():
				return tangledclient.PatchInfo{}, 0, false, false, ctx.Err()
			case <-time.After(time.Duration(i+1) * time.Second):
			}
		}
	}
	if lastErr != nil {
		return tangledclient.PatchInfo{}, 0, false, false, lastErr
	}
	return tangledclient.PatchInfo{}, 0, false, false, fmt.Errorf("no patch rounds found for %q", job.TicketURI)
}

func matchesPatch(item tangledclient.PatchInfo, patchURI string, target *tangled.ReviewPatch) bool {
	if patchURI != "" && item.URI == patchURI {
		return true
	}
	if patchURI == "" && target != nil && target.Head != nil && target.Head.Oid != "" {
		return item.Patch != nil && item.Patch.Head != nil && item.Patch.Head.Oid == target.Head.Oid
	}
	return false
}

func latestPatchRound(list *tangledclient.PatchList) (round int, known bool) {
	if list == nil || len(list.Items) == 0 {
		return 0, false
	}
	if list.HasTotal && list.Total > 0 {
		return list.Total - 1, true
	}
	if len(list.Items) < patchPageLimit && strings.TrimSpace(list.Cursor) == "" {
		return len(list.Items) - 1, true
	}
	return 0, false
}

func (d *Daemon) repoCloneURL(repoDID, ownerHandle, slug string) string {
	if ownerHandle != "" && slug != "" {
		return fmt.Sprintf("%s/%s/%s", d.cfg.Tangled.GitHost, ownerHandle, slug)
	}
	return fmt.Sprintf("%s/%s", d.cfg.Tangled.GitHost, repoDID)
}

// cloneURLForRepoDID resolves a fork clone URL using the repository's own
// authoritative manifest rather than trusting unverified cached declarations.
func (d *Daemon) cloneURLForRepoDID(ctx context.Context, repoDID string) string {
	if meta, err := d.tangled.GetRepoManifest(ctx, repoDID); err == nil && meta.OwnerDID != "" && meta.Slug != "" {
		if _, handle, herr := d.tangled.ResolveAccount(ctx, meta.OwnerDID); herr == nil && handle != "" {
			return fmt.Sprintf("%s/%s/%s", d.cfg.Tangled.GitHost, handle, meta.Slug)
		}
	}
	return fmt.Sprintf("%s/%s", d.cfg.Tangled.GitHost, repoDID)
}

func formatRepoTarget(repo *tangled.RepoDefs_RepoViewBasic) string {
	if repo == nil {
		return ""
	}
	if repo.Owner != nil && repo.Owner.Handle != "" && repo.Slug != "" {
		return repo.Owner.Handle + "/" + repo.Slug
	}
	return repo.Did
}

func (d *Daemon) recordReviewSessionMetrics(res agent.ReviewResult) {
	provider := strings.TrimSpace(res.Provider)
	if provider == "" {
		provider = d.cfg.Agent.Provider
	}
	model := strings.TrimSpace(res.Metadata.ModelID)
	if model == "" {
		model = d.cfg.Agent.Model
	}
	if res.Turns > 0 {
		d.metrics.ObserveReviewTurns(provider, model, res.Turns)
	}
	if res.Resumed {
		d.metrics.IncReviewSessionResumed(provider, model)
	}
	if !res.MetricsRecorded {
		d.metrics.AddLLMTokens(
			provider,
			model,
			res.Usage.InputTokens,
			res.Usage.OutputTokens,
			res.Usage.CacheReadTokens,
			res.Usage.CacheCreateTokens,
		)
	}
}

func outcomeString(o jobOutcome) string {
	switch o {
	case outcomeCompleted:
		return "completed"
	case outcomeSkipped:
		return "skipped"
	case outcomePaused:
		return "paused"
	default:
		return "unknown"
	}
}
