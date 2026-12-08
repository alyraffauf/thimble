package tangledclient

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	comatproto "github.com/bluesky-social/indigo/api/atproto"
	"github.com/bluesky-social/indigo/atproto/atclient"
	"github.com/bluesky-social/indigo/atproto/syntax"

	"github.com/alyraffauf/thimble/internal/atpauth"
	"github.com/alyraffauf/thimble/internal/atpref"
	"github.com/alyraffauf/thimble/internal/knot"
	"github.com/alyraffauf/thimble/internal/lex"
)

const (
	finishWriteTimeout    = 10 * time.Second
	reconcileWriteTimeout = 5 * time.Second
	reconcilePollInterval = 500 * time.Millisecond
)

// errReconcileMismatch reports that the record at the target rkey definitively
// holds different content than the write being reconciled.
var errReconcileMismatch = errors.New("record at rkey does not match submitted comment")

// ErrSummaryUpdateUnavailable indicates a definite non-committed failure to
// update an existing summary comment in place (such as missing putRecord OAuth
// scope, a deleted comment, or a 4xx knot rejection), making fallback to
// createRecord safe.
var ErrSummaryUpdateUnavailable = errors.New("in-place summary update unavailable")

// ErrWriteOutcomeAmbiguous indicates a knot write failed with a non-4xx error
// (or returned an unusable receipt) and follow-up reconciliation could not
// prove whether the record was committed. The knot may still commit it later.
// Callers must retry with the same CommentOptions.CreateRkey (never a new
// one); a retry that hits the committed record reconciles to success.
var ErrWriteOutcomeAmbiguous = errors.New("knot write outcome is ambiguous")

// CommentOptions optionally pins the resolved repository DID, target ticket
// strongRef, optional replyTo comment strongRef, optional caller-assigned rkey
// for idempotent createRecord, or optional existing comment rkey to update in
// place via com.atproto.repo.putRecord.
//
// When CommentOnPullRequest returns an error wrapping ErrWriteOutcomeAmbiguous,
// callers must retry with the same CreateRkey: a fresh rkey can publish a
// duplicate comment if the first write commits late.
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
func (c *Client) RetryPendingAttestations(ctx context.Context) (retried, remaining int, warnings []string, err error) {
	return c.RetryPendingAttestationsBatch(ctx, 0)
}

