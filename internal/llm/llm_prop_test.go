package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alyraffauf/thimble/internal/config"
	"pgregory.net/rapid"
)

// --- Shared test helpers ---

// withInstantSleep replaces sleepCtx for non-parallel retry tests so Rapid can
// execute hundreds of multi-attempt HTTP retry scenarios in milliseconds while
// asserting exact requested backoff durations.
func withInstantSleep(t *testing.T) *[]time.Duration {
	t.Helper()
	var (
		mu     sync.Mutex
		delays []time.Duration
	)
	orig := sleepCtx
	sleepCtx = func(ctx context.Context, d time.Duration) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		mu.Lock()
		delays = append(delays, d)
		mu.Unlock()
		return nil
	}
	t.Cleanup(func() { sleepCtx = orig })
	return &delays
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type mockCodexTokens struct {
	mu               sync.Mutex
	initialToken     string
	initialAccountID string
	refreshToken     string
	refreshAccountID string
	refreshErr       error
	refreshCalls     int
	lastRejectedTok  string
	lastRejectedAcct string
}

func (m *mockCodexTokens) AccessToken(ctx context.Context) (string, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.initialToken, m.initialAccountID, nil
}

func (m *mockCodexTokens) ForceRefresh(ctx context.Context, rejectedAccessToken, rejectedAccountID string) (string, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.refreshCalls++
	m.lastRejectedTok = rejectedAccessToken
	m.lastRejectedAcct = rejectedAccountID
	if m.refreshErr != nil {
		return "", "", m.refreshErr
	}
	return m.refreshToken, m.refreshAccountID, nil
}

// chunkedReader yields data split at arbitrary caller-chosen byte boundaries.
type chunkedReader struct {
	data   []byte
	splits []int // positive chunk lengths; cycles or finishes remaining bytes
	pos    int
	idx    int
}

func (r *chunkedReader) Read(p []byte) (int, error) {
	if r.pos >= len(r.data) {
		return 0, io.EOF
	}
	want := len(p)
	if r.idx < len(r.splits) {
		if s := r.splits[r.idx]; s > 0 && s < want {
			want = s
		}
		r.idx++
	}
	rem := len(r.data) - r.pos
	if want > rem {
		want = rem
	}
	n := copy(p[:want], r.data[r.pos:r.pos+want])
	r.pos += n
	return n, nil
}

func genJSONObjStr(t *rapid.T, label string) string {
	n := rapid.IntRange(0, 4).Draw(t, label+"_n")
	obj := make(map[string]any, n)
	for i := range n {
		k := fmt.Sprintf("k%d", i)
		switch rapid.IntRange(0, 2).Draw(t, label+"_vt") {
		case 0:
			obj[k] = rapid.StringN(0, 16, -1).Draw(t, label+"_vs")
		case 1:
			obj[k] = rapid.IntRange(-100, 100).Draw(t, label+"_vi")
		case 2:
			obj[k] = rapid.Bool().Draw(t, label+"_vb")
		}
	}
	b, _ := json.Marshal(obj)
	return string(b)
}

// --- 1. Redirect blocking across Anthropic, OpenAI, and Codex ---

func TestPropRedirectBlockingAllProviders(t *testing.T) {
	var (
		targetHits   atomic.Int64
		targetLeaked atomic.Bool
	)
	redirectTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		if r.Header.Get("x-api-key") != "" || r.Header.Get("Authorization") != "" || r.Header.Get("chatgpt-account-id") != "" {
			targetLeaked.Store(true)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"model":"hijacked","choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"pwned"}}]}`))
	}))
	defer redirectTarget.Close()

	var (
		redirectCode atomic.Int32
		primaryMu    sync.Mutex
		primaryHdr   http.Header
	)
	redirectCode.Store(http.StatusFound)

	primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryMu.Lock()
		primaryHdr = r.Header.Clone()
		primaryMu.Unlock()
		http.Redirect(w, r, redirectTarget.URL+r.URL.RequestURI(), int(redirectCode.Load()))
	}))
	defer primarySrv.Close()

	rapid.Check(t, func(t *rapid.T) {
		code := rapid.SampledFrom([]int{
			http.StatusMovedPermanently,
			http.StatusFound,
			http.StatusTemporaryRedirect,
			http.StatusPermanentRedirect,
		}).Draw(t, "redirect_status")
		providerKind := rapid.IntRange(0, 2).Draw(t, "provider_kind")
		secret := "secret-" + strconv.Itoa(rapid.IntRange(1000, 9999).Draw(t, "secret"))

		redirectCode.Store(int32(code))
		beforeHits := targetHits.Load()

		// Draw nil (provider default client) or an injected client whose
		// CheckRedirect would follow redirects; constructors must guard both.
		var injected *http.Client
		if rapid.Bool().Draw(t, "inject_client") {
			injected = &http.Client{Timeout: 5 * time.Second, Transport: http.DefaultTransport}
		}

		var p Provider
		var err error
		switch providerKind {
		case 0:
			p = NewAnthropicProvider(secret, primarySrv.URL, injected)
		case 1:
			p = NewOpenAIProvider(config.ProviderOpenAI, secret, primarySrv.URL, injected)
		case 2:
			p, err = NewCodexProvider(&mockCodexTokens{
				initialToken:     secret,
				initialAccountID: "acct-42",
			}, primarySrv.URL, injected)
			if err != nil {
				t.Fatalf("NewCodexProvider: %v", err)
			}
		}
		if injected != nil && injected.CheckRedirect != nil {
			t.Fatalf("provider constructor mutated the injected http.Client")
		}

		_, chatErr := p.Chat(context.Background(), ChatRequest{
			Model: "test-model",
			Messages: []Message{{
				Role:    RoleUser,
				Content: []ContentBlock{{Type: BlockText, Text: "hello"}},
			}},
		})
		if chatErr == nil {
			t.Fatalf("provider %s unexpectedly succeeded on HTTP %d redirect", p.Name(), code)
		}
		if targetHits.Load() != beforeHits || targetLeaked.Load() {
			t.Fatalf("provider %s (injected=%v) FOLLOWED HTTP %d redirect to target server!", p.Name(), injected != nil, code)
		}

		primaryMu.Lock()
		hdr := primaryHdr
		primaryMu.Unlock()
		switch providerKind {
		case 0:
			if hdr.Get("x-api-key") != secret {
				t.Fatalf("anthropic primary did not receive x-api-key")
			}
		case 1:
			if hdr.Get("Authorization") != "Bearer "+secret {
				t.Fatalf("openai primary did not receive Bearer token")
			}
		case 2:
			if hdr.Get("Authorization") != "Bearer "+secret || hdr.Get("chatgpt-account-id") != "acct-42" {
				t.Fatalf("codex primary did not receive auth headers")
			}
		}
	})
}

// --- 2. Retry / backoff / error classification & no stale lastStatus/lastBody leak ---

