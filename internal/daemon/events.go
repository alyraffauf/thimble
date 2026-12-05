package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/alyraffauf/thimble/internal/config"
	"github.com/alyraffauf/thimble/internal/lex"
	"github.com/alyraffauf/thimble/internal/lex/tangled"
	"github.com/alyraffauf/thimble/internal/scope"
	"github.com/alyraffauf/thimble/internal/store"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/bluesky-social/jetstream"
)

// HandleEvent validates a single Jetstream commit event and dispatches a review
// job if it matches configured scopes or @mention rules.
func (d *Daemon) HandleEvent(ctx context.Context, ev *jetstream.Event) {
	if ev == nil || ev.Kind != jetstream.KindCommit || ev.Commit == nil {
		return
	}
	commit := ev.Commit
	if commit.Operation == jetstream.OpDelete {
		return
	}

	decoded, err := d.validator.DecodeRecord(commit.Collection, commit.RecordCBOR, commit.Record)
	if err != nil {
		d.logger.Debug("skipping invalid or unhandled tangled record",
			"did", ev.DID,
			"collection", commit.Collection,
			"rkey", commit.Rkey,
			"err", err,
		)
		return
	}

	switch rec := decoded.(type) {
	case *tangled.RepoManifest:
		d.handleRepoManifest(ctx, ev.DID, rec)
	case *tangled.RepoDeclaration:
		d.handleRepoDeclaration(ctx, ev.DID, commit.Rkey, rec)
	case *tangled.TrackTicket:
		d.handleTicket(ctx, ev, rec)
	case *tangled.ReviewPatch:
		d.handlePatch(ctx, ev, rec)
	case *tangled.FeedComment:
		d.handleComment(ctx, ev, rec)
	}
}

func (d *Daemon) handleRepoManifest(ctx context.Context, repoDID string, manifest *tangled.RepoManifest) {
	if manifest.Declaration == nil {
		return
	}
	vis := "public"
	if manifest.Visibility != nil && *manifest.Visibility != "" {
		vis = *manifest.Visibility
	}
	_ = d.store.UpsertRepo(ctx, store.RepoRecord{
		RepoDID:    repoDID,
		OwnerDID:   manifest.Declaration.Owner,
		Slug:       strings.ToLower(manifest.Declaration.Name),
		Name:       manifest.Declaration.Name,
		Visibility: vis,
	})
}

func (d *Daemon) handleRepoDeclaration(ctx context.Context, ownerDID, rkey string, decl *tangled.RepoDeclaration) {
	if decl.Repo == "" || rkey == "" {
		return
	}
	_ = d.store.UpsertRepo(ctx, store.RepoRecord{
		RepoDID:  decl.Repo,
		OwnerDID: ownerDID,
		Slug:     strings.ToLower(rkey),
		Name:     rkey,
	})
}

