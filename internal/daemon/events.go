package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"

	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/bluesky-social/jetstream"

	"github.com/alyraffauf/thimble/internal/atpref"
	"github.com/alyraffauf/thimble/internal/lex"
	"github.com/alyraffauf/thimble/internal/lex/tangled"
	"github.com/alyraffauf/thimble/internal/scope"
	"github.com/alyraffauf/thimble/internal/tangledclient"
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
	case eventIgnored:
	}
	return "ignored"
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
		if skip, outcome := d.checkTicketUpdateDedup(ctx, ticketURI, hasMention, parsedCmd, versionToken); skip {
			return outcome
		}
	} else if !d.cfg.Triggers.OnNewPR && !hasMention {
		// Fast path: skip remote lookups on ticket creation when automatic PR
		// reviews are disabled and no configured reviewer is mentioned.
		return eventIgnored
	}

	view, viewOutcome := d.fetchCanonicalTicketView(ctx, ticketURI, ev.DID, "ticket event")
	if viewOutcome != eventQueued {
		return viewOutcome
	}

	repoDID := view.Repo.Did
	ownerDID := view.Repo.Owner.Did
	prAuthorDID := view.Author.Did

	actorDID, actorOutcome := d.resolveTicketActor(ctx, commit, ticketURI, prAuthorDID)
	if actorOutcome != eventQueued {
		return actorOutcome
	}

	facts := scope.EventFacts{
		Kind:             scope.EventNewPR,
		RepoDID:          repoDID,
		OwnerDID:         ownerDID,
		PRAuthorDID:      prAuthorDID,
		ActorDID:         actorDID,
		MentionedDIDs:    mentionDIDs,
		MentionedHandles: mentionHandles,
	}
	if commit.Operation == jetstream.OpUpdate {
		facts.Kind = scope.EventComment
	}

	dec, scopeOutcome := d.evaluateEventScope(ctx, facts, "ticket event")
	if scopeOutcome != eventQueued {
		return scopeOutcome
	}

	eventKey := "ticket:" + ticketURI
	var cmd scope.MentionCommand
	if dec.Trigger == scope.TriggerMention {
		if bodyMD == nil || parsedCmd == scope.CommandNone {
			d.logger.Debug("ignoring @mention in ticket body without recognized command", "ticket_uri", ticketURI)
			return eventIgnored
		}
		cmd = parsedCmd
		eventKey = ticketMentionEventKey(ticketURI, commit, view.Cid)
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

func (d *Daemon) checkTicketUpdateDedup(
	ctx context.Context,
	ticketURI string,
	hasMention bool,
	parsedCmd scope.MentionCommand,
	versionToken string,
) (bool, eventOutcome) {
	prevCmd, prevToken, err := d.store.GetTicketBodyCommand(ctx, ticketURI)
	if err != nil {
		d.logger.Warn("failed to read stored ticket body command", "ticket_uri", ticketURI, "err", err)
		return true, eventRetryable
	}
	if !hasMention || parsedCmd == scope.CommandNone {
		if prevCmd != "" {
			if err := d.store.SetTicketBodyCommand(ctx, ticketURI, "", versionToken); err != nil {
				d.logger.Warn("failed to clear ticket body command", "ticket_uri", ticketURI, "err", err)
				return true, eventRetryable
			}
		}
		return true, eventIgnored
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
		return true, eventIgnored
	}
	return false, eventQueued
}

func (d *Daemon) resolveTicketActor(ctx context.Context, commit *jetstream.Commit, ticketURI, prAuthorDID string) (string, eventOutcome) {
	if commit.Operation != jetstream.OpUpdate {
		return prAuthorDID, eventQueued
	}
	editor, editorCID, err := d.tangled.GetRecordEditor(ctx, ticketURI, false)
	if err != nil {
		d.logger.Warn("getRecordEditor failed for ticket update", "uri", ticketURI, "err", err)
		return "", eventRetryable
	}
	if editor == "" {
		d.logger.Warn("empty editor for ticket update", "uri", ticketURI)
		return "", eventRetryable
	}
	if commit.CID != "" && editorCID != "" && editorCID != commit.CID {
		d.logger.Debug("ignoring superseded ticket update whose editor CID does not match event",
			"uri", ticketURI,
			"event_cid", commit.CID,
			"editor_cid", editorCID,
		)
		return "", eventIgnored
	}
	return editor, eventQueued
}

func (d *Daemon) evaluateEventScope(ctx context.Context, facts scope.EventFacts, kindLabel string) (scope.Decision, eventOutcome) {
	dec := d.matcher.Evaluate(facts)
	if dec.NeedsCollaborator {
		isCollab, cerr := d.checkCollaborator(ctx, facts.RepoDID, facts.OwnerDID, facts.ActorDID)
		if cerr != nil {
			d.logger.Warn("collaborator lookup failed for "+kindLabel, "repo_did", facts.RepoDID, "actor_did", facts.ActorDID, "err", cerr)
			return scope.Decision{}, eventRetryable
		}
		facts.ActorIsCollaborator = isCollab
		facts.CollaboratorKnown = true
		dec = d.matcher.Evaluate(facts)
	}
	if !dec.ShouldReview {
		return dec, eventIgnored
	}
	return dec, eventQueued
}

func ticketMentionEventKey(ticketURI string, commit *jetstream.Commit, viewCID string) string {
	versionCID := strings.TrimSpace(commit.CID)
	if versionCID == "" {
		versionCID = strings.TrimSpace(viewCID)
	}
	if rev := strings.TrimSpace(commit.Rev); rev != "" {
		return "ticket-mention:" + ticketURI + ":" + rev + ":" + versionCID
	}
	return "ticket-mention:" + ticketURI + ":" + versionCID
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

func (d *Daemon) fetchCanonicalTicketView(ctx context.Context, ticketURI, expectedRepoDID, kindLabel string) (*tangled.TrackDefs_TicketViewDetailed, eventOutcome) {
	view, err := d.tangled.GetTicketView(ctx, ticketURI)
	if err != nil {
		if errors.Is(err, tangledclient.ErrRecordNotFound) {
			return nil, eventIgnored
		}
		d.logger.Warn("getTicketView failed for "+kindLabel, "ticket_uri", ticketURI, "err", err)
		return nil, eventRetryable
	}
	if view.Repo == nil || view.Author == nil || view.Repo.Owner == nil {
		return nil, eventIgnored
	}
	if view.Repo.Did != expectedRepoDID {
		d.logger.Debug("ignoring "+kindLabel+" whose repo DID does not match canonical view",
			"event_did", expectedRepoDID,
			"view_repo_did", view.Repo.Did,
			"ticket_uri", ticketURI,
		)
		return nil, eventIgnored
	}
	return view, eventQueued
}

func (d *Daemon) handlePatch(ctx, jobCtx context.Context, ev *jetstream.Event, patch *tangled.ReviewPatch, batch *cursorBatch) eventOutcome {
	if ev.Commit.Operation != jetstream.OpCreate || !d.cfg.Triggers.OnNewPatch || patch.Ticket == "" {
		return eventIgnored
	}

	repoDID := ev.DID
	ticketURI := fmt.Sprintf("at://%s/%s/%s", repoDID, lex.CollectionTicket, patch.Ticket)
	view, viewOutcome := d.fetchCanonicalTicketView(ctx, ticketURI, repoDID, "patch event")
	if viewOutcome != eventQueued {
		return viewOutcome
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

	ticketURI, ticketRkey, subjectOutcome := d.resolveCommentSubjectTicket(ctx, subjectURI, parsedSubject)
	if subjectOutcome != eventQueued {
		return subjectOutcome
	}

	view, viewOutcome := d.fetchCanonicalTicketView(ctx, ticketURI, ev.DID, "comment mention")
	if viewOutcome != eventQueued {
		return viewOutcome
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
		PRAuthorDID:      view.Author.Did,
		ActorDID:         editorDID,
		MentionedDIDs:    mentionDIDs,
		MentionedHandles: mentionHandles,
	}
	dec, scopeOutcome := d.evaluateEventScope(ctx, facts, "comment mention")
	if scopeOutcome != eventQueued {
		if scopeOutcome == eventIgnored {
			d.logger.Debug("ignoring @mention comment", "comment_uri", commentURI, "reason", dec.Reason)
		}
		return scopeOutcome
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

func (d *Daemon) resolveCommentSubjectTicket(ctx context.Context, subjectURI string, parsedSubject atpref.ATURI) (string, string, eventOutcome) {
	switch parsedSubject.Collection {
	case lex.CollectionTicket:
		return parsedSubject.Raw, parsedSubject.RKey, eventQueued
	case lex.CollectionPatch:
		patch, perr := d.tangled.GetPatch(ctx, subjectURI)
		if perr != nil {
			if errors.Is(perr, tangledclient.ErrRecordNotFound) {
				return "", "", eventIgnored
			}
			d.logger.Warn("failed to resolve patch subject for comment mention", "patch_uri", subjectURI, "err", perr)
			return "", "", eventRetryable
		}
		if patch == nil || patch.Ticket == "" {
			return "", "", eventIgnored
		}
		ticketURI := fmt.Sprintf("at://%s/%s/%s", parsedSubject.Authority, lex.CollectionTicket, patch.Ticket)
		return ticketURI, patch.Ticket, eventQueued
	default:
		return "", "", eventIgnored
	}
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
