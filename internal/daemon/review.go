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

func (d *Daemon) enqueueJob(ctx context.Context, job ReviewJob) {
	claimed, err := d.store.ClaimEvent(ctx, job.EventKey, string(job.Trigger), job.TicketURI)
	if err != nil {
		d.logger.Error("failed to claim review event", "event_key", job.EventKey, "err", err)
		return
	}
	if !claimed {
		d.logger.Debug("event already claimed or completed", "event_key", job.EventKey)
		return
	}

	batchEntry := d.attachBatchJob()
	d.wg.Add(1)

	d.prQueueMu.Lock()
	q, ok := d.prQueues[job.TicketURI]
	if !ok {
		q = &prQueue{}
		d.prQueues[job.TicketURI] = q
	}
	q.items = append(q.items, queuedJob{
		ctx:        ctx,
		job:        job,
		batchEntry: batchEntry,
	})
	startWorker := !q.running
	if startWorker {
		q.running = true
	}
	d.prQueueMu.Unlock()

	if startWorker {
		go d.runPRQueue(job.TicketURI, q)
	}
}

func (d *Daemon) runPRQueue(ticketURI string, q *prQueue) {
	for {
		d.prQueueMu.Lock()
		if len(q.items) == 0 {
			q.running = false
			delete(d.prQueues, ticketURI)
			d.prQueueMu.Unlock()
			return
		}
		item := q.items[0]
		q.items[0] = queuedJob{}
		q.items = q.items[1:]
		d.prQueueMu.Unlock()

		d.processQueuedJob(item)
	}
}

func (d *Daemon) processQueuedJob(item queuedJob) {
	defer d.wg.Done()
	aborted := false
	defer func() {
		d.finishBatchUnit(item.batchEntry, aborted)
	}()

	job := item.job
	// Acquire global review capacity only once this job is head-of-line for its PR.
	select {
	case d.sem <- struct{}{}:
		defer func() { <-d.sem }()
	case <-item.ctx.Done():
		aborted = true
		_ = d.store.FailEvent(context.Background(), job.EventKey, item.ctx.Err())
		return
	}

	runCtx, cancel := context.WithTimeout(item.ctx, d.cfg.Daemon.ReviewTimeout)
	defer cancel()

	d.logger.Info("starting PR review",
		"trigger", job.Trigger,
		"ticket_uri", job.TicketURI,
		"event_key", job.EventKey,
	)

	sessUpdate, err := d.executeJob(runCtx, job)
	if err != nil {
		if item.ctx.Err() != nil {
			// Shutdown interrupted this review; keep the Jetstream cursor
			// before this batch so the event replays on restart.
			aborted = true
		}
		d.logger.Error("PR review failed",
			"ticket_uri", job.TicketURI,
			"event_key", job.EventKey,
			"err", err,
		)
		_ = d.store.FailEvent(context.Background(), job.EventKey, err)
		return
	}

	if err := d.store.CompleteEventWithSession(context.Background(), job.EventKey, sessUpdate); err != nil {
		d.logger.Error("failed to persist review state and mark event completed",
			"ticket_uri", job.TicketURI,
			"event_key", job.EventKey,
			"err", err,
		)
		_ = d.store.FailEvent(context.Background(), job.EventKey, err)
		return
	}
	d.logger.Info("completed PR review", "ticket_uri", job.TicketURI, "event_key", job.EventKey)
}

