package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/alyraffauf/thimble/internal/config"
	"github.com/alyraffauf/thimble/internal/llm"
	"github.com/alyraffauf/thimble/internal/store"
	"pgregory.net/rapid"
)

// Independent reference oracle helpers (never calling production helpers
// isPromptBoundary/hasToolUse/hasToolResult/serializedArrayBytes).

func refHasBlockType(m llm.Message, blockType string) bool {
	for _, b := range m.Content {
		if b.Type == blockType {
			return true
		}
	}
	return false
}

func refIsNudge(m llm.Message) bool {
	return m.Role == llm.RoleUser &&
		len(m.Content) == 1 &&
		m.Content[0].Type == llm.BlockText &&
		m.Content[0].Text == reviewNudgeText
}

func refIsPromptBoundary(m llm.Message) bool {
	return m.Role == llm.RoleUser && !refHasBlockType(m, llm.BlockToolResult) && !refIsNudge(m)
}

func refMarshalLen(msgs []llm.Message) int {
	raw, err := json.Marshal(msgs)
	if err != nil {
		panic(err)
	}
	return len(raw)
}

func refMsgBytes(msgs []llm.Message) []int {
	out := make([]int, len(msgs))
	for i, m := range msgs {
		raw, err := json.Marshal(m)
		if err != nil {
			panic(err)
		}
		out[i] = len(raw)
	}
	return out
}

func refSliceJSONBytes(lens []int) int {
	if len(lens) == 0 {
		return 2
	}
	n := 2 + len(lens) - 1
	for _, l := range lens {
		n += l
	}
	return n
}

func refSanitize(msgs []llm.Message) []llm.Message {
	end := len(msgs)
	for end > 0 {
		last := msgs[end-1]
		if last.Role == llm.RoleAssistant && !refHasBlockType(last, llm.BlockToolUse) {
			break
		}
		end--
	}
	if end == 0 {
		return nil
	}
	start := 0
	for start < end && !refIsPromptBoundary(msgs[start]) {
		start++
	}
	if start >= end {
		return nil
	}
	out := make([]llm.Message, end-start)
	copy(out, msgs[start:end])
	return out
}

// refBoundForPersistence returns the newest suffix of whole exchanges that
// fits maxBytes. compacted reports that no whole exchange fits, in which case
// production compacts the newest exchange and callers must check the result
// with assertCompactedExchange instead of comparing against want.
func refBoundForPersistence(msgs []llm.Message, maxBytes int) (want []llm.Message, compacted bool) {
	clean := refSanitize(msgs)
	if len(clean) == 0 || maxBytes <= 0 {
		return clean, false
	}
	lens := refMsgBytes(clean)
	if refSliceJSONBytes(lens) <= maxBytes {
		return clean, false
	}
	// Find the earliest prompt boundary whose suffix fits in maxBytes.
	for i := 0; i < len(clean); i++ {
		if !refIsPromptBoundary(clean[i]) {
			continue
		}
		if refSliceJSONBytes(lens[i:]) <= maxBytes {
			out := make([]llm.Message, len(clean)-i)
			copy(out, clean[i:])
			return out, false
		}
	}
	return nil, true
}

type fatalHelper interface {
	Helper()
	Fatalf(format string, args ...any)
}

func refJSONLen(v any) int {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return len(raw)
}

// refToolIDs returns the tool_use IDs (or tool_result IDs) of m in order.
func refToolIDs(m llm.Message, blockType string) []string {
	var ids []string
	for _, b := range m.Content {
		if b.Type == blockType {
			if blockType == llm.BlockToolUse {
				ids = append(ids, b.ID)
			} else {
				ids = append(ids, b.ToolUseID)
			}
		}
	}
	return ids
}

func refSameIDSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	seen := map[string]int{}
	for _, id := range a {
		seen[id]++
	}
	for _, id := range b {
		seen[id]--
	}
	for _, n := range seen {
		if n != 0 {
			return false
		}
	}
	return true
}

func refUniqueNonEmpty(ids []string) bool {
	seen := map[string]bool{}
	for _, id := range ids {
		if id == "" || seen[id] {
			return false
		}
		seen[id] = true
	}
	return true
}

// assertStrictToolPairs checks the provider transcript contract: every
// assistant tool_use message is immediately followed by a user message whose
// tool_result IDs are exactly its tool_use IDs, and every tool_result message
// is immediately preceded by such an assistant message.
func assertStrictToolPairs(t fatalHelper, label string, msgs []llm.Message) {
	t.Helper()
	for i, m := range msgs {
		if m.Role == llm.RoleAssistant && refHasBlockType(m, llm.BlockToolUse) {
			if i+1 >= len(msgs) {
				t.Fatalf("%s: tool_use at index %d has no following tool_result message", label, i)
			}
			next := msgs[i+1]
			uses, results := refToolIDs(m, llm.BlockToolUse), refToolIDs(next, llm.BlockToolResult)
			if next.Role != llm.RoleUser || !refSameIDSet(uses, results) {
				t.Fatalf("%s: tool_use IDs %v at index %d not answered exactly by next message (role=%q ids=%v)", label, uses, i, next.Role, results)
			}
		}
		if refHasBlockType(m, llm.BlockToolResult) {
			if i == 0 || msgs[i-1].Role != llm.RoleAssistant ||
				!refSameIDSet(refToolIDs(msgs[i-1], llm.BlockToolUse), refToolIDs(m, llm.BlockToolResult)) {
				t.Fatalf("%s: tool_result message at index %d not preceded by its matching tool_use message", label, i)
			}
		}
	}
}

// refClippedFrom reports whether got is orig, or a prefix of orig followed by
// notice.
func refClippedFrom(got, orig, notice string) bool {
	if got == orig {
		return true
	}
	body, ok := strings.CutSuffix(got, notice)
	return ok && strings.HasPrefix(orig, body)
}

