package tangledclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/alyraffauf/thimble/internal/atpref"
	"github.com/alyraffauf/thimble/internal/lex"
	"github.com/alyraffauf/thimble/internal/lex/tangled"
	"github.com/alyraffauf/thimble/internal/xrpcclient"
	"github.com/bluesky-social/indigo/atproto/atclient"
	"github.com/bluesky-social/indigo/atproto/syntax"
)

const (
	maxFormatPatchBytes        = 100 << 20
	maxCollaboratorScanPages   = 20
	collaboratorScanPageSize   = 100
	defaultDiffPreviewMaxBytes = 256 << 10
)

// ErrRecordNotFound indicates a requested ATProto record does not exist.
var ErrRecordNotFound = errors.New("record not found")

// ErrRecordURIMismatch indicates a server answered a record lookup with a
// record whose AT-URI differs from the one requested.
var ErrRecordURIMismatch = errors.New("returned record URI does not match request")

// PatchList holds a page of patch rounds along with server pagination metadata.
type PatchList struct {
	Items    []PatchInfo
	Total    int
	HasTotal bool
	Cursor   string
}

// GetTicketView fetches the full Bobbin view for a ticket/PR AT-URI, including
// the original ticket author and repository owner.
func (c *Client) GetTicketView(ctx context.Context, ticketURI string) (*tangled.TrackDefs_TicketViewDetailed, error) {
	out, err := tangled.TrackGetTicketView(ctx, c.apiClient, ticketURI)
	if err != nil {
		if isHTTPNotFound(err) {
			return nil, fmt.Errorf("%w: %s", ErrRecordNotFound, ticketURI)
		}
		return nil, fmt.Errorf("getTicketView %q: %w", ticketURI, err)
	}
	return out, nil
}

// ListPatches returns one page of patch rounds attached to ticketURI ordered
// newest-first, along with server Total/Cursor metadata when provided.
// Items whose decoded value is not a *tangled.ReviewPatch with non-empty base
// and head OIDs are skipped.
func (c *Client) ListPatches(ctx context.Context, ticketURI string, limit int64) (*PatchList, error) {
	if limit <= 0 {
		limit = 20
	}
	out, err := tangled.TempReviewListPatches(ctx, c.apiClient, "", limit, 0, "desc", ticketURI)
	if err != nil {
		return nil, fmt.Errorf("listPatches %q: %w", ticketURI, err)
	}

	patches := make([]PatchInfo, 0, len(out.Items))
	for _, item := range out.Items {
		if item == nil || item.Value == nil {
			continue
		}
		patch, ok := item.Value.Val.(*tangled.ReviewPatch)
		if !ok || patch == nil {
			continue
		}
		if patch.Base == nil || patch.Base.Oid == "" || patch.Head == nil || patch.Head.Oid == "" {
			continue
		}
		patches = append(patches, PatchInfo{URI: item.Uri, Patch: patch})
	}
	res := &PatchList{
		Items:  patches,
		Cursor: derefString(out.Cursor),
	}
	if out.Total != nil && *out.Total >= 0 {
		res.Total = int(*out.Total)
		res.HasTotal = true
	}
	return res, nil
}

// GetPatch fetches a single org.tangled.review.patch record by its AT-URI.
func (c *Client) GetPatch(ctx context.Context, patchURI string) (*tangled.ReviewPatch, error) {
	parsed, err := atpref.ParseATURIWithCollection(patchURI, lex.CollectionPatch)
	if err != nil {
		return nil, fmt.Errorf("parse patch uri %q: %w", patchURI, err)
	}
	out, err := c.getRecord(ctx, lex.CollectionPatch, parsed.Authority, parsed.RKey)
	if err != nil {
		if isHTTPNotFound(err) {
			return nil, fmt.Errorf("%w: %s", ErrRecordNotFound, patchURI)
		}
		return nil, fmt.Errorf("get patch %q: %w", patchURI, err)
	}
	returned, err := atpref.ParseATURIWithCollection(out.Uri, lex.CollectionPatch)
	if err != nil {
		return nil, fmt.Errorf("%w: get patch %q returned invalid URI %q: %w", ErrRecordURIMismatch, patchURI, out.Uri, err)
	}
	if returned.Authority != parsed.Authority || returned.RKey != parsed.RKey {
		return nil, fmt.Errorf("%w: get patch %q returned record %q", ErrRecordURIMismatch, patchURI, out.Uri)
	}
	patch, ok := out.Value.Val.(*tangled.ReviewPatch)
	if !ok || patch == nil {
		return nil, fmt.Errorf("unexpected patch record type %T for %q", out.Value.Val, patchURI)
	}
	if _, err := syntax.ParseRecordKey(patch.Ticket); err != nil {
		return nil, fmt.Errorf("patch %q has invalid ticket record key %q: %w", patchURI, patch.Ticket, err)
	}
	return patch, nil
}