// RetryPendingAttestationsBatch replays up to maxItems (0 = unlimited) durably
// queued write attestations for the active bot account.
func (c *Client) RetryPendingAttestationsBatch(ctx context.Context, maxItems int) (retried, remaining int, warnings []string, err error) {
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

// CanUpdateComments reports whether the active auth session can edit comments
// in place via com.atproto.repo.putRecord. Pre-upgrade OAuth sessions lacking
// ScopePutRecord return false so callers can skip posting placeholder comments
// they would be unable to edit.
func (c *Client) CanUpdateComments(ctx context.Context) bool {
	if c.auth == nil {
		return false
	}
	hasScope, isOAuth, err := c.auth.OAuthSessionHasScope(ctx, atpauth.ScopePutRecord)
	if err == nil && isOAuth && !hasScope {
		return false
	}
	return true
}

type storedCommentValue struct {
	Subject *comatproto.RepoStrongRef `json:"subject"`
	ReplyTo *comatproto.RepoStrongRef `json:"replyTo"`
	Body    *struct {
		Text string `json:"text"`
	} `json:"body"`
	CreatedAt string `json:"createdAt"`
}

type commentKeyPlan struct {
	replyURI   string
	replyCID   string
	updateRkey string
	createRkey string
}

func (c *Client) prepareCommentKeys(ctx context.Context, opts CommentOptions) (commentKeyPlan, error) {
	plan := commentKeyPlan{
		replyURI:   strings.TrimSpace(opts.ReplyToURI),
		replyCID:   strings.TrimSpace(opts.ReplyToCID),
		updateRkey: strings.TrimSpace(opts.UpdateRkey),
		createRkey: strings.TrimSpace(opts.CreateRkey),
	}
	if (plan.replyURI != "" || plan.replyCID != "") && (plan.replyURI == "" || plan.replyCID == "") {
		return commentKeyPlan{}, errors.New("replyTo requires both ReplyToURI and ReplyToCID")
	}
	if plan.updateRkey != "" && plan.replyURI != "" {
		return commentKeyPlan{}, errors.New("cannot specify both ReplyToURI and UpdateRkey")
	}
	if plan.updateRkey != "" && plan.createRkey != "" {
		return commentKeyPlan{}, errors.New("cannot specify both CreateRkey and UpdateRkey")
	}
	if plan.updateRkey != "" {
		if _, err := syntax.ParseRecordKey(plan.updateRkey); err != nil {
			return commentKeyPlan{}, fmt.Errorf("invalid update comment rkey %q: %w", plan.updateRkey, err)
		}
		// Check putRecord OAuth grant before touching the knot so pre-upgrade
		// OAuth sessions degrade cleanly without failing or signing out.
		if hasScope, isOAuth, err := c.auth.OAuthSessionHasScope(ctx, atpauth.ScopePutRecord); err == nil && isOAuth && !hasScope {
			return commentKeyPlan{}, fmt.Errorf("%w: OAuth session lacks %s (run \"thimble auth login\" to enable in-place updates)", ErrSummaryUpdateUnavailable, atpauth.ScopePutRecord)
		}
		return plan, nil
	}

	if plan.createRkey == "" {
		rkey, err := NewRecordKey(c.now)
		if err != nil {
			return commentKeyPlan{}, fmt.Errorf("generate comment rkey: %w", err)
		}
		plan.createRkey = rkey
		return plan, nil
	}
	if _, err := syntax.ParseRecordKey(plan.createRkey); err != nil {
		return commentKeyPlan{}, fmt.Errorf("invalid create comment rkey %q: %w", plan.createRkey, err)
	}
	return plan, nil
}

func (c *Client) resolveVerifiedCommentKnot(ctx context.Context, repoRef, expectedRepoDID string) (RepoMeta, string, *knot.Client, error) {
	meta, err := c.resolveRepoRef(ctx, repoRef)
	if err != nil {
		return RepoMeta{}, "", nil, err
	}
	if wantDID := strings.TrimSpace(expectedRepoDID); wantDID != "" && meta.RepoDID != wantDID {
		return RepoMeta{}, "", nil, fmt.Errorf("resolved repository DID %q does not match pinned review target %q", meta.RepoDID, wantDID)
	}
	if meta.DeclarationURI == "" {
		return RepoMeta{}, "", nil, fmt.Errorf("repository %s is missing an owner declaration URI; refusing unverified write", meta.RepoDID)
	}
	if verifyErr := c.verifyRepositoryClaim(ctx, meta); verifyErr != nil {
		return RepoMeta{}, "", nil, verifyErr
	}

	// Resolve the authenticated write endpoint exclusively from the pinned
	// repository DID document's tangled_knot service (never AppView metadata).
	knotEndpoint, err := c.resolveRepoKnotWriteEndpoint(ctx, meta.RepoDID)
	if err != nil {
		return RepoMeta{}, "", nil, fmt.Errorf("resolve authoritative knot write endpoint for %s: %w", meta.RepoDID, err)
	}
	publicKnot, err := knot.NewPublic(knotEndpoint, c.knotOptions())
	if err != nil {
		return RepoMeta{}, "", nil, fmt.Errorf("configure knot client for %s: %w", knotEndpoint, err)
	}
	knotDesc, err := publicKnot.DescribeKnot(ctx)
	if err != nil {
		if errors.Is(err, knot.ErrDescribeNotSupported) {
			return RepoMeta{}, "", nil, fmt.Errorf("knot %s does not advertise %s: %w", knotEndpoint, knot.CapabilitySocialWrites, err)
		}
		return RepoMeta{}, "", nil, fmt.Errorf("probe origin knot capabilities: %w", err)
	}
	if !knotDesc.SupportsSocialWrites() {
		return RepoMeta{}, "", nil, fmt.Errorf("knot %s does not advertise %s", knotEndpoint, knot.CapabilitySocialWrites)
	}
	return meta, knotEndpoint, publicKnot, nil
}

type existingCommentState struct {
	subjectURI     string
	subjectCID     string
	createdAt      string
	swapRecord     string
	preservedReply *comatproto.RepoStrongRef
}

func loadExistingCommentForUpdate(
	ctx context.Context,
	publicKnot *knot.Client,
	repoDID, updateRkey, expectedSubjectURI, defaultCreatedAt string,
) (existingCommentState, error) {
	existing, err := publicKnot.GetRecord(ctx, repoDID, lex.CollectionComment, updateRkey)
	if err != nil {
		if isDefiniteHTTPClientError(err) {
			return existingCommentState{}, fmt.Errorf("%w: fetch existing comment %s: %w", ErrSummaryUpdateUnavailable, updateRkey, err)
		}
		return existingCommentState{}, fmt.Errorf("fetch existing comment %s: %w", updateRkey, err)
	}
	if _, err := syntax.ParseCID(existing.CID); err != nil {
		return existingCommentState{}, fmt.Errorf("%w: existing comment %s returned invalid CID %q: %w", ErrSummaryUpdateUnavailable, updateRkey, existing.CID, err)
	}
	var stored storedCommentValue
	if err := json.Unmarshal(existing.Value, &stored); err != nil {
		return existingCommentState{}, fmt.Errorf("%w: decode existing comment %s: %w", ErrSummaryUpdateUnavailable, updateRkey, err)
	}
	if stored.Subject == nil || strings.TrimSpace(stored.Subject.Uri) == "" || strings.TrimSpace(stored.Subject.Cid) == "" {
		return existingCommentState{}, fmt.Errorf("%w: existing comment %s is missing subject strongRef", ErrSummaryUpdateUnavailable, updateRkey)
	}
	if stored.Subject.Uri != expectedSubjectURI {
		return existingCommentState{}, fmt.Errorf("%w: existing comment %s targets %q, want %q", ErrSummaryUpdateUnavailable, updateRkey, stored.Subject.Uri, expectedSubjectURI)
	}
	if _, err := syntax.ParseCID(stored.Subject.Cid); err != nil {
		return existingCommentState{}, fmt.Errorf("%w: existing comment %s has invalid subject CID %q", ErrSummaryUpdateUnavailable, updateRkey, stored.Subject.Cid)
	}
	state := existingCommentState{
		subjectURI: stored.Subject.Uri,
		subjectCID: stored.Subject.Cid,
		createdAt:  defaultCreatedAt,
		swapRecord: existing.CID,
	}
	if stored.ReplyTo != nil && stored.ReplyTo.Uri != "" && stored.ReplyTo.Cid != "" {
		state.preservedReply = &comatproto.RepoStrongRef{
			LexiconTypeID: "com.atproto.repo.strongRef",
			Uri:           stored.ReplyTo.Uri,
			Cid:           stored.ReplyTo.Cid,
		}
	}
	if strings.TrimSpace(stored.CreatedAt) != "" {
		state.createdAt = strings.TrimSpace(stored.CreatedAt)
	}
	return state, nil
}

func resolveReplyStrongRef(
	ctx context.Context,
	publicKnot *knot.Client,
	repoDID, replyURI, replyCID string,
) (*comatproto.RepoStrongRef, []string, error) {
	parsedReply, err := atpref.ParseATURIWithCollection(replyURI, lex.CollectionComment)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid replyTo URI %q: %w", replyURI, err)
	}
	if parsedReply.Authority != repoDID {
		return nil, nil, fmt.Errorf("replyTo %q belongs to a different repository", replyURI)
	}
	if _, err := syntax.ParseCID(replyCID); err != nil {
		return nil, nil, fmt.Errorf("replyTo %q has invalid CID %q: %w", replyURI, replyCID, err)
	}
	if parentRec, gerr := publicKnot.GetRecord(ctx, repoDID, lex.CollectionComment, parsedReply.RKey); gerr == nil {
		if _, cerr := syntax.ParseCID(parentRec.CID); cerr == nil {
			replyCID = parentRec.CID
		}
	} else if isHTTPNotFound(gerr) {
		warning := fmt.Sprintf("reply target %s no longer exists; posted unthreaded reply", replyURI)
		return nil, []string{warning}, nil
	}
	return &comatproto.RepoStrongRef{
		LexiconTypeID: "com.atproto.repo.strongRef",
		Uri:           replyURI,
		Cid:           replyCID,
	}, nil, nil
}

