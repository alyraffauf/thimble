package tangledclient

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/alyraffauf/thimble/internal/lex"
	"github.com/alyraffauf/thimble/internal/lex/tangled"
	"github.com/bluesky-social/indigo/atproto/syntax"
)

// ListItemsOptions configures list_pull_requests and list_issues filtering.
type ListItemsOptions struct {
	Author string
	State  string
	Labels []string
	Limit  int
	Order  string
}

// TicketSummary describes one PR or issue in a listing.
type TicketSummary struct {
	URI          string   `json:"uri"`
	CID          string   `json:"cid,omitempty"`
	Rkey         string   `json:"rkey"`
	Title        string   `json:"title"`
	State        string   `json:"state"`
	AuthorDID    string   `json:"authorDid,omitempty"`
	TargetBranch string   `json:"targetBranch,omitempty"`
	Labels       []string `json:"labels,omitempty"`
	CommentCount int64    `json:"commentCount"`
	CreatedAt    string   `json:"createdAt,omitempty"`
}

// TicketListView is the structured response for list_pull_requests / list_issues.
type TicketListView struct {
	Repo  string          `json:"repo"`
	Items []TicketSummary `json:"items"`
}

// TicketDetailView is the structured response for view_pull_request / view_issue.
type TicketDetailView struct {
	URI          string            `json:"uri"`
	CID          string            `json:"cid,omitempty"`
	Rkey         string            `json:"rkey"`
	Title        string            `json:"title"`
	Body         string            `json:"body"`
	State        string            `json:"state"`
	AuthorDID    string            `json:"authorDid,omitempty"`
	AuthorHandle string            `json:"authorHandle,omitempty"`
	TargetBranch string            `json:"targetBranch,omitempty"`
	SourceBranch string            `json:"sourceBranch,omitempty"`
	Base         string            `json:"base,omitempty"`
	Head         string            `json:"head,omitempty"`
	RoundCount   int               `json:"roundCount,omitempty"`
	Labels       []LabelDefinition `json:"labels"`
	Comments     []CommentInfo     `json:"comments"`
	CreatedAt    string            `json:"createdAt,omitempty"`
}

// PullDiffView is the structured response for diff_pull_request.
type PullDiffView struct {
	URI          string `json:"uri"`
	CID          string `json:"cid,omitempty"`
	Rkey         string `json:"rkey"`
	Title        string `json:"title"`
	TargetBranch string `json:"targetBranch,omitempty"`
	Base         string `json:"base"`
	Head         string `json:"head"`
	Patch        string `json:"patch"`
}

// ListPullRequests lists pull requests in repoRef with optional filters.
func (c *Client) ListPullRequests(ctx context.Context, repoRef string, opts ListItemsOptions) (*TicketListView, error) {
	return c.listTickets(ctx, repoRef, opts, true)
}

// ListIssues lists issues in repoRef with optional filters.
func (c *Client) ListIssues(ctx context.Context, repoRef string, opts ListItemsOptions) (*TicketListView, error) {
	return c.listTickets(ctx, repoRef, opts, false)
}

// ViewPullRequest returns PR details, latest patch metadata, labels, and comments.
func (c *Client) ViewPullRequest(ctx context.Context, repoRef, rkey string) (*TicketDetailView, error) {
	return c.viewTicket(ctx, repoRef, rkey, true)
}

// ViewIssue returns issue details, labels, and comments.
func (c *Client) ViewIssue(ctx context.Context, repoRef, rkey string) (*TicketDetailView, error) {
	return c.viewTicket(ctx, repoRef, rkey, false)
}

// DiffPullRequest fetches the formatted git patch for a pull request's latest round.
func (c *Client) DiffPullRequest(ctx context.Context, repoRef, rkey string) (*PullDiffView, error) {
	meta, err := c.ResolveRepoRef(ctx, repoRef)
	if err != nil {
		return nil, err
	}
	ticketURI := ticketATURI(meta.RepoDID, rkey)
	view, err := c.GetTicketView(ctx, ticketURI)
	if err != nil {
		return nil, err
	}
	patches, err := c.ListPatches(ctx, ticketURI, 20)
	if err != nil {
		return nil, err
	}
	if len(patches) == 0 {
		return nil, fmt.Errorf("pull request %s has no patch rounds", rkey)
	}
	latest := patches[0]
	sourceRepo := meta.RepoDID
	if latest.Patch.Source != nil && latest.Patch.Source.Repo != "" {
		sourceRepo = latest.Patch.Source.Repo
	}
	patchBytes, err := c.FormatPatch(ctx, sourceRepo, latest.Patch.Base.Oid, latest.Patch.Head.Oid)
	if err != nil {
		return nil, err
	}
	return &PullDiffView{
		URI:          view.Uri,
		CID:          view.Cid,
		Rkey:         rkey,
		Title:        extractTicketTitle(view),
		TargetBranch: derefString(view.TargetBranch),
		Base:         latest.Patch.Base.Oid,
		Head:         latest.Patch.Head.Oid,
		Patch:        string(patchBytes),
	}, nil
}