// assertCompactedExchange checks a boundHistoryForPersistence result for an
// input whose newest exchange alone exceeds budget. It never reuses production
// helpers: it re-derives the newest exchange from the input and checks that
// out keeps its prompt (clipped only at the floor), its final reply verbatim,
// and a newest-first suffix of its matched tool pairs, each either intact or
// with tool_result contents replaced by the elision notice.
func assertCompactedExchange(t fatalHelper, label string, input []llm.Message, out []llm.Message, budget int) {
	t.Helper()
	clean := refSanitize(input)
	if len(clean) == 0 {
		t.Fatalf("%s: compaction expected only for non-empty sanitized input", label)
	}
	exStart := 0
	for i, m := range clean {
		if refIsPromptBoundary(m) {
			exStart = i
		}
	}
	ex := clean[exStart:]
	if len(out) < 2 {
		t.Fatalf("%s: compacted history has %d messages, want prompt and final reply", label, len(out))
	}
	if !reflect.DeepEqual(out[len(out)-1], ex[len(ex)-1]) {
		t.Fatalf("%s: final assistant reply was not preserved verbatim", label)
	}
	prompt := out[0]
	if !refIsPromptBoundary(prompt) || len(prompt.Content) != len(ex[0].Content) {
		t.Fatalf("%s: compacted history does not start with the exchange prompt", label)
	}
	promptClipped := false
	for i, b := range prompt.Content {
		ob := ex[0].Content[i]
		if b.Type == llm.BlockText && ob.Type == llm.BlockText {
			if !refClippedFrom(b.Text, ob.Text, promptClipNotice) {
				t.Fatalf("%s: prompt text block %d is not a clipped prefix of the original", label, i)
			}
			promptClipped = promptClipped || b.Text != ob.Text
			continue
		}
		if !reflect.DeepEqual(b, ob) {
			t.Fatalf("%s: non-text prompt block %d changed", label, i)
		}
	}
	assertStrictToolPairs(t, label, out)

	// Matched pairs in the original exchange (independent of production).
	var origPairs []int
	for i := 1; i+1 < len(ex)-1; i++ {
		u, r := ex[i], ex[i+1]
		ids := refToolIDs(u, llm.BlockToolUse)
		if u.Role == llm.RoleAssistant && r.Role == llm.RoleUser && len(ids) > 0 && refUniqueNonEmpty(ids) &&
			refSameIDSet(ids, refToolIDs(r, llm.BlockToolResult)) {
			origPairs = append(origPairs, i)
			i++
		}
	}
	middle := out[1 : len(out)-1]
	if len(middle)%2 != 0 {
		t.Fatalf("%s: compacted middle has odd length %d", label, len(middle))
	}
	kept := len(middle) / 2
	if kept > len(origPairs) {
		t.Fatalf("%s: kept %d pairs but exchange has only %d", label, kept, len(origPairs))
	}
	if promptClipped && kept > 0 {
		t.Fatalf("%s: prompt clipped while tool pairs were kept", label)
	}
	for k := 0; k < kept; k++ {
		oi := origPairs[len(origPairs)-kept+k]
		gotUse, gotRes := middle[2*k], middle[2*k+1]
		if !reflect.DeepEqual(gotUse, ex[oi]) {
			t.Fatalf("%s: kept pair %d is not the original newest-first tool_use message", label, k)
		}
		origRes := ex[oi+1]
		if len(gotRes.Content) != len(origRes.Content) {
			t.Fatalf("%s: kept pair %d tool_result block count changed", label, k)
		}
		for bi, b := range gotRes.Content {
			ob := origRes.Content[bi]
			if b.Type == llm.BlockToolResult && b.Content != ob.Content && b.Content != historyElisionNotice {
				t.Fatalf("%s: kept pair %d result %d is neither intact nor elided: %q", label, k, bi, b.Content)
			}
			ob.Content = b.Content
			if !reflect.DeepEqual(b, ob) {
				t.Fatalf("%s: kept pair %d result %d changed beyond content", label, k, bi)
			}
		}
	}
	if got := refJSONLen(out); got > budget {
		// Only the documented floor may exceed the budget: the final reply
		// plus a prompt whose text blocks are no larger than the notice.
		if len(out) != 2 {
			t.Fatalf("%s: %d bytes > budget %d but tool pairs were kept", label, got, budget)
		}
		for i, b := range out[0].Content {
			if b.Type == llm.BlockText && refJSONLen(b.Text) > refJSONLen(promptClipNotice) {
				t.Fatalf("%s: %d bytes > budget %d but prompt text block %d was not clipped to the floor", label, got, budget, i)
			}
		}
	}
	if refJSONLen([]llm.Message{ex[0], ex[len(ex)-1]}) <= budget {
		if promptClipped || refJSONLen(out) > budget {
			t.Fatalf("%s: budget %d fits the prompt and final reply but output clipped the prompt or overflowed (%d bytes)", label, budget, refJSONLen(out))
		}
	}
}

// assertPersistedMatchesOracle checks boundHistoryForPersistence against the
// whole-exchange oracle, falling back to compaction checks when no whole
// exchange fits.
func assertPersistedMatchesOracle(t fatalHelper, label string, input, persisted []llm.Message, budget int) {
	t.Helper()
	want, compacted := refBoundForPersistence(input, budget)
	if compacted {
		assertCompactedExchange(t, label, input, persisted, budget)
		return
	}
	if !reflect.DeepEqual(persisted, want) {
		t.Fatalf("%s: diverged from reference oracle: got len=%d want len=%d", label, len(persisted), len(want))
	}
	if budget > 0 && len(persisted) > 0 && refJSONLen(persisted) > budget {
		t.Fatalf("%s: persisted JSON %d > budget %d", label, refJSONLen(persisted), budget)
	}
}

