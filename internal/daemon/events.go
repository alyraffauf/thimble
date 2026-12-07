package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"

	"github.com/alyraffauf/thimble/internal/atpref"
	"github.com/alyraffauf/thimble/internal/lex"
	"github.com/alyraffauf/thimble/internal/lex/tangled"
	"github.com/alyraffauf/thimble/internal/scope"
	"github.com/alyraffauf/thimble/internal/tangledclient"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/bluesky-social/jetstream"
)

type eventOutcome int

const (
	eventIgnored eventOutcome = iota
	eventQueued
	eventRetryable
	// eventQueueFull is a retryable outcome caused by exhausted review queue
	// capacity; the dispatcher waits for a freed slot instead of backing off.
	eventQueueFull
)

func (o eventOutcome) retryable() bool {
	return o == eventRetryable || o == eventQueueFull
}

func (o eventOutcome) metricLabel() string {
	switch o {
	case eventQueued:
		return "queued"
	case eventRetryable, eventQueueFull:
		return "retryable"
	default:
		return "ignored"
	}
}

// HandleEvent validates a single Jetstream commit event and dispatches a review
// job if it matches configured scopes or @mention rules.
func (d *Daemon) HandleEvent(ctx context.Context, ev *jetstream.Event) {
	d.handleEvent(ctx, ctx, ev, nil)
}

func (d *Daemon) handleEvent(ctx, jobCtx context.Context, ev *jetstream.Event, batch *cursorBatch) eventOutcome {
	if ev == nil || ev.Kind != jetstream.KindCommit || ev.Commit == nil {
		return eventIgnored
	}
	commit := ev.Commit
	if commit.Operation == jetstream.OpDelete {
		d.metrics.IncJetstreamEvent(commit.Collection, "ignored")
		return eventIgnored
	}

	decoded, err := d.validator.DecodeRecord(commit.Collection, commit.RecordCBOR, commit.Record)
	if err != nil {
		d.metrics.IncJetstreamEvent(commit.Collection, "invalid")
		d.logger.Debug("skipping invalid or unhandled tangled record",
			"did", ev.DID,
			"collection", commit.Collection,
			"rkey", commit.Rkey,
			"err", err,
		)
		return eventIgnored
	}

	var outcome eventOutcome
	switch rec := decoded.(type) {
	case *tangled.TrackTicket:
		outcome = d.handleTicket(ctx, jobCtx, ev, rec, batch)
	case *tangled.ReviewPatch:
		outcome = d.handlePatch(ctx, jobCtx, ev, rec, batch)
	case *tangled.FeedComment:
		outcome = d.handleComment(ctx, jobCtx, ev, rec, batch)
	default:
		outcome = eventIgnored
	}
	d.metrics.IncJetstreamEvent(commit.Collection, outcome.metricLabel())
	return outcome
}

