package acpclient

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/alyraffauf/thimble/internal/atpauth"
	"github.com/alyraffauf/thimble/internal/config"
	"github.com/alyraffauf/thimble/internal/mcpserver"
	"github.com/alyraffauf/thimble/internal/reviewformat"
	"github.com/coder/acp-go-sdk"
)

const maxCapturedStderr = 8 * 1024

// ReviewRequest configures a single ACP review turn.
type ReviewRequest struct {
	WorkspaceDir    string
	ResumeSessionID string
	ReviewMeta      reviewformat.Meta
	AllowedRepoDID  string
	AllowedRepos    []string
	AllowedRkey     string
	PatchURI        string
	PatchCID        string
	BuildPrompt     func(resumed bool) string
}

// SessionMetadata captures agent and model details reported by the ACP harness.
type SessionMetadata struct {
	AgentName    string
	AgentVersion string
	ModelID      string
	ModelName    string
	ThoughtLevel string
	Mode         string
}

// ReviewResult contains the outcome of a completed ACP review turn.
type ReviewResult struct {
	SessionID      string
	Resumed        bool
	StopReason     acp.StopReason
	OutputText     string
	Metadata       SessionMetadata
	PostedComments []mcpserver.CommentReceipt
}

// Runner spawns ACP harness processes and drives review sessions with read-only
// client capabilities and thimble's built-in reviewer MCP server attached over
// stdio.
type Runner struct {
	acpCfg     config.ACPConfig
	tangledCfg config.TangledConfig
	dataDir    string
	account    string
	mcpBinary  string
	logger     *slog.Logger
}

// NewRunner constructs an ACP Runner from configuration.
func NewRunner(acpCfg config.ACPConfig, tangledCfg config.TangledConfig, dataDir string, logger *slog.Logger) *Runner {
	if logger == nil {
		logger = slog.Default()
	}
	return &Runner{
		acpCfg:     acpCfg,
		tangledCfg: tangledCfg,
		dataDir:    dataDir,
		logger:     logger,
	}
}

// SetAccount sets an explicit stored account handle or DID override forwarded
// to spawned `thimble mcp` subprocesses via `--account`.
func (r *Runner) SetAccount(selector string) {
	r.account = strings.TrimSpace(selector)
}

// SetMCPBinary overrides the executable invoked for `thimble mcp` (useful in tests).
func (r *Runner) SetMCPBinary(path string) {
	r.mcpBinary = path
}

// RunReview starts the configured ACP harness subprocess, attaches `thimble mcp`,
// resumes or creates a session, and runs the review prompt.
func (r *Runner) RunReview(ctx context.Context, req ReviewRequest) (ReviewResult, error) {
	if strings.TrimSpace(r.acpCfg.Command) == "" {
		return ReviewResult{}, errors.New("acp command is empty")
	}
	absWorkspace, err := filepath.Abs(req.WorkspaceDir)
	if err != nil {
		return ReviewResult{}, fmt.Errorf("resolve workspace path %q: %w", req.WorkspaceDir, err)
	}

	cmd := exec.CommandContext(ctx, r.acpCfg.Command, r.acpCfg.Args...)
	cmd.Dir = absWorkspace
	cmd.Env = mergeEnv(scrubEnv(os.Environ(), atpauth.EnvSecretVars()...), r.acpCfg.Env)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return ReviewResult{}, fmt.Errorf("acp stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return ReviewResult{}, fmt.Errorf("acp stdout pipe: %w", err)
	}
	stderrBuf := &boundedBuffer{limit: maxCapturedStderr}
	cmd.Stderr = stderrBuf

	if err := cmd.Start(); err != nil {
		return ReviewResult{}, fmt.Errorf("start acp harness %q: %w", r.acpCfg.Command, err)
	}
	defer func() {
		_ = stdin.Close()
		if cmd.Process != nil {
			_ = cmd.Wait()
		}
	}()

	req.WorkspaceDir = absWorkspace
	res, err := r.RunOnStreams(ctx, stdin, stdout, req)
	if err != nil {
		stderrText := strings.TrimSpace(r.redactSecrets(stderrBuf.String()))
		if stderrText != "" {
			return ReviewResult{}, fmt.Errorf("%w (harness stderr: %s)", err, truncateString(stderrText, 2048))
		}
		return ReviewResult{}, err
	}
	return res, nil
}

