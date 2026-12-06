package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/alyraffauf/thimble/internal/llm"
	"github.com/alyraffauf/thimble/internal/store"
)

const (
	// maxHistoryBytes caps the serialized conversation history persisted per PR
	// session so long-lived PRs never get wedged at a provider's context limit.
	maxHistoryBytes = 128 * 1024

	// maxRequestHistoryBytes caps the serialized transcript sent on each live
	// provider turn while preserving the current prompt and complete tool
	// call/result pairs.
	maxRequestHistoryBytes = 256 * 1024

	// maxToolCallsPerTurn limits how many tool calls a single assistant turn
	// may execute so one response cannot trigger unbounded work.
	maxToolCallsPerTurn = 16

	// maxTurnToolResultBytes caps aggregate tool result bytes appended in one turn.
	maxTurnToolResultBytes = 96 * 1024

	saveSessionTimeout = 5 * time.Second
)

func (r *Runner) loadOrStartSession(ctx context.Context, resumeID string) (string, []llm.Message, bool) {
	if r.store != nil && r.cfg.ResumeSessions && strings.TrimSpace(resumeID) != "" {
		conv, err := r.store.GetAgentConversation(ctx, resumeID)
		if err == nil && conv.Provider == r.provider.Name() && conv.Model == r.cfg.Model {
			var history []llm.Message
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

func (r *Runner) saveSession(sessionID, ticketURI string, messages []llm.Message) {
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
	saveCtx, cancel := context.WithTimeout(context.Background(), saveSessionTimeout)
	defer cancel()
	if err := r.store.UpsertAgentConversation(saveCtx, store.AgentConversation{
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
// blocks and start on a valid user prompt message.
func sanitizeHistoryForPersistence(messages []llm.Message) []llm.Message {
	end := len(messages)
	for end > 0 {
		last := messages[end-1]
		if last.Role == llm.RoleAssistant && !hasToolUse(last) {
			break
		}
		end--
	}
	if end == 0 {
		return nil
	}
	start := 0
	for start < end {
		if isPromptBoundary(messages[start]) {
			break
		}
		start++
	}
	if start >= end {
		return nil
	}
	out := make([]llm.Message, end-start)
	copy(out, messages[start:end])
	return out
}

// boundHistoryForPersistence sanitizes messages and keeps the newest complete
// exchanges (on clean user prompt boundaries) whose serialized JSON fits within
// maxBytes. Each message is marshaled once in O(n) time.
func boundHistoryForPersistence(messages []llm.Message, maxBytes int) []llm.Message {
	clean := sanitizeHistoryForPersistence(messages)
	if len(clean) == 0 || maxBytes <= 0 {
		return clean
	}

	sizes, ok := encodedMessageSizes(clean)
	if !ok {
		return nil
	}
	if serializedArrayBytes(sizes) <= maxBytes {
		return clean
	}

	// Collect indices of user prompt turns (not tool_result continuations).
	var turnStarts []int
	for i, msg := range clean {
		if isPromptBoundary(msg) {
			turnStarts = append(turnStarts, i)
		}
	}
	if len(turnStarts) == 0 {
		return nil
	}

	// Accumulate complete exchanges from newest backward so we keep the most
	// recent suffix that fits within maxBytes.
	bestStart := -1
	accumBytes := 2 // "[]"
	accumMsgs := 0
	for ex := len(turnStarts) - 1; ex >= 0; ex-- {
		start := turnStarts[ex]
		end := len(clean)
		if ex+1 < len(turnStarts) {
			end = turnStarts[ex+1]
		}
		exBytes := 0
		for i := start; i < end; i++ {
			exBytes += sizes[i]
			if accumMsgs > 0 || i > start {
				exBytes++ // comma separator
			}
		}
		if accumBytes+exBytes > maxBytes {
			break
		}
		accumBytes += exBytes
		accumMsgs += end - start
		bestStart = start
	}
	if bestStart < 0 {
		return nil
	}
	out := make([]llm.Message, len(clean)-bestStart)
	copy(out, clean[bestStart:])
	return out
}

// boundMessagesForRequest bounds the live request transcript to maxBytes while
// preserving the current prompt and complete tool_use/tool_result pairs.
func boundMessagesForRequest(messages []llm.Message, maxBytes int) []llm.Message {
	if len(messages) == 0 || maxBytes <= 0 {
		return messages
	}
	sizes, ok := encodedMessageSizes(messages)
	if !ok || serializedArrayBytes(sizes) <= maxBytes {
		return messages
	}

	var turnStarts []int
	for i, msg := range messages {
		if isPromptBoundary(msg) {
			turnStarts = append(turnStarts, i)
		}
	}
	if len(turnStarts) == 0 {
		return messages
	}

	activeStart := turnStarts[len(turnStarts)-1]
	activeBytes := serializedArrayBytes(sizes[activeStart:])
	if activeBytes <= maxBytes {
		// Fit as many complete prior exchanges before activeStart as possible.
		bestStart := activeStart
		accumBytes := activeBytes
		for ex := len(turnStarts) - 2; ex >= 0; ex-- {
			start := turnStarts[ex]
			end := turnStarts[ex+1]
			exBytes := 0
			for i := start; i < end; i++ {
				exBytes += sizes[i] + 1 // message + comma
			}
			if accumBytes+exBytes > maxBytes {
				break
			}
			accumBytes += exBytes
			bestStart = start
		}
		out := make([]llm.Message, len(messages)-bestStart)
		copy(out, messages[bestStart:])
		return out
	}

	// Active exchange alone exceeds maxBytes: keep the active prompt plus the
	// newest complete message groups (never splitting tool_use from tool_result).
	type msgGroup struct {
		start int
		end   int // exclusive
		bytes int // sum of sizes[start:end] plus internal commas
	}
	var groups []msgGroup
	for i := activeStart + 1; i < len(messages); {
		if messages[i].Role == llm.RoleAssistant && hasToolUse(messages[i]) &&
			i+1 < len(messages) && messages[i+1].Role == llm.RoleUser && hasToolResult(messages[i+1]) {
			groups = append(groups, msgGroup{
				start: i,
				end:   i + 2,
				bytes: sizes[i] + 1 + sizes[i+1],
			})
			i += 2
			continue
		}
		groups = append(groups, msgGroup{
			start: i,
			end:   i + 1,
			bytes: sizes[i],
		})
		i++
	}

	out := []llm.Message{messages[activeStart]}
	if len(groups) == 0 {
		return out
	}

	used := 2 + sizes[activeStart]
	keepFrom := len(groups)
	for g := len(groups) - 1; g >= 0; g-- {
		add := 1 + groups[g].bytes
		// Always retain the most recent group so the model sees its latest tool results.
		if g < len(groups)-1 && used+add > maxBytes {
			break
		}
		used += add
		keepFrom = g
	}
	for g := keepFrom; g < len(groups); g++ {
		out = append(out, messages[groups[g].start:groups[g].end]...)
	}
	return out
}

func encodedMessageSizes(messages []llm.Message) ([]int, bool) {
	sizes := make([]int, len(messages))
	for i, msg := range messages {
		raw, err := json.Marshal(msg)
		if err != nil {
			return nil, false
		}
		sizes[i] = len(raw)
	}
	return sizes, true
}

func serializedArrayBytes(sizes []int) int {
	if len(sizes) == 0 {
		return 2
	}
	total := 2 + (len(sizes) - 1) // brackets + commas
	for _, s := range sizes {
		total += s
	}
	return total
}

const reviewNudgeText = "You have not posted your review yet. Call `comment_on_pull_request` now to post your review (or a brief confirmation if no substantive issues were found)."

func isNudgeMessage(m llm.Message) bool {
	return m.Role == llm.RoleUser &&
		len(m.Content) == 1 &&
		m.Content[0].Type == llm.BlockText &&
		m.Content[0].Text == reviewNudgeText
}

func isPromptBoundary(m llm.Message) bool {
	return m.Role == llm.RoleUser && !hasToolResult(m) && !isNudgeMessage(m)
}

func hasToolUse(m llm.Message) bool {
	for _, b := range m.Content {
		if b.Type == llm.BlockToolUse {
			return true
		}
	}
	return false
}

func hasToolResult(m llm.Message) bool {
	for _, b := range m.Content {
		if b.Type == llm.BlockToolResult {
			return true
		}
	}
	return false
}

func newSessionID() string {
	var buf [16]byte
	_, _ = rand.Read(buf[:])
	return "thimble-" + hex.EncodeToString(buf[:])
}