// ListComments returns up to limit of the most recent comments attached to
// ticketURI, returned in chronological (oldest-to-newest) display order.
func (c *Client) ListComments(ctx context.Context, ticketURI string, limit int64) ([]CommentInfo, error) {
	if limit <= 0 {
		limit = 50
	}
	out, err := tangled.FeedListComments(ctx, c.apiClient, "", limit, 0, "desc", ticketURI)
	if err != nil {
		return nil, fmt.Errorf("listComments %q: %w", ticketURI, err)
	}
	comments := make([]CommentInfo, 0, len(out.Items))
	for _, item := range out.Items {
		if item == nil {
			continue
		}
		body := ""
		if item.Body != nil && item.Body.MarkupMarkdown != nil {
			body = item.Body.MarkupMarkdown.Text
		}
		comments = append(comments, CommentInfo{
			URI:       item.Uri,
			CID:       item.Cid,
			EditorDID: derefString(item.Editor),
			Body:      body,
			CreatedAt: item.CreatedAt,
		})
	}
	slices.Reverse(comments)
	return comments, nil
}

// GetCommentByURI fetches a single live org.tangled.feed.comment record by
// AT-URI. Returns an error wrapping ErrRecordNotFound if the record was deleted.
func (c *Client) GetCommentByURI(ctx context.Context, commentURI string) (*CommentInfo, error) {
	parsed, err := atpref.ParseATURIWithCollection(commentURI, lex.CollectionComment)
	if err != nil {
		return nil, fmt.Errorf("parse comment uri %q: %w", commentURI, err)
	}
	out, err := c.getRecord(ctx, lex.CollectionComment, parsed.Authority, parsed.RKey)
	if err != nil {
		if isHTTPNotFound(err) {
			return nil, fmt.Errorf("%w: %s", ErrRecordNotFound, commentURI)
		}
		return nil, fmt.Errorf("get comment %q: %w", commentURI, err)
	}
	comment, ok := out.Value.Val.(*tangled.FeedComment)
	if !ok || comment == nil {
		return nil, fmt.Errorf("unexpected comment record type %T for %q", out.Value.Val, commentURI)
	}
	body := ""
	if comment.Body != nil && comment.Body.MarkupMarkdown != nil {
		body = comment.Body.MarkupMarkdown.Text
	}
	return &CommentInfo{
		URI:       out.Uri,
		CID:       derefString(out.Cid),
		Body:      body,
		CreatedAt: comment.CreatedAt,
	}, nil
}

// GetRecordEditor resolves who authored (oldest=true) or last edited (oldest=false)
// a knot-hosted record using org.tangled.repo.listRecordVersions, returning both
// the validated editor DID and that version's CID.
func (c *Client) GetRecordEditor(ctx context.Context, recordURI string, oldest bool) (editorDID string, cid string, err error) {
	order := "desc"
	if oldest {
		order = "asc"
	}
	var repoDID string
	if parsed, perr := atpref.ParseATURI(recordURI); perr == nil {
		repoDID = parsed.Authority
	}
	out, err := queryWithKnotFallback(ctx, c, repoDID, func(ac *xrpcclient.Client) (*tangled.RepoListRecordVersions_Output, error) {
		return tangled.RepoListRecordVersions(ctx, ac, "", 1, order, recordURI)
	})
	if err != nil {
		return "", "", fmt.Errorf("listRecordVersions %q: %w", recordURI, err)
	}
	if len(out.Versions) == 0 || out.Versions[0] == nil {
		return "", "", fmt.Errorf("no valid versions found for %q", recordURI)
	}
	ver := out.Versions[0]
	editor := strings.TrimSpace(ver.Editor)
	if _, err := syntax.ParseDID(editor); err != nil {
		return "", "", fmt.Errorf("record version for %q has invalid editor DID %q: %w", recordURI, ver.Editor, err)
	}
	return editor, strings.TrimSpace(derefString(ver.Cid)), nil
}