// RunOnStreams executes an ACP review session over arbitrary reader/writer streams.
func (r *Runner) RunOnStreams(ctx context.Context, toAgent io.Writer, fromAgent io.Reader, req ReviewRequest) (ReviewResult, error) {
	if req.BuildPrompt == nil {
		return ReviewResult{}, errors.New("BuildPrompt callback is required")
	}
	absWorkspace, err := filepath.Abs(req.WorkspaceDir)
	if err != nil {
		return ReviewResult{}, fmt.Errorf("resolve workspace path %q: %w", req.WorkspaceDir, err)
	}

	sessionDir, err := os.MkdirTemp("", "thimble-mcp-session-*")
	if err != nil {
		return ReviewResult{}, fmt.Errorf("create mcp session dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(sessionDir) }()

	metaPath := filepath.Join(sessionDir, "meta.json")
	receiptsPath := filepath.Join(sessionDir, "receipts.jsonl")

	handler := newReadOnlyClient(absWorkspace, mcpserver.ServerName, r.logger)
	syncMeta := func() {
		if err := r.writeMergedSessionMeta(metaPath, handler.metadata(), req); err != nil {
			r.logger.Warn("failed to sync mcp session metadata", "err", err)
		}
	}
	handler.setOnMetaChange(syncMeta)

	conn := acp.NewClientSideConnection(handler, toAgent, fromAgent)
	conn.SetLogger(r.logger)

	initResp, err := conn.Initialize(ctx, acp.InitializeRequest{
		ProtocolVersion: acp.ProtocolVersionNumber,
		ClientCapabilities: acp.ClientCapabilities{
			Fs: acp.FileSystemCapabilities{
				ReadTextFile:  true,
				WriteTextFile: false,
			},
			Terminal: false,
		},
		ClientInfo: &acp.Implementation{
			Name:    "thimble",
			Version: "0.1.0",
		},
	})
	if err != nil {
		return ReviewResult{}, fmt.Errorf("acp initialize: %w", err)
	}

	if initResp.AgentInfo != nil {
		handler.setAgentInfo(initResp.AgentInfo.Name, initResp.AgentInfo.Version)
	} else if r.acpCfg.Command != "" {
		handler.setAgentInfo(filepath.Base(r.acpCfg.Command), "")
	}
	if err := r.writeMergedSessionMeta(metaPath, handler.metadata(), req); err != nil {
		return ReviewResult{}, fmt.Errorf("write initial mcp session metadata: %w", err)
	}

	mcpBinary := r.resolveMCPBinary()
	mcpServers := []acp.McpServer{
		BuildThimbleMCPServerWithAccount(mcpBinary, r.tangledCfg, r.dataDir, r.account, metaPath, receiptsPath),
	}
	sessionID, resumed, configOpts, modes, err := r.openSession(ctx, conn, initResp.AgentCapabilities, absWorkspace, mcpServers, req.ResumeSessionID)
	if err != nil {
		return ReviewResult{}, err
	}
	handler.applySessionState(configOpts, modes)
	r.configureSessionOverrides(ctx, conn, sessionID, handler)
	if err := r.writeMergedSessionMeta(metaPath, handler.metadata(), req); err != nil {
		return ReviewResult{}, fmt.Errorf("write mcp session metadata: %w", err)
	}

	promptText := req.BuildPrompt(resumed)
	handler.resetOutput()

	promptDone := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Cancel(context.Background(), acp.CancelNotification{SessionId: sessionID})
		case <-promptDone:
		}
	}()

	promptResp, err := conn.Prompt(ctx, acp.PromptRequest{
		SessionId: sessionID,
		Prompt:    []acp.ContentBlock{acp.TextBlock(promptText)},
	})
	close(promptDone)
	if err != nil {
		return ReviewResult{}, fmt.Errorf("acp prompt: %w", err)
	}

	meta := handler.metadata()
	if meta.ModelID == "" && r.acpCfg.Model != "" {
		meta.ModelID = r.acpCfg.Model
	}
	receipts, err := mcpserver.ReadReceipts(receiptsPath)
	if err != nil {
		r.logger.Warn("failed to read mcp comment receipts", "err", err)
	}

	return ReviewResult{
		SessionID:      string(sessionID),
		Resumed:        resumed,
		StopReason:     promptResp.StopReason,
		OutputText:     handler.collectedText(),
		Metadata:       meta,
		PostedComments: receipts,
	}, nil
}

