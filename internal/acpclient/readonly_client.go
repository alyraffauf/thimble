package acpclient

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/alyraffauf/thimble/internal/mcpserver"
	"github.com/coder/acp-go-sdk"
)

const maxReadTextFileBytes = 2 * 1024 * 1024

// ReadOnlyClient implements acp.Client with read-only local filesystem access
// scoped to workspaceRoot and read-only permission approval.
type ReadOnlyClient struct {
	workspaceRoot string
	mcpName       string
	logger        *slog.Logger

	mu           sync.Mutex
	output       strings.Builder
	meta         SessionMetadata
	modelCfgID   string
	onMetaChange func()
}

func newReadOnlyClient(workspaceRoot, mcpName string, logger *slog.Logger) *ReadOnlyClient {
	if mcpName == "" {
		mcpName = mcpserver.ServerName
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &ReadOnlyClient{
		workspaceRoot: workspaceRoot,
		mcpName:       strings.ToLower(mcpName),
		logger:        logger,
	}
}

// NewReadOnlyClient exposes ReadOnlyClient for direct unit testing.
func NewReadOnlyClient(workspaceRoot, mcpName string, logger *slog.Logger) *ReadOnlyClient {
	return newReadOnlyClient(workspaceRoot, mcpName, logger)
}

func (c *ReadOnlyClient) setOnMetaChange(fn func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onMetaChange = fn
}

func (c *ReadOnlyClient) notifyMetaChange() {
	c.mu.Lock()
	fn := c.onMetaChange
	c.mu.Unlock()
	if fn != nil {
		fn()
	}
}

func (c *ReadOnlyClient) resetOutput() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.output.Reset()
}

func (c *ReadOnlyClient) collectedText() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.output.String()
}

func (c *ReadOnlyClient) setAgentInfo(name, version string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if trimmed := strings.TrimSpace(name); trimmed != "" {
		c.meta.AgentName = trimmed
	}
	if trimmed := strings.TrimSpace(version); trimmed != "" {
		c.meta.AgentVersion = trimmed
	}
}

func (c *ReadOnlyClient) setMode(mode string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if trimmed := strings.TrimSpace(mode); trimmed != "" {
		c.meta.Mode = trimmed
	}
}

func (c *ReadOnlyClient) setFallbackModel(model string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.meta.ModelID == "" && strings.TrimSpace(model) != "" {
		c.meta.ModelID = strings.TrimSpace(model)
	}
}

func (c *ReadOnlyClient) modelConfigID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.modelCfgID
}

func (c *ReadOnlyClient) metadata() SessionMetadata {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.meta
}

func (c *ReadOnlyClient) applySessionState(opts []acp.SessionConfigOption, modes *acp.SessionModeState) {
	c.mu.Lock()
	defer c.mu.Unlock()
	applyConfigOptionsLocked(&c.meta, &c.modelCfgID, opts)
	if modes != nil && string(modes.CurrentModeId) != "" && c.meta.Mode == "" {
		c.meta.Mode = string(modes.CurrentModeId)
	}
}

func (c *ReadOnlyClient) applyConfigOptions(opts []acp.SessionConfigOption) {
	c.mu.Lock()
	defer c.mu.Unlock()
	applyConfigOptionsLocked(&c.meta, &c.modelCfgID, opts)
}

func (c *ReadOnlyClient) ReadTextFile(_ context.Context, params acp.ReadTextFileRequest) (acp.ReadTextFileResponse, error) {
	root, relPath, err := c.openWorkspaceRoot(params.Path)
	if err != nil {
		return acp.ReadTextFileResponse{}, err
	}
	defer func() { _ = root.Close() }()

	file, err := root.Open(relPath)
	if err != nil {
		return acp.ReadTextFileResponse{}, fmt.Errorf("read file %q: %w", params.Path, err)
	}
	defer func() { _ = file.Close() }()

	info, err := file.Stat()
	if err != nil {
		return acp.ReadTextFileResponse{}, fmt.Errorf("stat file %q: %w", params.Path, err)
	}
	if !info.Mode().IsRegular() {
		return acp.ReadTextFileResponse{}, fmt.Errorf("path %q is not a regular file", params.Path)
	}

	if params.Line == nil && params.Limit == nil {
		data, err := io.ReadAll(io.LimitReader(file, maxReadTextFileBytes+1))
		if err != nil {
			return acp.ReadTextFileResponse{}, fmt.Errorf("read file %q: %w", params.Path, err)
		}
		if len(data) > maxReadTextFileBytes {
			return acp.ReadTextFileResponse{}, fmt.Errorf("file %q exceeds %d byte read limit", params.Path, maxReadTextFileBytes)
		}
		return acp.ReadTextFileResponse{Content: string(data)}, nil
	}

	startLine := int64(1)
	if params.Line != nil && *params.Line > 0 {
		startLine = *params.Line
	}
	limitLines := int64(0)
	if params.Limit != nil && *params.Limit > 0 {
		limitLines = *params.Limit
	}

	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 64*1024), maxReadTextFileBytes)

	var (
		b          strings.Builder
		lineNum    int64
		emitted    int64
		totalBytes int
	)
	for scanner.Scan() {
		lineNum++
		if lineNum < startLine {
			continue
		}
		if limitLines > 0 && emitted >= limitLines {
			break
		}
		line := scanner.Text()
		addBytes := len(line)
		if emitted > 0 {
			addBytes++
		}
		if totalBytes+addBytes > maxReadTextFileBytes {
			return acp.ReadTextFileResponse{}, fmt.Errorf("file %q exceeds %d byte read limit", params.Path, maxReadTextFileBytes)
		}
		if emitted > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(line)
		totalBytes += addBytes
		emitted++
	}
	if err := scanner.Err(); err != nil {
		return acp.ReadTextFileResponse{}, fmt.Errorf("scan file %q: %w", params.Path, err)
	}
	return acp.ReadTextFileResponse{Content: b.String()}, nil
}

