package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/alyraffauf/thimble/internal/config"
	"github.com/alyraffauf/thimble/internal/store"
)

const (
	// maxHistoryBytes caps the serialized conversation history persisted per PR
	// session so long-lived PRs never get wedged at a provider's context limit.
	maxHistoryBytes = 128 * 1024

	baseSystemPrompt = `You are thimble, an automated code reviewer for Tangled pull requests.

You have read-only tools scoped to the checked-out PR worktree (read_file, list_files, search_files, git_diff, git_log, git_show) and in-process Tangled tools (view_pull_request, diff_pull_request, list_issues, view_issue, view_repo, list_pipelines, view_pipeline, pipeline_status, pipeline_logs, comment_on_pull_request).

Workflow:
1. Inspect the diff and read surrounding files in the worktree to verify every finding against actual code.
2. Focus on real bugs, edge cases, security issues, concurrency hazards, error handling, and broken assumptions. Skip formatting or style nitpicks.
3. Reference exact locations. When a Tangled Diff URL is provided in the prompt, link diff lines using Tangled inline comment format: [` + "`path/to/file.go:24`" + `](<<Diff URL>#file-path/to/file.go:R24>) (use :R<line> for new/head lines or :L<line> for old/base lines). Explain why each issue matters and include a concrete fix in a fenced code or diff block.
4. Post your review by calling comment_on_pull_request with the target repo and rkey. You may post a single summary comment with inline links or optionally post separate focused inline comments for individual findings. Pass only the Markdown review body; thimble automatically adds its bot header.
5. If you find no substantive issues, post a concise comment confirming what you inspected.`
)

// ErrMaxTurnsWithoutReview is returned when the agent loop exhausts max_turns
// without posting any comment on the pull request.
var ErrMaxTurnsWithoutReview = errors.New("review exhausted max_turns without posting a comment")

// RunnerOptions wires dependencies into the review Runner.
type RunnerOptions struct {
	Config   config.AgentConfig
	Provider Provider
	Tangled  TangledService
	Store    *store.Store
	Version  string
	Logger   *slog.Logger
}

// Runner executes PR reviews in-process using a direct LLM provider, jailed
// read-only workspace tools, in-process Tangled tools, and SQLite conversation
// persistence. It implements daemon.ReviewRunner.
type Runner struct {
	cfg      config.AgentConfig
	provider Provider
	tangled  TangledService
	store    *store.Store
	version  string
	logger   *slog.Logger
}