// assertRequestMatchesOracle checks boundMessagesForRequest against the
// unclipped oracle. When the oracle's output overflows the budget, production
// must either clip the newest tool_result contents to fit (keeping all IDs
// paired) or return a justified size error.
func assertRequestMatchesOracle(t fatalHelper, label string, input, got []llm.Message, gotErr error, budget int) {
	t.Helper()
	want := refBoundForRequest(input, budget)
	if budget <= 0 || refJSONLen(want) <= budget {
		if gotErr != nil {
			t.Fatalf("%s: unexpected error %v when oracle output fits", label, gotErr)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: diverged from oracle: got %d, want %d", label, len(got), len(want))
		}
		return
	}
	var lastPrompt llm.Message
	hasPrompt := false
	for _, m := range input {
		if refIsPromptBoundary(m) {
			lastPrompt, hasPrompt = m, true
		}
	}
	if gotErr != nil {
		switch {
		case errors.Is(gotErr, ErrPromptTooLarge):
			if !hasPrompt || refJSONLen([]llm.Message{lastPrompt}) <= budget {
				t.Fatalf("%s: ErrPromptTooLarge but the prompt fits budget %d", label, budget)
			}
		case errors.Is(gotErr, ErrTranscriptTooLarge):
			// Justify: even reducing every oversized newest tool_result to
			// the notice cannot fit.
			floor := append([]llm.Message(nil), want...)
			last := floor[len(floor)-1]
			prev := llm.Message{}
			if len(floor) >= 2 {
				prev = floor[len(floor)-2]
			}
			if hasPrompt && prev.Role == llm.RoleAssistant && refHasBlockType(prev, llm.BlockToolUse) &&
				last.Role == llm.RoleUser && refHasBlockType(last, llm.BlockToolResult) {
				clipped := llm.Message{Role: last.Role, Content: append([]llm.ContentBlock(nil), last.Content...)}
				for i, b := range clipped.Content {
					if b.Type == llm.BlockToolResult && refJSONLen(b.Content) > refJSONLen(requestClipNotice) {
						clipped.Content[i].Content = requestClipNotice
					}
				}
				floor[len(floor)-1] = clipped
				if refJSONLen(floor) <= budget {
					t.Fatalf("%s: ErrTranscriptTooLarge but a clipped transcript of %d bytes fits budget %d", label, refJSONLen(floor), budget)
				}
			}
		default:
			t.Fatalf("%s: unexpected error type %v", label, gotErr)
		}
		return
	}
	if n := refJSONLen(got); n > budget {
		t.Fatalf("%s: %d encoded bytes > budget %d", label, n, budget)
	}
	if len(got) != len(want) {
		t.Fatalf("%s: clipped transcript has %d messages, oracle %d", label, len(got), len(want))
	}
	for i := range want {
		if i < len(want)-1 {
			if !reflect.DeepEqual(got[i], want[i]) {
				t.Fatalf("%s: message %d changed; only the newest tool_result message may be clipped", label, i)
			}
			continue
		}
		if len(got[i].Content) != len(want[i].Content) || got[i].Role != want[i].Role {
			t.Fatalf("%s: newest message shape changed", label)
		}
		for bi, b := range got[i].Content {
			ob := want[i].Content[bi]
			if b.Type == llm.BlockToolResult {
				if !refClippedFrom(b.Content, ob.Content, requestClipNotice) {
					t.Fatalf("%s: tool_result %d is not a clipped prefix of the original", label, bi)
				}
				ob.Content = b.Content
			}
			if !reflect.DeepEqual(b, ob) {
				t.Fatalf("%s: newest block %d changed beyond tool_result content", label, bi)
			}
		}
	}
}

func refBoundForRequest(msgs []llm.Message, maxBytes int) []llm.Message {
	if len(msgs) == 0 || maxBytes <= 0 {
		return msgs
	}
	lens := refMsgBytes(msgs)
	if refSliceJSONBytes(lens) <= maxBytes {
		return msgs
	}
	var boundaries []int
	for i, m := range msgs {
		if refIsPromptBoundary(m) {
			boundaries = append(boundaries, i)
		}
	}
	if len(boundaries) == 0 {
		return msgs
	}
	activeStart := boundaries[len(boundaries)-1]
	if refSliceJSONBytes(lens[activeStart:]) <= maxBytes {
		for _, start := range boundaries {
			if refSliceJSONBytes(lens[start:]) <= maxBytes {
				out := make([]llm.Message, len(msgs)-start)
				copy(out, msgs[start:])
				return out
			}
		}
	}
	// Active exchange exceeds budget: group tool_use + tool_result pairs atomically.
	type grp struct {
		msgs []llm.Message
		lens []int
	}
	var groups []grp
	for i := activeStart + 1; i < len(msgs); {
		if msgs[i].Role == llm.RoleAssistant && refHasBlockType(msgs[i], llm.BlockToolUse) &&
			i+1 < len(msgs) && msgs[i+1].Role == llm.RoleUser && refHasBlockType(msgs[i+1], llm.BlockToolResult) {
			groups = append(groups, grp{msgs: []llm.Message{msgs[i], msgs[i+1]}, lens: []int{lens[i], lens[i+1]}})
			i += 2
		} else {
			groups = append(groups, grp{msgs: []llm.Message{msgs[i]}, lens: []int{lens[i]}})
			i++
		}
	}
	if len(groups) == 0 {
		return []llm.Message{msgs[activeStart]}
	}
	// Always keep the last group; greedily prepend earlier groups that still fit.
	keepFrom := len(groups) - 1
	total := 2 + lens[activeStart]
	for _, l := range groups[keepFrom].lens {
		total += 1 + l
	}
	for g := len(groups) - 2; g >= 0; g-- {
		add := 0
		for _, l := range groups[g].lens {
			add += 1 + l
		}
		if total+add <= maxBytes {
			total += add
			keepFrom = g
		} else {
			break
		}
	}
	out := []llm.Message{msgs[activeStart]}
	for k := keepFrom; k < len(groups); k++ {
		out = append(out, groups[k].msgs...)
	}
	return out
}

func assertNoOrphanedOrSplitToolPairs(t fatalHelper, label string, msgs []llm.Message) {
	t.Helper()
	for i, m := range msgs {
		if refHasBlockType(m, llm.BlockToolResult) {
			if i == 0 {
				t.Fatalf("%s: orphaned tool_result at index 0", label)
			}
			prev := msgs[i-1]
			if prev.Role != llm.RoleAssistant || !refHasBlockType(prev, llm.BlockToolUse) {
				t.Fatalf("%s: tool_result at index %d not preceded by assistant tool_use (prev role=%q)", label, i, prev.Role)
			}
			wantIDs := map[string]bool{}
			for _, b := range prev.Content {
				if b.Type == llm.BlockToolUse {
					wantIDs[b.ID] = true
				}
			}
			for _, b := range m.Content {
				if b.Type == llm.BlockToolResult && !wantIDs[b.ToolUseID] {
					t.Fatalf("%s: tool_result id %q at index %d has no matching tool_use in previous message", label, b.ToolUseID, i)
				}
			}
		}
		if m.Role == llm.RoleAssistant && refHasBlockType(m, llm.BlockToolUse) {
			if i+1 < len(msgs) {
				next := msgs[i+1]
				if next.Role != llm.RoleUser || !refHasBlockType(next, llm.BlockToolResult) {
					t.Fatalf("%s: assistant tool_use at index %d split from tool_result (next role=%q)", label, i, next.Role)
				}
			}
		}
	}
}

type convStateMachine struct {
	messages   []llm.Message
	nextCallID int
	inExchange bool
}

