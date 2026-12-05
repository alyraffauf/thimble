package daemon

import (
	"context"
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
	go func() {
		defer d.wg.Done()
		aborted := false
		defer func() {
			d.finishBatchUnit(batchEntry, aborted)
		}()

		select {
		case d.sem <- struct{}{}:
			defer func() { <-d.sem }()
		case <-ctx.Done():
			aborted = true
			_ = d.store.FailEvent(context.Background(), job.EventKey, ctx.Err())
			return
		}

		// Serialize work per PR so concurrent events reuse the worktree and
		// review session cleanly without racing.
		prLock := d.lockForPR(job.TicketURI)
		prLock.Lock()
		defer prLock.Unlock()

		runCtx, cancel := context.WithTimeout(ctx, d.cfg.Daemon.ReviewTimeout)
		defer cancel()

		d.logger.Info("starting PR review",
			"trigger", job.Trigger,
			"ticket_uri", job.TicketURI,
			"event_key", job.EventKey,
		)

		if err := d.executeJob(runCtx, job); err != nil {
			if ctx.Err() != nil {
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

		if err := d.store.CompleteEvent(context.Background(), job.EventKey); err != nil {
			d.logger.Warn("failed to mark event completed", "event_key", job.EventKey, "err", err)
		}
		d.logger.Info("completed PR review", "ticket_uri", job.TicketURI, "event_key", job.EventKey)
	}()
}

func (d *Daemon) executeJob(ctx context.Context, job ReviewJob) error {
	view, err := d.tangled.GetTicketView(ctx, job.TicketURI)
	if err != nil {
		return fmt.Errorf("fetch ticket view: %w", err)
	}
	if view.Repo == nil || view.Repo.Owner == nil {
		return fmt.Errorf("ticket %q missing repository metadata", job.TicketURI)
	}

	patchInfo, patchRound, err := d.resolveLatestPatch(ctx, job)
	if err != nil {
		return fmt.Errorf("resolve patch for %q: %w", job.TicketURI, err)
	}

	repoTarget := formatRepoTarget(view.Repo)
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

	var prevSession store.PRSession
	if saved, serr := d.store.GetPRSession(ctx, job.TicketURI); serr == nil {
		prevSession = saved
	}
	if (job.Trigger == scope.TriggerNewPatch || job.Trigger == scope.TriggerNewPR) &&
		headOID != "" &&
		prevSession.LastReviewedHeadOID == headOID {
		d.logger.Info("skipping duplicate automatic trigger for already-reviewed head",
			"trigger", job.Trigger,
			"ticket_uri", job.TicketURI,
			"head_oid", headOID,
		)
		return nil
	}

	prepared, err := d.workspace.Prepare(ctx, workspace.Request{
		RepoDID:        view.Repo.Did,
		TicketRkey:     job.TicketRkey,
		TargetCloneURL: targetCloneURL,
		SourceCloneURL: sourceCloneURL,
		SourceBranch:   sourceBranch,
		BaseOID:        baseOID,
		HeadOID:        headOID,
		TargetBranch:   targetBranch,
	})
	if err != nil {
		return fmt.Errorf("prepare workspace: %w", err)
	}

	runnerKey := d.reviewRunnerKey()
	resumeID := ""
	prevHeadOID := prevSession.LastReviewedHeadOID
	if d.cfg.Agent.ResumeSessions &&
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

	res, err := d.runner.RunReview(ctx, agent.ReviewRequest{
		WorkspaceDir:    prepared.Dir,
		TicketURI:       view.Uri,
		TicketCID:       view.Cid,
		BaseOID:         prepared.BaseOID,
		HeadOID:         prepared.HeadOID,
		PinnedDiff:      prepared.DiffPatch,
		ResumeSessionID: resumeID,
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
				Trigger:         job.Trigger,
				RepoTarget:      repoTarget,
				RepoDID:         view.Repo.Did,
				TicketRkey:      job.TicketRkey,
				TicketURI:       job.TicketURI,
				DiffBaseURL:     diffBaseURL,
				Title:           title,
				Body:            body,
				Author:          author,
				TargetBranch:    targetBranch,
				SourceRepo:      sourceRepo,
				SourceBranch:    sourceBranch,
				WorkspaceDir:    prepared.Dir,
				BaseOID:         prepared.BaseOID,
				HeadOID:         prepared.HeadOID,
				PreviousHeadOID: prevHeadOID,
				DiffStat:        prepared.DiffStat,
				DiffPatch:       prepared.DiffPatch,
				DiffTruncated:   prepared.DiffTruncated,
				TriggerComment:  job.TriggerComment,
				TriggerActor:    triggerActor,
				PriorComments:   priorComments,
				ResumedSession:  resumed,
			})
		},
	})
	if err != nil {
		return fmt.Errorf("run review: %w", err)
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

	lastReviewedHead := prevSession.LastReviewedHeadOID
	if len(res.PostedComments) > 0 && prepared.HeadOID != "" {
		lastReviewedHead = prepared.HeadOID
	}
	if res.SessionID != "" {
		if err := d.store.UpsertPRSession(context.Background(), store.PRSession{
			TicketURI:           job.TicketURI,
			RepoDID:             view.Repo.Did,
			TicketRkey:          job.TicketRkey,
			SessionID:           res.SessionID,
			WorkspacePath:       prepared.Dir,
			RunnerKey:           runnerKey,
			LastReviewedHeadOID: lastReviewedHead,
		}); err != nil {
			d.logger.Warn("failed to persist review session", "ticket_uri", job.TicketURI, "err", err)
		}
	}

	return nil
}

func (d *Daemon) reviewRunnerKey() string {
	return fmt.Sprintf("native:%s:%s", d.cfg.Agent.Provider, d.cfg.Agent.Model)
}

func (d *Daemon) resolveLatestPatch(ctx context.Context, job ReviewJob) (tangledclient.PatchInfo, int, error) {
	if job.Patch != nil {
		round := 0
		if patches, err := d.tangled.ListPatches(ctx, job.TicketURI, 50); err == nil && len(patches) > 0 {
			round = patchRoundIndex(patches, job.Patch)
		}
		return tangledclient.PatchInfo{Patch: job.Patch}, round, nil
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
			return patches[0], len(patches) - 1, nil
		}
		lastErr = err
		if i+1 < attempts {
			select {
			case <-ctx.Done():
				return tangledclient.PatchInfo{}, 0, ctx.Err()
			case <-time.After(time.Duration(i+1) * time.Second):
			}
		}
	}
	if lastErr != nil {
		return tangledclient.PatchInfo{}, 0, lastErr
	}
	return tangledclient.PatchInfo{}, 0, fmt.Errorf("no patch rounds found for %q", job.TicketURI)
}

// patchRoundIndex returns the 0-based chronological round index for target
// within a newest-first (desc) patches slice returned by ListPatches.
func patchRoundIndex(patches []tangledclient.PatchInfo, target *tangled.ReviewPatch) int {
	if len(patches) == 0 {
		return 0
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