func (c *ReadOnlyClient) openWorkspaceRoot(requested string) (*os.Root, string, error) {
	if strings.TrimSpace(requested) == "" {
		return nil, "", errors.New("empty file path")
	}
	cleanRoot := filepath.Clean(c.workspaceRoot)
	rootReal, err := filepath.EvalSymlinks(cleanRoot)
	if err != nil {
		rootReal = cleanRoot
	}

	var rel string
	if filepath.IsAbs(requested) {
		cleanReq := filepath.Clean(requested)
		rel, err = filepath.Rel(rootReal, cleanReq)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			// Also accept paths specified via the un-resolved workspaceRoot symlink prefix.
			rel, err = filepath.Rel(cleanRoot, cleanReq)
		}
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return nil, "", fmt.Errorf("path %q is outside workspace root", requested)
		}
	} else {
		rel = filepath.Clean(requested)
		if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return nil, "", fmt.Errorf("path %q is outside workspace root", requested)
		}
	}
	if rel == "." || rel == "" {
		return nil, "", fmt.Errorf("path %q is not a regular file", requested)
	}

	root, err := os.OpenRoot(rootReal)
	if err != nil {
		return nil, "", fmt.Errorf("open workspace root: %w", err)
	}
	return root, rel, nil
}

func (c *ReadOnlyClient) WriteTextFile(_ context.Context, _ acp.WriteTextFileRequest) (acp.WriteTextFileResponse, error) {
	return acp.WriteTextFileResponse{}, acp.NewMethodNotFound("fs/write_text_file")
}

func (c *ReadOnlyClient) CreateTerminal(_ context.Context, _ acp.CreateTerminalRequest) (acp.CreateTerminalResponse, error) {
	return acp.CreateTerminalResponse{}, acp.NewMethodNotFound("terminal/create")
}

func (c *ReadOnlyClient) KillTerminal(_ context.Context, _ acp.KillTerminalRequest) (acp.KillTerminalResponse, error) {
	return acp.KillTerminalResponse{}, acp.NewMethodNotFound("terminal/kill")
}

func (c *ReadOnlyClient) TerminalOutput(_ context.Context, _ acp.TerminalOutputRequest) (acp.TerminalOutputResponse, error) {
	return acp.TerminalOutputResponse{}, acp.NewMethodNotFound("terminal/output")
}

func (c *ReadOnlyClient) ReleaseTerminal(_ context.Context, _ acp.ReleaseTerminalRequest) (acp.ReleaseTerminalResponse, error) {
	return acp.ReleaseTerminalResponse{}, acp.NewMethodNotFound("terminal/release")
}

func (c *ReadOnlyClient) WaitForTerminalExit(_ context.Context, _ acp.WaitForTerminalExitRequest) (acp.WaitForTerminalExitResponse, error) {
	return acp.WaitForTerminalExitResponse{}, acp.NewMethodNotFound("terminal/wait_for_exit")
}

func (c *ReadOnlyClient) CreateElicitation(_ context.Context, _ acp.CreateElicitationRequest) (acp.CreateElicitationResponse, error) {
	return acp.CreateElicitationResponse{}, acp.NewMethodNotFound("session/elicitation")
}

func (c *ReadOnlyClient) CompleteElicitation(_ context.Context, _ acp.CompleteElicitationNotification) error {
	return nil
}

func (c *ReadOnlyClient) SessionUpdate(_ context.Context, params acp.SessionNotification) error {
	upd := params.Update
	switch {
	case upd.AgentMessageChunk != nil && upd.AgentMessageChunk.Content.Text != nil:
		c.mu.Lock()
		c.output.WriteString(upd.AgentMessageChunk.Content.Text.Text)
		c.mu.Unlock()
	case upd.ConfigOptionUpdate != nil:
		c.applyConfigOptions(upd.ConfigOptionUpdate.ConfigOptions)
		c.notifyMetaChange()
	case upd.CurrentModeUpdate != nil:
		c.setMode(string(upd.CurrentModeUpdate.CurrentModeId))
		c.notifyMetaChange()
	case upd.ToolCall != nil:
		c.logger.Debug("acp tool call started",
			"session_id", params.SessionId,
			"tool_call_id", upd.ToolCall.ToolCallId,
			"title", upd.ToolCall.Title,
			"kind", upd.ToolCall.Kind,
		)
	case upd.ToolCallUpdate != nil:
		status, _ := upd.ToolCallUpdate.Status.Value()
		c.logger.Debug("acp tool call updated",
			"session_id", params.SessionId,
			"tool_call_id", upd.ToolCallUpdate.ToolCallId,
			"status", status,
		)
	}
	return nil
}
