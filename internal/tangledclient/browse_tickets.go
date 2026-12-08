package tangledclient

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/bluesky-social/indigo/atproto/syntax"

	"github.com/alyraffauf/thimble/internal/gitcmd"
	"github.com/alyraffauf/thimble/internal/lex"
	"github.com/alyraffauf/thimble/internal/lex/tangled"
)

// ListItemsOptions configures list_issues filtering.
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

// TicketListView is the structured response for list_issues.
type TicketListView struct {
	Repo  string          `json:"repo"`
	Items []TicketSummary `json:"items"`
}

// TicketDetailView is the structured response for view_pull_request / view_issue / ViewTicket.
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
	Truncated    bool   `json:"truncated,omitempty"`
}

// ListIssues lists issues in repoRef with optional filters.
func (c *Client) ListIssues(ctx context.Context, repoRef string, opts ListItemsOptions) (*TicketListView, error) {
	return c.listTickets(ctx, repoRef, opts, false)
}

// ViewTicket returns lightweight ticket metadata (issue or PR) without fetching
// comments, patches, or label definitions.
func (c *Client) ViewTicket(ctx context.Context, repoRef, rkey string) (*TicketDetailView, error) {
	meta, err := c.resolveRepoRef(ctx, repoRef)
	if err != nil {
		return nil, err
	}
	ticketURI := ticketATURI(meta.RepoDID, rkey)
	view, err := c.GetTicketView(ctx, ticketURI)
	if err != nil {
		return nil, err
	}
	state := derefString(view.State)
	targetBranch := strings.TrimSpace(derefString(view.TargetBranch))
	if targetBranch != "" && state == "completed" {
		state = "merged"
	}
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
		TargetBranch: targetBranch,
		Labels:       []LabelDefinition{},
		Comments:     []CommentInfo{},
		CreatedAt:    view.CreatedAt,
	}, nil
}

// ViewPullRequest returns PR details, latest patch metadata, labels, and recent
// comments. Returns an error if the ticket is not a pull request.
func (c *Client) ViewPullRequest(ctx context.Context, repoRef, rkey string) (*TicketDetailView, error) {
	return c.viewTicketDetail(ctx, repoRef, rkey, true)
}

// ViewIssue returns issue details, labels, and recent comments. Returns an
// error if the ticket is a pull request.
func (c *Client) ViewIssue(ctx context.Context, repoRef, rkey string) (*TicketDetailView, error) {
	return c.viewTicketDetail(ctx, repoRef, rkey, false)
}

// DiffPullRequest fetches a bounded preview of the formatted git patch for a
// pull request's latest round.
func (c *Client) DiffPullRequest(ctx context.Context, repoRef, rkey string) (*PullDiffView, error) {
	meta, err := c.resolveRepoRef(ctx, repoRef)
	if err != nil {
		return nil, err
	}
	ticketURI := ticketATURI(meta.RepoDID, rkey)
	view, err := c.GetTicketView(ctx, ticketURI)
	if err != nil {
		return nil, err
	}
	targetBranch := strings.TrimSpace(derefString(view.TargetBranch))
	if targetBranch == "" {
		return nil, fmt.Errorf("ticket %s is an issue, not a pull request", rkey)
	}
	patches, err := c.ListPatches(ctx, ticketURI, 1)
	if err != nil {
		return nil, err
	}
	if len(patches.Items) == 0 {
		return nil, fmt.Errorf("pull request %s has no patch rounds", rkey)
	}
	latest := patches.Items[0]
	sourceRepo := meta.RepoDID
	if latest.Patch.Source != nil && latest.Patch.Source.Repo != "" {
		sourceRepo = latest.Patch.Source.Repo
	}
	patchBytes, truncated, err := c.formatPatch(ctx, sourceRepo, latest.Patch.Base.Oid, latest.Patch.Head.Oid, defaultDiffPreviewMaxBytes)
	if err != nil {
		return nil, err
	}
	patchText := string(patchBytes)
	if truncated {
		patchText, _ = gitcmd.ClipUTF8(patchText, len(patchText))
	}
	return &PullDiffView{
		URI:          view.Uri,
		CID:          view.Cid,
		Rkey:         rkey,
		Title:        extractTicketTitle(view),
		TargetBranch: targetBranch,
		Base:         latest.Patch.Base.Oid,
		Head:         latest.Patch.Head.Oid,
		Patch:        patchText,
		Truncated:    truncated,
	}, nil
}

type rawTicketItem struct {
	summary   TicketSummary
	labelKeys []string
}

type ticketListQuery struct {
	method            string
	repoDID           string
	authorDID         string
	order             string
	state             string
	labels            []string
	isPull            bool
	filteringByLabels bool
	labelByKey        map[string]string
}

func (c *Client) loadLabelMap(ctx context.Context, repoDID string) (map[string]string, error) {
	labelDefs, err := c.listLabelDefinitions(ctx, repoDID)
	if err != nil {
		return nil, err
	}
	labelByKey := make(map[string]string, len(labelDefs))
	for _, def := range labelDefs {
		labelByKey[def.Key] = def.Name
	}
	return labelByKey, nil
}