// NewRunner constructs a review Runner.
func NewRunner(opts RunnerOptions) (*Runner, error) {
	if opts.Provider == nil {
		return nil, errors.New("agent runner requires provider")
	}
	if opts.Tangled == nil {
		return nil, errors.New("agent runner requires tangled service")
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	version := strings.TrimSpace(opts.Version)
	if version == "" {
		version = "dev"
	}
	return &Runner{
		cfg:      opts.Config,
		provider: opts.Provider,
		tangled:  opts.Tangled,
		store:    opts.Store,
		version:  version,
		logger:   logger,
	}, nil
}

// RunReview runs a bounded multi-turn tool-calling review session against the
// checked-out workspace and returns the ReviewResult expected by daemon.Daemon.
func (r *Runner) RunReview(ctx context.Context, req ReviewRequest) (ReviewResult, error) {
	if req.BuildPrompt == nil {
		return ReviewResult{}, errors.New("BuildPrompt callback is required")
	}

	localTools, err := newLocalTools(req.WorkspaceDir, req.BaseOID, req.HeadOID)
	if err != nil {
		return ReviewResult{}, fmt.Errorf("init local review tools: %w", err)
	}

	agentName := "thimble/" + r.provider.Name()
	meta := req.ReviewMeta
	meta.AgentName = agentName
	meta.AgentVersion = r.version
	if meta.ModelID == "" {
		meta.ModelID = r.cfg.Model
	}
	if meta.ThoughtLevel == "" {
		meta.ThoughtLevel = r.cfg.ReasoningEffort
	}

	tangledBox := newTangledToolbox(r.tangled, SessionContext{
		Meta:           meta,
		AllowedRepoDID: req.AllowedRepoDID,
		AllowedRepos:   req.AllowedRepos,
		AllowedRkey:    req.AllowedRkey,
		TicketURI:      req.TicketURI,
		TicketCID:      req.TicketCID,
		BaseOID:        req.BaseOID,
		HeadOID:        req.HeadOID,
		PinnedDiff:     req.PinnedDiff,
	})

	allTools := append(localTools, tangledBox.tools()...)
	toolDefs := make([]ToolDef, 0, len(allTools))
	toolMap := make(map[string]ToolHandler, len(allTools))
	for _, t := range allTools {
		toolDefs = append(toolDefs, t.Def)
		toolMap[t.Def.Name] = t.Handler
	}

	sessionID, messages, resumed := r.loadOrStartSession(ctx, req.ResumeSessionID)
	promptText := req.BuildPrompt(resumed)
	messages = append(messages, Message{
		Role:    RoleUser,
		Content: []ContentBlock{{Type: BlockText, Text: promptText}},
	})

	systemPrompt := r.buildSystemPrompt()
	maxTurns := r.cfg.MaxTurns
	if maxTurns < 1 {
		maxTurns = 24
	}
	maxTokens := r.cfg.MaxTokens
	if maxTokens < 256 {
		maxTokens = 8192
	}

	var (
		totalUsage    Usage
		resolvedModel = r.cfg.Model
		lastText      strings.Builder
		stopReason    = StopMaxTurns
		nudged        bool
		turnsUsed     int
	)

	buildResult := func() ReviewResult {
		return ReviewResult{
			SessionID:  sessionID,
			Resumed:    resumed,
			StopReason: stopReason,
			OutputText: lastText.String(),
			Metadata: SessionMetadata{
				AgentName:    agentName,
				AgentVersion: r.version,
				ModelID:      resolvedModel,
			},
			PostedComments: tangledBox.receipts,
		}
	}

	for turn := 0; turn < maxTurns; turn++ {
		turnsUsed = turn + 1
		resp, err := r.provider.Chat(ctx, ChatRequest{
			Model:           r.cfg.Model,
			System:          systemPrompt,
			Messages:        messages,
			Tools:           toolDefs,
			MaxTokens:       maxTokens,
			SessionID:       sessionID,
			ReasoningEffort: r.cfg.ReasoningEffort,
		})
		if err != nil {
			// If comment_on_pull_request already succeeded on an earlier turn,
			// preserve the receipts and return success so replay never posts a
			// duplicate review.
			if len(tangledBox.receipts) > 0 {
				r.logger.Warn("agent turn failed after comment was already posted; completing review to avoid duplicate posts",
					"turn", turnsUsed,
					"provider", r.provider.Name(),
					"comments_posted", len(tangledBox.receipts),
					"err", err,
				)
				r.saveSession(sessionID, req.TicketURI, messages)
				return buildResult(), nil
			}
			return ReviewResult{}, fmt.Errorf("agent turn %d (%s): %w", turnsUsed, r.provider.Name(), err)
		}

		totalUsage.InputTokens += resp.Usage.InputTokens
		totalUsage.OutputTokens += resp.Usage.OutputTokens
		totalUsage.CacheReadTokens += resp.Usage.CacheReadTokens
		totalUsage.CacheCreateTokens += resp.Usage.CacheCreateTokens

		if strings.TrimSpace(resp.Model) != "" {
			resolvedModel = resp.Model
			tangledBox.setModelID(resolvedModel)
		}

		if len(resp.Content) > 0 {
			messages = append(messages, Message{
				Role:    RoleAssistant,
				Content: resp.Content,
			})
		}

		var toolUses []ContentBlock
		for _, block := range resp.Content {
			switch block.Type {
			case BlockText:
				if block.Text != "" {
					if lastText.Len() > 0 {
						lastText.WriteString("\n")
					}
					lastText.WriteString(block.Text)
				}
			case BlockToolUse:
				toolUses = append(toolUses, block)
			}
		}

		if len(toolUses) > 0 {
			results := make([]ContentBlock, 0, len(toolUses))
			for _, call := range toolUses {
				if ctx.Err() != nil {
					if len(tangledBox.receipts) > 0 {
						r.logger.Warn("review context cancelled after comment was already posted; completing review to avoid duplicate posts",
							"comments_posted", len(tangledBox.receipts),
							"err", ctx.Err(),
						)
						r.saveSession(sessionID, req.TicketURI, messages)
						return buildResult(), nil
					}
					return ReviewResult{}, ctx.Err()
				}
				out, toolErr := executeTool(ctx, toolMap, call)
				block := ContentBlock{
					Type:      BlockToolResult,
					ToolUseID: call.ID,
					Content:   out,
				}
				if toolErr != nil {
					block.IsError = true
					block.Content = "Error: " + toolErr.Error()
					r.logger.Debug("agent tool returned error",
						"tool", call.Name,
						"err", toolErr,
					)
				}
				results = append(results, block)
			}
			messages = append(messages, Message{
				Role:    RoleUser,
				Content: results,
			})
			continue
		}

		if len(tangledBox.receipts) == 0 && !nudged && turn+1 < maxTurns {
			nudged = true
			messages = append(messages, Message{
				Role: RoleUser,
				Content: []ContentBlock{{
					Type: BlockText,
					Text: "You have not posted your review yet. Call `comment_on_pull_request` now to post your review (or a brief confirmation if no substantive issues were found).",
				}},
			})
			continue
		}

		if resp.StopReason == StopMaxTokens {
			stopReason = StopMaxTokens
		} else {
			stopReason = StopEndTurn
		}
		break
	}

	r.saveSession(sessionID, req.TicketURI, messages)

	r.logger.Info("review loop finished",
		"provider", r.provider.Name(),
		"model", resolvedModel,
		"turns", turnsUsed,
		"resumed", resumed,
		"input_tokens", totalUsage.InputTokens,
		"output_tokens", totalUsage.OutputTokens,
		"cache_read_tokens", totalUsage.CacheReadTokens,
		"cache_create_tokens", totalUsage.CacheCreateTokens,
		"stop_reason", stopReason,
	)

	res := buildResult()
	if stopReason == StopMaxTurns && len(res.PostedComments) == 0 {
		return res, fmt.Errorf("%w (turns=%d)", ErrMaxTurnsWithoutReview, turnsUsed)
	}
	return res, nil
}

func (tb *tangledToolbox) setModelID(modelID string) {
	if strings.TrimSpace(modelID) != "" {
		tb.sessionCtx.Meta.ModelID = strings.TrimSpace(modelID)
	}
}

func (r *Runner) buildSystemPrompt() string {
	extra := strings.TrimSpace(r.cfg.SystemPrompt)
	if extra == "" {
		return baseSystemPrompt
	}
	return baseSystemPrompt + "\n\nAdditional repository/reviewer instructions:\n" + extra
}

func (r *Runner) loadOrStartSession(ctx context.Context, resumeID string) (string, []Message, bool) {
	if r.store != nil && r.cfg.ResumeSessions && strings.TrimSpace(resumeID) != "" {
		conv, err := r.store.GetAgentConversation(ctx, resumeID)
		if err == nil && conv.Provider == r.provider.Name() && conv.Model == r.cfg.Model {
			var history []Message
			if uerr := json.Unmarshal([]byte(conv.MessagesJSON), &history); uerr == nil && len(history) > 0 {
				history = boundHistoryForPersistence(history, maxHistoryBytes)
				if len(history) > 0 {
					return resumeID, history, true
				}
			} else if uerr != nil {
				r.logger.Warn("corrupt saved agent conversation; starting fresh session",
					"session_id", resumeID,
					"err", uerr,
				)
			}
		} else if err != nil && !errors.Is(err, store.ErrNotFound) {
			r.logger.Warn("failed to load agent conversation; starting fresh session",
				"session_id", resumeID,
				"err", err,
			)
		}
	}
	return newSessionID(), nil, false
}

func (r *Runner) saveSession(sessionID, ticketURI string, messages []Message) {
	if r.store == nil || !r.cfg.ResumeSessions || sessionID == "" {
		return
	}
	clean := boundHistoryForPersistence(messages, maxHistoryBytes)
	if len(clean) == 0 {
		return
	}
	data, err := json.Marshal(clean)
	if err != nil {
		r.logger.Warn("failed to marshal agent conversation", "session_id", sessionID, "err", err)
		return
	}
	if err := r.store.UpsertAgentConversation(context.Background(), store.AgentConversation{
		SessionID:    sessionID,
		TicketURI:    ticketURI,
		Provider:     r.provider.Name(),
		Model:        r.cfg.Model,
		MessagesJSON: string(data),
	}); err != nil {
		r.logger.Warn("failed to persist agent conversation", "session_id", sessionID, "err", err)
	}
}

// sanitizeHistoryForPersistence trims any incomplete trailing turn so saved
// histories always end with an assistant message that has no pending tool_use
// blocks. This ensures resumed turns alternate user/assistant roles cleanly.
func sanitizeHistoryForPersistence(messages []Message) []Message {
	end := len(messages)
	for end > 0 {
		last := messages[end-1]
		if last.Role == RoleAssistant && !hasToolUse(last) {
			break
		}
		end--
	}
	if end == 0 {
		return nil
	}
	out := make([]Message, end)
	copy(out, messages[:end])
	return out
}

// boundHistoryForPersistence sanitizes messages and drops oldest complete
// exchanges (on clean user prompt boundaries) until the serialized JSON fits
// within maxBytes, preventing resumed PR sessions from hitting provider context
// limits permanently.
func boundHistoryForPersistence(messages []Message, maxBytes int) []Message {
	clean := sanitizeHistoryForPersistence(messages)
	if len(clean) == 0 || maxBytes <= 0 {
		return clean
	}

	fits := func(slice []Message) bool {
		raw, err := json.Marshal(slice)
		return err == nil && len(raw) <= maxBytes
	}
	if fits(clean) {
		return clean
	}

	// Collect indices of user prompt turns (not tool_result continuations).
	var turnStarts []int
	for i, msg := range clean {
		if msg.Role == RoleUser && !hasToolResult(msg) {
			turnStarts = append(turnStarts, i)
		}
	}
	for _, start := range turnStarts[1:] {
		candidate := clean[start:]
		if fits(candidate) {
			out := make([]Message, len(candidate))
			copy(out, candidate)
			return out
		}
	}
	return nil
}

func hasToolUse(m Message) bool {
	for _, b := range m.Content {
		if b.Type == BlockToolUse {
			return true
		}
	}
	return false
}

func hasToolResult(m Message) bool {
	for _, b := range m.Content {
		if b.Type == BlockToolResult {
			return true
		}
	}
	return false
}

func executeTool(ctx context.Context, toolMap map[string]ToolHandler, call ContentBlock) (string, error) {
	handler, ok := toolMap[call.Name]
	if !ok {
		return "", fmt.Errorf("unknown tool %q", call.Name)
	}
	input := call.Input
	if len(input) == 0 {
		input = json.RawMessage(`{}`)
	}
	return handler(ctx, input)
}

func newSessionID() string {
	var buf [16]byte
	_, _ = rand.Read(buf[:])
	return "thimble-" + hex.EncodeToString(buf[:])
}