func (d *Daemon) handleTicket(ctx context.Context, ev *jetstream.Event, ticket *tangled.TrackTicket) {
	// Only pull requests (tickets with a non-empty targetBranch) are reviewed.
	if ticket.TargetBranch == nil || strings.TrimSpace(*ticket.TargetBranch) == "" {
		return
	}
	if ticket.State != nil && *ticket.State != "open" {
		return
	}

	commit := ev.Commit
	ticketURI := fmt.Sprintf("at://%s/%s/%s", ev.DID, lex.CollectionTicket, commit.Rkey)

	var bodyMD *tangled.MarkupMarkdown
	if ticket.Body != nil {
		bodyMD = ticket.Body.MarkupMarkdown
	}
	mentionDIDs, mentionHandles := scope.ExtractMentions(bodyMD)

	// On ticket updates, only act if the updated body @mentions the reviewer.
	if commit.Operation == jetstream.OpUpdate && !d.matcher.HasBotMention(mentionDIDs, mentionHandles) {
		return
	}

	view, err := d.tangled.GetTicketView(ctx, ticketURI)
	if err != nil {
		d.logger.Debug("getTicketView failed for ticket event", "uri", ticketURI, "err", err)
		return
	}
	if view.Repo == nil || view.Author == nil || view.Repo.Owner == nil {
		return
	}
	if view.Repo.Did != ev.DID {
		d.logger.Debug("ignoring ticket event whose repo DID does not match canonical view",
			"event_did", ev.DID,
			"view_repo_did", view.Repo.Did,
			"uri", ticketURI,
		)
		return
	}

	repoDID := view.Repo.Did
	ownerDID := view.Repo.Owner.Did
	slug := view.Repo.Slug
	prAuthorDID := view.Author.Did

	actorDID := prAuthorDID
	if commit.Operation == jetstream.OpUpdate {
		editor, err := d.tangled.GetRecordEditor(ctx, ticketURI, false)
		if err != nil || editor == "" {
			d.logger.Debug("unable to determine ticket update editor; ignoring mention",
				"uri", ticketURI,
				"err", err,
			)
			return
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

	if d.needsCollaboratorCheck(facts) {
		facts.ActorIsCollaborator = d.isCollaborator(ctx, repoDID, ownerDID, actorDID)
	}

	dec := d.matcher.Evaluate(facts)
	if !dec.ShouldReview {
		return
	}

	eventKey := "ticket:" + ticketURI
	var cmd scope.MentionCommand
	if dec.Trigger == scope.TriggerMention {
		if bodyMD == nil {
			return
		}
		cmd = scope.ParseMentionCommand(bodyMD.Text, d.matcher.MentionHandles())
		if cmd == scope.CommandNone {
			d.logger.Debug("ignoring @mention in ticket body without recognized command", "ticket_uri", ticketURI)
			return
		}
		// Deduplicate ticket-body mention commands by normalized body content
		// rather than ticket CID so title-only PR edits cannot reissue an
		// unchanged command left in the PR body.
		bodyHash := sha256.Sum256([]byte(strings.TrimSpace(bodyMD.Text)))
		eventKey = "ticket-mention:" + ticketURI + ":" + hex.EncodeToString(bodyHash[:16])
	}

	d.enqueueJob(ctx, ReviewJob{
		EventKey:       eventKey,
		Trigger:        dec.Trigger,
		TicketURI:      ticketURI,
		RepoDID:        repoDID,
		TicketRkey:     commit.Rkey,
		TriggerActor:   actorDID,
		MentionCommand: cmd,
	})
}

func (d *Daemon) handlePatch(ctx context.Context, ev *jetstream.Event, patch *tangled.ReviewPatch) {
	if ev.Commit.Operation != jetstream.OpCreate || !d.cfg.Triggers.OnNewPatch || patch.Ticket == "" {
		return
	}

	repoDID := ev.DID
	ticketURI := fmt.Sprintf("at://%s/%s/%s", repoDID, lex.CollectionTicket, patch.Ticket)
	view, err := d.tangled.GetTicketView(ctx, ticketURI)
	if err != nil {
		d.logger.Debug("getTicketView failed for patch event", "ticket_uri", ticketURI, "err", err)
		return
	}
	if view.Repo == nil || view.Author == nil || view.Repo.Owner == nil {
		return
	}
	if view.Repo.Did != repoDID {
		d.logger.Debug("ignoring patch event whose repo DID does not match canonical view",
			"event_did", repoDID,
			"view_repo_did", view.Repo.Did,
			"ticket_uri", ticketURI,
		)
		return
	}
	if view.TargetBranch == nil || strings.TrimSpace(*view.TargetBranch) == "" {
		return
	}
	if view.State != nil && *view.State != "open" {
		return
	}

	actorDID := view.Author.Did
	patchURI := fmt.Sprintf("at://%s/%s/%s", repoDID, lex.CollectionPatch, ev.Commit.Rkey)
	if editor, err := d.tangled.GetRecordEditor(ctx, patchURI, true); err == nil && editor != "" {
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
		return
	}

	d.enqueueJob(ctx, ReviewJob{
		EventKey:   "patch:" + patchURI,
		Trigger:    scope.TriggerNewPatch,
		TicketURI:  ticketURI,
		RepoDID:    view.Repo.Did,
		TicketRkey: patch.Ticket,
		PatchURI:   patchURI,
		Patch:      patch,
	})
}

func (d *Daemon) handleComment(ctx context.Context, ev *jetstream.Event, comment *tangled.FeedComment) {
	if comment.Body == nil || comment.Body.MarkupMarkdown == nil {
		return
	}
	if comment.Subject == nil || comment.Subject.RepoStrongRef == nil {
		return
	}

	mentionDIDs, mentionHandles := scope.ExtractMentions(comment.Body.MarkupMarkdown)
	// Fast path: discard comments that do not mention a configured reviewer or
	// lack an explicit command before making any network calls.
	if !d.matcher.HasBotMention(mentionDIDs, mentionHandles) {
		return
	}
	cmd := scope.ParseMentionCommand(comment.Body.MarkupMarkdown.Text, d.matcher.MentionHandles())
	if cmd == scope.CommandNone {
		d.logger.Debug("ignoring @mention comment without recognized command", "rkey", ev.Commit.Rkey)
		return
	}

	subjectURI := comment.Subject.RepoStrongRef.Uri
	parsedSubject, err := syntax.ParseATURI(subjectURI)
	if err != nil {
		return
	}
	// Require the comment repository DID and subject authority DID to agree
	// before making any lookups so a foreign repo cannot spoof caller identity
	// for commands targeting another repository's PR.
	if ev.DID == "" || parsedSubject.Authority().String() != ev.DID {
		d.logger.Debug("ignoring cross-repository comment mention",
			"event_did", ev.DID,
			"subject_authority", parsedSubject.Authority().String(),
			"subject_uri", subjectURI,
		)
		return
	}

	ticketURI := ""
	ticketRkey := ""
	switch parsedSubject.Collection().String() {
	case lex.CollectionTicket:
		ticketURI = subjectURI
		ticketRkey = parsedSubject.RecordKey().String()
	case lex.CollectionPatch:
		patch, perr := d.tangled.GetPatch(ctx, subjectURI)
		if perr != nil || patch == nil || patch.Ticket == "" {
			d.logger.Debug("failed to resolve patch subject for comment mention", "patch_uri", subjectURI, "err", perr)
			return
		}
		ticketRkey = patch.Ticket
		ticketURI = fmt.Sprintf("at://%s/%s/%s", parsedSubject.Authority().String(), lex.CollectionTicket, ticketRkey)
	default:
		return
	}

	view, err := d.tangled.GetTicketView(ctx, ticketURI)
	if err != nil {
		d.logger.Debug("getTicketView failed for comment mention", "ticket_uri", ticketURI, "err", err)
		return
	}
	if view.Repo == nil || view.Author == nil || view.Repo.Owner == nil {
		return
	}
	// Verify canonical PR repository DID matches the comment event DID before
	// any editor lookup or authorization check.
	if view.Repo.Did != ev.DID {
		d.logger.Debug("ignoring comment mention whose repo DID does not match canonical PR repo",
			"event_did", ev.DID,
			"view_repo_did", view.Repo.Did,
			"ticket_uri", ticketURI,
		)
		return
	}
	// Only review pull requests (tickets with targetBranch set).
	if view.TargetBranch == nil || strings.TrimSpace(*view.TargetBranch) == "" {
		return
	}

	commentURI := fmt.Sprintf("at://%s/%s/%s", ev.DID, lex.CollectionComment, ev.Commit.Rkey)
	editorDID, err := d.tangled.GetRecordEditor(ctx, commentURI, false)
	if err != nil || editorDID == "" {
		// Fall back to matching the exact comment URI and CID in listComments
		// so a newer edit's editor cannot be attributed to an older CID.
		if comments, cerr := d.tangled.ListComments(ctx, ticketURI, 100); cerr == nil {
			for _, c := range comments {
				if c.URI == commentURI && c.CID == ev.Commit.CID && c.EditorDID != "" {
					editorDID = c.EditorDID
					break
				}
			}
		}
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
	if d.needsCollaboratorCheck(facts) {
		facts.ActorIsCollaborator = d.isCollaborator(ctx, view.Repo.Did, view.Repo.Owner.Did, editorDID)
	}

	dec := d.matcher.Evaluate(facts)
	if !dec.ShouldReview {
		d.logger.Debug("ignoring @mention comment", "comment_uri", commentURI, "reason", dec.Reason)
		return
	}

	d.enqueueJob(ctx, ReviewJob{
		EventKey:          "comment:" + commentURI + ":" + ev.Commit.CID,
		Trigger:           scope.TriggerMention,
		TicketURI:         ticketURI,
		RepoDID:           view.Repo.Did,
		TicketRkey:        ticketRkey,
		TriggerCommentURI: commentURI,
		TriggerCommentCID: ev.Commit.CID,
		TriggerActor:      editorDID,
		MentionCommand:    cmd,
	})
}

func (d *Daemon) needsCollaboratorCheck(facts scope.EventFacts) bool {
	if !d.cfg.Mentions.Enabled || d.cfg.Mentions.AllowedCallers != config.CallersCollaborators {
		return false
	}
	if facts.ActorDID == "" || facts.ActorDID == facts.OwnerDID {
		return false
	}
	return d.matcher.HasBotMention(facts.MentionedDIDs, facts.MentionedHandles)
}

func (d *Daemon) isCollaborator(ctx context.Context, repoDID, ownerDID, actorDID string) bool {
	if actorDID == "" {
		return false
	}
	if actorDID == ownerDID {
		return true
	}
	collabs, err := d.tangled.ListCollaborators(ctx, repoDID)
	if err != nil {
		d.logger.Warn("listCollaborators failed", "repo_did", repoDID, "err", err)
		return false
	}
	_, ok := collabs[actorDID]
	return ok
}
