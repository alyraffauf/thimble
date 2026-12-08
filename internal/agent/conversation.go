package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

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

	// minTurnToolResultClipBytes is the smallest remaining per-turn budget
	// (JSON-encoded bytes) worth clipping a tool result into; below it the
	// result is replaced by a budget-exceeded error.
	minTurnToolResultClipBytes = 128

	saveSessionTimeout = 5 * time.Second

	historyElisionNotice = "[tool result elided to fit conversation history limit]"
	promptClipNotice     = "\n... [prompt clipped to fit conversation history limit]"
	requestClipNotice    = "\n... [tool result clipped to fit request limit]"
	turnBudgetNotice     = "\n... (turn result budget reached)"
)

var (
	// ErrPromptTooLarge reports that the current review prompt alone exceeds
	// the live request transcript limit, so no provider call is attempted.
	ErrPromptTooLarge = errors.New("review prompt exceeds request transcript limit")

	// ErrTranscriptTooLarge reports that no valid transcript (prompt plus the
	// newest tool call group, clipped) fits the live request limit.
	ErrTranscriptTooLarge = errors.New("review transcript exceeds request transcript limit")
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

// saveSession persists the bounded conversation under sessionID. It reports
// whether a conversation row for sessionID now holds this run's history; false
// means callers must not hand sessionID out as resumable (resume disabled, no
// store, nothing completed to save, or a marshal/store failure).
//
// saveCtx bounds the write; callers derive it from their shutdown budget
// (see ReviewRequest.CleanupContext) rather than the review context, which is
// usually already cancelled or expired by the time the save runs.
func (r *Runner) saveSession(saveCtx context.Context, sessionID, ticketURI string, messages []llm.Message) bool {
	if r.store == nil || !r.cfg.ResumeSessions || sessionID == "" {
		return false
	}
	clean := boundHistoryForPersistence(messages, maxHistoryBytes)
	if len(clean) == 0 {
		return false
	}
	data, err := json.Marshal(clean)
	if err != nil {
		r.logger.Warn("failed to marshal agent conversation", "session_id", sessionID, "err", err)
		return false
	}
	if err := r.store.UpsertAgentConversation(saveCtx, store.AgentConversation{
		SessionID:    sessionID,
		TicketURI:    ticketURI,
		Provider:     r.provider.Name(),
		Model:        r.cfg.Model,
		MessagesJSON: string(data),
	}); err != nil {
		r.logger.Warn("failed to persist agent conversation", "session_id", sessionID, "err", err)
		return false
	}
	return true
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
// maxBytes. When even the newest exchange alone is too large, it is compacted
// by compactExchange instead of being dropped, so a non-empty sanitized history
// always yields a non-empty result.
func boundHistoryForPersistence(messages []llm.Message, maxBytes int) []llm.Message {
	clean := sanitizeHistoryForPersistence(messages)
	if len(clean) == 0 || maxBytes <= 0 {
		return clean
	}

	sizes, err := encodedMessageSizes(clean)
	if err != nil {
		return nil
	}
	if serializedArrayBytes(sizes) <= maxBytes {
		return clean
	}

	// Collect indices of user prompt turns (not tool_result continuations).
	// clean[0] is always a prompt boundary after sanitizing.
	var turnStarts []int
	for i, msg := range clean {
		if isPromptBoundary(msg) {
			turnStarts = append(turnStarts, i)
		}
	}

	// Accumulate complete exchanges from newest backward so we keep the most
	// recent suffix that fits within maxBytes.
	bestStart := -1
	accumBytes := 2 // "[]"
	accumMsgs := 0
	for ex, start := range slices.Backward(turnStarts) {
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
		newest := turnStarts[len(turnStarts)-1]
		return compactExchange(clean[newest:], sizes[newest:], maxBytes)
	}
	out := make([]llm.Message, len(clean)-bestStart)
	copy(out, clean[bestStart:])
	return out
}

// compactExchange shrinks one completed exchange (prompt first, final assistant
// reply last) that alone exceeds maxBytes. sizes holds the encoded size of each
// message in ex.
//
// The result keeps the prompt, the final reply, and the longest newest suffix
// of matched tool_use/tool_result message pairs that fits. Pairs are never
// split: every kept pair is first included with its tool_result contents
// replaced by historyElisionNotice, then pairs are restored to full content
// newest first while the budget allows. Other intermediate messages (assistant
// text, review nudges, malformed pairs) are dropped so the transcript stays a
// valid user/assistant alternation.
//
// As a last resort, when the prompt plus the final reply alone exceed
// maxBytes, the prompt's text is clipped. The final reply is never modified
// because it may carry provider-signed reasoning blocks, so the size floor is
// the final reply plus a prompt reduced to promptClipNotice. Below that floor
// the result exceeds maxBytes but is still non-empty and resumable.
func compactExchange(ex []llm.Message, sizes []int, maxBytes int) []llm.Message {
	last := len(ex) - 1
	prompt, final := ex[0], ex[last]
	base := 2 + sizes[0] + 1 + sizes[last] // [prompt,final]
	if base > maxBytes {
		promptBudget := maxBytes - (base - sizes[0])
		return []llm.Message{clipTextBlocksToFit(prompt, promptBudget, promptClipNotice), final}
	}

	type toolPair struct {
		use, full, elided      llm.Message
		fullBytes, elidedBytes int // both messages plus the comma between them
	}
	var pairs []toolPair // oldest first
	for i := 1; i+1 < last; {
		if !isMatchedToolPair(ex[i], ex[i+1]) {
			i++
			continue
		}
		elided := clipToolResults(ex[i+1], jsonStringLen(historyElisionNotice), historyElisionNotice)
		elidedSize, err := encodedSize(elided)
		if err != nil {
			i += 2
			continue
		}
		pairs = append(pairs, toolPair{
			use:         ex[i],
			full:        ex[i+1],
			elided:      elided,
			fullBytes:   sizes[i] + 1 + sizes[i+1],
			elidedBytes: sizes[i] + 1 + elidedSize,
		})
		i += 2
	}

	used := base
	first := len(pairs)
	for k, pair := range slices.Backward(pairs) {
		add := 1 + pair.elidedBytes
		if used+add > maxBytes {
			break
		}
		used += add
		first = k
	}
	restored := make([]bool, len(pairs))
	for k := len(pairs) - 1; k >= first; k-- {
		extra := pairs[k].fullBytes - pairs[k].elidedBytes
		if used+extra <= maxBytes {
			used += extra
			restored[k] = true
		}
	}

	out := make([]llm.Message, 0, 2+2*(len(pairs)-first))
	out = append(out, prompt)
	for k := first; k < len(pairs); k++ {
		out = append(out, pairs[k].use)
		if restored[k] {
			out = append(out, pairs[k].full)
		} else {
			out = append(out, pairs[k].elided)
		}
	}
	return append(out, final)
}

// boundMessagesForRequest bounds the live request transcript to maxBytes while
// preserving the current prompt and complete tool_use/tool_result pairs. When
// the prompt plus the newest message group still exceed maxBytes, the newest
// group's tool_result contents are clipped (by JSON-encoded size) with
// requestClipNotice. For non-empty messages and maxBytes > 0, a nil error
// guarantees the encoded output fits maxBytes. It returns ErrPromptTooLarge when the current prompt
// alone exceeds maxBytes and ErrTranscriptTooLarge when no valid transcript
// fits, so callers can fail before calling the provider.
func boundMessagesForRequest(messages []llm.Message, maxBytes int) ([]llm.Message, error) {
	if len(messages) == 0 || maxBytes <= 0 {
		return messages, nil
	}
	sizes, err := encodedMessageSizes(messages)
	if err != nil {
		return nil, fmt.Errorf("encode request transcript: %w", err)
	}
	if serializedArrayBytes(sizes) <= maxBytes {
		return messages, nil
	}

	var turnStarts []int
	for i, msg := range messages {
		if isPromptBoundary(msg) {
			turnStarts = append(turnStarts, i)
		}
	}
	if len(turnStarts) == 0 {
		return nil, fmt.Errorf("%w: no user prompt to anchor %d-byte transcript (limit %d)",
			ErrTranscriptTooLarge, serializedArrayBytes(sizes), maxBytes)
	}

	activeStart := turnStarts[len(turnStarts)-1]
	if promptBytes := serializedArrayBytes(sizes[activeStart : activeStart+1]); promptBytes > maxBytes {
		return nil, fmt.Errorf("%w: %d encoded bytes, limit %d", ErrPromptTooLarge, promptBytes, maxBytes)
	}
	activeBytes := serializedArrayBytes(sizes[activeStart:])
	if activeBytes <= maxBytes {
		return prependFittingExchanges(messages, sizes, turnStarts, activeStart, activeBytes, maxBytes), nil
	}
	return boundActiveExchange(messages, sizes, activeStart, maxBytes)
}

func prependFittingExchanges(messages []llm.Message, sizes, turnStarts []int, activeStart, activeBytes, maxBytes int) []llm.Message {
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

func boundActiveExchange(messages []llm.Message, sizes []int, activeStart, maxBytes int) ([]llm.Message, error) {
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
		return out, nil
	}

	used := 2 + sizes[activeStart]
	newest := groups[len(groups)-1]
	if used+1+newest.bytes > maxBytes {
		// The newest group is mandatory (the model needs its latest tool
		// results), so clip its tool_result contents instead of dropping it.
		if newest.end-newest.start != 2 {
			return nil, fmt.Errorf("%w: newest %d-byte message does not fit with the prompt (limit %d)",
				ErrTranscriptTooLarge, newest.bytes, maxBytes)
		}
		use := messages[newest.start]
		resultBudget := maxBytes - used - 1 - sizes[newest.start] - 1
		results, ok := clipToolResultsToFit(messages[newest.start+1], resultBudget, requestClipNotice)
		if !ok {
			return nil, fmt.Errorf("%w: newest tool call group does not fit with the prompt even after clipping results (limit %d)",
				ErrTranscriptTooLarge, maxBytes)
		}
		return append(out, use, results), nil
	}

	keepFrom := len(groups)
	for g, group := range slices.Backward(groups) {
		add := 1 + group.bytes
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
	return out, nil
}

// isMatchedToolPair reports whether use is an assistant tool_use message and
// results is the user message answering exactly its tool IDs: every tool_use
// ID is unique, non-empty, and answered by exactly one tool_result, and every
// tool_result answers one of those IDs.
func isMatchedToolPair(use, results llm.Message) bool {
	if use.Role != llm.RoleAssistant || results.Role != llm.RoleUser {
		return false
	}
	pending := map[string]bool{}
	for _, b := range use.Content {
		if b.Type != llm.BlockToolUse {
			continue
		}
		if b.ID == "" || pending[b.ID] {
			return false
		}
		pending[b.ID] = true
	}
	if len(pending) == 0 {
		return false
	}
	answered := map[string]bool{}
	for _, b := range results.Content {
		if b.Type != llm.BlockToolResult {
			continue
		}
		if !pending[b.ToolUseID] || answered[b.ToolUseID] {
			return false
		}
		answered[b.ToolUseID] = true
	}
	return len(answered) == len(pending)
}

// clipToolResults returns a copy of msg whose tool_result contents are each
// clipped to at most maxContentBytes JSON-encoded bytes (quotes included),
// ending in notice when clipped. maxContentBytes below the encoded notice is
// raised to it, so every clipped content keeps the notice.
func clipToolResults(msg llm.Message, maxContentBytes int, notice string) llm.Message {
	maxContentBytes = max(maxContentBytes, jsonStringLen(notice))
	out := llm.Message{Role: msg.Role, Content: make([]llm.ContentBlock, len(msg.Content))}
	copy(out.Content, msg.Content)
	for i := range out.Content {
		if out.Content[i].Type == llm.BlockToolResult {
			out.Content[i].Content = clipStringToJSONBudget(out.Content[i].Content, maxContentBytes, notice)
		}
	}
	return out
}

// clipToolResultsToFit clips msg's tool_result contents to a uniform encoded
// cap, choosing the largest cap whose encoded message fits maxMsgBytes. It
// reports false when the message does not fit even with every oversized
// content reduced to notice.
func clipToolResultsToFit(msg llm.Message, maxMsgBytes int, notice string) (llm.Message, bool) {
	floor := jsonStringLen(notice)
	hi := floor
	for _, b := range msg.Content {
		if b.Type == llm.BlockToolResult {
			hi = max(hi, jsonStringLen(b.Content))
		}
	}
	build := func(c int) llm.Message { return clipToolResults(msg, c, notice) }
	c, ok := largestFittingCap(floor, hi, maxMsgBytes, func(c int) int { return encodedSizeOrMax(build(c)) })
	if !ok {
		return msg, false
	}
	return build(c), true
}

// clipTextBlocksToFit clips msg's text blocks to a uniform encoded cap so the
// encoded message fits maxMsgBytes when possible. When it cannot fit, every
// oversized text block is reduced to notice (the floor).
func clipTextBlocksToFit(msg llm.Message, maxMsgBytes int, notice string) llm.Message {
	floor := jsonStringLen(notice)
	hi := floor
	for _, b := range msg.Content {
		if b.Type == llm.BlockText {
			hi = max(hi, jsonStringLen(b.Text))
		}
	}
	build := func(c int) llm.Message {
		out := llm.Message{Role: msg.Role, Content: make([]llm.ContentBlock, len(msg.Content))}
		copy(out.Content, msg.Content)
		for i := range out.Content {
			if out.Content[i].Type == llm.BlockText {
				out.Content[i].Text = clipStringToJSONBudget(out.Content[i].Text, c, notice)
			}
		}
		return out
	}
	c, _ := largestFittingCap(floor, hi, maxMsgBytes, func(c int) int { return encodedSizeOrMax(build(c)) })
	return build(c)
}

// largestFittingCap returns the largest c in [lo, hi] with size(c) <= limit,
// assuming size is non-decreasing in c. It returns lo and false when even lo
// does not fit.
func largestFittingCap(lo, hi, limit int, size func(int) int) (int, bool) {
	hi = max(hi, lo)
	if size(lo) > limit {
		return lo, false
	}
	for lo < hi {
		mid := lo + (hi-lo+1)/2
		if size(mid) <= limit {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return lo, true
}

func encodedSize(msg llm.Message) (int, error) {
	raw, err := json.Marshal(msg)
	if err != nil {
		return 0, err
	}
	return len(raw), nil
}

func encodedSizeOrMax(msg llm.Message) int {
	n, err := encodedSize(msg)
	if err != nil {
		return math.MaxInt
	}
	return n
}

func encodedMessageSizes(messages []llm.Message) ([]int, error) {
	sizes := make([]int, len(messages))
	for i, msg := range messages {
		n, err := encodedSize(msg)
		if err != nil {
			return nil, err
		}
		sizes[i] = n
	}
	return sizes, nil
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

// wrapUpTurns is how many turns past max_turns the runner allows, with only
// comment_on_pull_request available, when nothing has been posted yet.
const wrapUpTurns = 2

const wrapUpText = "You have used your turn budget for exploring this pull request, and only `comment_on_pull_request` is available now. Post your review with what you have verified so far. Do not report anything you have not checked, and say briefly which parts of the change you did not get to."

// appendUserText adds text to the trailing user message (normally the latest
// tool results) so the transcript keeps alternating roles and the note does
// not become a new prompt boundary. It appends a user message otherwise.
func appendUserText(messages []llm.Message, text string) []llm.Message {
	block := llm.ContentBlock{Type: llm.BlockText, Text: text}
	if n := len(messages); n > 0 && messages[n-1].Role == llm.RoleUser && hasToolResult(messages[n-1]) {
		last := messages[n-1]
		content := make([]llm.ContentBlock, 0, len(last.Content)+1)
		content = append(content, last.Content...)
		messages[n-1] = llm.Message{Role: last.Role, Content: append(content, block)}
		return messages
	}
	return append(messages, llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{block}})
}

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

// JSON string encoding costs measured from encoding/json at init, so they
// track its escaping rules (which escape <, >, and & and vary across Go
// versions in how invalid UTF-8 is replaced) instead of restating them.
var (
	jsonASCIICost       = measureJSONASCIICosts()
	jsonInvalidByteCost = measureJSONStringCost("\xff")
	jsonLineSepCost     = measureJSONStringCost("\u2028")
)

func measureJSONStringCost(s string) int {
	raw, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	return len(raw) - 2
}

func measureJSONASCIICosts() (t [utf8.RuneSelf]int) {
	for c := range t {
		t[c] = measureJSONStringCost(string(rune(c)))
	}
	return t
}

// jsonRuneCost returns the encoded size of the rune or invalid byte at the
// start of non-empty s, and how many bytes of s it consumes. encoding/json
// replaces each invalid UTF-8 byte individually and escapes U+2028/U+2029.
func jsonRuneCost(s string) (cost, width int) {
	if c := s[0]; c < utf8.RuneSelf {
		return jsonASCIICost[c], 1
	}
	r, size := utf8.DecodeRuneInString(s)
	switch {
	case r == utf8.RuneError && size == 1:
		return jsonInvalidByteCost, 1
	case r == '\u2028' || r == '\u2029':
		return jsonLineSepCost, size
	}
	return size, size
}

// jsonStringLen returns len(json.Marshal(s)) without allocating.
func jsonStringLen(s string) int {
	n := 2
	for i := 0; i < len(s); {
		c, w := jsonRuneCost(s[i:])
		n += c
		i += w
	}
	return n
}

// jsonPrefix returns the longest prefix of s, cut on a rune (or invalid byte)
// boundary, whose JSON-escaped content (quotes excluded) costs at most budget.
func jsonPrefix(s string, budget int) string {
	used := 0
	for i := 0; i < len(s); {
		c, w := jsonRuneCost(s[i:])
		if used+c > budget {
			return s[:i]
		}
		used += c
		i += w
	}
	return s
}

// clipStringToJSONBudget returns s when its JSON encoding (quotes included)
// fits maxEncoded bytes. Otherwise it returns the longest prefix of s followed
// by notice whose encoding fits, or a prefix of notice alone when notice does
// not fit. The result's encoding fits maxEncoded whenever maxEncoded >= 2.
func clipStringToJSONBudget(s string, maxEncoded int, notice string) string {
	if jsonStringLen(s) <= maxEncoded {
		return s
	}
	avail := maxEncoded - jsonStringLen(notice)
	if avail < 0 {
		return jsonPrefix(notice, maxEncoded-2)
	}
	return jsonPrefix(s, avail) + notice
}