func (m *convStateMachine) AppendUserPrompt(t *rapid.T) {
	text := rapid.StringMatching(`[a-zA-Z0-9 _\-\.]{1,80}`).Draw(t, "prompt")
	if text == reviewNudgeText {
		text += "!"
	}
	// Complete any open pending tool_use before starting a fresh user prompt so
	// well-formed histories preserve tool pair discipline.
	if len(m.messages) > 0 && m.messages[len(m.messages)-1].Role == llm.RoleAssistant &&
		refHasBlockType(m.messages[len(m.messages)-1], llm.BlockToolUse) {
		m.completePendingToolResult(t)
	}
	m.messages = append(m.messages, llm.Message{
		Role:    llm.RoleUser,
		Content: []llm.ContentBlock{{Type: llm.BlockText, Text: text}},
	})
	m.inExchange = true
}

func (m *convStateMachine) AppendToolPair(t *rapid.T) {
	if !m.inExchange {
		m.AppendUserPrompt(t)
	}
	if len(m.messages) > 0 && m.messages[len(m.messages)-1].Role == llm.RoleAssistant &&
		refHasBlockType(m.messages[len(m.messages)-1], llm.BlockToolUse) {
		m.completePendingToolResult(t)
	}
	nCalls := rapid.IntRange(1, 3).Draw(t, "num_calls")
	useBlocks := make([]llm.ContentBlock, 0, nCalls+1)
	if rapid.Bool().Draw(t, "with_assistant_text") {
		useBlocks = append(useBlocks, llm.ContentBlock{
			Type: llm.BlockText,
			Text: rapid.StringMatching(`[a-z0-9 ]{1,40}`).Draw(t, "preface"),
		})
	}
	resBlocks := make([]llm.ContentBlock, 0, nCalls)
	for i := 0; i < nCalls; i++ {
		m.nextCallID++
		id := fmt.Sprintf("call_%d", m.nextCallID)
		useBlocks = append(useBlocks, llm.ContentBlock{
			Type:  llm.BlockToolUse,
			ID:    id,
			Name:  rapid.SampledFrom([]string{"read_file", "list_files", "search_files", "git_diff"}).Draw(t, "tool"),
			Input: json.RawMessage(`{"path":"a.go"}`),
		})
		payloadLen := rapid.IntRange(4, 36).Draw(t, "payload_len")
		resBlocks = append(resBlocks, llm.ContentBlock{
			Type:      llm.BlockToolResult,
			ToolUseID: id,
			Content:   strings.Repeat("x", payloadLen),
			IsError:   rapid.Bool().Draw(t, "is_error"),
		})
	}
	m.messages = append(m.messages,
		llm.Message{Role: llm.RoleAssistant, Content: useBlocks},
		llm.Message{Role: llm.RoleUser, Content: resBlocks},
	)
}

func (m *convStateMachine) AppendPendingToolUse(t *rapid.T) {
	if !m.inExchange {
		m.AppendUserPrompt(t)
	}
	if len(m.messages) > 0 && m.messages[len(m.messages)-1].Role == llm.RoleAssistant &&
		refHasBlockType(m.messages[len(m.messages)-1], llm.BlockToolUse) {
		return
	}
	m.nextCallID++
	id := fmt.Sprintf("call_%d", m.nextCallID)
	m.messages = append(m.messages, llm.Message{
		Role: llm.RoleAssistant,
		Content: []llm.ContentBlock{{
			Type:  llm.BlockToolUse,
			ID:    id,
			Name:  "read_file",
			Input: json.RawMessage(`{"path":"pending.go"}`),
		}},
	})
}

func (m *convStateMachine) completePendingToolResult(t *rapid.T) {
	last := m.messages[len(m.messages)-1]
	var res []llm.ContentBlock
	for _, b := range last.Content {
		if b.Type == llm.BlockToolUse {
			res = append(res, llm.ContentBlock{
				Type:      llm.BlockToolResult,
				ToolUseID: b.ID,
				Content:   "ok:" + b.ID,
			})
		}
	}
	if len(res) > 0 {
		m.messages = append(m.messages, llm.Message{Role: llm.RoleUser, Content: res})
	}
}

func (m *convStateMachine) AppendAssistantReply(t *rapid.T) {
	if !m.inExchange {
		m.AppendUserPrompt(t)
	}
	if len(m.messages) > 0 && m.messages[len(m.messages)-1].Role == llm.RoleAssistant &&
		refHasBlockType(m.messages[len(m.messages)-1], llm.BlockToolUse) {
		m.completePendingToolResult(t)
	}
	reply := rapid.StringMatching(`[a-zA-Z0-9 ,\.]{1,40}`).Draw(t, "reply")
	m.messages = append(m.messages, llm.Message{
		Role:    llm.RoleAssistant,
		Content: []llm.ContentBlock{{Type: llm.BlockText, Text: reply}},
	})
}

func (m *convStateMachine) AppendReviewNudge(t *rapid.T) {
	if !m.inExchange {
		return
	}
	if len(m.messages) > 0 && m.messages[len(m.messages)-1].Role == llm.RoleAssistant &&
		refHasBlockType(m.messages[len(m.messages)-1], llm.BlockToolUse) {
		m.completePendingToolResult(t)
	}
	nudge := llm.Message{
		Role:    llm.RoleUser,
		Content: []llm.ContentBlock{{Type: llm.BlockText, Text: reviewNudgeText}},
	}
	if isPromptBoundary(nudge) {
		t.Fatalf("reviewNudgeText must NEVER be treated as a prompt boundary")
	}
	m.messages = append(m.messages, nudge)
}

func (m *convStateMachine) CompactAndRoundTrip(t *rapid.T) {
	budget := rapid.SampledFrom([]int{0, 128, 256, 512, 1024}).Draw(t, "budget")
	persisted := boundHistoryForPersistence(m.messages, budget)
	assertPersistedMatchesOracle(t, fmt.Sprintf("boundHistoryForPersistence(budget=%d)", budget), m.messages, persisted, budget)
	if len(refSanitize(m.messages)) > 0 && len(persisted) == 0 {
		t.Fatalf("boundHistoryForPersistence(budget=%d) dropped a non-empty sanitized history", budget)
	}
	if len(persisted) > 0 {
		raw, err := json.Marshal(persisted)
		if err != nil {
			t.Fatalf("marshal persisted: %v", err)
		}
		var roundTripped []llm.Message
		if err := json.Unmarshal(raw, &roundTripped); err != nil {
			t.Fatalf("unmarshal persisted: %v", err)
		}
		if !reflect.DeepEqual(persisted, roundTripped) {
			t.Fatalf("JSON round-trip mismatch")
		}
		// Adopt compacted history on half the calls to simulate multi-session resume.
		if rapid.Bool().Draw(t, "adopt_compacted") {
			m.messages = roundTripped
			m.inExchange = true
		}
	}
}