type commentWriteSubmission struct {
	procedure  string
	targetRkey string
	swapRecord string
	subjectURI string
	body       string
	isUpdate   bool
	input      map[string]any
}

func (c *Client) executeCommentWrite(
	ctx context.Context,
	authedKnot, publicKnot *knot.Client,
	knotEndpoint, actorDID, repoDID string,
	sub commentWriteSubmission,
	preWriteWarning []string,
) (*CreatedRecordResult, error) {
	var receipt knot.Receipt
	writeErr := authedKnot.Procedure(ctx, sub.procedure, sub.input, &receipt)
	if !sub.isUpdate && isKnotMintsRkeyRejection(writeErr) {
		// This knot refuses caller-assigned comment rkeys (definite 400, so
		// nothing was committed). Resend without one and adopt the rkey the
		// knot minted. Without a known rkey an ambiguous outcome cannot be
		// reconciled, so it is reported as ambiguous rather than retried.
		return c.createCommentWithKnotRkey(ctx, authedKnot, knotEndpoint, actorDID, repoDID, sub.input, preWriteWarning)
	}

	reconcile := func() (knot.Receipt, error) {
		return c.reconcileCommentWrite(ctx, publicKnot, repoDID, sub.targetRkey, sub.subjectURI, sub.body, sub.swapRecord)
	}
	confirmed, err := confirmCommentReceipt(receipt, writeErr, repoDID, knotEndpoint, sub, reconcile)
	if err != nil {
		return nil, err
	}

	warnings := slices.Concat(preWriteWarning, c.finishWrite(ctx, actorDID, confirmed))
	return &CreatedRecordResult{
		URI:      confirmed.URI,
		CID:      confirmed.CID,
		Rkey:     sub.targetRkey,
		Updated:  sub.isUpdate,
		Warnings: warnings,
	}, nil
}

