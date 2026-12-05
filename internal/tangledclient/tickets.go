package tangledclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/alyraffauf/thimble/internal/lex"
	"github.com/alyraffauf/thimble/internal/lex/tangled"
	"github.com/bluesky-social/indigo/atproto/atclient"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/bluesky-social/indigo/xrpc"
)

const maxFormatPatchBytes = 100 << 20

// GetTicketView fetches the full Bobbin view for a ticket/PR AT-URI, including
// the original ticket author and repository owner.
func (c *Client) GetTicketView(ctx context.Context, ticketURI string) (*tangled.TrackDefs_TicketViewDetailed, error) {
	out, err := tangled.TrackGetTicketView(ctx, c.xrpcClient, ticketURI)
	if err != nil {
		return nil, fmt.Errorf("getTicketView %q: %w", ticketURI, err)
	}
	return out, nil
}

// ListPatches returns patch rounds attached to ticketURI ordered newest-first.
func (c *Client) ListPatches(ctx context.Context, ticketURI string, limit int64) ([]PatchInfo, error) {
	if limit <= 0 {
		limit = 20
	}
	out, err := tangled.TempReviewListPatches(ctx, c.xrpcClient, "", limit, 0, "desc", ticketURI)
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
			raw, merr := json.Marshal(item.Value)
			if merr != nil {
				continue
			}
			dec, derr := c.validator.DecodeJSON(lex.CollectionPatch, raw)
			if derr != nil {
				continue
			}
			patch = dec.(*tangled.ReviewPatch)
		}
		if patch.Base == nil || patch.Base.Oid == "" || patch.Head == nil || patch.Head.Oid == "" {
			continue
		}
		patches = append(patches, PatchInfo{URI: item.Uri, CID: derefString(item.Cid), Patch: patch})
	}
	return patches, nil
}

// GetPatch fetches a single org.tangled.review.patch record by its AT-URI.
func (c *Client) GetPatch(ctx context.Context, patchURI string) (*tangled.ReviewPatch, error) {
	parsed, err := syntax.ParseATURI(patchURI)
	if err != nil {
		return nil, fmt.Errorf("parse patch uri %q: %w", patchURI, err)
	}
	out, err := c.getRecord(ctx, lex.CollectionPatch, parsed.Authority().String(), parsed.RecordKey().String())
	if err != nil {
		return nil, fmt.Errorf("get patch %q: %w", patchURI, err)
	}
	patch, ok := out.Value.Val.(*tangled.ReviewPatch)
	if !ok || patch == nil {
		return nil, fmt.Errorf("unexpected patch record type %T for %q", out.Value.Val, patchURI)
	}
	return patch, nil
}

// ListComments returns comments attached to ticketURI ordered oldest-first.
func (c *Client) ListComments(ctx context.Context, ticketURI string, limit int64) ([]CommentInfo, error) {
	if limit <= 0 {
		limit = 50
	}
	out, err := tangled.FeedListComments(ctx, c.xrpcClient, "", limit, 0, "asc", ticketURI)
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
	return comments, nil
}

// GetRecordEditor resolves who authored (oldest=true) or last edited (oldest=false)
// a knot-hosted record using org.tangled.repo.listRecordVersions.
func (c *Client) GetRecordEditor(ctx context.Context, recordURI string, oldest bool) (string, error) {
	order := "desc"
	if oldest {
		order = "asc"
	}
	var repoDID string
	if parsed, err := syntax.ParseATURI(recordURI); err == nil {
		repoDID = parsed.Authority().String()
	}
	out, err := queryWithKnotFallback(ctx, c, repoDID, func(xc *xrpc.Client) (*tangled.RepoListRecordVersions_Output, error) {
		return tangled.RepoListRecordVersions(ctx, xc, "", 1, order, recordURI)
	})
	if err != nil {
		return "", fmt.Errorf("listRecordVersions %q: %w", recordURI, err)
	}
	if len(out.Versions) == 0 {
		return "", fmt.Errorf("no versions found for %q", recordURI)
	}
	return out.Versions[0].Editor, nil
}

// ListCollaborators returns the set of collaborator DIDs for repoDID.
func (c *Client) ListCollaborators(ctx context.Context, repoDID string) (map[string]struct{}, error) {
	collaborators := make(map[string]struct{})
	cursor := ""
	for page := 0; page < 10; page++ {
		out, err := tangled.RepoListCollaborators(ctx, c.xrpcClient, cursor, 100, 0, "asc", repoDID)
		if err != nil {
			return nil, fmt.Errorf("listCollaborators %s: %w", repoDID, err)
		}
		for _, item := range out.Items {
			if item != nil && item.Subject != "" {
				collaborators[item.Subject] = struct{}{}
			}
		}
		if out.Cursor == nil || *out.Cursor == "" {
			break
		}
		cursor = *out.Cursor
	}
	return collaborators, nil
}

// FormatPatch fetches a formatted git patch between base and head commits from Bobbin.
func (c *Client) FormatPatch(ctx context.Context, repoDID, base, head string) ([]byte, error) {
	req := atclient.NewAPIRequest(http.MethodGet, syntax.NSID("org.tangled.temp.git.formatPatch"), nil)
	req.QueryParams.Set("repo", repoDID)
	req.QueryParams.Set("from", base)
	req.QueryParams.Set("to", head)
	resp, err := c.apiClient.Do(ctx, req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		var errBody atclient.ErrorBody
		if decErr := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&errBody); decErr != nil {
			return nil, &atclient.APIError{StatusCode: resp.StatusCode}
		}
		apiErr := errBody.APIError(resp.StatusCode)
		if errBody.Name == "RevisionNotFound" {
			return nil, fmt.Errorf("git mirror has not caught up with %s..%s yet: %w", base, head, apiErr)
		}
		return nil, apiErr
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxFormatPatchBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxFormatPatchBytes {
		return nil, errors.New("patch exceeds 100 MiB limit")
	}
	return data, nil
}

// AwaitRecord waits for Bobbin to confirm indexing of a newly written record.
func (c *Client) AwaitRecord(ctx context.Context, uri, cid string) error {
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
