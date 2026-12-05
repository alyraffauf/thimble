package acpclient

import (
	"context"
	"strings"

	"github.com/coder/acp-go-sdk"
)

// RequestPermission enforces read-only local execution while allowing read-only
// tool kinds and MCP calls belonging to thimble's built-in MCP server.
func (c *ReadOnlyClient) RequestPermission(_ context.Context, params acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
	allowed := c.isToolCallAllowed(params.ToolCall)
	name, _ := params.ToolCall.Name.Value()
	title, _ := params.ToolCall.Title.Value()
	kind, _ := params.ToolCall.Kind.Value()
	c.logger.Debug("acp permission request", "allowed", allowed, "kind", kind, "name", name, "title", title)

	preferred := []acp.PermissionOptionKind{acp.PermissionOptionKindRejectOnce, acp.PermissionOptionKindRejectAlways}
	if allowed {
		preferred = []acp.PermissionOptionKind{acp.PermissionOptionKindAllowOnce, acp.PermissionOptionKindAllowAlways}
	}
	outcome := acp.NewRequestPermissionOutcomeCancelled()
	if optID, ok := selectOption(params.Options, preferred...); ok {
		outcome = acp.NewRequestPermissionOutcomeSelected(optID)
	}
	return acp.RequestPermissionResponse{Outcome: outcome}, nil
}

// isToolCallAllowed rejects mutating tool kinds before considering the tool's
// name, so an MCP-looking name cannot unlock edit/delete/move/execute/switch_mode.
// An unset kind is the zero ToolKind and matches none of the cases below.
func (c *ReadOnlyClient) isToolCallAllowed(tc acp.ToolCallUpdate) bool {
	kind, _ := tc.Kind.Value()
	switch kind {
	case acp.ToolKindEdit, acp.ToolKindDelete, acp.ToolKindMove, acp.ToolKindExecute, acp.ToolKindSwitchMode:
		return false
	}

	name, _ := tc.Name.Value()
	title, _ := tc.Title.Value()
	if c.isMCPTool(name) || c.isMCPTool(title) {
		return true
	}

	switch kind {
	case acp.ToolKindRead, acp.ToolKindSearch, acp.ToolKindThink, acp.ToolKindFetch:
		return true
	}
	return false
}

// isMCPTool reports whether identifier names a tool of thimble's MCP server
// under any harness naming convention. Separators other than a single "_" may
// appear anywhere in identifier; "thimble__" also covers "mcp__thimble__".
func (c *ReadOnlyClient) isMCPTool(identifier string) bool {
	low := strings.ToLower(strings.TrimSpace(identifier))
	if low == "" {
		return false
	}
	if strings.HasPrefix(low, c.mcpName+"_") {
		return true
	}
	for _, marker := range []string{
		c.mcpName + ":",
		c.mcpName + "/",
		c.mcpName + ".",
		c.mcpName + "__",
		"mcp_" + c.mcpName + "_",
	} {
		if strings.Contains(low, marker) {
			return true
		}
	}
	return false
}

func selectOption(options []acp.PermissionOption, preferred ...acp.PermissionOptionKind) (acp.PermissionOptionId, bool) {
	for _, want := range preferred {
		for _, opt := range options {
			if opt.Kind == want {
				return opt.OptionId, true
			}
		}
	}
	return "", false
}