func confirmCommentReceipt(
	receipt knot.Receipt,
	writeErr error,
	repoDID, knotEndpoint string,
	sub commentWriteSubmission,
	reconcile func() (knot.Receipt, error),
) (knot.Receipt, error) {
	switch {
	case writeErr == nil:
		if verr := knot.ValidateReceipt(receipt, repoDID, lex.CollectionComment, sub.targetRkey); verr != nil {
			// A 2xx with an unusable receipt may still have committed. Attest
			// only what the origin knot confirms.
			reconciled, rerr := reconcile()
			if rerr != nil {
				return knot.Receipt{}, fmt.Errorf("%w: knot %s returned invalid %s receipt: %w (reconcile: %s)", ErrWriteOutcomeAmbiguous, knotEndpoint, sub.procedure, verr, rerr.Error())
			}
			if reconciled.URI == receipt.URI {
				reconciled.Change = receipt.Change
			}
			return reconciled, nil
		}
		return receipt, nil

	case isWriteConflict(writeErr):
		// A conflict on our caller-assigned rkey (or swap CID) usually means an
		// earlier ambiguous attempt committed; confirm before declaring failure.
		reconciled, rerr := reconcile()
		switch {
		case rerr == nil:
			return reconciled, nil
		case errors.Is(rerr, errReconcileMismatch):
			return knot.Receipt{}, formatDefiniteWriteError(sub.isUpdate, knotEndpoint, sub.procedure, writeErr)
		default:
			return knot.Receipt{}, fmt.Errorf("%w: post PR comment to knot %s (%s): %w (reconcile: %s)", ErrWriteOutcomeAmbiguous, knotEndpoint, sub.procedure, writeErr, rerr.Error())
		}

	case isDefiniteHTTPClientError(writeErr):
		return knot.Receipt{}, formatDefiniteWriteError(sub.isUpdate, knotEndpoint, sub.procedure, writeErr)

	default:
		// Ambiguous outcome (timeout, network error, 5xx, or receipt decode
		// failure): the knot may commit now or later, so only a confirmed
		// matching record resolves it.
		reconciled, rerr := reconcile()
		if rerr != nil {
			return knot.Receipt{}, fmt.Errorf("%w: post PR comment to knot %s (%s): %w (reconcile: %s)", ErrWriteOutcomeAmbiguous, knotEndpoint, sub.procedure, writeErr, rerr.Error())
		}
		return reconciled, nil
	}
}

