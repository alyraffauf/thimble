package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"reflect"
	"strings"
	"testing"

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

func refBoundForPersistence(msgs []llm.Message, maxBytes int) []llm.Message {
	clean := refSanitize(msgs)
	if len(clean) == 0 || maxBytes <= 0 {
		return clean
	}
	lens := refMsgBytes(clean)
	if refSliceJSONBytes(lens) <= maxBytes {
		return clean
	}
	// Find the earliest prompt boundary whose suffix fits in maxBytes.
	for i := 0; i < len(clean); i++ {
		if !refIsPromptBoundary(clean[i]) {
			continue
		}
		if refSliceJSONBytes(lens[i:]) <= maxBytes {
			out := make([]llm.Message, len(clean)-i)
			copy(out, clean[i:])
			return out
		}
	}
	return nil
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

func assertNoOrphanedOrSplitToolPairs(t *rapid.T, label string, msgs []llm.Message) {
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
	wantPersisted := refBoundForPersistence(m.messages, budget)
	if !reflect.DeepEqual(persisted, wantPersisted) {
		t.Fatalf("boundHistoryForPersistence(budget=%d) diverged from reference oracle:\ngot  len=%d\nwant len=%d", budget, len(persisted), len(wantPersisted))
	}
	if len(persisted) > 0 {
		raw, err := json.Marshal(persisted)
		if err != nil {
			t.Fatalf("marshal persisted: %v", err)
		}
		if budget > 0 && len(raw) > budget {
			t.Fatalf("persisted JSON %d > budget %d", len(raw), budget)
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
	wantPersisted := refBoundForPersistence(m.messages, b)
	if !reflect.DeepEqual(persisted, wantPersisted) {
		t.Fatalf("boundHistoryForPersistence(%d) diverged from oracle: got %d, want %d", b, len(persisted), len(wantPersisted))
	}
	if len(persisted) > 0 {
		if refMarshalLen(persisted) > b {
			t.Fatalf("boundHistoryForPersistence(%d) exceeded budget: %d", b, refMarshalLen(persisted))
		}
		if refIsNudge(persisted[0]) || !refIsPromptBoundary(persisted[0]) {
			t.Fatalf("boundHistoryForPersistence(%d) invalid start message", b)
		}
		assertNoOrphanedOrSplitToolPairs(t, "persisted", persisted)
	}

	reqMsgs := boundMessagesForRequest(m.messages, b)
	wantReq := refBoundForRequest(m.messages, b)
	if !reflect.DeepEqual(reqMsgs, wantReq) {
		t.Fatalf("boundMessagesForRequest(%d) diverged from oracle: got %d, want %d", b, len(reqMsgs), len(wantReq))
	}
	if len(reqMsgs) > 0 {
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
		if len(persisted) > 0 {
			if !refIsPromptBoundary(persisted[0]) || refIsNudge(persisted[0]) {
				t.Fatalf("boundHistoryForPersistence invalid start message")
			}
			last := persisted[len(persisted)-1]
			if last.Role != llm.RoleAssistant || refHasBlockType(last, llm.BlockToolUse) {
				t.Fatalf("boundHistoryForPersistence invalid end message")
			}
			raw, err := json.Marshal(persisted)
			if err != nil {
				t.Fatalf("re-marshal persisted failed: %v", err)
			}
			if maxBytes > 0 && len(raw) > maxBytes {
				t.Fatalf("boundHistoryForPersistence exceeded budget: len=%d > maxBytes=%d", len(raw), maxBytes)
			}
		}

		req := boundMessagesForRequest(msgs, maxBytes)
		if _, err := json.Marshal(req); err != nil {
			t.Fatalf("re-marshal request messages failed: %v", err)
		}
	})
}