func (d *Daemon) executeJob(ctx context.Context, job ReviewJob) (*store.PRSession, error) {
	unlockPR, err := acquirePRFileLock(ctx, d.prLockDir(), job.TicketURI)
	if err != nil {
		return nil, fmt.Errorf("acquire PR lock: %w", err)
	}
	defer unlockPR()

	view, err := d.tangled.GetTicketView(ctx, job.TicketURI)
	if err != nil {
		return nil, fmt.Errorf("fetch ticket view: %w", err)
	}
	if view.Repo == nil || view.Repo.Owner == nil {
		return nil, fmt.Errorf("ticket %q missing repository metadata", job.TicketURI)
	}

	repoTarget := formatRepoTarget(view.Repo)

	// Revalidate queued comment commands against live comments so a command
	// edited out before execution does not take effect or reply to a stale CID.
	if job.Trigger == scope.TriggerMention && strings.TrimSpace(job.TriggerCommentURI) != "" {
		active, liveCID := d.revalidateCommentCommand(ctx, job)
		if !active {
			d.logger.Info("skipping superseded @mention command removed by comment edit",
				"ticket_uri", job.TicketURI,
				"comment_uri", job.TriggerCommentURI,
				"command", job.MentionCommand,
			)
			return nil, nil
		}
		if liveCID != "" {
			job.TriggerCommentCID = liveCID
		}
	}

	// Handle lightweight pause/resume control commands without launching an LLM review,
	// and ignore unrecognized mention commands outside the LLM layer.
	if job.Trigger == scope.TriggerMention {
		switch job.MentionCommand {
		case scope.CommandPause, scope.CommandResume:
			return nil, d.handlePauseCommand(ctx, job, view, repoTarget)
		case scope.CommandReview, scope.CommandWalkthrough:
		default:
			d.logger.Debug("ignoring unrecognized mention command",
				"ticket_uri", job.TicketURI,
				"command", job.MentionCommand,
			)
			return nil, nil
		}
	}

	var prevSession store.PRSession
	saved, serr := d.store.GetPRSession(ctx, job.TicketURI)
	switch {
	case serr == nil:
		prevSession = saved
	case errors.Is(serr, store.ErrNotFound):
	default:
		return nil, fmt.Errorf("load PR session: %w", serr)
	}

	if !job.Manual &&
		(job.Trigger == scope.TriggerNewPR || job.Trigger == scope.TriggerNewPatch) &&
		prevSession.Paused {
		d.logger.Info("skipping automatic review for paused PR",
			"trigger", job.Trigger,
			"ticket_uri", job.TicketURI,
		)
		return nil, nil
	}

	patchInfo, patchRound, superseded, err := d.resolveLatestPatch(ctx, job)
	if err != nil {
		return nil, fmt.Errorf("resolve patch for %q: %w", job.TicketURI, err)
	}
	if superseded {
		d.logger.Info("skipping superseded patch event",
			"ticket_uri", job.TicketURI,
			"patch_uri", job.PatchURI,
		)
		return nil, nil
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
		return nil, nil
	}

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
	if err != nil {
		return nil, fmt.Errorf("prepare workspace: %w", err)
	}
	if prepared.RepoConfigError != "" {
		d.logger.Warn("ignoring invalid .thimble.toml on base commit",
			"ticket_uri", job.TicketURI,
			"err", prepared.RepoConfigError,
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

	priorComments, _ := d.tangled.ListComments(ctx, job.TicketURI, 50)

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
	if strings.TrimSpace(d.cfg.Tangled.GitHost) != "" && repoTarget != "" && job.TicketRkey != "" {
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
		WorkspaceDir:      prepared.Dir,
		TicketURI:         view.Uri,
		TicketCID:         view.Cid,
		BaseOID:           prepared.BaseOID,
		HeadOID:           prepared.HeadOID,
		DiffBaseURL:       diffBaseURL,
		PinnedDiff:        prepared.DiffPatch,
		HasPinnedDiff:     prepared.BaseOID != "",
		ResumeSessionID:   resumeID,
		ReadOnlySession:   isWalkthrough,
		ReviewMode:        reviewMode,
		SkipWalkthrough:   skipWalkthrough,
		ReplyToURI:        replyToURI,
		ReplyToCID:        replyToCID,
		UpdateSummaryRkey: updateSummaryRkey,
		ReviewMeta: reviewformat.Meta{
			Trigger:      job.Trigger,
			TriggerActor: triggerActor,
			HeadOID:      prepared.HeadOID,
		},
		AllowedRepoDID: view.Repo.Did,
		AllowedRepos:   allowedRepos,
		AllowedRkey:    job.TicketRkey,
		BuildPrompt: func(resumed bool) string {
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
				PriorComments:        priorComments,
				ResumedSession:       resumed,
			})
		},
	})
	if err != nil {
		return nil, fmt.Errorf("run review: %w", err)
	}

	if len(res.PostedComments) == 0 {
		d.logger.Warn("review finished without calling comment_on_pull_request",
			"ticket_uri", job.TicketURI,
			"model", res.Metadata.ModelID,
			"harness", res.Metadata.AgentName,
			"resumed", res.Resumed,
		)
	} else {
		uris := make([]string, 0, len(res.PostedComments))
		for _, c := range res.PostedComments {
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
	}

	// Keep walkthroughs separate from completed full reviews so a walkthrough
	// never suppresses an automatic review for that head or replaces the saved
	// full-review conversation and summary pointer.
	if isWalkthrough {
		return nil, nil
	}

	lastReviewedHead := prevSession.LastReviewedHeadOID
	if len(res.PostedComments) > 0 && prepared.HeadOID != "" {
		lastReviewedHead = prepared.HeadOID
	}

	// Only pass a new summary comment pointer when this run posted/updated a
	// canonical summary; leaving them empty preserves any concurrently updated
	// summary pointer in SQLite.
	newSummaryRkey := ""
	newSummaryURI := ""
	if job.Trigger != scope.TriggerMention && len(res.PostedComments) > 0 {
		first := res.PostedComments[0]
		if rk := commentRkeyFromReceipt(first); rk != "" {
			newSummaryRkey = rk
			newSummaryURI = first.URI
		}
	}

	if res.SessionID != "" || newSummaryRkey != "" || lastReviewedHead != prevSession.LastReviewedHeadOID {
		return &store.PRSession{
			TicketURI:           job.TicketURI,
			RepoDID:             view.Repo.Did,
			TicketRkey:          job.TicketRkey,
			SessionID:           res.SessionID,
			WorkspacePath:       prepared.Dir,
			RunnerKey:           runnerKey,
			LastReviewedHeadOID: lastReviewedHead,
			SummaryCommentRkey:  newSummaryRkey,
			SummaryCommentURI:   newSummaryURI,
		}, nil
	}

	return nil, nil
}