func formatDefiniteWriteError(isUpdate bool, knotEndpoint, procedure string, writeErr error) error {
	if isUpdate {
		return fmt.Errorf("%w: post PR comment to knot %s (%s): %w", ErrSummaryUpdateUnavailable, knotEndpoint, procedure, writeErr)
	}
	return fmt.Errorf("post PR comment to knot %s (%s): %w", knotEndpoint, procedure, writeErr)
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

	keys, err := c.prepareCommentKeys(ctx, opts)
	if err != nil {
		return nil, err
	}

	meta, knotEndpoint, publicKnot, err := c.resolveVerifiedCommentKnot(ctx, repoRef, opts.ExpectedRepoDID)
	if err != nil {
		return nil, err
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
	if keys.updateRkey != "" {
		state, loadErr := loadExistingCommentForUpdate(ctx, publicKnot, meta.RepoDID, keys.updateRkey, subjectURI, createdAt)
		if loadErr != nil {
			return nil, loadErr
		}
		subjectURI = state.subjectURI
		subjectCID = state.subjectCID
		createdAt = state.createdAt
		swapRecord = state.swapRecord
		preservedReply = state.preservedReply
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
	} else if keys.replyURI != "" {
		replyRef, warnings, replyErr := resolveReplyStrongRef(ctx, publicKnot, meta.RepoDID, keys.replyURI, keys.replyCID)
		if replyErr != nil {
			return nil, replyErr
		}
		preWriteWarning = append(preWriteWarning, warnings...)
		if replyRef != nil {
			record["replyTo"] = replyRef
		}
	}

	encodedRecord, err := json.Marshal(record)
	if err != nil {
		return nil, fmt.Errorf("encode comment record: %w", err)
	}
	if valErr := c.validator.ValidateJSON(lex.CollectionComment, encodedRecord); valErr != nil {
		return nil, fmt.Errorf("validate comment record: %w", valErr)
	}

	sub := commentWriteSubmission{
		procedure:  "com.atproto.repo.createRecord",
		targetRkey: keys.createRkey,
		swapRecord: swapRecord,
		subjectURI: subjectURI,
		body:       body,
		isUpdate:   keys.updateRkey != "",
		input: map[string]any{
			"repo":       meta.RepoDID,
			"collection": lex.CollectionComment,
			"rkey":       keys.createRkey,
			"record":     record,
		},
	}
	if sub.isUpdate {
		sub.procedure = "com.atproto.repo.putRecord"
		sub.targetRkey = keys.updateRkey
		sub.input["rkey"] = keys.updateRkey
		sub.input["swapRecord"] = swapRecord
	}

	serviceToken, err := c.auth.GetServiceAuth(ctx, meta.RepoDID, sub.procedure)
	if err != nil {
		if sub.isUpdate && isDefiniteHTTPClientError(err) {
			return nil, fmt.Errorf("%w: authorize %s: %w", ErrSummaryUpdateUnavailable, sub.procedure, err)
		}
		return nil, fmt.Errorf("authorize %s; renew OAuth grants with thimble auth login if needed: %w", sub.procedure, err)
	}

	authedKnot, err := knot.New(knotEndpoint, serviceToken, c.knotOptions())
	if err != nil {
		return nil, fmt.Errorf("configure authenticated knot client for %s: %w", knotEndpoint, err)
	}

	return c.executeCommentWrite(ctx, authedKnot, publicKnot, knotEndpoint, actorDID.String(), meta.RepoDID, sub, preWriteWarning)
}

// reconcileCommentWrite polls the origin knot for targetRkey (bounded by
// c.reconcileTimeout, independent of ctx cancellation) after an ambiguous or
// conflicting createRecord/putRecord. It returns the confirmed receipt when the
// record holds the submitted subject and body. A missing record, or one still
// at swapRecord's CID, keeps the outcome ambiguous because the knot may commit
// later; the returned error then describes the last observation. A record with
// different content returns an error wrapping errReconcileMismatch.
func (c *Client) reconcileCommentWrite(
	ctx context.Context,
	publicKnot *knot.Client,
	repoDID, rkey, subjectURI, body, swapRecord string,
) (knot.Receipt, error) {
	timeout := cmp.Or(c.reconcileTimeout, reconcileWriteTimeout)
	poll := cmp.Or(c.reconcilePoll, reconcilePollInterval)
	reconcileCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()

	for {
		receipt, done, err := checkCommentCommitted(reconcileCtx, publicKnot, repoDID, rkey, subjectURI, body, swapRecord)
		if done {
			return receipt, err
		}
		timer := time.NewTimer(poll)
		select {
		case <-reconcileCtx.Done():
			timer.Stop()
			return knot.Receipt{}, fmt.Errorf("write not confirmed within %s: %w", timeout, err)
		case <-timer.C:
		}
	}
}

// checkCommentCommitted performs one reconciliation read. done reports a
// definitive answer: (receipt, true, nil) when the write is visible, or
// (zero, true, errReconcileMismatch) when other content occupies the rkey.
func checkCommentCommitted(
	ctx context.Context,
	publicKnot *knot.Client,
	repoDID, rkey, subjectURI, body, swapRecord string,
) (knot.Receipt, bool, error) {
	existing, err := publicKnot.GetRecord(ctx, repoDID, lex.CollectionComment, rkey)
	if err != nil {
		if isHTTPNotFound(err) {
			return knot.Receipt{}, false, fmt.Errorf("record %s not found yet: %w", rkey, err)
		}
		return knot.Receipt{}, false, err
	}
	if _, err := syntax.ParseCID(existing.CID); err != nil {
		return knot.Receipt{}, false, fmt.Errorf("reconciled record has invalid CID %q: %w", existing.CID, err)
	}
	var stored storedCommentValue
	if err := json.Unmarshal(existing.Value, &stored); err != nil {
		return knot.Receipt{}, false, fmt.Errorf("decode reconciled record: %w", err)
	}
	if stored.Subject != nil && stored.Subject.Uri == subjectURI && stored.Body != nil && stored.Body.Text == body {
		return knot.Receipt{URI: existing.URI, CID: existing.CID}, true, nil
	}
	if swapRecord != "" && existing.CID == swapRecord {
		return knot.Receipt{}, false, fmt.Errorf("record %s still at previous version %s", rkey, swapRecord)
	}
	return knot.Receipt{}, true, errReconcileMismatch
}

// isWriteConflict reports whether err is a knot rejection that an earlier
// committed attempt at the same rkey would cause (409, or 400 with
// RecordAlreadyExists / InvalidSwap).
func isWriteConflict(err error) bool {
	var apiErr *atclient.APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	if apiErr.StatusCode == http.StatusConflict {
		return true
	}
	if apiErr.StatusCode != http.StatusBadRequest {
		return false
	}
	switch strings.ToLower(apiErr.Name) {
	case "recordalreadyexists", "invalidswap":
		return true
	}
	return false
}

// isKnotMintsRkeyRejection reports whether err is a knot's definite refusal of
// a caller-assigned rkey on createRecord (newer knots mint comment rkeys
// themselves and reject an explicit one with 400 InvalidRequest).
func isKnotMintsRkeyRejection(err error) bool {
	var apiErr *atclient.APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadRequest {
		return false
	}
	msg := strings.ToLower(apiErr.Message)
	return strings.Contains(msg, "mints the record key") || strings.Contains(msg, "leave rkey out")
}

// createCommentWithKnotRkey creates a comment without a caller-assigned rkey
// and returns the receipt for the rkey the knot minted.
func (c *Client) createCommentWithKnotRkey(
	ctx context.Context,
	authedKnot *knot.Client,
	knotEndpoint, actorDID, repoDID string,
	input map[string]any,
	preWriteWarning []string,
) (*CreatedRecordResult, error) {
	const procedure = "com.atproto.repo.createRecord"
	minted := make(map[string]any, len(input))
	for k, v := range input {
		if k != "rkey" {
			minted[k] = v
		}
	}
	var receipt knot.Receipt
	if err := authedKnot.Procedure(ctx, procedure, minted, &receipt); err != nil {
		if isDefiniteHTTPClientError(err) {
			return nil, fmt.Errorf("post PR comment to knot %s (%s): %w", knotEndpoint, procedure, err)
		}
		return nil, fmt.Errorf("%w: post PR comment to knot %s (%s, knot-assigned rkey): %w", ErrWriteOutcomeAmbiguous, knotEndpoint, procedure, err)
	}
	if err := knot.ValidateReceipt(receipt, repoDID, lex.CollectionComment, ""); err != nil {
		return nil, fmt.Errorf("%w: knot %s returned invalid %s receipt: %w", ErrWriteOutcomeAmbiguous, knotEndpoint, procedure, err)
	}
	parsed, err := atpref.ParseATURIWithCollection(receipt.URI, lex.CollectionComment)
	if err != nil {
		return nil, fmt.Errorf("%w: knot %s returned unparseable receipt URI %q: %w", ErrWriteOutcomeAmbiguous, knotEndpoint, receipt.URI, err)
	}
	warnings := slices.Concat(preWriteWarning, c.finishWrite(ctx, actorDID, receipt))
	return &CreatedRecordResult{
		URI:      receipt.URI,
		CID:      receipt.CID,
		Rkey:     parsed.RKey,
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
	if apiErr.StatusCode == http.StatusNotFound {
		return true
	}
	name := strings.ToLower(apiErr.Name)
	return apiErr.StatusCode == http.StatusBadRequest && (name == "recordnotfound" || name == "notfound")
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
		switch {
		case err == nil:
		case errors.Is(err, ErrAttestationQueued):
			warnings = append(warnings, fmt.Sprintf("saved %s (%s), attestation queued for retry: %v", receipt.URI, receipt.CID, err))
		default:
			warnings = append(warnings, fmt.Sprintf("saved %s (%s), attestation failed and was NOT queued for retry: %v", receipt.URI, receipt.CID, err))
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