type attemptSpec struct {
	dropConn   bool
	status     int
	retryAfter string
	body       string
}

type refJSONResult struct {
	attempts int
	status   int
	body     string
	wantErr  bool
	canceled bool
	delays   []time.Duration
}

func refIsRetryable(code int) bool {
	switch code {
	case 429, 500, 502, 503, 504, 529:
		return true
	default:
		return false
	}
}

func refBackoff(attempt int, retryAfter string) time.Duration {
	const capSecs = 30 // maxRetryAfter, written independently
	if s := strings.TrimSpace(retryAfter); s != "" {
		if secs, err := strconv.ParseInt(s, 10, 64); err == nil && secs > 0 {
			if secs >= capSecs {
				return capSecs * time.Second
			}
			return time.Duration(secs) * time.Second
		}
	}
	d := time.Duration(1<<uint(attempt-1)) * time.Second
	if d > maxRetryAfter {
		return maxRetryAfter
	}
	return d
}

// Independent reference model for doJSONRequest retry loop. When
// cancelAtFirstSleep is set, the context is canceled as the first backoff
// sleep begins: the call must fail with context.Canceled and send no further
// requests, never returning the previous retryable response.
func refDoJSONRequest(specs []attemptSpec, cancelAtFirstSleep bool) refJSONResult {
	var res refJSONResult
	var lastStatus int
	var lastBody string
	var nextDelay time.Duration

	for attempt := 1; attempt <= maxRetryAttempts; attempt++ {
		if nextDelay > 0 {
			if cancelAtFirstSleep {
				res.wantErr = true
				res.canceled = true
				return res
			}
			res.delays = append(res.delays, nextDelay)
			nextDelay = 0
		}
		res.attempts++
		lastStatus = 0
		lastBody = ""

		spec := specs[attempt-1]
		if spec.dropConn {
			nextDelay = refBackoff(attempt, "")
			continue
		}
		if !refIsRetryable(spec.status) {
			res.status = spec.status
			res.body = spec.body
			res.wantErr = false
			return res
		}
		lastStatus = spec.status
		lastBody = spec.body
		nextDelay = refBackoff(attempt, spec.retryAfter)
	}
	if lastStatus != 0 {
		res.status = lastStatus
		res.body = lastBody
		res.wantErr = false
		return res
	}
	res.wantErr = true
	return res
}

func TestPropDoJSONRequestRetryAndNoStaleLeak(t *testing.T) {
	delays := withInstantSleep(t)

	var (
		mu      sync.Mutex
		script  []attemptSpec
		attempt int
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		idx := attempt
		attempt++
		spec := script[idx]
		mu.Unlock()

		if spec.dropConn {
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					_ = conn.Close()
					return
				}
			}
		}
		if spec.retryAfter != "" {
			w.Header().Set("Retry-After", spec.retryAfter)
		}
		w.WriteHeader(spec.status)
		_, _ = w.Write([]byte(spec.body))
	}))
	defer srv.Close()

	// Exercise real defaultSleepCtx briefly so it is directly verified too.
	if err := defaultSleepCtx(context.Background(), time.Millisecond); err != nil {
		t.Fatalf("defaultSleepCtx 1ms failed: %v", err)
	}
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := defaultSleepCtx(cctx, time.Hour); !errors.Is(err, context.Canceled) {
		t.Fatalf("defaultSleepCtx canceled want context.Canceled, got %v", err)
	}

	// Cancel the request context as the first backoff sleep starts.
	var cancelNextSleep atomic.Pointer[context.CancelFunc]
	recordingSleep := sleepCtx
	sleepCtx = func(ctx context.Context, d time.Duration) error {
		if cancel := cancelNextSleep.Swap(nil); cancel != nil {
			(*cancel)()
		}
		return recordingSleep(ctx, d)
	}

	statuses := []int{200, 400, 401, 403, 404, 422, 429, 500, 502, 503, 504, 529}
	retryAfterVals := []string{"", "0", "-5", "abc", "2", "15", "29", "30", "31", "120",
		"9223372036854775807", "-9223372036854775808", "99999999999999999999"}

	rapid.Check(t, func(t *rapid.T) {
		specs := make([]attemptSpec, maxRetryAttempts)
		for i := range maxRetryAttempts {
			drop := rapid.IntRange(0, 5).Draw(t, fmt.Sprintf("drop_%d", i)) == 0
			st := rapid.SampledFrom(statuses).Draw(t, fmt.Sprintf("status_%d", i))
			ra := rapid.SampledFrom(retryAfterVals).Draw(t, fmt.Sprintf("ra_%d", i))
			specs[i] = attemptSpec{
				dropConn:   drop,
				status:     st,
				retryAfter: ra,
				body:       fmt.Sprintf("attempt-%d-status-%d", i+1, st),
			}
		}

		// Force the critical stale-state scenario frequently: retryable HTTP followed by connection drops.
		if rapid.IntRange(0, 4).Draw(t, "force_stale_case") == 0 {
			specs[0] = attemptSpec{status: 503, body: "stale-attempt-1"}
			specs[1] = attemptSpec{dropConn: true}
			specs[2] = attemptSpec{dropConn: true}
		}
		cancelAtSleep := rapid.IntRange(0, 3).Draw(t, "cancel_during_backoff") == 0

		mu.Lock()
		script = specs
		attempt = 0
		mu.Unlock()
		*delays = (*delays)[:0]

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if cancelAtSleep {
			cancelNextSleep.Store(&cancel)
		} else {
			cancelNextSleep.Store(nil)
		}
		gotStatus, gotBody, err := doJSONRequest(ctx, newProviderClient(5*time.Second), srv.URL, map[string]string{"X-Test": "1"}, []byte(`{}`))
		cancelNextSleep.Store(nil)

		mu.Lock()
		gotAttempts := attempt
		mu.Unlock()

		want := refDoJSONRequest(specs, cancelAtSleep)
		if want.canceled && !errors.Is(err, context.Canceled) {
			t.Fatalf("cancel during backoff: want context.Canceled, got status=%d body=%q err=%v", gotStatus, gotBody, err)
		}

		if gotAttempts != want.attempts {
			t.Fatalf("attempts=%d want %d (specs=%+v)", gotAttempts, want.attempts, specs)
		}
		if (err != nil) != want.wantErr {
			t.Fatalf("err=%v wantErr=%v (status=%d body=%q specs=%+v)", err, want.wantErr, gotStatus, string(gotBody), specs)
		}
		if !want.wantErr {
			if gotStatus != want.status || string(gotBody) != want.body {
				t.Fatalf("got (%d, %q) want (%d, %q) specs=%+v", gotStatus, string(gotBody), want.status, want.body, specs)
			}
		} else {
			if gotStatus != 0 || len(gotBody) != 0 {
				t.Fatalf("stale lastStatus/lastBody leaked on transport error: (%d, %q)", gotStatus, string(gotBody))
			}
		}
		if !reflect.DeepEqual(*delays, want.delays) && !(len(*delays) == 0 && len(want.delays) == 0) {
			t.Fatalf("backoff delays=%v want %v (specs=%+v)", *delays, want.delays, specs)
		}
	})
}

