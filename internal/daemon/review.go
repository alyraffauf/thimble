package daemon

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/bluesky-social/indigo/atproto/syntax"

	"github.com/alyraffauf/thimble/internal/agent"
	"github.com/alyraffauf/thimble/internal/checks"
	"github.com/alyraffauf/thimble/internal/lex/tangled"
	"github.com/alyraffauf/thimble/internal/prompt"
	"github.com/alyraffauf/thimble/internal/reviewformat"
	"github.com/alyraffauf/thimble/internal/scope"
	"github.com/alyraffauf/thimble/internal/store"
	"github.com/alyraffauf/thimble/internal/tangledclient"
	"github.com/alyraffauf/thimble/internal/workspace"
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
		d.logger.Warn("review queue full; waiting for capacity",
			"ticket_uri", job.TicketURI,
			"event_key", job.EventKey,
		)
		return eventQueueFull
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
		// Mark the claim failed so the retried (or replayed) event can re-claim it.
		d.failEvent(ctx, job.EventKey, errQueueFull)
		d.logger.Warn("review queue full after claim; waiting for capacity",
			"ticket_uri", job.TicketURI,
			"event_key", job.EventKey,
		)
		return eventQueueFull
	}
	return eventQueued
}

// processQueuedJob runs one dequeued job. markStarted releases the job's
// outstanding queue slot; it is called right after the global review slot is
// acquired and (via defer) on every early-return or panic path.
func (d *Daemon) processQueuedJob(ctx context.Context, item queuedJob, markStarted func()) {
	defer d.sched.workerDone()
	aborted := false
	defer func() {
		d.sched.finishBatchUnit(ctx, d, item.batchEntry, aborted)
	}()
	defer markStarted()

	job := item.job
	if d.draining.Load() || ctx.Err() != nil {
		aborted = true
		d.failEvent(ctx, job.EventKey, context.Canceled)
		return
	}

	// Acquire the cross-process PR file lock before consuming a global review
	// worker slot so contention with a manual `thimble review` does not starve
	// unrelated PRs. Hold the PR lock through the final SQLite commit.
	unlockPR, err := acquirePRFileLock(ctx, d.prLockDir(), job.TicketURI)
	if err != nil {
		aborted = ctx.Err() != nil || d.draining.Load()
		d.logger.Error("failed to acquire PR lock", "ticket_uri", job.TicketURI, "event_key", job.EventKey, "err", err)
		d.failEvent(ctx, job.EventKey, err)
		return
	}
	defer unlockPR()

	select {
	case d.sched.sem <- struct{}{}:
		markStarted()
		d.metrics.IncReviewsInFlight()
		defer func() {
			d.metrics.DecReviewsInFlight()
			<-d.sched.sem
		}()
	case <-ctx.Done():
		aborted = true
		d.failEvent(ctx, job.EventKey, ctx.Err())
		return
	}

	if d.draining.Load() || ctx.Err() != nil {
		aborted = true
		d.failEvent(ctx, job.EventKey, context.Canceled)
		return
	}

	runCtx, cancel := context.WithTimeout(ctx, d.cfg.Daemon.ReviewTimeout)
	defer cancel()

	d.logger.Info("starting PR review",
		"trigger", job.Trigger,
		"ticket_uri", job.TicketURI,
		"event_key", job.EventKey,
	)

	outcome, err := d.executeAndPersistLocked(runCtx, job, true)
	if err != nil {
		aborted = ctx.Err() != nil || d.draining.Load()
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

	res, err := d.executeJob(ctx, job, persistEvent)
	if err != nil {
		if persistEvent {
			d.failEvent(ctx, job.EventKey, err)
		}
		d.metrics.ObserveReview(trigger, "error", time.Since(start))
		return outcomeSkipped, err
	}

	// SQLite finalization runs after the review context may have expired, so
	// it uses a cleanup context bounded by the shared shutdown deadline.
	persistCtx, cancelPersist := d.cleanupContext(ctx, cleanupTimeout)
	defer cancelPersist()

	switch res.outcome {
	case outcomePaused:
		if res.pause == nil {
			d.metrics.ObserveReview(trigger, "error", time.Since(start))
			return outcomeSkipped, errors.New("pause outcome missing transition details")
		}
		if persistEvent {
			if err := d.store.CompleteEventWithPause(
				persistCtx,
				job.EventKey,
				res.pause.ticketURI,
				res.pause.repoDID,
				res.pause.ticketRkey,
				res.pause.paused,
			); err != nil {
				d.failEvent(ctx, job.EventKey, err)
				d.metrics.ObserveReview(trigger, "error", time.Since(start))
				return outcomeSkipped, fmt.Errorf("persist pause state and complete event: %w", err)
			}
		} else {
			if err := d.store.SetPRPaused(
				persistCtx,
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
			if err := d.store.CompleteEventWithSession(persistCtx, job.EventKey, res.session); err != nil {
				d.failEvent(ctx, job.EventKey, err)
				d.metrics.ObserveReview(trigger, "error", time.Since(start))
				return outcomeSkipped, fmt.Errorf("persist review state and mark event completed: %w", err)
			}
		} else if res.session != nil {
			if err := d.store.UpsertPRSession(persistCtx, *res.session); err != nil {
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
	for attempt := range maxAttempts {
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

func (d *Daemon) executeJob(ctx context.Context, job reviewJob, persistEvent bool) (jobResult, error) {
	view, skip, err := d.fetchAndValidateTicketForJob(ctx, job)
	if err != nil {
		return jobResult{}, err
	}
	if skip {
		return jobResult{outcome: outcomeSkipped}, nil
	}

	repoTarget := formatRepoTarget(view.Repo)

	// Revalidate queued mention commands against live records before execution.
	if job.Trigger == scope.TriggerMention {
		handled, mentionRes, merr := d.handleMentionJob(ctx, &job, view, repoTarget)
		if merr != nil || handled {
			return mentionRes, merr
		}
	}

	prevSession, err := d.loadPRSession(ctx, job.TicketURI)
	if err != nil {
		return jobResult{}, err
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

	wsReq, prepared, skipHead, cleanupWorkspace, err := d.prepareJobWorkspace(ctx, job, view, patchInfo, prevSession)
	if err != nil {
		return jobResult{}, err
	}
	if skipHead {
		return jobResult{outcome: outcomeSkipped}, nil
	}
	defer cleanupWorkspace()

	placeholder := d.postPlaceholderComment(ctx, job, view, repoTarget, prepared.HeadOID, persistEvent)

	runnerKey := d.reviewRunnerKey()
	resumeID := resolveResumeSessionID(d.cfg.Agent.ResumeSessions, job, prevSession, runnerKey, prepared.Dir)
	triggerActor := d.resolveTriggerActorHandle(ctx, job.TriggerActor)

	diffBaseURL := reviewDiffBaseURL(d.cfg.Tangled.GitHost, repoTarget, job.TicketRkey, patchRound, roundKnown)
	title, body := ticketText(view)
	linkedIssues := d.collectLinkedIssues(ctx, title, body, repoTarget, job.TicketURI, job.TicketRkey)
	failingCI := d.collectFailingCI(ctx, repoTarget, prepared.HeadOID, wsReq.SourceBranch, wsReq.TargetBranch)
	staticAnalysis := d.runStaticAnalysis(ctx, job, prepared)

	placeholderRkey, placeholderURI := "", ""
	if placeholder != nil {
		placeholderRkey = placeholder.rkey
		placeholderURI = placeholder.uri
	}

	reviewReq := buildReviewRequest(job, view, prepared, repoTarget, resumeID, diffBaseURL, placeholderRkey)
	reviewReq.CleanupContext = func(timeout time.Duration) (context.Context, context.CancelFunc) {
		return d.cleanupContext(ctx, timeout)
	}
	reviewReq.BuildPrompt = d.makeReviewPromptBuilder(ctx, promptBuildContext{
		job:                job,
		view:               view,
		wsReq:              wsReq,
		patchInfo:          patchInfo,
		prepared:           prepared,
		prevSession:        prevSession,
		repoTarget:         repoTarget,
		diffBaseURL:        diffBaseURL,
		title:              title,
		body:               body,
		triggerActor:       triggerActor,
		linkedIssues:       linkedIssues,
		failingCI:          failingCI,
		staticAnalysis:     staticAnalysis,
		skipWalkthrough:    reviewReq.SkipWalkthrough,
		excludeCommentURI:  placeholderURI,
		excludeCommentRkey: placeholderRkey,
	})

	res, err := d.runner.RunReview(ctx, reviewReq)
	d.recordReviewSessionMetrics(res)
	if err != nil {
		d.updatePlaceholderOnFailure(ctx, job, view, repoTarget, placeholder, err)
		return jobResult{}, fmt.Errorf("run review: %w", err)
	}
	if len(res.PostedComments) == 0 {
		noSubErr := fmt.Errorf("review finished without posting a comment: %w", agent.ErrNoSubmission)
		d.updatePlaceholderOnFailure(ctx, job, view, repoTarget, placeholder, noSubErr)
		return jobResult{}, noSubErr
	}

	d.recordPostedComments(job, staticAnalysis, res)

	return jobResult{
		outcome: outcomeCompleted,
		session: buildPRSession(job, view.Repo.Did, prepared, prevSession, res, runnerKey),
	}, nil
}

func (d *Daemon) fetchAndValidateTicketForJob(ctx context.Context, job reviewJob) (*tangled.TrackDefs_TicketViewDetailed, bool, error) {
	view, err := d.tangled.GetTicketView(ctx, job.TicketURI)
	if err != nil {
		if errors.Is(err, tangledclient.ErrRecordNotFound) {
			d.logger.Info("skipping job for deleted ticket", "ticket_uri", job.TicketURI)
			return nil, true, nil
		}
		return nil, false, fmt.Errorf("fetch ticket view: %w", err)
	}
	if view == nil || view.Repo == nil || view.Repo.Owner == nil {
		d.logger.Warn("skipping ticket missing repository metadata", "ticket_uri", job.TicketURI)
		return nil, true, nil
	}

	// Re-check live target branch and open state before executing automatic work
	// so queued triggers on closed/merged PRs do not publish stale reviews.
	if !job.Manual && (job.Trigger == scope.TriggerNewPR || job.Trigger == scope.TriggerNewPatch) {
		if view.TargetBranch == nil || strings.TrimSpace(*view.TargetBranch) == "" {
			d.logger.Info("skipping automatic trigger for ticket without target branch", "ticket_uri", job.TicketURI)
			return nil, true, nil
		}
		if view.State != nil && *view.State != "open" {
			d.logger.Info("skipping automatic trigger for non-open PR",
				"ticket_uri", job.TicketURI,
				"state", *view.State,
			)
			return nil, true, nil
		}
	}
	return view, false, nil
}

func (d *Daemon) handleMentionJob(
	ctx context.Context,
	job *reviewJob,
	view *tangled.TrackDefs_TicketViewDetailed,
	repoTarget string,
) (bool, jobResult, error) {
	if strings.TrimSpace(job.TriggerCommentURI) != "" {
		active, rerr := d.revalidateCommentCommand(ctx, job, view)
		if rerr != nil {
			return false, jobResult{}, fmt.Errorf("revalidate comment command: %w", rerr)
		}
		if !active {
			d.logger.Info("skipping superseded or unauthorized @mention comment command",
				"ticket_uri", job.TicketURI,
				"comment_uri", job.TriggerCommentURI,
				"command", job.MentionCommand,
			)
			return true, jobResult{outcome: outcomeSkipped}, nil
		}
	} else {
		active, rerr := d.revalidateTicketBodyCommand(ctx, job, view)
		if rerr != nil {
			return false, jobResult{}, fmt.Errorf("revalidate ticket body command: %w", rerr)
		}
		if !active {
			d.logger.Info("skipping superseded or unauthorized @mention ticket command",
				"ticket_uri", job.TicketURI,
				"command", job.MentionCommand,
			)
			return true, jobResult{outcome: outcomeSkipped}, nil
		}
	}

	switch job.MentionCommand {
	case scope.CommandPause, scope.CommandResume:
		paused := job.MentionCommand == scope.CommandPause
		msg := "Resumed automatic reviews on this PR."
		if paused {
			msg = "Paused automatic reviews on this PR. Mention me with `resume` to re-enable, or `review` to run a review on demand."
		}
		return true, jobResult{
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
		return false, jobResult{}, nil
	case scope.CommandNone:
	}
	d.logger.Debug("ignoring unrecognized mention command",
		"ticket_uri", job.TicketURI,
		"command", job.MentionCommand,
	)
	return true, jobResult{outcome: outcomeSkipped}, nil
}

func (d *Daemon) loadPRSession(ctx context.Context, ticketURI string) (store.PRSession, error) {
	saved, err := d.store.GetPRSession(ctx, ticketURI)
	switch {
	case err == nil:
		return saved, nil
	case errors.Is(err, store.ErrNotFound):
		return store.PRSession{}, nil
	default:
		return store.PRSession{}, fmt.Errorf("load PR session: %w", err)
	}
}

func (d *Daemon) prepareJobWorkspace(
	ctx context.Context,
	job reviewJob,
	view *tangled.TrackDefs_TicketViewDetailed,
	patchInfo tangledclient.PatchInfo,
	prevSession store.PRSession,
) (workspace.Request, workspace.Prepared, bool, func(), error) {
	targetCloneURL := d.repoCloneURL(view.Repo.Did, view.Repo.Owner.Handle, view.Repo.Slug)
	sourceCloneURL := ""
	if repo := forkSourceRepo(view, patchInfo.Patch); repo != "" {
		sourceCloneURL = d.cloneURLForRepoDID(ctx, repo)
	}
	wsReq := buildWorkspaceRequest(view, job.TicketRkey, patchInfo.Patch, prevSession, targetCloneURL, sourceCloneURL)

	if !job.Manual &&
		(job.Trigger == scope.TriggerNewPatch || job.Trigger == scope.TriggerNewPR) &&
		wsReq.HeadOID != "" &&
		prevSession.LastReviewedHeadOID == wsReq.HeadOID {
		d.logger.Info("skipping duplicate automatic trigger for already-reviewed head",
			"trigger", job.Trigger,
			"ticket_uri", job.TicketURI,
			"head_oid", wsReq.HeadOID,
		)
		return wsReq, workspace.Prepared{}, true, func() {}, nil
	}

	prepStart := time.Now()
	prepared, err := d.workspace.Prepare(ctx, wsReq)
	d.metrics.ObserveWorkspacePrepare(time.Since(prepStart), err == nil)
	if err != nil {
		return wsReq, workspace.Prepared{}, false, func() {}, fmt.Errorf("prepare workspace: %w", err)
	}

	releaseActiveDir := d.sched.markActiveDir(prepared.Dir)
	repoDID := view.Repo.Did
	ticketRkey := job.TicketRkey
	cleanup := func() {
		if d.worktreeCleaner != nil {
			// Cleanup outlives review cancellation but shares the daemon's
			// shutdown deadline instead of stacking a fresh timeout.
			cleanCtx, cancelClean := d.cleanupContext(ctx, cleanupTimeout)
			defer cancelClean()
			if cerr := d.worktreeCleaner.RemoveWorktree(cleanCtx, repoDID, ticketRkey); cerr != nil {
				d.logger.Warn("remove completed PR worktree failed",
					"repo_did", repoDID,
					"ticket_rkey", ticketRkey,
					"err", cerr,
				)
			}
		}
		releaseActiveDir()
	}

	if wsReq.HeadOID != "" && !strings.EqualFold(strings.TrimSpace(prepared.HeadOID), strings.TrimSpace(wsReq.HeadOID)) {
		cleanup()
		return wsReq, workspace.Prepared{}, false, func() {}, fmt.Errorf("prepared workspace head %q does not match requested patch head %q", prepared.HeadOID, wsReq.HeadOID)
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
	return wsReq, prepared, false, cleanup, nil
}

func resolveResumeSessionID(resumeEnabled bool, job reviewJob, prevSession store.PRSession, runnerKey, workspaceDir string) string {
	if resumeEnabled &&
		job.MentionCommand != scope.CommandReview &&
		prevSession.RunnerKey == runnerKey &&
		prevSession.WorkspacePath == workspaceDir &&
		prevSession.SessionID != "" {
		return prevSession.SessionID
	}
	return ""
}

func (d *Daemon) resolveTriggerActorHandle(ctx context.Context, triggerActor string) string {
	if triggerActor == "" {
		return ""
	}
	if _, handle, err := d.tangled.ResolveAccount(ctx, triggerActor); err == nil && handle != "" {
		return handle
	}
	return triggerActor
}

type promptBuildContext struct {
	job                reviewJob
	view               *tangled.TrackDefs_TicketViewDetailed
	wsReq              workspace.Request
	patchInfo          tangledclient.PatchInfo
	prepared           workspace.Prepared
	prevSession        store.PRSession
	repoTarget         string
	diffBaseURL        string
	title              string
	body               string
	triggerActor       string
	linkedIssues       []prompt.LinkedIssueContext
	failingCI          []prompt.FailingWorkflowContext
	staticAnalysis     checks.Report
	skipWalkthrough    bool
	excludeCommentURI  string
	excludeCommentRkey string
}

func (d *Daemon) makeReviewPromptBuilder(ctx context.Context, p promptBuildContext) func(bool) string {
	return func(resumed bool) string {
		var promptComments []prompt.Comment
		if !resumed {
			if priorComments, cerr := d.tangled.ListComments(ctx, p.job.TicketURI, 50); cerr == nil {
				promptComments = make([]prompt.Comment, 0, len(priorComments))
				for _, c := range priorComments {
					if matchesExcludedComment(c, p.excludeCommentURI, p.excludeCommentRkey) {
						continue
					}
					promptComments = append(promptComments, prompt.Comment{
						EditorDID: c.EditorDID,
						Body:      c.Body,
						CreatedAt: c.CreatedAt,
					})
				}
			} else {
				d.logger.Debug("failed to fetch prior PR comments for prompt", "ticket_uri", p.job.TicketURI, "err", cerr)
			}
		}
		return prompt.Build(prompt.ReviewInput{
			Trigger:              p.job.Trigger,
			MentionCommand:       p.job.MentionCommand,
			RepoTarget:           p.repoTarget,
			RepoDID:              p.view.Repo.Did,
			TicketRkey:           p.job.TicketRkey,
			TicketURI:            p.job.TicketURI,
			DiffBaseURL:          p.diffBaseURL,
			Title:                p.title,
			Body:                 p.body,
			Author:               ticketAuthor(p.view),
			TargetBranch:         p.wsReq.TargetBranch,
			SourceRepo:           forkSourceRepo(p.view, p.patchInfo.Patch),
			SourceBranch:         p.wsReq.SourceBranch,
			WorkspaceDir:         p.prepared.Dir,
			BaseOID:              p.prepared.BaseOID,
			PolicyOID:            p.prepared.PolicyOID,
			HeadOID:              p.prepared.HeadOID,
			PreviousHeadOID:      p.prevSession.LastReviewedHeadOID,
			DiffStat:             p.prepared.DiffStat,
			DiffPatch:            p.prepared.DiffPatch,
			DiffTruncated:        p.prepared.DiffTruncated,
			InterdiffStat:        p.prepared.InterdiffStat,
			InterdiffPatch:       p.prepared.InterdiffPatch,
			InterdiffTruncated:   p.prepared.InterdiffTruncated,
			InterdiffUnavailable: p.prepared.InterdiffUnavailable,
			IgnoredFiles:         p.prepared.IgnoredFiles,
			RepoInstructions:     p.prepared.RepoInstructions,
			PathInstructions:     p.prepared.PathInstructions,
			LinkedIssues:         p.linkedIssues,
			FailingCI:            p.failingCI,
			StaticAnalysis:       p.staticAnalysis,
			SkipWalkthrough:      p.skipWalkthrough,
			TriggerActor:         p.triggerActor,
			PriorComments:        promptComments,
			ResumedSession:       resumed,
		})
	}
}

func (d *Daemon) recordPostedComments(job reviewJob, staticAnalysis checks.Report, res agent.ReviewResult) {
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
	d.recordStaticAnalysisUptake(job, staticAnalysis, res.PostedFindings)
}

// runStaticAnalysis runs the analyzers for full reviews. Walkthroughs skip
// them because they report no findings.
func (d *Daemon) runStaticAnalysis(ctx context.Context, job reviewJob, prepared workspace.Prepared) checks.Report {
	if d.checks == nil || (job.Trigger == scope.TriggerMention && job.MentionCommand != scope.CommandReview) {
		return checks.Report{}
	}
	start := time.Now()
	report := d.checks.Run(ctx, checks.Request{
		Dir:     prepared.Dir,
		BaseOID: prepared.BaseOID,
		HeadOID: prepared.HeadOID,
		Files:   prepared.ChangedFiles,
	})
	summary := make([]string, 0, len(report.Results))
	for _, res := range report.Results {
		d.metrics.ObserveStaticAnalyzer(res.Tool, string(res.Status), res.Duration, len(res.Findings)+res.Omitted, res.Unchanged)
		entry := fmt.Sprintf("%s=%s:%d", res.Tool, res.Status, len(res.Findings)+res.Omitted)
		if res.Detail != "" {
			entry += " (" + res.Detail + ")"
		}
		summary = append(summary, entry)
	}
	d.logger.Info("static analysis finished",
		"ticket_uri", job.TicketURI,
		"head_oid", prepared.HeadOID,
		"duration", time.Since(start).Round(time.Millisecond),
		"results", summary,
	)
	return report
}

// recordStaticAnalysisUptake compares a posted full review's findings with the
// analyzer findings its prompt showed. Reviews without analysis, and modes
// that post no structured findings, are skipped so they do not dilute the
// ratio.
func (d *Daemon) recordStaticAnalysisUptake(job reviewJob, report checks.Report, posted []reviewformat.Finding) {
	if report.Empty() || posted == nil {
		return
	}
	locs := make([]checks.Location, 0, len(posted))
	for _, f := range posted {
		if strings.TrimSpace(f.Side) == "L" {
			continue
		}
		locs = append(locs, checks.Location{
			Path:    strings.TrimPrefix(strings.TrimSpace(f.File), "./"),
			Line:    f.Line,
			EndLine: f.EndLine,
		})
	}
	u := report.Uptake(locs)
	d.metrics.ObserveStaticAnalysisUptake(u.Cited, u.Overlapping, u.Locations)
	shown := 0
	for _, res := range report.Results {
		shown += len(res.Findings)
	}
	d.logger.Info("static analysis uptake",
		"ticket_uri", job.TicketURI,
		"analyzer_findings_shown", shown,
		"analyzer_findings_cited", u.Cited,
		"review_findings", u.Locations,
		"review_findings_overlapping", u.Overlapping,
	)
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

func (d *Daemon) resolveLatestPatch(ctx context.Context, job reviewJob) (info tangledclient.PatchInfo, round int, roundKnown, superseded bool, err error) {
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
	for i := range attempts {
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