func (d *Daemon) handleTicket(ctx, jobCtx context.Context, ev *jetstream.Event, ticket *tangled.TrackTicket, batch *cursorBatch) eventOutcome {
	// Only pull requests (tickets with a non-empty targetBranch) are reviewed.
	if ticket.TargetBranch == nil || strings.TrimSpace(*ticket.TargetBranch) == "" {
		return eventIgnored
	}
	if ticket.State != nil && *ticket.State != "open" {
		return eventIgnored
	}

	commit := ev.Commit
	ticketURI := fmt.Sprintf("at://%s/%s/%s", ev.DID, lex.CollectionTicket, commit.Rkey)

	var bodyMD *tangled.MarkupMarkdown
	if ticket.Body != nil {
		bodyMD = ticket.Body.MarkupMarkdown
	}
	mentionDIDs, mentionHandles := scope.ExtractMentions(bodyMD)
	hasMention := d.matcher.HasBotMention(mentionDIDs, mentionHandles)

	var parsedCmd scope.MentionCommand
	if hasMention && bodyMD != nil {
		parsedCmd = scope.ParseMentionCommand(bodyMD.Text, d.matcher.MentionHandles())
	}

	versionToken := ticketVersionToken(commit.Rev, commit.CID)
	if commit.Operation == jetstream.OpUpdate {
		prevCmd, prevToken, err := d.store.GetTicketBodyCommand(ctx, ticketURI)
		if err != nil {
			d.logger.Warn("failed to read stored ticket body command", "ticket_uri", ticketURI, "err", err)
			return eventRetryable
		}
		if !hasMention || parsedCmd == scope.CommandNone {
			if prevCmd != "" {
				if err := d.store.SetTicketBodyCommand(ctx, ticketURI, "", versionToken); err != nil {
					d.logger.Warn("failed to clear ticket body command", "ticket_uri", ticketURI, "err", err)
					return eventRetryable
				}
			}
			return eventIgnored
		}
		// Deduplicate unchanged directives across adjacent versions (e.g.
		// title-only PR edits or title reverts back to an earlier CID with a
		// new commit rev) while allowing an identical (rev, CID) stream replay
		// after a transient failure and allowing a restored command after removal.
		if string(parsedCmd) == prevCmd && (versionToken == "" || prevToken != versionToken) {
			d.logger.Debug("ignoring unchanged @mention command across adjacent PR edit",
				"ticket_uri", ticketURI,
				"command", parsedCmd,
			)
			return eventIgnored
		}
	} else {
		// Fast path: skip remote lookups on ticket creation when automatic PR
		// reviews are disabled and no configured reviewer is mentioned.
		if !d.cfg.Triggers.OnNewPR && !hasMention {
			return eventIgnored
		}
	}

	view, err := d.tangled.GetTicketView(ctx, ticketURI)
	if err != nil {
		if errors.Is(err, tangledclient.ErrRecordNotFound) {
			return eventIgnored
		}
		d.logger.Warn("getTicketView failed for ticket event", "uri", ticketURI, "err", err)
		return eventRetryable
	}
	if view.Repo == nil || view.Author == nil || view.Repo.Owner == nil {
		return eventIgnored
	}
	if view.Repo.Did != ev.DID {
		d.logger.Debug("ignoring ticket event whose repo DID does not match canonical view",
			"event_did", ev.DID,
			"view_repo_did", view.Repo.Did,
			"uri", ticketURI,
		)
		return eventIgnored
	}

	repoDID := view.Repo.Did
	ownerDID := view.Repo.Owner.Did
	slug := view.Repo.Slug
	prAuthorDID := view.Author.Did

	actorDID := prAuthorDID
	if commit.Operation == jetstream.OpUpdate {
		editor, editorCID, err := d.tangled.GetRecordEditor(ctx, ticketURI, false)
		if err != nil {
			d.logger.Warn("getRecordEditor failed for ticket update", "uri", ticketURI, "err", err)
			return eventRetryable
		}
		if editor == "" {
			d.logger.Warn("empty editor for ticket update", "uri", ticketURI)
			return eventRetryable
		}
		if commit.CID != "" && editorCID != "" && editorCID != commit.CID {
			d.logger.Debug("ignoring superseded ticket update whose editor CID does not match event",
				"uri", ticketURI,
				"event_cid", commit.CID,
				"editor_cid", editorCID,
			)
			return eventIgnored
		}
		actorDID = editor
	}

	facts := scope.EventFacts{
		Kind:             scope.EventNewPR,
		RepoDID:          repoDID,
		OwnerDID:         ownerDID,
		RepoSlug:         slug,
		PRAuthorDID:      prAuthorDID,
		ActorDID:         actorDID,
		MentionedDIDs:    mentionDIDs,
		MentionedHandles: mentionHandles,
	}
	if commit.Operation == jetstream.OpUpdate {
		facts.Kind = scope.EventComment
	}

	dec := d.matcher.Evaluate(facts)
	if dec.NeedsCollaborator {
		isCollab, cerr := d.checkCollaborator(ctx, repoDID, ownerDID, actorDID)
		if cerr != nil {
			d.logger.Warn("collaborator lookup failed for ticket event", "repo_did", repoDID, "actor_did", actorDID, "err", cerr)
			return eventRetryable
		}
		facts.ActorIsCollaborator = isCollab
		facts.CollaboratorKnown = true
		dec = d.matcher.Evaluate(facts)
	}
	if !dec.ShouldReview {
		return eventIgnored
	}

	eventKey := "ticket:" + ticketURI
	var cmd scope.MentionCommand
	if dec.Trigger == scope.TriggerMention {
		if bodyMD == nil || parsedCmd == scope.CommandNone {
			d.logger.Debug("ignoring @mention in ticket body without recognized command", "ticket_uri", ticketURI)
			return eventIgnored
		}
		cmd = parsedCmd
		versionCID := strings.TrimSpace(commit.CID)
		if versionCID == "" {
			versionCID = strings.TrimSpace(view.Cid)
		}
		if rev := strings.TrimSpace(commit.Rev); rev != "" {
			eventKey = "ticket-mention:" + ticketURI + ":" + rev + ":" + versionCID
		} else {
			eventKey = "ticket-mention:" + ticketURI + ":" + versionCID
		}
	}

	outcome := d.enqueueJob(ctx, jobCtx, reviewJob{
		EventKey:         eventKey,
		Trigger:          dec.Trigger,
		TicketURI:        ticketURI,
		TicketRkey:       commit.Rkey,
		TriggerTicketCID: commit.CID,
		TriggerActor:     actorDID,
		MentionCommand:   cmd,
		CreateRkey:       stableCreateRkey(eventKey, eventTimestampUS(ev)),
	}, batch)

	if outcome == eventQueued && dec.Trigger == scope.TriggerMention {
		if err := d.store.SetTicketBodyCommand(ctx, ticketURI, string(cmd), versionToken); err != nil {
			d.logger.Warn("failed to record ticket body command transition", "ticket_uri", ticketURI, "err", err)
		}
	}
	return outcome
}