func (c *Client) listTickets(ctx context.Context, repoRef string, opts ListItemsOptions, isPull bool) (*TicketListView, error) {
	meta, err := c.ResolveRepoRef(ctx, repoRef)
	if err != nil {
		return nil, err
	}
	var authorDID string
	if strings.TrimSpace(opts.Author) != "" {
		authorDID, _, err = c.ResolveAccount(ctx, opts.Author)
		if err != nil {
			return nil, fmt.Errorf("resolve author filter %q: %w", opts.Author, err)
		}
	}
	labelDefs, _ := c.ListLabelDefinitions(ctx, meta.RepoDID)
	labelByKey := make(map[string]string, len(labelDefs))
	for _, def := range labelDefs {
		labelByKey[def.Key] = def.Name
	}

	limit := opts.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 100 {
		limit = 100
	}
	order := normalizeOrder(opts.Order)
	method := "org.tangled.repo.listIssues"
	if isPull {
		method = "org.tangled.repo.listPulls"
	}

	items, err := fetchAllPages(ctx, limit, func(ctx context.Context, cursor string) ([]TicketSummary, string, error) {
		params := map[string]any{"subject": meta.RepoDID, "limit": 100, "order": order}
		if state := strings.TrimSpace(opts.State); state != "" {
			if isPull {
				if state == "merged" {
					state = "completed"
				}
				params["status"] = state
			} else {
				params["state"] = state
			}
		}
		if cursor != "" {
			params["cursor"] = cursor
		}
		var page struct {
			Items []struct {
				Author       string          `json:"author"`
				URI          string          `json:"uri"`
				CID          string          `json:"cid"`
				Value        json.RawMessage `json:"value"`
				State        string          `json:"state"`
				CommentCount int64           `json:"commentCount"`
			} `json:"items"`
			Cursor string `json:"cursor"`
		}
		if err := c.apiClient.Get(ctx, syntax.NSID(method), params, &page); err != nil {
			return nil, "", err
		}
		out := make([]TicketSummary, 0, len(page.Items))
		for _, item := range page.Items {
			if authorDID != "" && item.Author != authorDID {
				continue
			}
			rec, ok := decodeWireTicket(item.Value)
			if !ok {
				continue
			}
			names := resolveLabelNames(rec.LabelKeys, labelByKey)
			if !hasAllLabels(names, opts.Labels) {
				continue
			}
			state := item.State
			if isPull && state == "completed" {
				state = "merged"
			}
			parsed, err := syntax.ParseATURI(item.URI)
			if err != nil {
				continue
			}
			out = append(out, TicketSummary{
				URI:          item.URI,
				CID:          item.CID,
				Rkey:         parsed.RecordKey().String(),
				Title:        rec.Title,
				State:        state,
				AuthorDID:    item.Author,
				TargetBranch: rec.TargetBranch,
				Labels:       names,
				CommentCount: item.CommentCount,
				CreatedAt:    rec.CreatedAt,
			})
		}
		return out, page.Cursor, nil
	})
	if err != nil {
		return nil, fmt.Errorf("list %s in %s: %w", method, meta.RepoDID, err)
	}
	if items == nil {
		items = []TicketSummary{}
	}
	return &TicketListView{Repo: meta.RepoDID, Items: items}, nil
}

func (c *Client) viewTicket(ctx context.Context, repoRef, rkey string, isPull bool) (*TicketDetailView, error) {
	meta, err := c.ResolveRepoRef(ctx, repoRef)
	if err != nil {
		return nil, err
	}
	ticketURI := ticketATURI(meta.RepoDID, rkey)
	view, err := c.GetTicketView(ctx, ticketURI)
	if err != nil {
		return nil, err
	}
	comments, err := c.ListComments(ctx, ticketURI, 100)
	if err != nil {
		return nil, err
	}
	if comments == nil {
		comments = []CommentInfo{}
	}

	state := derefString(view.State)
	var sourceBranch, baseOID, headOID string
	var roundCount int
	if isPull {
		if state == "completed" {
			state = "merged"
		}
		patches, perr := c.ListPatches(ctx, ticketURI, 50)
		if perr != nil {
			return nil, perr
		}
		roundCount = len(patches)
		if len(patches) > 0 {
			latest := patches[0]
			baseOID = latest.Patch.Base.Oid
			headOID = latest.Patch.Head.Oid
			if latest.Patch.Source != nil {
				sourceBranch = latest.Patch.Source.Branch
			}
		}
	}

	labels := c.resolveTicketLabels(ctx, meta.RepoDID, view.TangledLabels)

	var authorDID, authorHandle string
	if view.Author != nil {
		authorDID = view.Author.Did
		authorHandle = view.Author.Handle
	}

	return &TicketDetailView{
		URI:          view.Uri,
		CID:          view.Cid,
		Rkey:         rkey,
		Title:        extractTicketTitle(view),
		Body:         extractTicketBody(view),
		State:        state,
		AuthorDID:    authorDID,
		AuthorHandle: authorHandle,
		TargetBranch: derefString(view.TargetBranch),
		SourceBranch: sourceBranch,
		Base:         baseOID,
		Head:         headOID,
		RoundCount:   roundCount,
		Labels:       labels,
		Comments:     comments,
		CreatedAt:    view.CreatedAt,
	}, nil
}

