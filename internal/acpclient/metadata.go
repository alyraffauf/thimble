package acpclient

import (
	"strings"

	"github.com/coder/acp-go-sdk"
)

func applyConfigOptionsLocked(meta *SessionMetadata, modelCfgID *string, opts []acp.SessionConfigOption) {
	for _, opt := range opts {
		if opt.Select == nil {
			continue
		}
		sel := opt.Select
		id := strings.TrimSpace(string(sel.Id))
		val := strings.TrimSpace(string(sel.CurrentValue))
		isModel := (sel.Category != nil && *sel.Category == acp.SessionConfigOptionCategoryModel) ||
			strings.EqualFold(id, "model")
		isThought := (sel.Category != nil && *sel.Category == acp.SessionConfigOptionCategoryThoughtLevel) ||
			strings.EqualFold(id, "effort") ||
			strings.EqualFold(id, "thought_level")
		isMode := (sel.Category != nil && *sel.Category == acp.SessionConfigOptionCategoryMode) ||
			strings.EqualFold(id, "mode")

		switch {
		case isModel:
			if id != "" {
				*modelCfgID = id
			}
			if val != "" {
				meta.ModelID = val
				meta.ModelName = findSelectOptionName(sel.Options, sel.CurrentValue)
			}
		case isThought:
			if val != "" {
				meta.ThoughtLevel = val
			}
		case isMode:
			if val != "" {
				meta.Mode = val
			}
		}
	}
}

func findSelectOptionName(opts acp.SessionConfigSelectOptions, value acp.SessionConfigValueId) string {
	if opts.Ungrouped != nil {
		for _, item := range *opts.Ungrouped {
			if item.Value == value {
				return strings.TrimSpace(item.Name)
			}
		}
	}
	if opts.Grouped != nil {
		for _, grp := range *opts.Grouped {
			for _, item := range grp.Options {
				if item.Value == value {
					return strings.TrimSpace(item.Name)
				}
			}
		}
	}
	return ""
}

func scrubEnv(base []string, drop ...string) []string {
	if len(drop) == 0 {
		return base
	}
	dropSet := make(map[string]struct{}, len(drop))
	for _, name := range drop {
		dropSet[name] = struct{}{}
	}
	out := make([]string, 0, len(base))
	for _, entry := range base {
		name, _, ok := strings.Cut(entry, "=")
		if ok {
			if _, skip := dropSet[name]; skip {
				continue
			}
		}
		out = append(out, entry)
	}
	return out
}

func mergeEnv(base []string, extra map[string]string) []string {
	if len(extra) == 0 {
		return base
	}
	out := make([]string, 0, len(base)+len(extra))
	out = append(out, base...)
	for k, v := range extra {
		out = append(out, k+"="+v)
	}
	return out
}

func truncateString(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "...(truncated)"
}