// ticketVersionToken uniquely identifies a specific ticket commit version by
// combining commit rev and CID so that a title revert (new rev, earlier CID) is
// distinguished from a stream replay of the same commit (identical rev and CID).
func ticketVersionToken(rev, cid string) string {
	rev = strings.TrimSpace(rev)
	cid = strings.TrimSpace(cid)
	if rev != "" {
		return rev + ":" + cid
	}
	return cid
}

func (d *Daemon) handlePatch(ctx, jobCtx context.Context, ev *jetstream.Event, patch *tangled.ReviewPatch, batch *cursorBatch) eventOutcome {
	if ev.Commit.Operation != jetstream.OpCreate || !d.cfg.Triggers.OnNewPatch || patch.Ticket == "" {
		return eventIgnored
	}

	repoDID := ev.DID
	ticketURI := fmt.Sprintf("at://%s/%s/%s", repoDID, lex.CollectionTicket, patch.Ticket)
	view, err := d.tangled.GetTicketView(ctx, ticketURI)
	if err != nil {
		if errors.Is(err, tangledclient.ErrRecordNotFound) {
			return eventIgnored
		}
		d.logger.Warn("getTicketView failed for patch event", "ticket_uri", ticketURI, "err", err)
		return eventRetryable
	}
	if view.Repo == nil || view.Author == nil || view.Repo.Owner == nil {
		return eventIgnored
	}
	if view.Repo.Did != repoDID {
		d.logger.Debug("ignoring patch event whose repo DID does not match canonical view",
			"event_did", repoDID,
			"view_repo_did", view.Repo.Did,
			"ticket_uri", ticketURI,
		)
		return eventIgnored
	}
	if view.TargetBranch == nil || strings.TrimSpace(*view.TargetBranch) == "" {
		return eventIgnored
	}
	if view.State != nil && *view.State != "open" {
		return eventIgnored
	}

	actorDID := view.Author.Did
	patchURI := fmt.Sprintf("at://%s/%s/%s", repoDID, lex.CollectionPatch, ev.Commit.Rkey)
	if editor, _, err := d.tangled.GetRecordEditor(ctx, patchURI, true); err == nil && editor != "" {
		actorDID = editor
	}

	dec := d.matcher.Evaluate(scope.EventFacts{
		Kind:        scope.EventNewPatch,
		RepoDID:     view.Repo.Did,
		OwnerDID:    view.Repo.Owner.Did,
		RepoSlug:    view.Repo.Slug,
		PRAuthorDID: view.Author.Did,
		ActorDID:    actorDID,
	})
	if !dec.ShouldReview {
		return eventIgnored
	}

	eventKey := "patch:" + patchURI
	return d.enqueueJob(ctx, jobCtx, reviewJob{
		EventKey:   eventKey,
		Trigger:    scope.TriggerNewPatch,
		TicketURI:  ticketURI,
		TicketRkey: patch.Ticket,
		PatchURI:   patchURI,
		Patch:      patch,
		CreateRkey: stableCreateRkey(eventKey, eventTimestampUS(ev)),
	}, batch)
}

