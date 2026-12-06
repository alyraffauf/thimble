package tangledclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/alyraffauf/thimble/internal/atpauth"
	"github.com/alyraffauf/thimble/internal/atpref"
	"github.com/alyraffauf/thimble/internal/knot"
	"github.com/alyraffauf/thimble/internal/lex"
	comatproto "github.com/bluesky-social/indigo/api/atproto"
	"github.com/bluesky-social/indigo/atproto/atclient"
	"github.com/bluesky-social/indigo/atproto/syntax"
)

const (
	finishWriteTimeout    = 10 * time.Second
	reconcileWriteTimeout = 5 * time.Second
)

// ErrSummaryUpdateUnavailable indicates a definite non-committed failure to
// update an existing summary comment in place (such as missing putRecord OAuth
// scope, a deleted comment, or a 4xx knot rejection), making fallback to
// createRecord safe.
var ErrSummaryUpdateUnavailable = errors.New("in-place summary update unavailable")

// ErrWriteOutcomeAmbiguous indicates a knot write failed with a non-4xx error
// and follow-up reconciliation could not prove whether the record was committed.
// Callers must not blindly retry with a new record key.
var ErrWriteOutcomeAmbiguous = errors.New("knot write outcome is ambiguous")

// CommentOptions optionally pins the resolved repository DID, target ticket
// strongRef, optional replyTo comment strongRef, optional caller-assigned rkey
// for idempotent createRecord, or optional existing comment rkey to update in
// place via com.atproto.repo.putRecord.
type CommentOptions struct {
	ExpectedRepoDID string
	TicketURI       string
	TicketCID       string
	ReplyToURI      string
	ReplyToCID      string
	CreateRkey      string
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

// ListPendingAttestations returns any durably queued write attestations for
// the active bot account.
func (c *Client) ListPendingAttestations(ctx context.Context) (items []AttestationEntry, warnings []string, err error) {
	if c.attestations == nil || c.auth == nil {
		return nil, nil, nil
	}
	did, err := c.auth.CurrentDID(ctx)
	if err != nil {
		if errors.Is(err, atpauth.ErrNotConfigured) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	return c.attestations.Pending(did.String())
}

// RetryPendingAttestations replays any durably queued write attestations for
// the active bot account.
func (c *Client) RetryPendingAttestations(ctx context.Context) (retried int, remaining int, warnings []string, err error) {
	return c.RetryPendingAttestationsBatch(ctx, 0)
}

// RetryPendingAttestationsBatch replays up to maxItems (0 = unlimited) durably
// queued write attestations for the active bot account.
func (c *Client) RetryPendingAttestationsBatch(ctx context.Context, maxItems int) (retried int, remaining int, warnings []string, err error) {
	if c.attestations == nil || c.auth == nil {
		return 0, 0, nil, nil
	}
	did, err := c.auth.CurrentDID(ctx)
	if err != nil {
		if errors.Is(err, atpauth.ErrNotConfigured) {
			return 0, 0, nil, nil
		}
		return 0, 0, nil, err
	}
	return c.attestations.RetryPendingBatch(ctx, c.auth, did.String(), maxItems)
}

type storedCommentValue struct {
	Subject *comatproto.RepoStrongRef `json:"subject"`
	ReplyTo *comatproto.RepoStrongRef `json:"replyTo"`
	Body    *struct {
		Text string `json:"text"`
	} `json:"body"`
	CreatedAt string `json:"createdAt"`
}

// CommentOnPullRequest posts (or updates in place when opts.UpdateRkey is set)
// an authenticated org.tangled.feed.comment record targeting pull request
// ticket rkey in repoRef.
func (c *Client) CommentOnPullRequest(ctx context.Context, repoRef, rkey, body string, opts CommentOptions) (*CreatedRecordResult, error) {
	if strings.TrimSpace(body) == "" {
		return nil, errors.New("comment body must not be empty")
	}
	if c.auth == nil {
		return nil, atpauth.ErrNotConfigured
	}
	actorDID, err := c.auth.CurrentDID(ctx)
	if err != nil {
		return nil, err
	}

	replyURI := strings.TrimSpace(opts.ReplyToURI)
	replyCID := strings.TrimSpace(opts.ReplyToCID)
	updateRkey := strings.TrimSpace(opts.UpdateRkey)
	createRkey := strings.TrimSpace(opts.CreateRkey)
	if (replyURI != "" || replyCID != "") && (replyURI == "" || replyCID == "") {
		return nil, errors.New("replyTo requires both ReplyToURI and ReplyToCID")
	}
	if updateRkey != "" && replyURI != "" {
		return nil, errors.New("cannot specify both ReplyToURI and UpdateRkey")
	}
	if updateRkey != "" && createRkey != "" {
		return nil, errors.New("cannot specify both CreateRkey and UpdateRkey")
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
	} else {
		if createRkey == "" {
			createRkey, err = NewRecordKey(c.now)
			if err != nil {
				return nil, fmt.Errorf("generate comment rkey: %w", err)
			}
		} else if _, err := syntax.ParseRecordKey(createRkey); err != nil {
			return nil, fmt.Errorf("invalid create comment rkey %q: %w", createRkey, err)
		}
	}

	meta, err := c.resolveRepoRef(ctx, repoRef)
	if err != nil {
		return nil, err
	}
	if wantDID := strings.TrimSpace(opts.ExpectedRepoDID); wantDID != "" && meta.RepoDID != wantDID {
		return nil, fmt.Errorf("resolved repository DID %q does not match pinned review target %q", meta.RepoDID, wantDID)
	}
	if meta.DeclarationURI == "" {
		return nil, fmt.Errorf("repository %s is missing an owner declaration URI; refusing unverified write", meta.RepoDID)
	}
	if err := c.verifyRepositoryClaim(ctx, meta); err != nil {
		return nil, err
	}

	// Resolve the authenticated write endpoint exclusively from the pinned
	// repository DID document's tangled_knot service (never AppView metadata).
	knotEndpoint, err := c.resolveRepoKnotWriteEndpoint(ctx, meta.RepoDID)
	if err != nil {
		return nil, fmt.Errorf("resolve authoritative knot write endpoint for %s: %w", meta.RepoDID, err)
	}
	publicKnot, err := knot.NewPublic(knotEndpoint, c.knotOptions())
	if err != nil {
		return nil, fmt.Errorf("configure knot client for %s: %w", knotEndpoint, err)
	}
	knotDesc, err := publicKnot.DescribeKnot(ctx)
	if err != nil {
		if errors.Is(err, knot.ErrDescribeNotSupported) {
			return nil, fmt.Errorf("knot %s does not advertise %s: %w", knotEndpoint, knot.CapabilitySocialWrites, err)
		}
		return nil, fmt.Errorf("probe origin knot capabilities: %w", err)
	}
	if !knotDesc.SupportsSocialWrites() {
		return nil, fmt.Errorf("knot %s does not advertise %s", knotEndpoint, knot.CapabilitySocialWrites)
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
		parsedReply, err := atpref.ParseATURIWithCollection(replyURI, lex.CollectionComment)
		if err != nil {
			return nil, fmt.Errorf("invalid replyTo URI %q: %w", replyURI, err)
		}
		if parsedReply.Authority != meta.RepoDID {
			return nil, fmt.Errorf("replyTo %q belongs to a different repository", replyURI)
		}
		if _, err := syntax.ParseCID(replyCID); err != nil {
			return nil, fmt.Errorf("replyTo %q has invalid CID %q: %w", replyURI, replyCID, err)
		}
		attachReply := true
		if parentRec, gerr := publicKnot.GetRecord(ctx, meta.RepoDID, lex.CollectionComment, parsedReply.RKey); gerr == nil {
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
	if err := c.validator.ValidateJSON(lex.CollectionComment, encodedRecord); err != nil {
		return nil, fmt.Errorf("validate comment record: %w", err)
	}

	procedure := "com.atproto.repo.createRecord"
	targetRkey := createRkey
	input := map[string]any{
		"repo":       meta.RepoDID,
		"collection": lex.CollectionComment,
		"rkey":       createRkey,
		"record":     record,
	}
	if updateRkey != "" {
		procedure = "com.atproto.repo.putRecord"
		targetRkey = updateRkey
		input["rkey"] = updateRkey
		input["swapRecord"] = swapRecord
	}

	serviceToken, err := c.auth.GetServiceAuth(ctx, meta.RepoDID, procedure)
	if err != nil {
		if updateRkey != "" && isDefiniteHTTPClientError(err) {
			return nil, fmt.Errorf("%w: authorize %s: %w", ErrSummaryUpdateUnavailable, procedure, err)
		}
		return nil, fmt.Errorf("authorize %s; renew OAuth grants with thimble auth login if needed: %w", procedure, err)
	}

	authedKnot, err := knot.New(knotEndpoint, serviceToken, c.knotOptions())
	if err != nil {
		return nil, fmt.Errorf("configure authenticated knot client for %s: %w", knotEndpoint, err)
	}

	var receipt knot.Receipt
	if err := authedKnot.Procedure(ctx, procedure, input, &receipt); err != nil {
		if isDefiniteHTTPClientError(err) {
			if updateRkey != "" {
				return nil, fmt.Errorf("%w: post PR comment to knot %s (%s): %w", ErrSummaryUpdateUnavailable, knotEndpoint, procedure, err)
			}
			return nil, fmt.Errorf("post PR comment to knot %s (%s): %w", knotEndpoint, procedure, err)
		}
		// Ambiguous outcome (timeout, network error, 5xx, or receipt decode
		// failure): reconcile against the origin knot using our stable rkey
		// before returning so callers never create a duplicate comment.
		reconciled, confirmed, rerr := reconcileCommentWrite(ctx, publicKnot, meta.RepoDID, targetRkey, subjectURI, body, swapRecord)
		if confirmed {
			receipt = reconciled
		} else if rerr != nil {
			return nil, fmt.Errorf("%w: post PR comment to knot %s (%s): %w (reconcile: %v)", ErrWriteOutcomeAmbiguous, knotEndpoint, procedure, err, rerr)
		} else {
			return nil, fmt.Errorf("post PR comment to knot %s (%s): %w", knotEndpoint, procedure, err)
		}
	}

	if err := knot.ValidateReceipt(receipt, meta.RepoDID, lex.CollectionComment, targetRkey); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrWriteOutcomeAmbiguous, err)
	}

	warnings := append(preWriteWarning, c.finishWrite(ctx, actorDID.String(), receipt)...)
	return &CreatedRecordResult{
		URI:      receipt.URI,
		CID:      receipt.CID,
		Rkey:     targetRkey,
		Updated:  updateRkey != "",
		Warnings: warnings,
	}, nil
}

// reconcileCommentWrite checks the origin knot for targetRkey after an
// ambiguous createRecord/putRecord error.
// Returns (receipt, true, nil) if the exact write is confirmed committed,
// (zero, false, nil) if confirmed NOT committed, or (zero, false, err) if
// outcome remains ambiguous.
func reconcileCommentWrite(
	ctx context.Context,
	publicKnot *knot.Client,
	repoDID, rkey, subjectURI, body, swapRecord string,
) (knot.Receipt, bool, error) {
	reconcileCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), reconcileWriteTimeout)
	defer cancel()

	existing, err := publicKnot.GetRecord(reconcileCtx, repoDID, lex.CollectionComment, rkey)
	if err != nil {
		if isHTTPNotFound(err) {
			if swapRecord == "" {
				return knot.Receipt{}, false, nil
			}
			return knot.Receipt{}, false, err
		}
		return knot.Receipt{}, false, err
	}
	if _, err := syntax.ParseCID(existing.CID); err != nil {
		return knot.Receipt{}, false, fmt.Errorf("reconciled record has invalid CID %q: %w", existing.CID, err)
	}
	if swapRecord != "" && existing.CID == swapRecord {
		// putRecord left the previous CID untouched: confirmed not committed.
		return knot.Receipt{}, false, nil
	}
	var stored storedCommentValue
	if err := json.Unmarshal(existing.Value, &stored); err != nil {
		return knot.Receipt{}, false, fmt.Errorf("decode reconciled record: %w", err)
	}
	if stored.Subject != nil && stored.Subject.Uri == subjectURI && stored.Body != nil && stored.Body.Text == body {
		return knot.Receipt{
			URI: existing.URI,
			CID: existing.CID,
		}, true, nil
	}
	return knot.Receipt{}, false, errors.New("record at rkey does not match submitted comment")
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

	parsedURI, err := atpref.ParseATURIWithCollection(ticketURI, lex.CollectionTicket)
	if err != nil {
		return "", "", fmt.Errorf("invalid ticket URI %q: %w", ticketURI, err)
	}
	if parsedURI.Authority != repoDID {
		return "", "", fmt.Errorf("ticket %q belongs to a different repository", ticketURI)
	}
	if rkey != "" && parsedURI.RKey != rkey {
		return "", "", fmt.Errorf("ticket %q does not match pull request %q", ticketURI, rkey)
	}
	if _, err := syntax.ParseCID(ticketCID); err != nil {
		return "", "", fmt.Errorf("ticket %q has invalid CID %q: %w", ticketURI, ticketCID, err)
	}
	return ticketURI, ticketCID, nil
}

func (c *Client) finishWrite(ctx context.Context, actorDID string, receipt knot.Receipt) []string {
	var warnings []string
	if c.attestations != nil && c.auth != nil && actorDID != "" {
		attestCtx, cancelAttest := context.WithTimeout(ctx, finishWriteTimeout)
		err := c.attestations.QueueAndSubmit(attestCtx, c.auth, actorDID, receipt.URI, receipt.CID, receipt.Change)
		cancelAttest()
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("saved %s (%s), attestation pending: %v", receipt.URI, receipt.CID, err))
		}
	}

	awaitCtx, cancelAwait := context.WithTimeout(ctx, finishWriteTimeout)
	err := c.awaitRecord(awaitCtx, receipt.URI, receipt.CID)
	cancelAwait()
	if err != nil {
		warnings = append(warnings, fmt.Sprintf("saved %s, Bobbin indexing confirmation pending: %v", receipt.URI, err))
	}
	return warnings
}
