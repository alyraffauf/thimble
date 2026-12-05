package tangledclient

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/alyraffauf/thimble/internal/lex"
	"github.com/alyraffauf/thimble/internal/spindle"
	"github.com/bluesky-social/indigo/atproto/syntax"
)

const (
	labelDefinitionCollection = "org.tangled.label.definition"
	maxPaginationPages        = 100
)

// LabelDefinition describes one repository label definition.
type LabelDefinition struct {
	URI   string `json:"uri,omitempty"`
	Key   string `json:"key"`
	Name  string `json:"name"`
	Color string `json:"color,omitempty"`
}

// RepoView is the structured response for MCP view_repo.
type RepoView struct {
	URI            string            `json:"uri"`
	RepoDID        string            `json:"repoDid"`
	OwnerDID       string            `json:"ownerDid"`
	OwnerHandle    string            `json:"ownerHandle,omitempty"`
	Name           string            `json:"name"`
	Knot           string            `json:"knot,omitempty"`
	Spindle        string            `json:"spindle,omitempty"`
	DefaultBranch  string            `json:"defaultBranch,omitempty"`
	Description    string            `json:"description,omitempty"`
	Website        string            `json:"website,omitempty"`
	Topics         []string          `json:"topics,omitempty"`
	Stars          int64             `json:"stars,omitempty"`
	CreatedAt      string            `json:"createdAt,omitempty"`
	Labels         []LabelDefinition `json:"labels"`
	LatestPipeline *spindle.Pipeline `json:"latestPipeline,omitempty"`
}

// RepoListView is the structured response for MCP list_repos.
type RepoListView struct {
	Account string     `json:"account"`
	Items   []RepoView `json:"items"`
}

// SearchHit describes a repository matched by org.tangled.search.query.
type SearchHit struct {
	URI   string         `json:"uri"`
	CID   string         `json:"cid"`
	NSID  string         `json:"nsid"`
	Score float64        `json:"score"`
	Value map[string]any `json:"value"`
}

// SearchReposView is the structured response for MCP search_repos.
type SearchReposView struct {
	Hits []SearchHit `json:"hits"`
}

// ViewRepo resolves repository metadata, label definitions, star count, and
// latest CI pipeline (best-effort when spindle is configured).
func (c *Client) ViewRepo(ctx context.Context, repoRef string) (*RepoView, error) {
	meta, err := c.ResolveRepoRef(ctx, repoRef)
	if err != nil {
		return nil, err
	}
	if meta.OwnerHandle == "" && meta.OwnerDID != "" {
		if _, handle, rerr := c.ResolveAccount(ctx, meta.OwnerDID); rerr == nil {
			meta.OwnerHandle = handle
		}
	}
	labels, _ := c.ListLabelDefinitions(ctx, meta.RepoDID)
	if labels == nil {
		labels = []LabelDefinition{}
	}
	stars, _ := c.countStars(ctx, meta.RepoDID)

	view := &RepoView{
		URI:           meta.URI,
		RepoDID:       meta.RepoDID,
		OwnerDID:      meta.OwnerDID,
		OwnerHandle:   meta.OwnerHandle,
		Name:          meta.Name,
		Knot:          meta.KnotHost,
		Spindle:       meta.Spindle,
		DefaultBranch: meta.DefaultBranch,
		Description:   meta.Description,
		Website:       meta.Website,
		Topics:        meta.Topics,
		Stars:         stars,
		CreatedAt:     meta.CreatedAt,
		Labels:        labels,
	}
	if meta.Spindle != "" {
		if status, serr := c.PipelineStatus(ctx, meta.RepoDID); serr == nil && status != nil {
			view.LatestPipeline = status.Pipeline
		}
	}
	return view, nil
}

// ListRepos lists repositories belonging to account (or the configured bot DID if empty).
func (c *Client) ListRepos(ctx context.Context, account string) (*RepoListView, error) {
	target := strings.TrimSpace(account)
	if target == "" && c.auth != nil {
		target = c.auth.DID()
	}
	if target == "" {
		return nil, fmt.Errorf("account is required when no bot DID is configured")
	}
	ownerDID, ownerHandle, err := c.ResolveAccount(ctx, target)
	if err != nil {
		return nil, err
	}
	rawRepos, err := fetchAllPages(ctx, 0, func(ctx context.Context, cursor string) ([]wireRepo, string, error) {
		params := map[string]any{"subject": ownerDID, "limit": 100}
		if cursor != "" {
			params["cursor"] = cursor
		}
		var page struct {
			Items  []wireRepo `json:"items"`
			Cursor string     `json:"cursor"`
		}
		if err := c.apiClient.Get(ctx, syntax.NSID("org.tangled.repo.listRepos"), params, &page); err != nil {
			return nil, "", err
		}
		return page.Items, page.Cursor, nil
	})
	if err != nil {
		return nil, fmt.Errorf("list repositories for %s: %w", ownerDID, err)
	}
	items := make([]RepoView, 0, len(rawRepos))
	for _, raw := range rawRepos {
		meta, derr := decodeWireRepo(raw, ownerDID, "")
		if derr != nil {
			continue
		}
		items = append(items, RepoView{
			URI:           meta.URI,
			RepoDID:       meta.RepoDID,
			OwnerDID:      meta.OwnerDID,
			OwnerHandle:   ownerHandle,
			Name:          meta.Name,
			Knot:          meta.KnotHost,
			Spindle:       meta.Spindle,
			DefaultBranch: meta.DefaultBranch,
			Description:   meta.Description,
			Website:       meta.Website,
			Topics:        meta.Topics,
			CreatedAt:     meta.CreatedAt,
			Labels:        []LabelDefinition{},
		})
	}
	return &RepoListView{Account: ownerDID, Items: items}, nil
}