// --- 3. Anthropic provider protocol properties ---

func TestPropAnthropicProtocolAndRoundTrip(t *testing.T) {
	t.Parallel()

	var (
		mu       sync.Mutex
		respBody []byte
		lastReq  anthropicRequest
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		lastReq = anthropicRequest{}
		_ = json.Unmarshal(raw, &lastReq)
		body := respBody
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	provider := NewAnthropicProvider("ant-key", srv.URL, nil)

	rapid.Check(t, func(t *rapid.T) {
		stopRaw := rapid.SampledFrom([]string{
			"end_turn", "stop_sequence", "max_tokens", "model_context_window_exceeded", "tool_use", "",
		}).Draw(t, "stop_reason")

		nBlocks := rapid.IntRange(0, 6).Draw(t, "n_blocks")
		wireBlocks := make([]anthropicContentBlock, nBlocks)
		wantBlocks := make([]ContentBlock, nBlocks)

		for i := range nBlocks {
			kind := rapid.IntRange(0, 4).Draw(t, fmt.Sprintf("bk_%d", i))
			switch kind {
			case 0: // text
				txt := rapid.StringN(0, 40, -1).Draw(t, fmt.Sprintf("txt_%d", i))
				wireBlocks[i] = anthropicContentBlock{Type: BlockText, Text: txt}
				wantBlocks[i] = ContentBlock{Type: BlockText, Text: txt}
			case 1: // tool_use with valid object input
				id := "tu_" + strconv.Itoa(i)
				name := "tool_" + strconv.Itoa(i)
				in := genJSONObjStr(t, fmt.Sprintf("tu_in_%d", i))
				wireBlocks[i] = anthropicContentBlock{Type: BlockToolUse, ID: " " + id + " ", Name: " " + name + " ", Input: json.RawMessage(in)}
				wantBlocks[i] = ContentBlock{Type: BlockToolUse, ID: id, Name: name, Input: json.RawMessage(in)}
			case 2: // tool_use with non-object / invalid JSON input -> Input={} + InputError != ""
				id := "tu_bad_" + strconv.Itoa(i)
				name := "tool_bad"
				badIn := rapid.SampledFrom([]string{`[1,2]`, `"str"`, `123`, `null`, `true`}).Draw(t, fmt.Sprintf("bad_in_%d", i))
				wireBlocks[i] = anthropicContentBlock{Type: BlockToolUse, ID: id, Name: name, Input: json.RawMessage(badIn)}
				wantBlocks[i] = ContentBlock{Type: BlockToolUse, ID: id, Name: name, Input: json.RawMessage(`{}`), InputError: "NON_EMPTY"}
			case 3: // thinking
				th := rapid.StringN(0, 20, -1).Draw(t, fmt.Sprintf("th_%d", i))
				sig := rapid.StringN(0, 20, -1).Draw(t, fmt.Sprintf("sig_%d", i))
				wireBlocks[i] = anthropicContentBlock{Type: BlockThinking, Thinking: th, Signature: sig}
				wantBlocks[i] = ContentBlock{Type: BlockThinking, Thinking: th, Signature: sig}
			case 4: // redacted_thinking
				dat := rapid.StringN(0, 20, -1).Draw(t, fmt.Sprintf("rd_%d", i))
				wireBlocks[i] = anthropicContentBlock{Type: BlockRedactedThinking, Data: dat}
				wantBlocks[i] = ContentBlock{Type: BlockRedactedThinking, Data: dat}
			}
		}

		inTok := rapid.IntRange(0, 10000).Draw(t, "in_tok")
		outTok := rapid.IntRange(0, 4000).Draw(t, "out_tok")
		cacheRead := rapid.IntRange(0, 5000).Draw(t, "cache_read")
		cacheCreate := rapid.IntRange(0, 5000).Draw(t, "cache_create")

		wire := anthropicResponse{
			Type:       "message",
			ID:         "msg_1",
			Role:       "assistant",
			Model:      "claude-test",
			Content:    wireBlocks,
			StopReason: stopRaw,
		}
		wire.Usage.InputTokens = inTok
		wire.Usage.OutputTokens = outTok
		wire.Usage.CacheReadInputTokens = cacheRead
		wire.Usage.CacheCreationInputTokens = cacheCreate
		raw, _ := json.Marshal(wire)

		mu.Lock()
		respBody = raw
		mu.Unlock()

		// Send multi-turn request containing text + tool_use + tool_result to test request encoding too.
		resp, err := provider.Chat(context.Background(), ChatRequest{
			Model:  "claude-test",
			System: "be helpful",
			Tools:  []ToolDef{{Name: "read_file", Description: "read"}},
			Messages: []Message{
				{Role: RoleUser, Content: []ContentBlock{{Type: BlockText, Text: "hi"}}},
				{Role: RoleAssistant, Content: []ContentBlock{
					{Type: BlockText, Text: "checking"},
					{Type: BlockToolUse, ID: "c1", Name: "read_file", Input: json.RawMessage(`{"path":"a.go"}`)},
				}},
				{Role: RoleUser, Content: []ContentBlock{
					{Type: BlockToolResult, ToolUseID: "c1", Content: "package a"},
				}},
			},
		})
		if err != nil {
			t.Fatalf("AnthropicProvider.Chat failed: %v", err)
		}

		// Independent stop_reason oracle.
		wantStop := StopEndTurn
		switch stopRaw {
		case "max_tokens", "model_context_window_exceeded":
			wantStop = StopMaxTokens
		case "tool_use":
			wantStop = StopToolUse
		}
		if resp.StopReason != wantStop {
			t.Fatalf("stop_reason=%q -> StopReason=%q want %q", stopRaw, resp.StopReason, wantStop)
		}
		if resp.Usage != (Usage{InputTokens: inTok, OutputTokens: outTok, CacheReadTokens: cacheRead, CacheCreateTokens: cacheCreate}) {
			t.Fatalf("usage mismatch: %+v", resp.Usage)
		}
		if len(resp.Content) != len(wantBlocks) {
			t.Fatalf("content len=%d want %d", len(resp.Content), len(wantBlocks))
		}
		for i, want := range wantBlocks {
			got := resp.Content[i]
			if want.InputError == "NON_EMPTY" {
				if got.InputError == "" || string(got.Input) != "{}" || got.ID != want.ID || got.Name != want.Name {
					t.Fatalf("block %d bad tool input: got %+v", i, got)
				}
			} else if !reflect.DeepEqual(got, want) {
				t.Fatalf("block %d mismatch:\n got: %+v\nwant: %+v", i, got, want)
			}
		}

		// Verify prompt caching markers were attached to system, last tool, and last user block.
		mu.Lock()
		sent := lastReq
		mu.Unlock()
		if len(sent.System) != 1 || sent.System[0].CacheControl == nil {
			t.Fatalf("expected cache_control on system block: %+v", sent.System)
		}
		if len(sent.Tools) != 1 || sent.Tools[0].CacheControl == nil {
			t.Fatalf("expected cache_control on last tool: %+v", sent.Tools)
		}
		if len(sent.Messages) != 3 || sent.Messages[2].Content[0].CacheControl == nil {
			t.Fatalf("expected cache_control on last user message block: %+v", sent.Messages)
		}
	})
}

// --- 4. OpenAI provider protocol properties ---

func TestPropOpenAIProtocolErrorsAndToolDecoding(t *testing.T) {
	t.Parallel()

	var (
		mu       sync.Mutex
		respBody []byte
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		body := respBody
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	provider := NewOpenAIProvider(config.ProviderOpenAI, "oa-key", srv.URL, nil)

	rapid.Check(t, func(t *rapid.T) {
		scenario := rapid.IntRange(0, 4).Draw(t, "oa_scenario")
		switch scenario {
		case 0: // HTTP 200 with top-level error -> MUST fail
			errObj := map[string]any{
				"message": rapid.SampledFrom([]string{"", "upstream provider failed", "rate limited"}).Draw(t, "top_msg"),
			}
			if rapid.Bool().Draw(t, "has_type") {
				errObj["type"] = "server_error"
			}
			if rapid.Bool().Draw(t, "has_code") {
				errObj["code"] = 502
			}
			raw, _ := json.Marshal(map[string]any{
				"model": "gpt-test",
				"error": errObj,
				"choices": []map[string]any{{
					"finish_reason": "stop",
					"message":       map[string]any{"role": "assistant", "content": "ignored"},
				}},
			})
			mu.Lock()
			respBody = raw
			mu.Unlock()
			if _, err := provider.Chat(context.Background(), ChatRequest{Model: "gpt-test"}); err == nil {
				t.Fatalf("OpenAI HTTP 200 top-level error must return error")
			}

		case 1: // HTTP 200 with per-choice error -> MUST fail
			raw, _ := json.Marshal(map[string]any{
				"model": "gpt-test",
				"choices": []map[string]any{{
					"finish_reason": "stop",
					"error":         map[string]any{"code": 500, "message": "choice error"},
					"message":       map[string]any{"role": "assistant", "content": "partial"},
				}},
			})
			mu.Lock()
			respBody = raw
			mu.Unlock()
			if _, err := provider.Chat(context.Background(), ChatRequest{Model: "gpt-test"}); err == nil {
				t.Fatalf("OpenAI HTTP 200 per-choice error must return error")
			}

		case 2: // HTTP 200 with finish_reason == "error" -> MUST fail
			raw, _ := json.Marshal(map[string]any{
				"model": "gpt-test",
				"choices": []map[string]any{{
					"finish_reason": "error",
					"message":       map[string]any{"role": "assistant", "content": "partial"},
				}},
			})
			mu.Lock()
			respBody = raw
			mu.Unlock()
			if _, err := provider.Chat(context.Background(), ChatRequest{Model: "gpt-test"}); err == nil {
				t.Fatalf("OpenAI HTTP 200 finish_reason=error must return error")
			}

		case 3: // HTTP 200 with empty choices -> MUST fail
			mu.Lock()
			respBody = []byte(`{"model":"gpt-test","choices":[]}`)
			mu.Unlock()
			if _, err := provider.Chat(context.Background(), ChatRequest{Model: "gpt-test"}); err == nil {
				t.Fatalf("OpenAI HTTP 200 empty choices must return error")
			}

		case 4: // Valid choice with arbitrary content, tool_calls (valid, empty, invalid args), and finish_reason
			finish := rapid.SampledFrom([]string{"stop", "length", "tool_calls", "content_filter"}).Draw(t, "finish")
			content := rapid.StringN(0, 32, -1).Draw(t, "content")
			nCalls := rapid.IntRange(0, 3).Draw(t, "n_calls")

			type tcSpec struct {
				id       string
				name     string
				args     string
				wantIn   string
				wantBadI bool
			}
			specs := make([]tcSpec, nCalls)
			wireCalls := make([]openAIToolCall, nCalls)
			for i := range nCalls {
				id := fmt.Sprintf("call_%d", i)
				name := fmt.Sprintf("fn_%d", i)
				argKind := rapid.IntRange(0, 2).Draw(t, fmt.Sprintf("arg_k_%d", i))
				var args, wantIn string
				var wantBad bool
				switch argKind {
				case 0:
					args = genJSONObjStr(t, fmt.Sprintf("oa_in_%d", i))
					wantIn = args
				case 1:
					args = "   "
					wantIn = "{}"
				case 2:
					args = rapid.SampledFrom([]string{`{broken`, `[1,2]`, `"str"`, `null`, `42`}).Draw(t, fmt.Sprintf("oa_bad_%d", i))
					wantIn = "{}"
					wantBad = true
				}
				specs[i] = tcSpec{id: id, name: name, args: args, wantIn: wantIn, wantBadI: wantBad}
				wireCalls[i] = openAIToolCall{ID: " " + id + " ", Type: "function"}
				wireCalls[i].Function.Name = " " + name + " "
				wireCalls[i].Function.Arguments = args
			}

			raw, _ := json.Marshal(map[string]any{
				"model": "gpt-test",
				"choices": []map[string]any{{
					"finish_reason": finish,
					"message": map[string]any{
						"role":       "assistant",
						"content":    content,
						"tool_calls": wireCalls,
					},
				}},
				"usage": map[string]any{
					"prompt_tokens":     10,
					"completion_tokens": 5,
					"prompt_tokens_details": map[string]any{
						"cached_tokens": 3,
					},
				},
			})
			mu.Lock()
			respBody = raw
			mu.Unlock()

			got, err := provider.Chat(context.Background(), ChatRequest{Model: "gpt-test"})
			if err != nil {
				t.Fatalf("OpenAI valid choice failed: %v", err)
			}

			// Independent stop-reason oracle: length ALWAYS wins over tool_calls!
			wantStop := StopEndTurn
			switch {
			case finish == "length":
				wantStop = StopMaxTokens
			case nCalls > 0 || finish == "tool_calls":
				wantStop = StopToolUse
			}
			if got.StopReason != wantStop {
				t.Fatalf("finish=%q nCalls=%d -> StopReason=%q want %q", finish, nCalls, got.StopReason, wantStop)
			}

			idx := 0
			if content != "" {
				if idx >= len(got.Content) || got.Content[idx].Type != BlockText || got.Content[idx].Text != content {
					t.Fatalf("missing/mismatched text block: %+v", got.Content)
				}
				idx++
			}
			if len(got.Content)-idx != nCalls {
				t.Fatalf("tool_use count=%d want %d", len(got.Content)-idx, nCalls)
			}
			for i, sp := range specs {
				b := got.Content[idx+i]
				if b.Type != BlockToolUse || b.ID != sp.id || b.Name != sp.name || string(b.Input) != sp.wantIn {
					t.Fatalf("tool_use[%d]=%+v want id=%q name=%q input=%q", i, b, sp.id, sp.name, sp.wantIn)
				}
				if (b.InputError != "") != sp.wantBadI {
					t.Fatalf("tool_use[%d] InputError=%q wantBad=%v", i, b.InputError, sp.wantBadI)
				}
			}
		}
	})
}

// --- 5. Codex SSE metamorphic chunk-boundary splitting, phase preservation, retries, 401 ForceRefresh ---

func TestPropCodexSSEChunkSplittingAndPhasePreservation(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(t *rapid.T) {
		eol := rapid.SampledFrom([]string{"\n", "\r\n", "\r"}).Draw(t, "eol")
		useFallbackItems := rapid.Bool().Draw(t, "use_fallback_items")
		omitFinalNewline := rapid.Bool().Draw(t, "omit_final_nl")
		includeDone := rapid.Bool().Draw(t, "include_done")
		nItems := rapid.IntRange(0, 6).Draw(t, "n_items")

		var rawItems []json.RawMessage
		var wantBlocks []ContentBlock
		wantToolCall := false

		for i := range nItems {
			kind := rapid.IntRange(0, 2).Draw(t, fmt.Sprintf("item_%d", i))
			switch kind {
			case 0: // reasoning with or without encrypted_content
				enc := rapid.SampledFrom([]string{"", "enc-blob-" + strconv.Itoa(i)}).Draw(t, fmt.Sprintf("enc_%d", i))
				b, _ := json.Marshal(map[string]any{
					"type":              "reasoning",
					"encrypted_content": enc,
				})
				rawItems = append(rawItems, b)
				if enc != "" {
					wantBlocks = append(wantBlocks, ContentBlock{Type: BlockThinking, Data: string(b)})
				}
			case 1: // message with arbitrary phase
				phase := rapid.SampledFrom([]string{"", "commentary", "final_answer", "  commentary  "}).Draw(t, fmt.Sprintf("phase_%d", i))
				txt := rapid.StringN(1, 32, -1).Draw(t, fmt.Sprintf("mtxt_%d", i))
				partType := rapid.SampledFrom([]string{"output_text", "text"}).Draw(t, fmt.Sprintf("pt_%d", i))
				b, _ := json.Marshal(map[string]any{
					"type":  "message",
					"role":  "assistant",
					"phase": phase,
					"content": []map[string]any{{
						"type": partType,
						"text": txt,
					}},
				})
				rawItems = append(rawItems, b)
				wantBlocks = append(wantBlocks, ContentBlock{
					Type:  BlockText,
					Text:  txt,
					Phase: strings.TrimSpace(phase),
				})
			case 2: // function_call
				cid := fmt.Sprintf("fc_%d", i)
				name := fmt.Sprintf("tool_%d", i)
				args := genJSONObjStr(t, fmt.Sprintf("fc_args_%d", i))
				if rapid.Bool().Draw(t, fmt.Sprintf("fc_empty_%d", i)) {
					args = ""
				}
				b, _ := json.Marshal(map[string]any{
					"type":      "function_call",
					"status":    "completed",
					"call_id":   " " + cid + " ",
					"name":      " " + name + " ",
					"arguments": args,
				})
				rawItems = append(rawItems, b)
				wantToolCall = true
				wantArgs := args
				if wantArgs == "" {
					wantArgs = "{}"
				}
				wantBlocks = append(wantBlocks, ContentBlock{
					Type:  BlockToolUse,
					ID:    cid,
					Name:  name,
					Input: json.RawMessage(wantArgs),
				})
			}
		}

		var sse bytes.Buffer
		sse.WriteString(": keepalive comment" + eol + eol)
		if useFallbackItems {
			for _, it := range rawItems {
				evBytes, _ := json.Marshal(map[string]any{
					"type": "response.output_item.done",
					"item": it,
				})
				sse.WriteString("data: " + string(evBytes) + eol + eol)
			}
		}

		completedPayload := map[string]any{
			"model":  "gpt-5-codex",
			"status": "completed",
			"usage": map[string]any{
				"input_tokens":  100,
				"output_tokens": 50,
				"input_tokens_details": map[string]any{
					"cached_tokens": 25,
				},
			},
		}
		if !useFallbackItems {
			completedPayload["output"] = rawItems
		}
		compEv, _ := json.Marshal(map[string]any{
			"type":     "response.completed",
			"response": completedPayload,
		})
		// Split the completed event across multiple data: lines sometimes (valid SSE multi-line JSON).
		if rapid.Bool().Draw(t, "multiline_data") {
			indented, _ := json.MarshalIndent(map[string]any{
				"type":     "response.completed",
				"response": completedPayload,
			}, "", "  ")
			for _, ln := range strings.Split(string(indented), "\n") {
				sse.WriteString("data: " + ln + eol)
			}
		} else {
			sse.WriteString("data: " + string(compEv) + eol)
		}

		if includeDone {
			sse.WriteString(eol + "data: [DONE]" + eol + eol)
		} else if !omitFinalNewline {
			sse.WriteString(eol)
		} else {
			// Strip the terminating blank line: per the SSE spec the
			// undelimited final event is discarded at EOF, so the turn is
			// incomplete and must fail as retryable, at any chunking.
			b := bytes.TrimRight(sse.Bytes(), "\r\n")
			if rapid.Bool().Draw(t, "keep_one_eol") {
				b = append(b, eol...) // data line ends, but no blank line follows
			}
			for _, r := range []io.Reader{bytes.NewReader(b), &chunkedReader{data: b, splits: []int{1, 3, 7}}} {
				_, perr := parseCodexSSE(r)
				var apiErr *codexAPIError
				if !errors.As(perr, &apiErr) || !apiErr.Retryable {
					t.Fatalf("stream without final blank line must fail retryably, got %v\nstream: %q", perr, b)
				}
			}
			return
		}

		streamBytes := sse.Bytes()

		// 1. Parse unsplit stream.
		wholeResp, err := parseCodexSSE(bytes.NewReader(streamBytes))
		if err != nil {
			t.Fatalf("parseCodexSSE whole failed: %v\nstream:\n%q", err, string(streamBytes))
		}

		// Verify against reference model.
		wantStop := StopEndTurn
		if wantToolCall {
			wantStop = StopToolUse
		}
		if wholeResp.StopReason != wantStop || wholeResp.Model != "gpt-5-codex" {
			t.Fatalf("wholeResp header mismatch: %+v", wholeResp)
		}
		if wholeResp.Usage != (Usage{InputTokens: 100, OutputTokens: 50, CacheReadTokens: 25}) {
			t.Fatalf("wholeResp usage mismatch: %+v", wholeResp.Usage)
		}
		if len(wholeResp.Content) != len(wantBlocks) {
			t.Fatalf("wholeResp content len=%d want %d", len(wholeResp.Content), len(wantBlocks))
		}
		for i, want := range wantBlocks {
			got := wholeResp.Content[i]
			if want.Type == BlockThinking {
				var compact bytes.Buffer
				if cerr := json.Compact(&compact, []byte(got.Data)); cerr != nil {
					t.Fatalf("thinking Data is not valid JSON: %q: %v", got.Data, cerr)
				}
				got.Data = compact.String()
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("wholeResp content[%d] mismatch:\n got: %+v\nwant: %+v", i, got, want)
			}
		}

		// 2. Metamorphic property: splitting the EXACT SAME byte stream at arbitrary random byte boundaries
		// MUST produce the exact identical ChatResponse!
		nSplits := rapid.IntRange(1, 32).Draw(t, "n_splits")
		splits := make([]int, nSplits)
		for i := range nSplits {
			splits[i] = rapid.IntRange(1, 17).Draw(t, fmt.Sprintf("split_%d", i))
		}
		chunkedResp, cerr := parseCodexSSE(&chunkedReader{data: streamBytes, splits: splits})
		if cerr != nil {
			t.Fatalf("parseCodexSSE chunked failed: %v (splits=%v)", cerr, splits)
		}
		if !reflect.DeepEqual(chunkedResp, wholeResp) {
			t.Fatalf("chunk-boundary metamorphic invariant violated!\nchunked: %+v\nwhole:   %+v", chunkedResp, wholeResp)
		}

		// Also verify extreme 1-byte-at-a-time chunking!
		oneByteSplits := make([]int, len(streamBytes))
		for i := range oneByteSplits {
			oneByteSplits[i] = 1
		}
		oneByteResp, oerr := parseCodexSSE(&chunkedReader{data: streamBytes, splits: oneByteSplits})
		if oerr != nil || !reflect.DeepEqual(oneByteResp, wholeResp) {
			t.Fatalf("1-byte chunking mismatch: err=%v resp=%+v want=%+v", oerr, oneByteResp, wholeResp)
		}

		// 3. Phase preservation round-trip through encodeCodexRequest!
		encReqBytes, err := encodeCodexRequest("sess-1", ChatRequest{
			Model:    "gpt-5-codex",
			Messages: []Message{{Role: RoleAssistant, Content: wholeResp.Content}},
		})
		if err != nil {
			t.Fatalf("encodeCodexRequest failed: %v", err)
		}
		var wireReq struct {
			Input []map[string]any `json:"input"`
		}
		if err := json.Unmarshal(encReqBytes, &wireReq); err != nil {
			t.Fatalf("unmarshal encoded codex request: %v", err)
		}
		var gotPhases []string
		for _, item := range wireReq.Input {
			if item["type"] == "message" {
				p, _ := item["phase"].(string)
				gotPhases = append(gotPhases, p)
			}
		}
		var wantPhases []string
		for _, b := range wholeResp.Content {
			if b.Type == BlockText && b.Text != "" {
				wantPhases = append(wantPhases, b.Phase)
			}
		}
		if len(gotPhases) != len(wantPhases) || (len(wantPhases) > 0 && !reflect.DeepEqual(gotPhases, wantPhases)) {
			t.Fatalf("phase preservation round-trip mismatch: got %v want %v", gotPhases, wantPhases)
		}
	})
}

func TestPropCodexOverloadRetriesAnd401ForceRefresh(t *testing.T) {
	delays := withInstantSleep(t)

	type codexStep struct {
		status int
		body   string
	}
	var (
		mu        sync.Mutex
		steps     []codexStep
		stepIdx   int
		seenAuths []string
		seenAccts []string
	)
	okSSE := "data: " + `{"type":"response.completed","response":{"model":"gpt-5-codex","status":"completed","output":[{"type":"message","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"done"}]}]}}` + "\n\n"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenAuths = append(seenAuths, r.Header.Get("Authorization"))
		seenAccts = append(seenAccts, r.Header.Get("chatgpt-account-id"))
		idx := stepIdx
		stepIdx++
		st := steps[idx]
		mu.Unlock()

		if st.status == http.StatusOK {
			w.Header().Set("Content-Type", "text/event-stream")
		} else {
			w.Header().Set("Content-Type", "application/json")
		}
		w.WriteHeader(st.status)
		_, _ = w.Write([]byte(st.body))
	}))
	defer srv.Close()

	// Property A: server_is_overloaded & slow_down SSE errors retry cleanly (both code and type, response.failed and error).
	t.Run("TransientSSEErrorsRetry", func(t *testing.T) {
		rapid.Check(t, func(t *rapid.T) {
			errLabel := rapid.SampledFrom([]string{"server_is_overloaded", "slow_down", "overloaded", "server_error"}).Draw(t, "err_label")
			inType := rapid.Bool().Draw(t, "in_type")
			evType := rapid.SampledFrom([]string{"response.failed", "error"}).Draw(t, "ev_type")
			failCount := rapid.IntRange(1, maxRetryAttempts).Draw(t, "fail_count")

			errObj := map[string]any{"message": "busy"}
			if inType && (errLabel == "server_is_overloaded" || errLabel == "slow_down") {
				errObj["type"] = errLabel
			} else {
				errObj["code"] = errLabel
			}
			var evPayload map[string]any
			if evType == "response.failed" {
				evPayload = map[string]any{"type": "response.failed", "response": map[string]any{"error": errObj}}
			} else {
				evPayload = map[string]any{"type": "error", "error": errObj}
			}
			errJSON, _ := json.Marshal(evPayload)
			errSSE := "data: " + string(errJSON) + "\n\n"

			plan := make([]codexStep, 0, maxRetryAttempts+1)
			for range failCount {
				plan = append(plan, codexStep{status: 200, body: errSSE})
			}
			plan = append(plan, codexStep{status: 200, body: okSSE})

			mu.Lock()
			steps = plan
			stepIdx = 0
			seenAuths = nil
			seenAccts = nil
			mu.Unlock()
			*delays = (*delays)[:0]

			p, err := NewCodexProvider(&mockCodexTokens{initialToken: "t0", initialAccountID: "a0"}, srv.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, chatErr := p.Chat(context.Background(), ChatRequest{Model: "gpt-5-codex"})
			if failCount < maxRetryAttempts {
				if chatErr != nil || len(resp.Content) != 1 || resp.Content[0].Text != "done" {
					t.Fatalf("expected success after %d transient errors (%s), got resp=%+v err=%v", failCount, errLabel, resp, chatErr)
				}
				if stepIdx != failCount+1 {
					t.Fatalf("attempts=%d want %d", stepIdx, failCount+1)
				}
			} else {
				if chatErr == nil || stepIdx != maxRetryAttempts {
					t.Fatalf("expected terminal failure after %d retries, got attempts=%d err=%v", maxRetryAttempts, stepIdx, chatErr)
				}
			}
		})
	})

	// Property B: usage_limit_reached is ALWAYS terminal (never retried), while rate_limit_exceeded retries & honors resets_in_seconds.
	t.Run("UsageLimitTerminalVsRateLimitRetry", func(t *testing.T) {
		rapid.Check(t, func(t *rapid.T) {
			isUsageLimit := rapid.Bool().Draw(t, "is_usage_limit")
			viaHTTP429 := rapid.Bool().Draw(t, "via_http_429")
			resetsSec := rapid.Float64Range(0.5, 60.0).Draw(t, "resets_sec")

			var firstStep codexStep
			if isUsageLimit {
				if viaHTTP429 {
					firstStep = codexStep{status: 429, body: `{"error":{"type":"usage_limit_reached","message":"quota exhausted"}}`}
				} else {
					firstStep = codexStep{status: 200, body: "data: " + `{"type":"error","error":{"code":"usage_limit_reached","message":"quota exhausted"}}` + "\n\n"}
				}
			} else {
				if viaHTTP429 {
					firstStep = codexStep{status: 429, body: fmt.Sprintf(`{"error":{"type":"rate_limit_exceeded","message":"slow","resets_in_seconds":%v}}`, resetsSec)}
				} else {
					firstStep = codexStep{status: 200, body: fmt.Sprintf("data: "+`{"type":"error","error":{"code":"rate_limit_exceeded","message":"slow","resets_in_seconds":%v}}`+"\n\n", resetsSec)}
				}
			}

			mu.Lock()
			steps = []codexStep{firstStep, {status: 200, body: okSSE}}
			stepIdx = 0
			mu.Unlock()
			*delays = (*delays)[:0]

			p, _ := NewCodexProvider(&mockCodexTokens{initialToken: "t0", initialAccountID: "a0"}, srv.URL, nil)
			_, chatErr := p.Chat(context.Background(), ChatRequest{Model: "gpt-5-codex"})
			if isUsageLimit {
				if chatErr == nil || stepIdx != 1 {
					t.Fatalf("usage_limit_reached must fail immediately on 1st attempt: attempts=%d err=%v", stepIdx, chatErr)
				}
			} else {
				if chatErr != nil || stepIdx != 2 {
					t.Fatalf("rate_limit_exceeded should retry and succeed on 2nd attempt: attempts=%d err=%v", stepIdx, chatErr)
				}
				wantDelay := time.Duration(resetsSec * float64(time.Second))
				if wantDelay > maxRetryAfter {
					wantDelay = maxRetryAfter
				}
				if len(*delays) != 1 || (*delays)[0] != wantDelay {
					t.Fatalf("rate_limit delay=%v want [%v]", *delays, wantDelay)
				}
			}
		})
	})

	// Property C: ForceRefresh on HTTP 401 (does not consume retry attempts, refreshes once, swaps headers).
	t.Run("ForceRefreshOn401", func(t *testing.T) {
		rapid.Check(t, func(t *rapid.T) {
			scenario := rapid.IntRange(0, 3).Draw(t, "refresh_scenario")
			tokSrc := &mockCodexTokens{
				initialToken:     "old-tok",
				initialAccountID: "old-acct",
				refreshToken:     "new-tok",
				refreshAccountID: "new-acct",
			}

			var plan []codexStep
			switch scenario {
			case 0: // 401 -> refresh -> 200
				plan = []codexStep{{status: 401, body: "expired"}, {status: 200, body: okSSE}}
			case 1: // 401 -> refresh (ConsumeAttempt=false!) -> 503 -> 503 -> 200 (still succeeds!)
				plan = []codexStep{
					{status: 401, body: "expired"},
					{status: 503, body: "busy1"},
					{status: 503, body: "busy2"},
					{status: 200, body: okSSE},
				}
			case 2: // 401 -> refresh -> 401 again (must NOT call ForceRefresh a second time!)
				plan = []codexStep{{status: 401, body: "expired1"}, {status: 401, body: "expired2"}}
			case 3: // 401 -> ForceRefresh itself returns error
				tokSrc.refreshErr = errors.New("refresh token revoked")
				plan = []codexStep{{status: 401, body: "expired"}}
			}

			mu.Lock()
			steps = plan
			stepIdx = 0
			seenAuths = nil
			seenAccts = nil
			mu.Unlock()
			*delays = (*delays)[:0]

			p, _ := NewCodexProvider(tokSrc, srv.URL, nil)
			resp, chatErr := p.Chat(context.Background(), ChatRequest{Model: "gpt-5-codex"})

			if tokSrc.refreshCalls != 1 {
				t.Fatalf("scenario=%d ForceRefresh calls=%d want 1", scenario, tokSrc.refreshCalls)
			}
			if tokSrc.lastRejectedTok != "old-tok" || tokSrc.lastRejectedAcct != "old-acct" {
				t.Fatalf("ForceRefresh received wrong rejected creds: (%q, %q)", tokSrc.lastRejectedTok, tokSrc.lastRejectedAcct)
			}

			switch scenario {
			case 0:
				if chatErr != nil || len(resp.Content) != 1 || resp.Content[0].Text != "done" {
					t.Fatalf("scenario 0 failed: %+v %v", resp, chatErr)
				}
				if len(*delays) != 0 {
					t.Fatalf("401 refresh retry should have 0 delay, got %v", *delays)
				}
				if !reflect.DeepEqual(seenAuths, []string{"Bearer old-tok", "Bearer new-tok"}) ||
					!reflect.DeepEqual(seenAccts, []string{"old-acct", "new-acct"}) {
					t.Fatalf("unexpected headers across refresh: auths=%v accts=%v", seenAuths, seenAccts)
				}
			case 1:
				if chatErr != nil || stepIdx != 4 {
					t.Fatalf("scenario 1 (401 + 2x503 + 200) must succeed without 401 consuming attempt: attempts=%d err=%v", stepIdx, chatErr)
				}
			case 2:
				if chatErr == nil || stepIdx != 2 {
					t.Fatalf("scenario 2 (double 401) must fail after 2nd attempt: attempts=%d err=%v", stepIdx, chatErr)
				}
			case 3:
				if chatErr == nil || stepIdx != 1 || !strings.Contains(chatErr.Error(), "refresh") {
					t.Fatalf("scenario 3 (refresh error) must fail immediately: attempts=%d err=%v", stepIdx, chatErr)
				}
			}
		})
	})
}

