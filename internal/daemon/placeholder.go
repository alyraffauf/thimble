package daemon

import (
	"context"
	"errors"
	"strings"

	"github.com/alyraffauf/thimble/internal/agent"
	"github.com/alyraffauf/thimble/internal/config"
	"github.com/alyraffauf/thimble/internal/lex/tangled"
	"github.com/alyraffauf/thimble/internal/reviewformat"
	"github.com/alyraffauf/thimble/internal/scope"
	"github.com/alyraffauf/thimble/internal/store"
	"github.com/alyraffauf/thimble/internal/tangledclient"
)

type commentUpdateChecker interface {
	CanUpdateComments(ctx context.Context) bool
}

type placeholderState struct {
	rkey        string
	uri         string
	meta        reviewformat.Meta
	walkthrough bool
}

func (d *Daemon) canUpdateComments(ctx context.Context) bool {
	if checker, ok := d.tangled.(commentUpdateChecker); ok {
		return checker.CanUpdateComments(ctx)
	}
	return true
}

func (d *Daemon) placeholderMeta(headOID string) reviewformat.Meta {
	meta := reviewformat.Meta{
		ModelID: d.cfg.Agent.Model,
		HeadOID: headOID,
	}
	if d.cfg.Agent.Provider == config.ProviderCodex {
		meta.ThoughtLevel = d.cfg.Agent.ReasoningEffort
	}
	return meta
}

// postPlaceholderComment posts an in-progress comment for job (or refreshes a
// previously recorded placeholder when replaying an interrupted event) so the
// final review edits it in place. It degrades gracefully and returns nil when
// placeholders are disabled, putRecord is unavailable, or the write fails.
func (d *Daemon) postPlaceholderComment(
	ctx context.Context,
	job reviewJob,
	view *tangled.TrackDefs_TicketViewDetailed,
	repoTarget, headOID string,
	persistEvent bool,
) *placeholderState {
	if !d.cfg.Triggers.PlaceholderComment {
		return nil
	}
	if !d.canUpdateComments(ctx) {
		d.logger.Debug("skipping placeholder comment because session lacks putRecord scope",
			"ticket_uri", job.TicketURI,
		)
		return nil
	}

	meta := d.placeholderMeta(headOID)
	walkthrough := isWalkthroughJob(job)
	body := reviewformat.FormatPlaceholder(meta, walkthrough)

	var savedRkey, savedURI string
	if persistEvent && d.store != nil {
		if rk, uri, err := d.store.GetEventPlaceholder(ctx, job.EventKey); err == nil {
			savedRkey = strings.TrimSpace(rk)
			savedURI = strings.TrimSpace(uri)
		} else if !errors.Is(err, store.ErrNotFound) {
			d.logger.Warn("failed to load saved placeholder comment",
				"ticket_uri", job.TicketURI,
				"event_key", job.EventKey,
				"err", err,
			)
		}
	}

	if savedRkey != "" {
		created, err := d.tangled.CommentOnPullRequest(ctx, repoTarget, job.TicketRkey, body, tangledclient.CommentOptions{
			ExpectedRepoDID: view.Repo.Did,
			TicketURI:       view.Uri,
			TicketCID:       view.Cid,
			UpdateRkey:      savedRkey,
		})
		switch {
		case err == nil:
			d.metrics.IncCommentPosted("placeholder")
			rkey := strings.TrimSpace(created.Rkey)
			if rkey == "" {
				rkey = savedRkey
			}
			uri := strings.TrimSpace(created.URI)
			if uri == "" {
				uri = savedURI
			}
			return &placeholderState{
				rkey:        rkey,
				uri:         uri,
				meta:        meta,
				walkthrough: walkthrough,
			}
		case errors.Is(err, tangledclient.ErrSummaryUpdateUnavailable):
			// The earlier placeholder was deleted or is no longer editable;
			// fall through to create a fresh placeholder below.
			d.logger.Warn("saved placeholder comment unavailable on replay; creating a new one",
				"ticket_uri", job.TicketURI,
				"rkey", savedRkey,
				"err", err,
			)
		default:
			// Transient error refreshing an existing placeholder: keep its rkey
			// so the final review still edits it instead of posting a duplicate.
			d.logger.Warn("failed to refresh saved placeholder comment; reusing existing rkey",
				"ticket_uri", job.TicketURI,
				"rkey", savedRkey,
				"err", err,
			)
			return &placeholderState{
				rkey:        savedRkey,
				uri:         savedURI,
				meta:        meta,
				walkthrough: walkthrough,
			}
		}
	}

	createRkey := strings.TrimSpace(job.CreateRkey)
	if savedRkey != "" && savedRkey == createRkey {
		createRkey = ""
	}
	opts := tangledclient.CommentOptions{
		ExpectedRepoDID: view.Repo.Did,
		TicketURI:       view.Uri,
		TicketCID:       view.Cid,
		CreateRkey:      createRkey,
	}
	if job.Trigger == scope.TriggerMention &&
		strings.TrimSpace(job.TriggerCommentURI) != "" &&
		strings.TrimSpace(job.TriggerCommentCID) != "" {
		opts.ReplyToURI = strings.TrimSpace(job.TriggerCommentURI)
		opts.ReplyToCID = strings.TrimSpace(job.TriggerCommentCID)
	}

	created, err := d.tangled.CommentOnPullRequest(ctx, repoTarget, job.TicketRkey, body, opts)
	if err != nil {
		d.logger.Warn("failed to post placeholder comment; continuing without placeholder",
			"ticket_uri", job.TicketURI,
			"err", err,
		)
		if errors.Is(err, tangledclient.ErrWriteOutcomeAmbiguous) && createRkey != "" {
			// The knot may still commit this placeholder at createRkey. Passing
			// it as the update target lets the final review edit it in place if
			// it lands, or fall back to createRecord on 404 if it does not.
			return &placeholderState{
				rkey:        createRkey,
				meta:        meta,
				walkthrough: walkthrough,
			}
		}
		return nil
	}

	d.metrics.IncCommentPosted("placeholder")
	rkey := strings.TrimSpace(created.Rkey)
	if rkey == "" {
		rkey = createRkey
	}
	uri := strings.TrimSpace(created.URI)
	if persistEvent && d.store != nil && rkey != "" {
		if serr := d.store.SetEventPlaceholder(ctx, job.EventKey, rkey, uri); serr != nil {
			d.logger.Warn("failed to persist placeholder comment rkey",
				"ticket_uri", job.TicketURI,
				"event_key", job.EventKey,
				"rkey", rkey,
				"err", serr,
			)
		}
	}
	return &placeholderState{
		rkey:        rkey,
		uri:         uri,
		meta:        meta,
		walkthrough: walkthrough,
	}
}