// SearchRepos searches Tangled repository manifests.
func (c *Client) SearchRepos(ctx context.Context, query string, limit int) (*SearchReposView, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 100 {
		limit = 100
	}
	hits, err := fetchAllPages(ctx, limit, func(ctx context.Context, cursor string) ([]SearchHit, string, error) {
		params := map[string]any{"q": query, "nsid": lex.CollectionRepoManifest, "limit": limit}
		if cursor != "" {
			params["cursor"] = cursor
		}
		var page struct {
			Hits   []SearchHit `json:"hits"`
			Cursor string      `json:"cursor"`
		}
		if err := c.apiClient.Get(ctx, syntax.NSID("org.tangled.search.query"), params, &page); err != nil {
			return nil, "", err
		}
		return page.Hits, page.Cursor, nil
	})
	if err != nil {
		return nil, fmt.Errorf("search repositories for %q: %w", query, err)
	}
	if hits == nil {
		hits = []SearchHit{}
	}
	return &SearchReposView{Hits: hits}, nil
}

// ListLabelDefinitions returns all org.tangled.label.definition records for repoDID.
func (c *Client) ListLabelDefinitions(ctx context.Context, repoDID string) ([]LabelDefinition, error) {
	return fetchAllPages(ctx, 0, func(ctx context.Context, cursor string) ([]LabelDefinition, string, error) {
		params := map[string]any{"subject": repoDID, "limit": 100, "order": "asc"}
		if cursor != "" {
			params["cursor"] = cursor
		}
		var page struct {
			Items []struct {
				URI   string          `json:"uri"`
				Value json.RawMessage `json:"value"`
			} `json:"items"`
			Cursor string `json:"cursor"`
		}
		if err := c.apiClient.Get(ctx, syntax.NSID("org.tangled.label.listDefinitions"), params, &page); err != nil {
			return nil, "", err
		}
		defs := make([]LabelDefinition, 0, len(page.Items))
		for _, item := range page.Items {
			parsed, err := syntax.ParseATURI(item.URI)
			if err != nil || parsed.Authority().String() != repoDID || parsed.Collection().String() != labelDefinitionCollection {
				continue
			}
			var val struct {
				Name  string `json:"name"`
				Color string `json:"color"`
			}
			if err := json.Unmarshal(item.Value, &val); err != nil || val.Name == "" {
				continue
			}
			defs = append(defs, LabelDefinition{
				URI:   item.URI,
				Key:   parsed.RecordKey().String(),
				Name:  val.Name,
				Color: val.Color,
			})
		}
		return defs, page.Cursor, nil
	})
}

func (c *Client) countStars(ctx context.Context, repoDID string) (int64, error) {
	var out struct {
		Count int64 `json:"count"`
	}
	if err := c.apiClient.Get(ctx, syntax.NSID("org.tangled.feed.countStars"), map[string]any{"subject": repoDID}, &out); err != nil {
		return 0, err
	}
	return out.Count, nil
}

func fetchAllPages[T any](ctx context.Context, maxItems int, fetch func(context.Context, string) ([]T, string, error)) ([]T, error) {
	var all []T
	cursor := ""
	seen := make(map[string]struct{})
	for page := 0; page < maxPaginationPages; page++ {
		items, nextCursor, err := fetch(ctx, cursor)
		if err != nil {
			return nil, err
		}
		if maxItems > 0 && len(all)+len(items) > maxItems {
			items = items[:maxItems-len(all)]
		}
		all = append(all, items...)
		if maxItems > 0 && len(all) >= maxItems {
			return all, nil
		}
		if nextCursor == "" {
			return all, nil
		}
		if _, dup := seen[nextCursor]; dup {
			return nil, fmt.Errorf("pagination repeated cursor %q", nextCursor)
		}
		seen[nextCursor] = struct{}{}
		cursor = nextCursor
	}
	return nil, fmt.Errorf("exceeded %d pages during pagination", maxPaginationPages)
}