func (r *Runner) writeMergedSessionMeta(metaPath string, sm SessionMetadata, req ReviewRequest) error {
	merged := req.ReviewMeta
	if sm.AgentName != "" {
		merged.AgentName = sm.AgentName
	}
	if sm.AgentVersion != "" {
		merged.AgentVersion = sm.AgentVersion
	}
	if sm.ModelID != "" {
		merged.ModelID = sm.ModelID
	} else if merged.ModelID == "" && r.acpCfg.Model != "" {
		merged.ModelID = r.acpCfg.Model
	}
	if sm.ModelName != "" {
		merged.ModelName = sm.ModelName
	}
	if sm.ThoughtLevel != "" {
		merged.ThoughtLevel = sm.ThoughtLevel
	}
	return mcpserver.WriteSessionContext(metaPath, mcpserver.SessionContext{
		Meta:           merged,
		AllowedRepoDID: req.AllowedRepoDID,
		AllowedRepos:   req.AllowedRepos,
		AllowedRkey:    req.AllowedRkey,
		PatchURI:       req.PatchURI,
		PatchCID:       req.PatchCID,
	})
}

func (r *Runner) redactSecrets(s string) string {
	if pw, err := atpauth.ResolveEnvAppPassword(); err == nil && strings.TrimSpace(pw) != "" {
		s = strings.ReplaceAll(s, pw, "[REDACTED]")
	}
	return s
}

type boundedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	remaining := b.limit - b.buf.Len()
	if remaining > 0 {
		if len(p) > remaining {
			_, _ = b.buf.Write(p[:remaining])
		} else {
			_, _ = b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *boundedBuffer) String() string {
	return b.buf.String()
}

func (r *Runner) configureSessionOverrides(ctx context.Context, conn *acp.ClientSideConnection, sessionID acp.SessionId, handler *ReadOnlyClient) {
	if r.acpCfg.Mode != "" {
		if _, err := conn.SetSessionMode(ctx, acp.SetSessionModeRequest{
			SessionId: sessionID,
			ModeId:    acp.SessionModeId(r.acpCfg.Mode),
		}); err != nil {
			r.logger.Warn("acp set_session_mode failed; continuing with default mode", "mode", r.acpCfg.Mode, "err", err)
		} else {
			handler.setMode(r.acpCfg.Mode)
		}
	}
	if r.acpCfg.Model != "" {
		modelConfigID := handler.modelConfigID()
		if modelConfigID == "" {
			modelConfigID = "model"
		}
		if setResp, err := conn.SetSessionConfigOption(ctx, acp.SetSessionConfigOptionRequest{
			ValueId: &acp.SetSessionConfigOptionValueId{
				SessionId: sessionID,
				ConfigId:  acp.SessionConfigId(modelConfigID),
				Value:     acp.SessionConfigValueId(r.acpCfg.Model),
			},
		}); err != nil {
			r.logger.Warn("acp set_session_config_option(model) failed; continuing with default model", "model", r.acpCfg.Model, "err", err)
		} else {
			handler.applyConfigOptions(setResp.ConfigOptions)
			handler.setFallbackModel(r.acpCfg.Model)
		}
	}
}

func (r *Runner) openSession(
	ctx context.Context,
	conn *acp.ClientSideConnection,
	caps acp.AgentCapabilities,
	workspaceDir string,
	mcpServers []acp.McpServer,
	resumeSessionID string,
) (acp.SessionId, bool, []acp.SessionConfigOption, *acp.SessionModeState, error) {
	if r.acpCfg.ResumeSessions && resumeSessionID != "" {
		sid := acp.SessionId(resumeSessionID)
		if caps.SessionCapabilities.Resume != nil {
			resp, err := conn.ResumeSession(ctx, acp.ResumeSessionRequest{
				SessionId:  sid,
				Cwd:        workspaceDir,
				McpServers: mcpServers,
			})
			if err == nil {
				return sid, true, resp.ConfigOptions, resp.Modes, nil
			}
			r.logger.Warn("acp resume_session failed; falling back to new session", "session_id", resumeSessionID, "err", err)
		} else if caps.LoadSession {
			resp, err := conn.LoadSession(ctx, acp.LoadSessionRequest{
				SessionId:  sid,
				Cwd:        workspaceDir,
				McpServers: mcpServers,
			})
			if err == nil {
				return sid, true, resp.ConfigOptions, resp.Modes, nil
			}
			r.logger.Warn("acp load_session failed; falling back to new session", "session_id", resumeSessionID, "err", err)
		}
	}

	sess, err := conn.NewSession(ctx, acp.NewSessionRequest{
		Cwd:        workspaceDir,
		McpServers: mcpServers,
	})
	if err != nil {
		return "", false, nil, nil, fmt.Errorf("acp new_session: %w", err)
	}
	return sess.SessionId, false, sess.ConfigOptions, sess.Modes, nil
}