func (m *convStateMachine) Check(t *rapid.T) {
	// Verify sanitizeHistoryForPersistence against oracle.
	san := sanitizeHistoryForPersistence(m.messages)
	wantSan := refSanitize(m.messages)
	if !reflect.DeepEqual(san, wantSan) {
		t.Fatalf("sanitizeHistoryForPersistence diverged from oracle: got %d, want %d", len(san), len(wantSan))
	}
	if len(san) > 0 {
		if !refIsPromptBoundary(san[0]) {
			t.Fatalf("sanitized history does not start on prompt boundary")
		}
		if refIsNudge(san[0]) {
			t.Fatalf("sanitized history starts on reviewNudgeText")
		}
		last := san[len(san)-1]
		if last.Role != llm.RoleAssistant || refHasBlockType(last, llm.BlockToolUse) {
			t.Fatalf("sanitized history does not end on completed assistant turn")
		}
		assertNoOrphanedOrSplitToolPairs(t, "sanitized", san)
	}

	// Check boundHistoryForPersistence and boundMessagesForRequest at a tight
	// pruning budget on every step (CompactAndRoundTrip sweeps multiple budgets).
	const b = 320
	persisted := boundHistoryForPersistence(m.messages, b)
	assertPersistedMatchesOracle(t, "boundHistoryForPersistence(320)", m.messages, persisted, b)
	if len(san) > 0 && len(persisted) == 0 {
		t.Fatalf("boundHistoryForPersistence(%d) dropped a non-empty sanitized history", b)
	}
	if len(persisted) > 0 {
		if refIsNudge(persisted[0]) || !refIsPromptBoundary(persisted[0]) {
			t.Fatalf("boundHistoryForPersistence(%d) invalid start message", b)
		}
		assertNoOrphanedOrSplitToolPairs(t, "persisted", persisted)
	}

	reqMsgs, reqErr := boundMessagesForRequest(m.messages, b)
	assertRequestMatchesOracle(t, "boundMessagesForRequest(320)", m.messages, reqMsgs, reqErr, b)
	if reqErr == nil && len(reqMsgs) > 0 {
		if refIsNudge(reqMsgs[0]) {
			t.Fatalf("boundMessagesForRequest(%d) started on reviewNudgeText", b)
		}
		assertNoOrphanedOrSplitToolPairs(t, "request", reqMsgs)
	}
}

func TestConversationStateMachine(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		sm := &convStateMachine{}
		rt.Repeat(rapid.StateMachineActions(sm))
	})
}

// TestLoadOrStartSessionInvariants checks SQLite persistence/resume invariants
// (matching provider+model, mismatching provider/model, corrupt JSON, ResumeSessions=false).
func TestLoadOrStartSessionInvariants(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	iter := 0
	rapid.Check(t, func(rt *rapid.T) {
		iter++
		resumeEnabled := rapid.Bool().Draw(rt, "resume_enabled")
		savedProvider := rapid.SampledFrom([]string{"anthropic", "openai", "codex"}).Draw(rt, "saved_provider")
		liveProvider := rapid.SampledFrom([]string{"anthropic", "openai", "codex"}).Draw(rt, "live_provider")
		savedModel := rapid.SampledFrom([]string{"m1", "m2"}).Draw(rt, "saved_model")
		liveModel := rapid.SampledFrom([]string{"m1", "m2"}).Draw(rt, "live_model")
		corrupt := rapid.Bool().Draw(rt, "corrupt_json")
		hasCompleteTurn := rapid.Bool().Draw(rt, "has_complete_turn")

		sessionID := fmt.Sprintf("thimble-existing-%d", iter)
		var savedMsgs []llm.Message
		if hasCompleteTurn {
			savedMsgs = []llm.Message{
				{Role: llm.RoleUser, Content: []llm.ContentBlock{{Type: llm.BlockText, Text: "Review PR"}}},
				{Role: llm.RoleAssistant, Content: []llm.ContentBlock{{Type: llm.BlockText, Text: "Looks good"}}},
			}
		} else {
			// Incomplete turn only (trailing tool_use without assistant finish)
			savedMsgs = []llm.Message{
				{Role: llm.RoleUser, Content: []llm.ContentBlock{{Type: llm.BlockText, Text: "Review PR"}}},
				{Role: llm.RoleAssistant, Content: []llm.ContentBlock{{Type: llm.BlockToolUse, ID: "c1", Name: "read_file", Input: json.RawMessage(`{}`)}}},
			}
		}

		payload := "{corrupt-json"
		if !corrupt {
			raw, err := json.Marshal(savedMsgs)
			if err != nil {
				rt.Fatalf("marshal: %v", err)
			}
			payload = string(raw)
		}

		if err := st.UpsertAgentConversation(ctx, store.AgentConversation{
			SessionID:    sessionID,
			TicketURI:    "at://did:plc:repo/org.tangled.track.ticket/r1",
			Provider:     savedProvider,
			Model:        savedModel,
			MessagesJSON: payload,
		}); err != nil {
			rt.Fatalf("upsert conversation: %v", err)
		}

		r := &Runner{
			cfg:      config.AgentConfig{Model: liveModel, ResumeSessions: resumeEnabled},
			provider: &staticNameProvider{name: liveProvider},
			store:    st,
			logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		}

		gotID, gotHist, gotResumed := r.loadOrStartSession(ctx, sessionID)
		wantResumed := resumeEnabled && !corrupt && savedProvider == liveProvider && savedModel == liveModel && hasCompleteTurn
		if gotResumed != wantResumed {
			rt.Fatalf("resumed=%v want %v (resumeEnabled=%v corrupt=%v prov=%s/%s model=%s/%s complete=%v)",
				gotResumed, wantResumed, resumeEnabled, corrupt, savedProvider, liveProvider, savedModel, liveModel, hasCompleteTurn)
		}
		if wantResumed {
			if gotID != sessionID {
				rt.Fatalf("gotID=%q want %q", gotID, sessionID)
			}
			if !reflect.DeepEqual(gotHist, savedMsgs) {
				rt.Fatalf("resumed history mismatch")
			}
		} else {
			if gotID == sessionID || !strings.HasPrefix(gotID, "thimble-") {
				rt.Fatalf("expected fresh session id, got %q", gotID)
			}
			if len(gotHist) != 0 {
				rt.Fatalf("expected empty history on fresh session, got %d", len(gotHist))
			}
		}
	})
}