func (d *Daemon) handleComment(ctx, jobCtx context.Context, ev *jetstream.Event, comment *tangled.FeedComment, batch *cursorBatch) eventOutcome {
	if comment.Body == nil || comment.Body.MarkupMarkdown == nil {
		return eventIgnored
	}
	if comment.Subject == nil || comment.Subject.RepoStrongRef == nil {
		return eventIgnored
	}

	mentionDIDs, mentionHandles := scope.ExtractMentions(comment.Body.MarkupMarkdown)
	// Fast path: discard comments that do not mention a configured reviewer or
	// lack an explicit command before making any network calls.
	if !d.matcher.HasBotMention(mentionDIDs, mentionHandles) {
		return eventIgnored
	}
	cmd := scope.ParseMentionCommand(comment.Body.MarkupMarkdown.Text, d.matcher.MentionHandles())
	if cmd == scope.CommandNone {
		d.logger.Debug("ignoring @mention comment without recognized command", "rkey", ev.Commit.Rkey)
		return eventIgnored
	}

	subjectURI := comment.Subject.RepoStrongRef.Uri
	parsedSubject, err := atpref.ParseATURI(subjectURI)
	if err != nil {
		return eventIgnored
	}
	// Require the comment repository DID and subject authority DID to agree
	// before making any lookups so a foreign repo cannot spoof caller identity
	// for commands targeting another repository's PR.
	if ev.DID == "" || parsedSubject.Authority != ev.DID {
		d.logger.Debug("ignoring cross-repository comment mention",
			"event_did", ev.DID,
			"subject_authority", parsedSubject.Authority,
			"subject_uri", subjectURI,
		)
		return eventIgnored
	}

	ticketURI := ""
	ticketRkey := ""
	switch parsedSubject.Collection {
	case lex.CollectionTicket:
		ticketURI = parsedSubject.Raw
		ticketRkey = parsedSubject.RKey
	case lex.CollectionPatch:
		patch, perr := d.tangled.GetPatch(ctx, subjectURI)
		if perr != nil {
			if errors.Is(perr, tangledclient.ErrRecordNotFound) {
				return eventIgnored
			}
			d.logger.Warn("failed to resolve patch subject for comment mention", "patch_uri", subjectURI, "err", perr)
			return eventRetryable
		}
		if patch == nil || patch.Ticket == "" {
			return eventIgnored
		}
		ticketRkey = patch.Ticket
		ticketURI = fmt.Sprintf("at://%s/%s/%s", parsedSubject.Authority, lex.CollectionTicket, ticketRkey)
	default:
		return eventIgnored
	}

	view, err := d.tangled.GetTicketView(ctx, ticketURI)
	if err != nil {
		if errors.Is(err, tangledclient.ErrRecordNotFound) {
			return eventIgnored
		}
		d.logger.Warn("getTicketView failed for comment mention", "ticket_uri", ticketURI, "err", err)
		return eventRetryable
	}
	if view.Repo == nil || view.Author == nil || view.Repo.Owner == nil {
		return eventIgnored
	}
	if view.Repo.Did != ev.DID {
		d.logger.Debug("ignoring comment mention whose repo DID does not match canonical PR repo",
			"event_did", ev.DID,
			"view_repo_did", view.Repo.Did,
			"ticket_uri", ticketURI,
		)
		return eventIgnored
	}
	if view.TargetBranch == nil || strings.TrimSpace(*view.TargetBranch) == "" {
		return eventIgnored
	}

	commentURI := fmt.Sprintf("at://%s/%s/%s", ev.DID, lex.CollectionComment, ev.Commit.Rkey)
	editorDID, outcome := d.resolveCommentEditorForCID(ctx, ticketURI, commentURI, ev.Commit.CID)
	if outcome != eventQueued {
		return outcome
	}

	facts := scope.EventFacts{
		Kind:             scope.EventComment,
		RepoDID:          view.Repo.Did,
		OwnerDID:         view.Repo.Owner.Did,
		RepoSlug:         view.Repo.Slug,
		PRAuthorDID:      view.Author.Did,
		ActorDID:         editorDID,
		MentionedDIDs:    mentionDIDs,
		MentionedHandles: mentionHandles,
	}
	dec := d.matcher.Evaluate(facts)
	if dec.NeedsCollaborator {
		isCollab, cerr := d.checkCollaborator(ctx, view.Repo.Did, view.Repo.Owner.Did, editorDID)
		if cerr != nil {
			d.logger.Warn("collaborator lookup failed for comment mention", "repo_did", view.Repo.Did, "actor_did", editorDID, "err", cerr)
			return eventRetryable
		}
		facts.ActorIsCollaborator = isCollab
		facts.CollaboratorKnown = true
		dec = d.matcher.Evaluate(facts)
	}
	if !dec.ShouldReview {
		d.logger.Debug("ignoring @mention comment", "comment_uri", commentURI, "reason", dec.Reason)
		return eventIgnored
	}

	eventKey := "comment:" + commentURI + ":" + ev.Commit.CID
	if rev := strings.TrimSpace(ev.Commit.Rev); rev != "" {
		eventKey = "comment:" + commentURI + ":" + rev + ":" + ev.Commit.CID
	}
	return d.enqueueJob(ctx, jobCtx, reviewJob{
		EventKey:          eventKey,
		Trigger:           scope.TriggerMention,
		TicketURI:         ticketURI,
		TicketRkey:        ticketRkey,
		TriggerCommentURI: commentURI,
		TriggerCommentCID: ev.Commit.CID,
		TriggerActor:      editorDID,
		MentionCommand:    cmd,
		CreateRkey:        stableCreateRkey(eventKey, eventTimestampUS(ev)),
	}, batch)
}

