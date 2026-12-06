package tangledclient

import (
	"context"
	"encoding/json"
	"fmt"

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

// RepoView is the structured response for view_repo.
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

// ViewRepo resolves repository metadata, label definitions, star count, and
// latest CI pipeline (best-effort when spindle is configured) without
// re-resolving repository metadata.
func (c *Client) ViewRepo(ctx context.Context, repoRef string) (*RepoView, error) {
	meta, err := c.resolveRepoRef(ctx, repoRef)
	if err != nil {
		return nil, err
	}
	if meta.OwnerHandle == "" && meta.OwnerDID != "" {
		if _, handle, rerr := c.ResolveAccount(ctx, meta.OwnerDID); rerr == nil {
			meta.OwnerHandle = handle
		}
	}
	labels, _ := c.listLabelDefinitions(ctx, meta.RepoDID)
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
		if rs, serr := c.spindleForMeta(ctx, meta); serr == nil {
			if status, perr := rs.PipelineStatus(ctx); perr == nil && status != nil {
				view.LatestPipeline = status.Pipeline
			}
		}
	}
	return view, nil
}

// listLabelDefinitions returns all org.tangled.label.definition records for repoDID.
func (c *Client) listLabelDefinitions(ctx context.Context, repoDID string) ([]LabelDefinition, error) {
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