type staticNameProvider struct{ name string }

func (p *staticNameProvider) Name() string { return p.name }
func (p *staticNameProvider) Chat(context.Context, llm.ChatRequest) (llm.ChatResponse, error) {
	return llm.ChatResponse{}, nil
}

func FuzzUnmarshalConversation(f *testing.F) {
	f.Add([]byte(`[{"role":"user","content":[{"type":"text","text":"hello"}]},{"role":"assistant","content":[{"type":"text","text":"hi"}]}]`), 512)
	f.Add([]byte(`[{"role":"user","content":[{"type":"text","text":"`+reviewNudgeText+`"}]},{"role":"assistant","content":[{"type":"text","text":"done"}]}]`), 256)
	f.Add([]byte(`[{"role":"user","content":[{"type":"tool_result","tool_use_id":"1","content":"orphan"}]},{"role":"assistant","content":[{"type":"tool_use","id":"2","name":"read_file","input":{}}]}]`), 128)
	f.Add([]byte(`[]`), 64)
	f.Add([]byte(`{not-json`), 64)

	f.Fuzz(func(t *testing.T, data []byte, maxBytes int) {
		var msgs []llm.Message
		if err := json.Unmarshal(data, &msgs); err != nil {
			return
		}
		if maxBytes < 0 {
			maxBytes = 0
		}
		if maxBytes > 64*1024 {
			maxBytes = 64 * 1024
		}

		san := sanitizeHistoryForPersistence(msgs)
		if len(san) > 0 {
			if !refIsPromptBoundary(san[0]) {
				t.Fatalf("sanitizeHistoryForPersistence started on non-boundary: %+v", san[0])
			}
			last := san[len(san)-1]
			if last.Role != llm.RoleAssistant || refHasBlockType(last, llm.BlockToolUse) {
				t.Fatalf("sanitizeHistoryForPersistence ended on invalid assistant message: %+v", last)
			}
		}

		persisted := boundHistoryForPersistence(msgs, maxBytes)
		if len(san) > 0 && len(persisted) == 0 {
			t.Fatalf("boundHistoryForPersistence dropped a non-empty sanitized history")
		}
		if len(persisted) > 0 {
			if !refIsPromptBoundary(persisted[0]) || refIsNudge(persisted[0]) {
				t.Fatalf("boundHistoryForPersistence invalid start message")
			}
			last := persisted[len(persisted)-1]
			if last.Role != llm.RoleAssistant || refHasBlockType(last, llm.BlockToolUse) {
				t.Fatalf("boundHistoryForPersistence invalid end message")
			}
			if _, err := json.Marshal(persisted); err != nil {
				t.Fatalf("re-marshal persisted failed: %v", err)
			}
			assertPersistedMatchesOracle(t, "boundHistoryForPersistence", msgs, persisted, maxBytes)
		}

		req, reqErr := boundMessagesForRequest(msgs, maxBytes)
		if _, err := json.Marshal(req); err != nil {
			t.Fatalf("re-marshal request messages failed: %v", err)
		}
		if reqErr == nil && len(msgs) > 0 && maxBytes > 0 && refJSONLen(req) > maxBytes {
			t.Fatalf("boundMessagesForRequest returned %d bytes > maxBytes=%d without error", refJSONLen(req), maxBytes)
		}
		if hasPromptBoundary(msgs) {
			assertRequestMatchesOracle(t, "boundMessagesForRequest", msgs, req, reqErr, maxBytes)
		}
	})
}

func hasPromptBoundary(msgs []llm.Message) bool {
	for _, m := range msgs {
		if refIsPromptBoundary(m) {
			return true
		}
	}
	return false
}

// escapeHeavyPieces inflate under encoding/json: <>& and control characters
// become \u00XX (6 bytes), invalid UTF-8 bytes become � (6 bytes), and
// U+2028/U+2029 are escaped too.
var escapeHeavyPieces = []string{
	"<", ">", "&", "\x00", "\x01", "\x1f", "\x7f", "\n", "\t", "\"", "\\",
	" ", " ", "é", "€", "\U0001F600", "\xff", "\xe2\x82", "\xc3", "a", "Z", " ",
}

// drawHeavyString draws a string of up to maxLen bytes built by repeating a
// drawn unit of escape-heavy pieces (repetition keeps large draws fast). With
// validUTF8 the invalid-byte pieces are excluded so JSON round-trips exactly.
func drawHeavyString(t *rapid.T, label string, minLen, maxLen int, validUTF8 bool) string {
	pieces := escapeHeavyPieces
	if validUTF8 {
		pieces = nil
		for _, p := range escapeHeavyPieces {
			if utf8.ValidString(p) {
				pieces = append(pieces, p)
			}
		}
	}
	n := rapid.IntRange(minLen, maxLen).Draw(t, label+"_len")
	unit := strings.Join(rapid.SliceOfN(rapid.SampledFrom(pieces), 1, 12).Draw(t, label+"_unit"), "")
	var b strings.Builder
	for b.Len() < n {
		b.WriteString(unit)
	}
	return b.String()
}

// drawToolPair draws an assistant tool_use message with 1-4 calls and the
// user message answering every call ID (results possibly reordered).
func drawToolPair(t *rapid.T, nextID *int, maxResultLen int, validUTF8 bool) (llm.Message, llm.Message) {
	n := rapid.IntRange(1, 4).Draw(t, "calls")
	var uses, results []llm.ContentBlock
	if rapid.Bool().Draw(t, "use_preface") {
		uses = append(uses, llm.ContentBlock{Type: llm.BlockText, Text: "checking"})
	}
	for i := 0; i < n; i++ {
		*nextID++
		id := fmt.Sprintf("toolu_%d", *nextID)
		uses = append(uses, llm.ContentBlock{
			Type:  llm.BlockToolUse,
			ID:    id,
			Name:  "read_file",
			Input: json.RawMessage(`{"path":"a.go"}`),
		})
		results = append(results, llm.ContentBlock{
			Type:      llm.BlockToolResult,
			ToolUseID: id,
			Content:   drawHeavyString(t, "result", 0, maxResultLen, validUTF8),
			IsError:   rapid.Bool().Draw(t, "is_error"),
		})
	}
	if rapid.Bool().Draw(t, "reverse_results") {
		for i, j := 0, len(results)-1; i < j; i, j = i+1, j-1 {
			results[i], results[j] = results[j], results[i]
		}
	}
	return llm.Message{Role: llm.RoleAssistant, Content: uses}, llm.Message{Role: llm.RoleUser, Content: results}
}