// --- 6. Go native Fuzz targets ---

func FuzzDecodeAnthropicResponse(f *testing.F) {
	f.Add([]byte(`{"type":"message","role":"assistant","id":"m1","model":"claude","stop_reason":"end_turn","content":[{"type":"text","text":"hi"}],"usage":{"input_tokens":1,"output_tokens":2}}`))
	f.Add([]byte(`{"type":"message","role":"assistant","id":"m2","model":"claude","stop_reason":"model_context_window_exceeded","content":[{"type":"tool_use","id":"t1","name":"f","input":{"a":1}}]}`))
	f.Add([]byte(`{"type":"message","role":"assistant","id":"m3","model":"claude","stop_reason":"tool_use","content":[{"type":"tool_use","id":"t1","name":"f","input":[1,2,3]}]}`))
	f.Add([]byte(`{"type":"message","role":"assistant","id":"m4","content":[{"type":"thinking","thinking":"hmm","signature":"s"},{"type":"redacted_thinking","data":"d"}]}`))
	f.Add([]byte(`{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`))
	f.Add([]byte(`{}`))
	f.Add([]byte(`not-json`))

	f.Fuzz(func(t *testing.T, raw []byte) {
		client := &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(bytes.NewReader(raw)),
				}, nil
			}),
		}
		p := NewAnthropicProvider("k", "http://fuzz.local", client)
		resp, err := p.Chat(context.Background(), ChatRequest{Model: "m"})
		if err != nil {
			return
		}
		var env struct {
			Type string `json:"type"`
			ID   string `json:"id"`
			Role string `json:"role"`
		}
		if json.Unmarshal(raw, &env) != nil || env.Type != "message" || strings.TrimSpace(env.ID) == "" || strings.TrimSpace(env.Role) == "" {
			t.Fatalf("accepted a non-message Anthropic envelope: %q", raw)
		}
		switch resp.StopReason {
		case StopEndTurn, StopMaxTokens, StopToolUse:
		default:
			t.Fatalf("unexpected Anthropic StopReason %q", resp.StopReason)
		}
		for _, b := range resp.Content {
			if b.Type == BlockToolUse {
				if !json.Valid(b.Input) {
					t.Fatalf("Anthropic tool_use produced invalid JSON Input: %q", string(b.Input))
				}
			}
		}
	})
}

