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
	"github.com/bluesky-social/indigo/atproto/syntax"
)

const finishWriteTimeout = 10 * time.Second

// CommentOptions optionally pins the resolved repository DID and target patch
// strongRef so review comments always attach to the exact PR round reviewed.
type CommentOptions struct {
	ExpectedRepoDID string
	PatchURI        string
	PatchCID        string
}

// CreatedRecordResult describes a record created on a Tangled repository knot.
type CreatedRecordResult struct {
	URI      string   `json:"uri"`
	CID      string   `json:"cid"`
	Rkey     string   `json:"rkey"`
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

// CommentOnPullRequest posts an authenticated org.tangled.feed.comment record
// targeting the reviewed patch round (or latest patch round) of pull request
// rkey in repoRef.
func (c *Client) CommentOnPullRequest(ctx context.Context, repoRef, rkey, body string, opts CommentOptions) (*CreatedRecordResult, error) {
	if strings.TrimSpace(body) == "" {
		return nil, errors.New("comment body must not be empty")
	}
	if c.auth == nil || !c.auth.Configured() {
		return nil, atpauth.ErrNotConfigured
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

	knotDesc, err := knot.NewPublic(meta.KnotHost, c.httpClient).DescribeKnot(ctx)
	if err != nil {
		return nil, fmt.Errorf("probe origin knot capabilities: %w", err)
	}
	if !knotDesc.SupportsSocialWrites() {
		return nil, fmt.Errorf("knot %s does not advertise %s", meta.KnotHost, knot.CapabilitySocialWrites)
	}

	subjectURI, subjectCID, err := c.resolveCommentPatchTarget(ctx, meta.RepoDID, rkey, opts)
	if err != nil {
		return nil, err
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
		"createdAt": c.now().UTC().Format(time.RFC3339),
	}
	encodedRecord, err := json.Marshal(record)
	if err != nil {
		return nil, fmt.Errorf("encode comment record: %w", err)
	}
	if _, err := c.validator.DecodeJSON(lex.CollectionComment, encodedRecord); err != nil {
		return nil, fmt.Errorf("validate comment record: %w", err)
	}

	serviceToken, err := c.auth.GetServiceAuth(ctx, meta.RepoDID, "com.atproto.repo.createRecord")
	if err != nil {
		return nil, fmt.Errorf("authorize com.atproto.repo.createRecord; renew OAuth grants with thimble auth login if needed: %w", err)
	}

	var receipt knot.Receipt
	input := map[string]any{
		"repo":       meta.RepoDID,
		"collection": lex.CollectionComment,
		"record":     record,
	}
	if err := knot.New(meta.KnotHost, serviceToken, c.httpClient).Procedure(ctx, "com.atproto.repo.createRecord", input, &receipt); err != nil {
		return nil, fmt.Errorf("post PR comment to knot %s: %w", meta.KnotHost, err)
	}
	if err := knot.ValidateReceipt(receipt, meta.RepoDID, lex.CollectionComment); err != nil {
		return nil, err
	}

	warnings := c.finishWrite(ctx, receipt)
	parsedReceipt, _ := syntax.ParseATURI(receipt.URI)
	return &CreatedRecordResult{
		URI:      receipt.URI,
		CID:      receipt.CID,
		Rkey:     parsedReceipt.RecordKey().String(),
		Warnings: warnings,
	}, nil
}

func (c *Client) resolveCommentPatchTarget(ctx context.Context, repoDID, rkey string, opts CommentOptions) (string, string, error) {
	patchURI := strings.TrimSpace(opts.PatchURI)
	patchCID := strings.TrimSpace(opts.PatchCID)
	if patchURI == "" || patchCID == "" {
		ticketURI := ticketATURI(repoDID, rkey)
		patches, err := c.ListPatches(ctx, ticketURI, 20)
		if err != nil {
			return "", "", err
		}
		if len(patches) == 0 {
			return "", "", fmt.Errorf("pull request %s has no patch rounds", rkey)
		}
		latest := patches[0]
		if latest.Patch != nil && latest.Patch.Ticket != "" && latest.Patch.Ticket != strings.TrimSpace(rkey) {
			return "", "", fmt.Errorf("patch %q belongs to ticket %q, not %q", latest.URI, latest.Patch.Ticket, rkey)
		}
		patchURI = latest.URI
		patchCID = latest.CID
	}

	parsedPatchURI, err := syntax.ParseATURI(patchURI)
	if err != nil {
		return "", "", fmt.Errorf("invalid patch URI %q: %w", patchURI, err)
	}
	if parsedPatchURI.Authority().String() != repoDID {
		return "", "", fmt.Errorf("patch %q belongs to a different repository", patchURI)
	}
	if parsedPatchURI.Collection().String() != lex.CollectionPatch || parsedPatchURI.RecordKey().String() == "" {
		return "", "", fmt.Errorf("patch %q is not a valid %s record URI", patchURI, lex.CollectionPatch)
	}
	if _, err := syntax.ParseCID(patchCID); err != nil {
		return "", "", fmt.Errorf("patch %q has invalid CID %q: %w", patchURI, patchCID, err)
	}
	return patchURI, patchCID, nil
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