func textMessage(role, text string) llm.Message {
	return llm.Message{Role: role, Content: []llm.ContentBlock{{Type: llm.BlockText, Text: text}}}
}

// drawCompletedHistory draws 1-3 completed review exchanges, each ending with
// a final assistant reply that has no tool_use.
func drawCompletedHistory(t *rapid.T, maxResultLen int, validUTF8 bool) []llm.Message {
	var msgs []llm.Message
	nextID := 0
	exchanges := rapid.IntRange(1, 3).Draw(t, "exchanges")
	for ex := 0; ex < exchanges; ex++ {
		msgs = append(msgs, textMessage(llm.RoleUser, "Review: "+drawHeavyString(t, "prompt", 1, 2000, validUTF8)))
		pairs := rapid.IntRange(0, 10).Draw(t, "pairs")
		for p := 0; p < pairs; p++ {
			if rapid.IntRange(0, 5).Draw(t, "nudge_roll") == 0 {
				msgs = append(msgs, textMessage(llm.RoleAssistant, "thinking"), textMessage(llm.RoleUser, reviewNudgeText))
			}
			use, res := drawToolPair(t, &nextID, maxResultLen, validUTF8)
			msgs = append(msgs, use, res)
		}
		msgs = append(msgs, textMessage(llm.RoleAssistant, drawHeavyString(t, "final", 1, 200, validUTF8)))
	}
	return msgs
}

// TestBoundHistoryForPersistenceNeverDropsCompletedHistory checks that any
// non-empty sanitized history persists as a non-empty, strictly paired,
// prompt-first and final-reply-last transcript that fits the budget whenever
// the newest prompt plus final reply fit.
func TestBoundHistoryForPersistenceNeverDropsCompletedHistory(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		msgs := drawCompletedHistory(rt, 4000, false)
		budget := rapid.OneOf(
			rapid.IntRange(1, 512),
			rapid.IntRange(512, 16*1024),
			rapid.IntRange(16*1024, 96*1024),
		).Draw(rt, "budget")

		out := boundHistoryForPersistence(msgs, budget)
		if len(out) == 0 {
			rt.Fatalf("boundHistoryForPersistence(budget=%d) returned empty for a completed history", budget)
		}
		if !refIsPromptBoundary(out[0]) {
			rt.Fatalf("persisted history does not start on a prompt")
		}
		if !reflect.DeepEqual(out[len(out)-1], msgs[len(msgs)-1]) {
			rt.Fatalf("persisted history does not end with the newest final reply")
		}
		assertStrictToolPairs(rt, "persisted", out)
		assertPersistedMatchesOracle(rt, "persisted", msgs, out, budget)
	})
}

// buildOversizedReviewExchange builds one completed review exchange made of
// many multi-call tool turns whose encoded size is far above maxHistoryBytes.
func buildOversizedReviewExchange() []llm.Message {
	msgs := []llm.Message{textMessage(llm.RoleUser, "Please review PR pr1 <diff & context>\n"+strings.Repeat("+ line of diff\n", 200))}
	id := 0
	for turn := 0; turn < 40; turn++ {
		var uses, results []llm.ContentBlock
		for c := 0; c < 3; c++ {
			id++
			callID := fmt.Sprintf("toolu_%03d", id)
			uses = append(uses, llm.ContentBlock{
				Type:  llm.BlockToolUse,
				ID:    callID,
				Name:  "read_file",
				Input: json.RawMessage(fmt.Sprintf(`{"path":"pkg/file_%d.go"}`, id)),
			})
			results = append(results, llm.ContentBlock{
				Type:      llm.BlockToolResult,
				ToolUseID: callID,
				Content:   fmt.Sprintf("File %d\n", id) + strings.Repeat("if a < b && c > d {}\n", 120),
			})
		}
		msgs = append(msgs,
			llm.Message{Role: llm.RoleAssistant, Content: uses},
			llm.Message{Role: llm.RoleUser, Content: results},
		)
	}
	return append(msgs, textMessage(llm.RoleAssistant, "Posted review with 2 findings."))
}

func TestSaveSessionPersistsOversizedSingleExchange(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	discard := slog.New(slog.NewTextHandler(io.Discard, nil))
	r := &Runner{
		cfg:      config.AgentConfig{Model: "m1", ResumeSessions: true},
		provider: &staticNameProvider{name: config.ProviderAnthropic},
		store:    st,
		logger:   discard,
	}

	msgs := buildOversizedReviewExchange()
	if n := refJSONLen(msgs); n < 300*1024 {
		t.Fatalf("fixture exchange is %d bytes, want >= 300 KiB", n)
	}
	const sessionID = "thimble-oversized"
	if !r.saveSession(context.Background(), sessionID, "at://did:plc:repo/org.tangled.track.ticket/pr1", msgs) {
		t.Fatalf("saveSession reported failure for an oversized completed exchange")
	}

	conv, err := st.GetAgentConversation(ctx, sessionID)
	if err != nil {
		t.Fatalf("conversation row missing after save: %v", err)
	}
	if len(conv.MessagesJSON) > maxHistoryBytes {
		t.Fatalf("persisted %d bytes > maxHistoryBytes %d", len(conv.MessagesJSON), maxHistoryBytes)
	}
	var saved []llm.Message
	if err := json.Unmarshal([]byte(conv.MessagesJSON), &saved); err != nil {
		t.Fatalf("unmarshal saved conversation: %v", err)
	}
	if !reflect.DeepEqual(saved[0], msgs[0]) {
		t.Fatalf("prompt was not preserved intact")
	}
	if !reflect.DeepEqual(saved[len(saved)-1], msgs[len(msgs)-1]) {
		t.Fatalf("final reply was not preserved intact")
	}
	assertStrictToolPairs(t, "saved", saved)
	assertCompactedExchange(t, "saved", msgs, saved, maxHistoryBytes)
	// The newest tool turn survives with full results.
	if !reflect.DeepEqual(saved[len(saved)-3:len(saved)-1], msgs[len(msgs)-3:len(msgs)-1]) {
		t.Fatalf("newest tool turn was not kept with full results")
	}

	gotID, hist, resumed := r.loadOrStartSession(ctx, sessionID)
	if !resumed || gotID != sessionID {
		t.Fatalf("loadOrStartSession resumed=%v id=%q, want resumed %q", resumed, gotID, sessionID)
	}
	if !reflect.DeepEqual(hist, saved) {
		t.Fatalf("resumed history differs from the saved row")
	}
}