func (c *Client) fetchTicketPage(ctx context.Context, q ticketListQuery, cursor string) ([]rawTicketItem, string, error) {
	params := map[string]any{"subject": q.repoDID, "limit": 100, "order": q.order}
	if state := q.state; state != "" {
		if q.isPull {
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
	if err := c.apiClient.Get(ctx, syntax.NSID(q.method), params, &page); err != nil {
		return nil, "", err
	}
	out := make([]rawTicketItem, 0, len(page.Items))
	for _, item := range page.Items {
		if q.authorDID != "" && item.Author != q.authorDID {
			continue
		}
		rec, ok := decodeWireTicket(item.Value)
		if !ok {
			continue
		}
		var names []string
		if q.filteringByLabels {
			names = resolveLabelNames(rec.LabelKeys, q.labelByKey)
			if !hasAllLabels(names, q.labels) {
				continue
			}
		}
		state := item.State
		if q.isPull && state == "completed" {
			state = "merged"
		}
		parsed, err := syntax.ParseATURI(item.URI)
		if err != nil {
			continue
		}
		out = append(out, rawTicketItem{
			summary: TicketSummary{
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
			},
			labelKeys: rec.LabelKeys,
		})
	}
	return out, page.Cursor, nil
}

func (c *Client) listTickets(ctx context.Context, repoRef string, opts ListItemsOptions, isPull bool) (*TicketListView, error) {
	meta, err := c.resolveRepoRef(ctx, repoRef)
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

	// Only fetch label definitions up front when filtering by label names, and
	// fail explicitly if definitions cannot be loaded so filtering never
	// returns silent false negatives.
	var labelByKey map[string]string
	filteringByLabels := len(opts.Labels) > 0
	if filteringByLabels {
		labelByKey, err = c.loadLabelMap(ctx, meta.RepoDID)
		if err != nil {
			return nil, fmt.Errorf("load label definitions for %s: %w", meta.RepoDID, err)
		}
	}

	limit := opts.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 100 {
		limit = 100
	}
	method := "org.tangled.repo.listIssues"
	if isPull {
		method = "org.tangled.repo.listPulls"
	}

	query := ticketListQuery{
		method:            method,
		repoDID:           meta.RepoDID,
		authorDID:         authorDID,
		order:             normalizeOrder(opts.Order),
		state:             strings.TrimSpace(opts.State),
		labels:            opts.Labels,
		isPull:            isPull,
		filteringByLabels: filteringByLabels,
		labelByKey:        labelByKey,
	}
	rawItems, err := fetchAllPages(ctx, limit, func(ctx context.Context, cursor string) ([]rawTicketItem, string, error) {
		return c.fetchTicketPage(ctx, query, cursor)
	})
	if err != nil {
		return nil, fmt.Errorf("list %s in %s: %w", method, meta.RepoDID, err)
	}

	// For unfiltered lists, resolve label names lazily only when at least one
	// returned ticket actually carries labels.
	if !filteringByLabels && hasAnyLabelKeys(rawItems) {
		if defs, lerr := c.loadLabelMap(ctx, meta.RepoDID); lerr == nil {
			labelByKey = defs
		}
	}

	items := make([]TicketSummary, 0, len(rawItems))
	for _, raw := range rawItems {
		summary := raw.summary
		if !filteringByLabels && len(raw.labelKeys) > 0 {
			summary.Labels = resolveLabelNames(raw.labelKeys, labelByKey)
		}
		items = append(items, summary)
	}
	return &TicketListView{Repo: meta.RepoDID, Items: items}, nil
}

func hasAnyLabelKeys(items []rawTicketItem) bool {
	for _, item := range items {
		if len(item.labelKeys) > 0 {
			return true
		}
	}
	return false
}

func (c *Client) viewTicketDetail(ctx context.Context, repoRef, rkey string, isPull bool) (*TicketDetailView, error) {
	meta, err := c.resolveRepoRef(ctx, repoRef)
	if err != nil {
		return nil, err
	}
	ticketURI := ticketATURI(meta.RepoDID, rkey)
	view, err := c.GetTicketView(ctx, ticketURI)
	if err != nil {
		return nil, err
	}
	targetBranch := strings.TrimSpace(derefString(view.TargetBranch))
	if isPull && targetBranch == "" {
		return nil, fmt.Errorf("ticket %s is an issue, not a pull request", rkey)
	}
	if !isPull && targetBranch != "" {
		return nil, fmt.Errorf("ticket %s is a pull request, not an issue", rkey)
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
		patches, perr := c.ListPatches(ctx, ticketURI, 1)
		if perr != nil {
			return nil, perr
		}
		if patches.HasTotal {
			roundCount = patches.Total
		} else {
			roundCount = len(patches.Items)
		}
		if len(patches.Items) > 0 {
			latest := patches.Items[0]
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
		TargetBranch: targetBranch,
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
	defs, _ := c.listLabelDefinitions(ctx, repoDID)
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
