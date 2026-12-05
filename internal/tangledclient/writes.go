package tangledclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/alyraffauf/thimble/internal/atpauth"
	"github.com/alyraffauf/thimble/internal/knot"
	"github.com/alyraffauf/thimble/internal/lex"
	comatproto "github.com/bluesky-social/indigo/api/atproto"
	"github.com/bluesky-social/indigo/atproto/atclient"
	"github.com/bluesky-social/indigo/atproto/syntax"
)

const finishWriteTimeout = 10 * time.Second

// ErrSummaryUpdateUnavailable indicates a definite non-committed failure to
// update an existing summary comment in place (such as missing putRecord OAuth
// scope, a deleted comment, or a 4xx knot rejection), making fallback to
// createRecord safe.
var ErrSummaryUpdateUnavailable = errors.New("in-place summary update unavailable")

// CommentOptions optionally pins the resolved repository DID, target ticket
// strongRef, optional replyTo comment strongRef, and optional existing comment
// rkey to update in place via com.atproto.repo.putRecord.
type CommentOptions struct {
	ExpectedRepoDID string
	TicketURI       string
	TicketCID       string
	ReplyToURI      string
	ReplyToCID      string
	UpdateRkey      string
}

// CreatedRecordResult describes a record created or updated on a Tangled repository knot.
type CreatedRecordResult struct {
	URI      string   `json:"uri"`
	CID      string   `json:"cid"`
	Rkey     string   `json:"rkey"`
	Updated  bool     `json:"updated,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
}

// AuthStatus reports whether the configured bot account is authenticated on its PDS.
func (c *Client) AuthStatus(ctx context.Context) (atpauth.Status, error) {
	if c.auth == nil {
		return atpauth.Status{Configured: false, Authenticated: false}, nil
	}
	return c.auth.Status(ctx)
}

// ListPendingAttestations returns any durably queued write attestations for
// the active bot account.
func (c *Client) ListPendingAttestations() (items []atpauth.AttestationEntry, warnings []string, err error) {
	if c.attestations == nil || c.auth == nil || !c.auth.Configured() {
		return nil, nil, nil
	}
	return c.attestations.Pending(c.auth.DID())
}

// RetryPendingAttestations replays any durably queued write attestations for
// the configured bot account.
func (c *Client) RetryPendingAttestations(ctx context.Context) (retried int, remaining int, warnings []string, err error) {
	if c.attestations == nil || c.auth == nil || !c.auth.Configured() {
		return 0, 0, nil, nil
	}
	return c.attestations.RetryPending(ctx, c.auth, c.auth.DID())
}

type storedCommentValue struct {
	Subject   *comatproto.RepoStrongRef `json:"subject"`
	ReplyTo   *comatproto.RepoStrongRef `json:"replyTo"`
	CreatedAt string                    `json:"createdAt"`
}

// CommentOnPullRequest posts (or updates in place when opts.UpdateRkey is set)
// an authenticated org.tangled.feed.comment record targeting pull request
// ticket rkey in repoRef.
func (c *Client) CommentOnPullRequest(ctx context.Context, repoRef, rkey, body string, opts CommentOptions) (*CreatedRecordResult, error) {
	if strings.TrimSpace(body) == "" {
		return nil, errors.New("comment body must not be empty")
	}
	if c.auth == nil || !c.auth.Configured() {
		return nil, atpauth.ErrNotConfigured
	}

	replyURI := strings.TrimSpace(opts.ReplyToURI)
	replyCID := strings.TrimSpace(opts.ReplyToCID)
	updateRkey := strings.TrimSpace(opts.UpdateRkey)
	if (replyURI != "" || replyCID != "") && (replyURI == "" || replyCID == "") {
		return nil, errors.New("replyTo requires both ReplyToURI and ReplyToCID")
	}
	if updateRkey != "" && replyURI != "" {
		return nil, errors.New("cannot specify both ReplyToURI and UpdateRkey")
	}
	if updateRkey != "" {
		if _, err := syntax.ParseRecordKey(updateRkey); err != nil {
			return nil, fmt.Errorf("invalid update comment rkey %q: %w", updateRkey, err)
		}
		// Check putRecord OAuth grant before touching the knot so pre-upgrade
		// OAuth sessions degrade cleanly without failing or signing out.
		if hasScope, isOAuth, err := c.auth.OAuthSessionHasScope(ctx, atpauth.ScopePutRecord); err == nil && isOAuth && !hasScope {
			return nil, fmt.Errorf("%w: OAuth session lacks %s (run \"thimble auth login\" to enable in-place updates)", ErrSummaryUpdateUnavailable, atpauth.ScopePutRecord)
		}
	}

	meta, err := c.ResolveRepoRef(ctx, repoRef)
	if err != nil {
		return nil, err
	}
	if wantDID := strings.TrimSpace(opts.ExpectedRepoDID); wantDID != "" && meta.RepoDID != wantDID {
		return nil, fmt.Errorf("resolved repository DID %q does not match pinned review target %q", meta.RepoDID, wantDID)
	}
	if meta.KnotHost == "" {
		endpoint, kerr := c.resolveRepoKnotEndpoint(ctx, meta.RepoDID)
		if kerr != nil {
			return nil, fmt.Errorf("resolve knot host for %s: %w", meta.RepoDID, kerr)
		}
		meta.KnotHost = endpoint
	}
	if meta.DeclarationURI == "" {
		return nil, fmt.Errorf("repository %s is missing an owner declaration URI; refusing unverified write", meta.RepoDID)
	}
	if err := c.VerifyRepositoryClaim(ctx, meta); err != nil {
		return nil, err
	}

	publicKnot := knot.NewPublic(meta.KnotHost, c.httpClient)
	knotDesc, err := publicKnot.DescribeKnot(ctx)
	if err != nil {
		return nil, fmt.Errorf("probe origin knot capabilities: %w", err)
	}
	if !knotDesc.SupportsSocialWrites() {
		return nil, fmt.Errorf("knot %s does not advertise %s", meta.KnotHost, knot.CapabilitySocialWrites)
	}

	subjectURI, subjectCID, err := c.resolveCommentTicketTarget(ctx, meta.RepoDID, rkey, opts)
	if err != nil {
		return nil, err
	}

	var (
		swapRecord      string
		createdAt       = c.now().UTC().Format(time.RFC3339)
		preservedReply  *comatproto.RepoStrongRef
		preWriteWarning []string
	)

	if updateRkey != "" {
		// Tangled's knot requires swapRecord (the existing comment's current
		// CID) and preserves the comment's original subject strongRef and
		// replyTo strongRef across edits.
		existing, err := publicKnot.GetRecord(ctx, meta.RepoDID, lex.CollectionComment, updateRkey)
		if err != nil {
			if isDefiniteHTTPClientError(err) {
				return nil, fmt.Errorf("%w: fetch existing comment %s: %w", ErrSummaryUpdateUnavailable, updateRkey, err)
			}
			return nil, fmt.Errorf("fetch existing comment %s: %w", updateRkey, err)
		}
		if _, err := syntax.ParseCID(existing.CID); err != nil {
			return nil, fmt.Errorf("%w: existing comment %s returned invalid CID %q: %w", ErrSummaryUpdateUnavailable, updateRkey, existing.CID, err)
		}
		var stored storedCommentValue
		if err := json.Unmarshal(existing.Value, &stored); err != nil {
			return nil, fmt.Errorf("%w: decode existing comment %s: %w", ErrSummaryUpdateUnavailable, updateRkey, err)
		}
		if stored.Subject == nil || strings.TrimSpace(stored.Subject.Uri) == "" || strings.TrimSpace(stored.Subject.Cid) == "" {
			return nil, fmt.Errorf("%w: existing comment %s is missing subject strongRef", ErrSummaryUpdateUnavailable, updateRkey)
		}
		if stored.Subject.Uri != subjectURI {
			return nil, fmt.Errorf("%w: existing comment %s targets %q, want %q", ErrSummaryUpdateUnavailable, updateRkey, stored.Subject.Uri, subjectURI)
		}
		if _, err := syntax.ParseCID(stored.Subject.Cid); err != nil {
			return nil, fmt.Errorf("%w: existing comment %s has invalid subject CID %q", ErrSummaryUpdateUnavailable, updateRkey, stored.Subject.Cid)
		}
		subjectURI = stored.Subject.Uri
		subjectCID = stored.Subject.Cid
		if stored.ReplyTo != nil && stored.ReplyTo.Uri != "" && stored.ReplyTo.Cid != "" {
			preservedReply = &comatproto.RepoStrongRef{
				LexiconTypeID: "com.atproto.repo.strongRef",
				Uri:           stored.ReplyTo.Uri,
				Cid:           stored.ReplyTo.Cid,
			}
		}
		if strings.TrimSpace(stored.CreatedAt) != "" {
			createdAt = strings.TrimSpace(stored.CreatedAt)
		}
		swapRecord = existing.CID
	}

	record := map[string]any{
		"$type": lex.CollectionComment,
		"subject": &comatproto.RepoStrongRef{
			LexiconTypeID: "com.atproto.repo.strongRef",
			Uri:           subjectURI,
			Cid:           subjectCID,
		},
		"body": map[string]any{
			"$type": "org.tangled.markup.markdown",
			"text":  body,
		},
		"createdAt": createdAt,
	}

	if preservedReply != nil {
		record["replyTo"] = preservedReply
	} else if replyURI != "" {
		parsedReply, err := syntax.ParseATURI(replyURI)
		if err != nil {
			return nil, fmt.Errorf("invalid replyTo URI %q: %w", replyURI, err)
		}
		if parsedReply.Authority().String() != meta.RepoDID {
			return nil, fmt.Errorf("replyTo %q belongs to a different repository", replyURI)
		}
		if parsedReply.Collection().String() != lex.CollectionComment || parsedReply.RecordKey().String() == "" {
			return nil, fmt.Errorf("replyTo %q is not a valid %s record URI", replyURI, lex.CollectionComment)
		}
		if _, err := syntax.ParseCID(replyCID); err != nil {
			return nil, fmt.Errorf("replyTo %q has invalid CID %q: %w", replyURI, replyCID, err)
		}
		// Refresh the parent comment's standing CID from the knot so an edit
		// while the review was running doesn't cause createRecord to reject
		// replyTo; if the parent was deleted (404), post unthreaded with a note.
		attachReply := true
		if parentRec, gerr := publicKnot.GetRecord(ctx, meta.RepoDID, lex.CollectionComment, parsedReply.RecordKey().String()); gerr == nil {
			if _, cerr := syntax.ParseCID(parentRec.CID); cerr == nil {
				replyCID = parentRec.CID
			}
		} else if isHTTPNotFound(gerr) {
			attachReply = false
			preWriteWarning = append(preWriteWarning, fmt.Sprintf("reply target %s no longer exists; posted unthreaded reply", replyURI))
		}
		if attachReply {
			record["replyTo"] = &comatproto.RepoStrongRef{
				LexiconTypeID: "com.atproto.repo.strongRef",
				Uri:           replyURI,
				Cid:           replyCID,
			}
		}
	}

	encodedRecord, err := json.Marshal(record)
	if err != nil {
		return nil, fmt.Errorf("encode comment record: %w", err)
	}
	if _, err := c.validator.DecodeJSON(lex.CollectionComment, encodedRecord); err != nil {
		return nil, fmt.Errorf("validate comment record: %w", err)
	}

	procedure := "com.atproto.repo.createRecord"
	input := map[string]any{
		"repo":       meta.RepoDID,
		"collection": lex.CollectionComment,
		"record":     record,
	}
	expectedURI := ""
	if updateRkey != "" {
		procedure = "com.atproto.repo.putRecord"
		input["rkey"] = updateRkey
		input["swapRecord"] = swapRecord
		expectedURI = fmt.Sprintf("at://%s/%s/%s", meta.RepoDID, lex.CollectionComment, updateRkey)
	}

	serviceToken, err := c.auth.GetServiceAuth(ctx, meta.RepoDID, procedure)
	if err != nil {
		if updateRkey != "" && isDefiniteHTTPClientError(err) {
			return nil, fmt.Errorf("%w: authorize %s: %w", ErrSummaryUpdateUnavailable, procedure, err)
		}
		return nil, fmt.Errorf("authorize %s; renew OAuth grants with thimble auth login if needed: %w", procedure, err)
	}

	var receipt knot.Receipt
	if err := knot.New(meta.KnotHost, serviceToken, c.httpClient).Procedure(ctx, procedure, input, &receipt); err != nil {
		if updateRkey != "" && isDefiniteHTTPClientError(err) {
			return nil, fmt.Errorf("%w: post PR comment to knot %s (%s): %w", ErrSummaryUpdateUnavailable, meta.KnotHost, procedure, err)
		}
		return nil, fmt.Errorf("post PR comment to knot %s (%s): %w", meta.KnotHost, procedure, err)
	}
	if err := knot.ValidateReceipt(receipt, meta.RepoDID, lex.CollectionComment); err != nil {
		return nil, err
	}
	if expectedURI != "" && receipt.URI != expectedURI {
		return nil, fmt.Errorf("knot putRecord returned receipt URI %q, expected %q", receipt.URI, expectedURI)
	}

	warnings := append(preWriteWarning, c.finishWrite(ctx, receipt)...)
	parsedReceipt, _ := syntax.ParseATURI(receipt.URI)
	return &CreatedRecordResult{
		URI:      receipt.URI,
		CID:      receipt.CID,
		Rkey:     parsedReceipt.RecordKey().String(),
		Updated:  updateRkey != "",
		Warnings: warnings,
	}, nil
}

func isDefiniteHTTPClientError(err error) bool {
	var apiErr *atclient.APIError
	return errors.As(err, &apiErr) && apiErr.StatusCode >= 400 && apiErr.StatusCode < 500
}

func isHTTPNotFound(err error) bool {
	var apiErr *atclient.APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	if apiErr.StatusCode == 404 {
		return true
	}
	name := strings.ToLower(apiErr.Name)
	return apiErr.StatusCode == 400 && (name == "recordnotfound" || name == "notfound")
}

func (c *Client) resolveCommentTicketTarget(ctx context.Context, repoDID, rkey string, opts CommentOptions) (string, string, error) {
	rkey = strings.TrimSpace(rkey)
	ticketURI := strings.TrimSpace(opts.TicketURI)
	ticketCID := strings.TrimSpace(opts.TicketCID)
	if ticketURI == "" || ticketCID == "" {
		view, err := c.GetTicketView(ctx, ticketATURI(repoDID, rkey))
		if err != nil {
			return "", "", fmt.Errorf("resolve pull request ticket %s: %w", rkey, err)
		}
		ticketURI = strings.TrimSpace(view.Uri)
		ticketCID = strings.TrimSpace(view.Cid)
	}

	parsedURI, err := syntax.ParseATURI(ticketURI)
	if err != nil {
		return "", "", fmt.Errorf("invalid ticket URI %q: %w", ticketURI, err)
	}
	if parsedURI.Authority().String() != repoDID {
		return "", "", fmt.Errorf("ticket %q belongs to a different repository", ticketURI)
	}
	if parsedURI.Collection().String() != lex.CollectionTicket || parsedURI.RecordKey().String() == "" {
		return "", "", fmt.Errorf("ticket %q is not a valid %s record URI", ticketURI, lex.CollectionTicket)
	}
	if rkey != "" && parsedURI.RecordKey().String() != rkey {
		return "", "", fmt.Errorf("ticket %q does not match pull request %q", ticketURI, rkey)
	}
	if _, err := syntax.ParseCID(ticketCID); err != nil {
		return "", "", fmt.Errorf("ticket %q has invalid CID %q: %w", ticketURI, ticketCID, err)
	}
	return ticketURI, ticketCID, nil
}

func (c *Client) finishWrite(ctx context.Context, receipt knot.Receipt) []string {
	var warnings []string
	if c.attestations != nil && c.auth != nil && c.auth.Configured() {
		attestCtx, cancelAttest := context.WithTimeout(ctx, finishWriteTimeout)
		err := c.attestations.QueueAndSubmit(attestCtx, c.auth, c.auth.DID(), receipt.URI, receipt.CID, receipt.Change)
		cancelAttest()
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("saved %s (%s), attestation pending: %v", receipt.URI, receipt.CID, err))
		}
	}

	awaitCtx, cancelAwait := context.WithTimeout(ctx, finishWriteTimeout)
	err := c.AwaitRecord(awaitCtx, receipt.URI, receipt.CID)
	cancelAwait()
	if err != nil {
		warnings = append(warnings, fmt.Sprintf("saved %s, Bobbin indexing confirmation pending: %v", receipt.URI, err))
	}
	return warnings
}