func FuzzDecodeOpenAIResponse(f *testing.F) {
	f.Add([]byte(`{"model":"gpt","choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"ok"}}]}`))
	f.Add([]byte(`{"model":"gpt","error":{"type":"server_error","message":"boom"},"choices":[{"finish_reason":"stop","message":{"content":"x"}}]}`))
	f.Add([]byte(`{"model":"gpt","choices":[{"finish_reason":"stop","error":{"code":500,"message":"bad"},"message":{"content":"x"}}]}`))
	f.Add([]byte(`{"model":"gpt","choices":[{"finish_reason":"error","message":{"content":"x"}}]}`))
	f.Add([]byte(`{"model":"gpt","choices":[{"finish_reason":"length","message":{"tool_calls":[{"id":"1","type":"function","function":{"name":"f","arguments":"{\"a\":1}"}}]}}]}`))
	f.Add([]byte(`{"model":"gpt","choices":[{"finish_reason":"tool_calls","message":{"tool_calls":[{"id":"1","type":"function","function":{"name":"f","arguments":"bad"}}]}}]}`))
	f.Add([]byte(`{"model":"gpt","choices":[]}`))
	f.Add([]byte(`not-json`))

	f.Fuzz(func(t *testing.T, raw []byte) {
		client := &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(bytes.NewReader(raw)),
				}, nil
			}),
		}
		p := NewOpenAIProvider(config.ProviderOpenAI, "k", "http://fuzz.local", client)
		resp, err := p.Chat(context.Background(), ChatRequest{Model: "m"})
		if err != nil {
			return
		}
		switch resp.StopReason {
		case StopEndTurn, StopMaxTokens, StopToolUse:
		default:
			t.Fatalf("unexpected OpenAI StopReason %q", resp.StopReason)
		}
		for _, b := range resp.Content {
			if b.Type == BlockToolUse && !json.Valid(b.Input) {
				t.Fatalf("OpenAI tool_use produced invalid JSON Input: %q", string(b.Input))
			}
		}
	})
}