// IsCollaborator checks whether actorDID is listed as a collaborator on repoDID.
// It stops as soon as actorDID is found and returns an error (never false) if
// pagination repeats a cursor or exhausts its page budget before completing.
func (c *Client) IsCollaborator(ctx context.Context, repoDID, actorDID string) (bool, error) {
	if _, err := syntax.ParseDID(strings.TrimSpace(actorDID)); err != nil {
		return false, fmt.Errorf("invalid actor DID %q: %w", actorDID, err)
	}
	cursor := ""
	seen := make(map[string]struct{})
	for page := 0; page < maxCollaboratorScanPages; page++ {
		out, err := tangled.RepoListCollaborators(ctx, c.apiClient, cursor, collaboratorScanPageSize, 0, "asc", repoDID)
		if err != nil {
			return false, fmt.Errorf("listCollaborators %s: %w", repoDID, err)
		}
		for _, item := range out.Items {
			if item != nil && item.Subject == actorDID {
				return true, nil
			}
		}
		if out.Cursor == nil || *out.Cursor == "" {
			return false, nil
		}
		next := *out.Cursor
		if _, dup := seen[next]; dup {
			return false, fmt.Errorf("listCollaborators %s: repeated cursor %q before completing scan", repoDID, next)
		}
		seen[next] = struct{}{}
		cursor = next
	}
	return false, fmt.Errorf("listCollaborators %s: exceeded %d pages without completing scan", repoDID, maxCollaboratorScanPages)
}

// formatPatch fetches a formatted git patch between base and head commits from
// Bobbin, bounded to maxBytes. When maxBytes is set below maxFormatPatchBytes
// and the patch exceeds maxBytes, formatPatch returns the prefix with
// truncated=true rather than downloading up to 100 MiB.
func (c *Client) formatPatch(ctx context.Context, repoDID, base, head string, maxBytes int64) ([]byte, bool, error) {
	if maxBytes <= 0 || maxBytes > maxFormatPatchBytes {
		maxBytes = maxFormatPatchBytes
	}
	patchAPI := &atclient.APIClient{Host: c.apiClient.Host, Client: c.rawHTTPClient}
	req := atclient.NewAPIRequest(http.MethodGet, syntax.NSID("org.tangled.temp.git.formatPatch"), nil)
	req.QueryParams.Set("repo", repoDID)
	req.QueryParams.Set("from", base)
	req.QueryParams.Set("to", head)
	resp, err := patchAPI.Do(ctx, req)
	if err != nil {
		return nil, false, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		var errBody atclient.ErrorBody
		if decErr := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&errBody); decErr != nil {
			return nil, false, &atclient.APIError{StatusCode: resp.StatusCode}
		}
		apiErr := errBody.APIError(resp.StatusCode)
		if errBody.Name == "RevisionNotFound" {
			return nil, false, fmt.Errorf("git mirror has not caught up with %s..%s yet: %w", base, head, apiErr)
		}
		return nil, false, apiErr
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, false, err
	}
	if int64(len(data)) > maxBytes {
		if maxBytes == maxFormatPatchBytes {
			return nil, false, errors.New("patch exceeds 100 MiB limit")
		}
		return data[:maxBytes], true, nil
	}
	return data, false, nil
}

// awaitRecord waits for Bobbin to confirm indexing of a newly written record.
func (c *Client) awaitRecord(ctx context.Context, uri, cid string) error {
	var out struct {
		Status string `json:"status"`
		Detail string `json:"detail"`
	}
	params := map[string]any{"uri": uri}
	if cid != "" {
		params["cid"] = cid
	}
	if err := c.apiClient.Get(ctx, syntax.NSID("org.tangled.bobbin.awaitRecord"), params, &out); err != nil {
		return err
	}
	if out.Status != "indexed" {
		if out.Detail != "" {
			return fmt.Errorf("record not indexed by Bobbin (status=%s): %s", out.Status, out.Detail)
		}
		return fmt.Errorf("record not indexed by Bobbin (status=%s)", out.Status)
	}
	return nil
}