// revalidateCommentCommand checks whether a queued comment-triggered command is
// still present on the live comment version. If ListComments does not return
// the comment (for example in minimal test stubs), the queued command proceeds.
func (d *Daemon) revalidateCommentCommand(ctx context.Context, job ReviewJob) (bool, string) {
	comments, err := d.tangled.ListComments(ctx, job.TicketURI, 100)
	if err != nil || len(comments) == 0 {
		return true, ""
	}
	for _, c := range comments {
		if c.URI != job.TriggerCommentURI {
			continue
		}
		if c.CID != "" && job.TriggerCommentCID != "" && c.CID != job.TriggerCommentCID {
			liveCmd := scope.ParseMentionCommand(c.Body, d.matcher.MentionHandles())
			if liveCmd != job.MentionCommand {
				return false, ""
			}
			return true, c.CID
		}
		return true, c.CID
	}
	return true, ""
}

func (d *Daemon) handlePauseCommand(ctx context.Context, job ReviewJob, view *tangled.TrackDefs_TicketViewDetailed, repoTarget string) error {
	paused := job.MentionCommand == scope.CommandPause
	if err := d.store.SetPRPaused(ctx, job.TicketURI, view.Repo.Did, job.TicketRkey, paused); err != nil {
		return fmt.Errorf("update PR pause state: %w", err)
	}
	msg := "Resumed automatic reviews on this PR."
	if paused {
		msg = "Paused automatic reviews on this PR. Mention me with `resume` to re-enable, or `review` to run a review on demand."
	}
	_, err := d.tangled.CommentOnPullRequest(ctx, repoTarget, job.TicketRkey, msg, tangledclient.CommentOptions{
		ExpectedRepoDID: view.Repo.Did,
		TicketURI:       view.Uri,
		TicketCID:       view.Cid,
		ReplyToURI:      strings.TrimSpace(job.TriggerCommentURI),
		ReplyToCID:      strings.TrimSpace(job.TriggerCommentCID),
	})
	if err != nil {
		return fmt.Errorf("post %s confirmation comment: %w", job.MentionCommand, err)
	}
	d.logger.Info("updated PR automatic review pause state",
		"ticket_uri", job.TicketURI,
		"paused", paused,
	)
	return nil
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

func (d *Daemon) resolveLatestPatch(ctx context.Context, job ReviewJob) (tangledclient.PatchInfo, int, bool, error) {
	if job.Patch != nil {
		round := 0
		if patches, err := d.tangled.ListPatches(ctx, job.TicketURI, 50); err == nil && len(patches) > 0 {
			if job.Trigger == scope.TriggerNewPatch && isSupersededPatch(patches, job.PatchURI, job.Patch) {
				return tangledclient.PatchInfo{}, 0, true, nil
			}
			round = patchRoundIndex(patches, job.PatchURI, job.Patch)
		}
		return tangledclient.PatchInfo{URI: job.PatchURI, Patch: job.Patch}, round, false, nil
	}

	// Newly created PR tickets may have their initial patch record written a
	// moment after the ticket itself; retry briefly before giving up.
	var lastErr error
	attempts := 1
	if job.Trigger == scope.TriggerNewPR {
		attempts = 4
	}
	for i := 0; i < attempts; i++ {
		patches, err := d.tangled.ListPatches(ctx, job.TicketURI, 50)
		if err == nil && len(patches) > 0 {
			return patches[0], len(patches) - 1, false, nil
		}
		lastErr = err
		if i+1 < attempts {
			select {
			case <-ctx.Done():
				return tangledclient.PatchInfo{}, 0, false, ctx.Err()
			case <-time.After(time.Duration(i+1) * time.Second):
			}
		}
	}
	if lastErr != nil {
		return tangledclient.PatchInfo{}, 0, false, lastErr
	}
	return tangledclient.PatchInfo{}, 0, false, fmt.Errorf("no patch rounds found for %q", job.TicketURI)
}

// isSupersededPatch reports whether target appears strictly behind the newest
// patch in a newest-first patches slice.
func isSupersededPatch(patches []tangledclient.PatchInfo, patchURI string, target *tangled.ReviewPatch) bool {
	if len(patches) < 2 {
		return false
	}
	if patchURI != "" {
		if patches[0].URI == patchURI {
			return false
		}
		for i := 1; i < len(patches); i++ {
			if patches[i].URI == patchURI {
				return true
			}
		}
	}
	if target != nil && target.Head != nil && target.Head.Oid != "" {
		if patches[0].Patch != nil && patches[0].Patch.Head != nil && patches[0].Patch.Head.Oid == target.Head.Oid {
			return false
		}
		for i := 1; i < len(patches); i++ {
			if patches[i].Patch != nil && patches[i].Patch.Head != nil && patches[i].Patch.Head.Oid == target.Head.Oid {
				return true
			}
		}
	}
	return false
}

// patchRoundIndex returns the 0-based chronological round index for target
// within a newest-first (desc) patches slice returned by ListPatches.
func patchRoundIndex(patches []tangledclient.PatchInfo, patchURI string, target *tangled.ReviewPatch) int {
	if len(patches) == 0 {
		return 0
	}
	if patchURI != "" {
		for i, p := range patches {
			if p.URI == patchURI {
				return len(patches) - 1 - i
			}
		}
	}
	if target != nil && target.Head != nil && target.Head.Oid != "" {
		for i, p := range patches {
			if p.Patch != nil && p.Patch.Head != nil && p.Patch.Head.Oid == target.Head.Oid {
				return len(patches) - 1 - i
			}
		}
	}
	return len(patches) - 1
}

func (d *Daemon) repoCloneURL(repoDID, ownerHandle, slug string) string {
	if ownerHandle != "" && slug != "" {
		return fmt.Sprintf("%s/%s/%s", d.cfg.Tangled.GitHost, ownerHandle, slug)
	}
	return fmt.Sprintf("%s/%s", d.cfg.Tangled.GitHost, repoDID)
}

func (d *Daemon) cloneURLForRepoDID(ctx context.Context, repoDID string) string {
	if rec, err := d.store.GetRepo(ctx, repoDID); err == nil && rec.OwnerDID != "" && rec.Slug != "" {
		if _, handle, herr := d.tangled.ResolveAccount(ctx, rec.OwnerDID); herr == nil && handle != "" {
			return fmt.Sprintf("%s/%s/%s", d.cfg.Tangled.GitHost, handle, rec.Slug)
		}
	}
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