func (c *Client) resolveTicketLabels(ctx context.Context, repoDID string, tokens []*tangled.TrackDefs_TicketViewDetailed_TangledLabels_Elem) []LabelDefinition {
	if len(tokens) == 0 {
		return []LabelDefinition{}
	}
	defs, _ := c.ListLabelDefinitions(ctx, repoDID)
	byKey := make(map[string]LabelDefinition, len(defs))
	for _, def := range defs {
		byKey[def.Key] = def
	}
	resolved := make([]LabelDefinition, 0, len(tokens))
	for _, tok := range tokens {
		if tok == nil || tok.LabelDefs_LabelToken == nil || tok.LabelDefs_LabelToken.Key == "" {
			continue
		}
		key := tok.LabelDefs_LabelToken.Key
		if def, ok := byKey[key]; ok {
			resolved = append(resolved, def)
		} else {
			resolved = append(resolved, LabelDefinition{Key: key, Name: key})
		}
	}
	return resolved
}

type decodedTicket struct {
	Title        string
	TargetBranch string
	CreatedAt    string
	LabelKeys    []string
}

func decodeWireTicket(raw json.RawMessage) (decodedTicket, bool) {
	var wire struct {
		Type          string          `json:"$type"`
		Title         json.RawMessage `json:"title"`
		TargetBranch  string          `json:"targetBranch"`
		CreatedAt     string          `json:"createdAt"`
		TangledLabels []struct {
			Key string `json:"key"`
		} `json:"tangledLabels"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil || wire.Type != lex.CollectionTicket {
		return decodedTicket{}, false
	}
	title := ""
	trimmed := bytes.TrimSpace(wire.Title)
	if len(trimmed) > 0 && trimmed[0] == '"' {
		_ = json.Unmarshal(trimmed, &title)
	} else if len(trimmed) > 0 {
		var md struct {
			Text string `json:"text"`
		}
		_ = json.Unmarshal(trimmed, &md)
		title = md.Text
	}
	keys := make([]string, 0, len(wire.TangledLabels))
	for _, tok := range wire.TangledLabels {
		if tok.Key != "" {
			keys = append(keys, tok.Key)
		}
	}
	return decodedTicket{
		Title:        title,
		TargetBranch: wire.TargetBranch,
		CreatedAt:    wire.CreatedAt,
		LabelKeys:    keys,
	}, true
}

func ticketATURI(repoDID, rkey string) string {
	return "at://" + repoDID + "/" + lex.CollectionTicket + "/" + strings.TrimSpace(rkey)
}

func normalizeOrder(order string) string {
	switch strings.ToLower(strings.TrimSpace(order)) {
	case "oldest", "asc":
		return "asc"
	default:
		return "desc"
	}
}

func resolveLabelNames(keys []string, byKey map[string]string) []string {
	if len(keys) == 0 {
		return nil
	}
	out := make([]string, 0, len(keys))
	for _, key := range keys {
		if name, ok := byKey[key]; ok {
			out = append(out, name)
		} else {
			out = append(out, key)
		}
	}
	return out
}

func hasAllLabels(have, want []string) bool {
	for _, required := range want {
		if !slices.Contains(have, required) {
			return false
		}
	}
	return true
}

func extractTicketTitle(view *tangled.TrackDefs_TicketViewDetailed) string {
	if view == nil || view.Title == nil || view.Title.MarkupMarkdown_Inline == nil {
		return ""
	}
	return view.Title.MarkupMarkdown_Inline.Text
}

func extractTicketBody(view *tangled.TrackDefs_TicketViewDetailed) string {
	if view == nil || view.Body == nil || view.Body.MarkupMarkdown == nil {
		return ""
	}
	return view.Body.MarkupMarkdown.Text
}