func TestSaveSessionReportsNotPersisted(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	closed, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	_ = closed.Close()

	complete := []llm.Message{textMessage(llm.RoleUser, "Review"), textMessage(llm.RoleAssistant, "Done")}
	incomplete := []llm.Message{textMessage(llm.RoleUser, "Review")}
	discard := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, tc := range []struct {
		name    string
		st      *store.Store
		resume  bool
		session string
		msgs    []llm.Message
		want    bool
	}{
		{"persisted", st, true, "s-ok", complete, true},
		{"resume disabled", st, false, "s-off", complete, false},
		{"no store", nil, true, "s-nil", complete, false},
		{"empty session id", st, true, "", complete, false},
		{"nothing completed", st, true, "s-empty", incomplete, false},
		{"store failure", closed, true, "s-closed", complete, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &Runner{
				cfg:      config.AgentConfig{Model: "m1", ResumeSessions: tc.resume},
				provider: &staticNameProvider{name: config.ProviderAnthropic},
				store:    tc.st,
				logger:   discard,
			}
			if got := r.saveSession(context.Background(), tc.session, "at://t", tc.msgs); got != tc.want {
				t.Fatalf("saveSession = %v, want %v", got, tc.want)
			}
			if tc.session == "" || tc.st != st {
				return
			}
			_, err := st.GetAgentConversation(ctx, tc.session)
			if tc.want != (err == nil) {
				t.Fatalf("row exists = %v, want %v (err=%v)", err == nil, tc.want, err)
			}
		})
	}
}

// drawLiveTranscript draws a live request transcript: completed prior
// exchanges, then the active prompt followed by tool turns, ending on the
// newest tool_result message (or on the prompt when no tool turn ran yet).
func drawLiveTranscript(t *rapid.T) []llm.Message {
	var msgs []llm.Message
	if rapid.Bool().Draw(t, "has_prior") {
		msgs = append(msgs, drawCompletedHistory(t, 600, false)...)
	}
	nextID := 1000
	msgs = append(msgs, textMessage(llm.RoleUser, drawHeavyString(t, "active_prompt", 1, 1500, false)))
	turns := rapid.IntRange(0, 5).Draw(t, "active_turns")
	for i := 0; i < turns; i++ {
		use, res := drawToolPair(t, &nextID, 6000, false)
		msgs = append(msgs, use, res)
	}
	return msgs
}

// TestBoundMessagesForRequestFitsEncodedBudget checks, independently of the
// production size math, that every successful request transcript marshals to
// at most maxBytes, keeps every tool_use answered in the next message, and
// keeps the newest tool turn; errors must be justified by the input.
func TestBoundMessagesForRequestFitsEncodedBudget(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		msgs := drawLiveTranscript(rt)
		budget := rapid.OneOf(
			rapid.IntRange(64, 2048),
			rapid.IntRange(2048, 64*1024),
		).Draw(rt, "budget")

		out, err := boundMessagesForRequest(msgs, budget)
		assertRequestMatchesOracle(rt, "request", msgs, out, err, budget)
		if err != nil {
			return
		}
		if n := refJSONLen(out); n > budget {
			rt.Fatalf("request transcript marshals to %d bytes > budget %d", n, budget)
		}
		if len(out) == 0 || !refIsPromptBoundary(out[0]) {
			rt.Fatalf("request transcript does not start on a prompt")
		}
		assertStrictToolPairs(rt, "request", out)
		gotLast, wantLast := out[len(out)-1], msgs[len(msgs)-1]
		if !reflect.DeepEqual(refToolIDs(gotLast, llm.BlockToolResult), refToolIDs(wantLast, llm.BlockToolResult)) {
			rt.Fatalf("newest tool results were not kept")
		}
	})
}

func TestBoundMessagesForRequestRejectsOversizedPrompt(t *testing.T) {
	prompt := textMessage(llm.RoleUser, strings.Repeat("<&>", 200))
	msgs := []llm.Message{prompt}
	budget := refJSONLen(msgs) - 1
	if _, err := boundMessagesForRequest(msgs, budget); !errors.Is(err, ErrPromptTooLarge) {
		t.Fatalf("boundMessagesForRequest with a %d-byte prompt and budget %d: err=%v, want ErrPromptTooLarge", refJSONLen(msgs), budget, err)
	}
	if out, err := boundMessagesForRequest(msgs, budget+1); err != nil || !reflect.DeepEqual(out, msgs) {
		t.Fatalf("prompt that exactly fits: out=%d err=%v", len(out), err)
	}
}

// FuzzJSONStringClip checks the JSON size helpers against encoding/json and
// that clipping always fits the budget and keeps a prefix of the input.
func FuzzJSONStringClip(f *testing.F) {
	f.Add("plain text", 8)
	f.Add("<script>&amp;</script>", 20)
	f.Add("\x00\x01\x02\n\t\"\\", 12)
	f.Add("\xff\xfe\xe2\x82 invalid", 30)
	f.Add("   separators é € 😀", 16)
	f.Fuzz(func(t *testing.T, s string, budget int) {
		if got, want := jsonStringLen(s), refJSONLen(s); got != want {
			t.Fatalf("jsonStringLen(%q) = %d, json.Marshal length %d", s, got, want)
		}
		budget = 2 + abs(budget)%4096
		clipped := clipStringToJSONBudget(s, budget, turnBudgetNotice)
		if n := refJSONLen(clipped); n > budget {
			t.Fatalf("clipStringToJSONBudget(%q, %d) = %q encodes to %d bytes", s, budget, clipped, n)
		}
		if refJSONLen(s) <= budget && clipped != s {
			t.Fatalf("clipStringToJSONBudget changed a string that fits")
		}
		if !refClippedFrom(clipped, s, turnBudgetNotice) && !strings.HasPrefix(turnBudgetNotice, clipped) {
			t.Fatalf("clipStringToJSONBudget(%q, %d) = %q is neither a clipped prefix nor a notice prefix", s, budget, clipped)
		}
	})
}

func abs(n int) int {
	if n < 0 {
		if n == math.MinInt {
			return math.MaxInt
		}
		return -n
	}
	return n
}