func FuzzDecodeCodexSSE(f *testing.F) {
	f.Add([]byte("data: {\"type\":\"response.completed\",\"response\":{\"model\":\"gpt-5-codex\",\"output\":[{\"type\":\"message\",\"phase\":\"final_answer\",\"content\":[{\"type\":\"output_text\",\"text\":\"hi\"}]}]}}\n\n"))
	f.Add([]byte("data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"function_call\",\"call_id\":\"c1\",\"name\":\"fn\",\"arguments\":\"{}\"}}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"model\":\"m\"}}\n\ndata: [DONE]\n\n"))
	f.Add([]byte("data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"server_is_overloaded\",\"message\":\"busy\"}}}\n\n"))
	f.Add([]byte("data: {\"type\":\"response.incomplete\",\"response\":{\"incomplete_details\":{\"reason\":\"max_output_tokens\"}}}\n\n"))
	f.Add([]byte("data: {\"type\":\"error\",\"code\":\"slow_down\",\"message\":\"wait\"}\n\n"))
	f.Add([]byte(": keepalive\n\n"))
	f.Add([]byte("data: {broken\n\n"))
	f.Add([]byte("data: {\"type\":\"response.completed\",\"response\":{\"model\":\"m\"}}\r\r"))
	f.Add([]byte("data: {\"type\":\"response.completed\",\"response\":{\"model\":\"m\"}}\r\n\r\n"))
	f.Add([]byte("data: {\"type\":\"response.completed\",\"response\":{\"model\":\"m\"}}\n"))

	f.Fuzz(func(t *testing.T, data []byte) {
		whole, err1 := parseCodexSSE(bytes.NewReader(data))
		// Verify metamorphic chunk-splitting invariant even on arbitrary fuzz inputs!
		if len(data) > 1 {
			mid := len(data) / 2
			chunked, err2 := parseCodexSSE(&chunkedReader{data: data, splits: []int{1, mid}})
			if (err1 == nil) != (err2 == nil) {
				t.Fatalf("chunking changed error status: whole err=%v, chunked err=%v", err1, err2)
			}
			if err1 == nil && !reflect.DeepEqual(whole, chunked) {
				t.Fatalf("chunking changed decoded response:\nwhole:   %+v\nchunked: %+v", whole, chunked)
			}
		}
		if err1 != nil {
			return
		}
		if whole.StopReason != StopEndTurn && whole.StopReason != StopToolUse {
			t.Fatalf("unexpected Codex StopReason %q", whole.StopReason)
		}
		for _, b := range whole.Content {
			if b.Type == BlockToolUse {
				if b.ID == "" || b.Name == "" || !json.Valid(b.Input) {
					t.Fatalf("Codex accepted malformed tool_use block: %+v", b)
				}
			}
		}
	})
}