// updatePlaceholderOnFailure replaces an active placeholder comment with a
// concise failure notice so a failed or timed-out job never leaves a stale
// working message on the pull request.
func (d *Daemon) updatePlaceholderOnFailure(
	ctx context.Context,
	job reviewJob,
	view *tangled.TrackDefs_TicketViewDetailed,
	repoTarget string,
	placeholder *placeholderState,
	cause error,
) {
	if placeholder == nil || placeholder.rkey == "" {
		return
	}
	if errors.Is(cause, agent.ErrSubmissionAmbiguous) {
		// The final review write may have committed on the knot; do not
		// overwrite a potentially completed review with a failure notice.
		return
	}

	cleanupCtx, cancel := d.cleanupContext(ctx, cleanupTimeout)
	defer cancel()

	body := reviewformat.FormatFailure(placeholder.meta, placeholder.walkthrough, failureReason(cause))
	_, err := d.tangled.CommentOnPullRequest(cleanupCtx, repoTarget, job.TicketRkey, body, tangledclient.CommentOptions{
		ExpectedRepoDID: view.Repo.Did,
		TicketURI:       view.Uri,
		TicketCID:       view.Cid,
		UpdateRkey:      placeholder.rkey,
	})
	if err != nil {
		d.logger.Warn("failed to update placeholder comment with failure status",
			"ticket_uri", job.TicketURI,
			"rkey", placeholder.rkey,
			"err", err,
		)
		return
	}
	d.metrics.IncCommentPosted("placeholder_failed")
}

func failureReason(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timed out"
	case errors.Is(err, context.Canceled):
		return "interrupted"
	case errors.Is(err, agent.ErrMaxTurnsWithoutReview):
		return "reached turn limit without posting"
	case errors.Is(err, agent.ErrNoSubmission):
		return "finished without submitting"
	default:
		return "review error"
	}
}

func matchesExcludedComment(c tangledclient.CommentInfo, excludeURI, excludeRkey string) bool {
	if excludeURI != "" && c.URI == excludeURI {
		return true
	}
	if excludeRkey != "" && strings.HasSuffix(c.URI, "/"+excludeRkey) {
		return true
	}
	return false
}