// resolveCommentEditorForCID resolves the editor DID bound specifically to
// wantCID. Returns (editorDID, eventQueued) when verified, ("", eventIgnored)
// when superseded by a newer CID, or ("", eventRetryable) on lookup failure.
func (d *Daemon) resolveCommentEditorForCID(ctx context.Context, ticketURI, commentURI, wantCID string) (string, eventOutcome) {
	editorDID, editorCID, err := d.tangled.GetRecordEditor(ctx, commentURI, false)
	if err == nil && editorDID != "" {
		if wantCID == "" || editorCID == wantCID {
			return editorDID, eventQueued
		}
		// Latest version moved past wantCID; check exact (URI, CID) match in
		// comments before treating this version as superseded.
		comments, cerr := d.tangled.ListComments(ctx, ticketURI, 100)
		if cerr != nil {
			d.logger.Warn("listComments fallback failed after CID mismatch", "comment_uri", commentURI, "err", cerr)
			return "", eventRetryable
		}
		for _, c := range comments {
			if c.URI == commentURI && c.CID == wantCID && c.EditorDID != "" {
				return c.EditorDID, eventQueued
			}
		}
		d.logger.Debug("ignoring superseded comment version whose CID no longer matches latest editor",
			"comment_uri", commentURI,
			"event_cid", wantCID,
			"editor_cid", editorCID,
		)
		return "", eventIgnored
	}

	// GetRecordEditor failed or returned an empty editor; fall back to an exact
	// (URI, CID) match in listComments, otherwise retry.
	comments, cerr := d.tangled.ListComments(ctx, ticketURI, 100)
	if cerr == nil {
		for _, c := range comments {
			if c.URI == commentURI && (wantCID == "" || c.CID == wantCID) && c.EditorDID != "" {
				return c.EditorDID, eventQueued
			}
		}
	}
	if err != nil {
		d.logger.Warn("getRecordEditor failed for comment mention", "comment_uri", commentURI, "err", err)
	}
	return "", eventRetryable
}

func (d *Daemon) checkCollaborator(ctx context.Context, repoDID, ownerDID, actorDID string) (bool, error) {
	if actorDID == "" {
		return false, nil
	}
	if actorDID == ownerDID {
		return true, nil
	}
	return d.tangled.IsCollaborator(ctx, repoDID, actorDID)
}

func eventTimestampUS(ev *jetstream.Event) int64 {
	if ev == nil {
		return 0
	}
	if ev.Commit != nil && ev.Commit.Rev != "" {
		if tid, err := syntax.ParseTID(ev.Commit.Rev); err == nil {
			if us := tid.Time().UnixMicro(); us > 0 {
				return us
			}
		}
	}
	if ev.TimeUS > 0 {
		return ev.TimeUS
	}
	if ev.WitnessedAtUS > 0 {
		return ev.WitnessedAtUS
	}
	return 0
}

// stableCreateRkey derives a deterministic, syntactically valid ATProto TID
// from eventKey (and eventTimeUS when available) so replayed stream jobs reuse
// the same comment record key and reconcile against existing remote writes.
func stableCreateRkey(eventKey string, eventTimeUS int64) string {
	sum := sha256.Sum256([]byte(eventKey))
	clockID := uint(binary.BigEndian.Uint16(sum[:2]) & 0x03ff)
	micros := eventTimeUS
	if micros <= 0 {
		// Deterministic baseline timestamp (2025-01-01T00:00:00Z) + 32-bit hash offset.
		micros = 1735689600000000 + int64(binary.BigEndian.Uint32(sum[2:6]))
	}
	return syntax.NewTID(micros, clockID).String()
}
