package e2e_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alyraffauf/thimble/internal/atpauth"
	"github.com/alyraffauf/thimble/internal/config"
	"github.com/alyraffauf/thimble/internal/lex"
	"github.com/alyraffauf/thimble/internal/llm"
	"github.com/alyraffauf/thimble/internal/tangledclient"
	"github.com/coder/websocket"
)

type errRecordPutter struct{}

func (errRecordPutter) PutRecord(context.Context, atpauth.PutRecordInput) error {
	return errors.New("simulated pre-restart PDS outage")
}

func makeJetstreamLiveCommitFrame(t *testing.T, seq uint64, did, collection, rkey, cid string, record map[string]any) []byte {
	t.Helper()
	frame := map[string]any{
		"$type": "message",
		"payload": map[string]any{
			"$type":      "network.bsky.jetstream.subscribeEvents#commit",
			"seq":        seq,
			"did":        did,
			"time":       "2026-12-05T09:00:00.000001Z",
			"rev":        "3lf4rev000001",
			"operation":  "create",
			"collection": collection,
			"rkey":       rkey,
			"cid":        cid,
			"record":     record,
		},
	}
	raw, err := json.Marshal(frame)
	if err != nil {
		t.Fatalf("marshal jetstream live frame: %v", err)
	}
	return raw
}

// TestEndToEndDaemonRunLiveJetstreamWebSocketAndCursorResume runs the real
// Daemon.Run loop against a local Jetstream v2 WebSocket server:
//  1. Startup attestation retry drains a pre-queued attestation from disk.
//  2. Live Jetstream v2 WebSocket delivers a PR ticket #commit frame over TCP.
//  3. Daemon reviews the PR from the real Git fork, posts to Origin Knot + PDS,
//     and persists the Jetstream sequence cursor in SQLite.
//  4. After closing SQLite and restarting Daemon.Run, the daemon reconnects
//     with ?cursor=<savedSeq> in the WebSocket request URL.
func TestEndToEndDaemonRunLiveJetstreamWebSocketAndCursorResume(t *testing.T) {
	ctx, cancelTest := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancelTest)

	env := newTangledEnv(t)
	dataDir := t.TempDir()

	// Seed a pending attestation on disk before Daemon.Run starts to verify
	// startup retry drains it automatically.
	const staleAttestURI = "at://did:web:repo.alice.example.com/org.tangled.feed.comment/3lf4prequeued"
	q := tangledclient.NewAttestationQueue(filepath.Join(dataDir, "attestations"), nil)
	if err := q.QueueAndSubmit(ctx, errRecordPutter{}, botDID, staleAttestURI, cidTicket, "create"); err == nil {
		t.Fatal("expected initial QueueAndSubmit with failing putter to return error and leave pending file on disk")
	}

	const ticketSeq uint64 = 42001
	ticketFrame := makeJetstreamLiveCommitFrame(t, ticketSeq, repoDID, lex.CollectionTicket, ticketRkey, cidTicket, map[string]any{
		"$type":        lex.CollectionTicket,
		"title":        map[string]any{"$type": "org.tangled.markup.markdown#inline", "text": "Add Ratio helper to calc"},
		"body":         map[string]any{"$type": "org.tangled.markup.markdown", "text": "Adds Ratio helper."},
		"state":        "open",
		"targetBranch": "main",
		"createdAt":    "2026-12-05T09:00:00Z",
	})

	var (
		expectRestart atomic.Bool
		sentInitial   atomic.Bool
		reconnectSeen = make(chan url.Values, 1)
		wsErrs        = make(chan error, 4)

		connsMu     sync.Mutex
		activeConns []*websocket.Conn
	)
	jsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/xrpc/network.bsky.jetstream.subscribeEvents" {
			http.NotFound(w, r)
			return
		}
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
			InsecureSkipVerify: true,
		})
		if err != nil {
			wsErrs <- err
			return
		}
		connsMu.Lock()
		activeConns = append(activeConns, conn)
		connsMu.Unlock()
		defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()

		if expectRestart.Load() {
			select {
			case reconnectSeen <- r.URL.Query():
			default:
			}
		} else if sentInitial.CompareAndSwap(false, true) {
			if err := conn.Write(r.Context(), websocket.MessageText, ticketFrame); err != nil {
				wsErrs <- err
				return
			}
		}

		// Hold the socket open until the client closes or the test ends.
		for {
			if _, _, err := conn.Read(r.Context()); err != nil {
				return
			}
		}
	}))
	t.Cleanup(func() {
		connsMu.Lock()
		for _, c := range activeConns {
			_ = c.Close(websocket.StatusGoingAway, "test cleanup")
		}
		connsMu.Unlock()
		jsSrv.Close()
	})

	var (
		llmMu   sync.Mutex
		llmStep int
	)
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		llmMu.Lock()
		llmStep++
		step := llmStep
		llmMu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if step == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          "msg_ws_1",
				"model":       "claude-sonnet-4-5-20250929",
				"stop_reason": "tool_use",
				"content": []map[string]any{{
					"type": "tool_use",
					"id":   "tu_ws_post",
					"name": "comment_on_pull_request",
					"input": map[string]any{
						"repo":           ownerHandle + "/" + repoSlug,
						"rkey":           ticketRkey,
						"review_summary": "Live Jetstream E2E review: `Ratio` divides by zero when `b == 0`.",
						"findings": []map[string]any{{
							"category": "Bug",
							"file":     "calc.go",
							"line":     8,
							"headline": "Division by zero when b == 0.",
							"details":  "Guard against `b == 0` before dividing.",
						}},
						"verdict": "Needs changes",
					},
				}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":          "msg_ws_2",
			"model":       "claude-sonnet-4-5-20250929",
			"stop_reason": "end_turn",
			"content":     []map[string]any{{"type": "text", "text": "Done."}},
		})
	}))
	t.Cleanup(llmSrv.Close)

	agentCfg := config.AgentConfig{
		Provider:       config.ProviderAnthropic,
		Model:          "claude-sonnet-4-5",
		BaseURL:        llmSrv.URL,
		MaxTurns:       4,
		MaxTokens:      1024,
		ResumeSessions: true,
	}
	provider := llm.NewAnthropicProvider("sk-ant-ws", llmSrv.URL, llmSrv.Client())
	withLocalJS := func(cfg *config.Config) {
		cfg.Jetstream.Host = jsSrv.URL
		cfg.Jetstream.FailoverHosts = nil
		cfg.Jetstream.Zstd = false
	}

	// --- Run 1: Startup attestation retry + live WebSocket event + cursor save ---
	d1, st1, _ := env.buildStack(ctx, dataDir, agentCfg, provider, withLocalJS)
	run1Ctx, cancel1 := context.WithCancel(ctx)
	run1Done := make(chan struct{})
	var run1Err error
	go func() {
		defer close(run1Done)
		run1Err = d1.Run(run1Ctx)
	}()
	t.Cleanup(func() {
		cancel1()
		<-run1Done
	})

	// Wait until the live event review, PDS attestation, and SQLite cursor save all complete.
	streamKey := "jetstream-v2-seq:" + jsSrv.URL
	for {
		select {
		case err := <-wsErrs:
			t.Fatalf("local Jetstream WebSocket error: %v", err)
		case <-ctx.Done():
			t.Fatalf("timed out waiting for run 1 review, attestation, and cursor save")
		default:
		}
		if len(env.snapshotPosted()) >= 1 && len(env.snapshotAttestations()) >= 2 {
			if saved, err := st1.GetCursor(ctx, streamKey); err == nil && saved.Seq == ticketSeq {
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	cancel1()
	<-run1Done
	if run1Err != nil {
		t.Fatalf("d1.Run() returned unexpected error: %v", run1Err)
	}

	posted := env.snapshotPosted()
	if len(posted) != 1 || !strings.Contains(posted[0].Body, "Live Jetstream E2E review") {
		t.Fatalf("posted comments = %+v, want 1 live Jetstream review", posted)
	}
	atts := env.snapshotAttestations()
	if len(atts) != 2 || atts[0] != staleAttestURI || atts[1] != posted[0].ReceiptURI {
		t.Fatalf("attestations = %v, want [%s %s]", atts, staleAttestURI, posted[0].ReceiptURI)
	}
	saved, err := st1.GetCursor(ctx, streamKey)
	if err != nil || saved.Seq != ticketSeq {
		t.Fatalf("saved cursor = (%+v, %v), want seq %d", saved, err, ticketSeq)
	}
	if err := st1.Close(); err != nil {
		t.Fatalf("close store after run 1: %v", err)
	}

	// Only start capturing the restart connection AFTER run 1 has fully exited,
	// so a run-1 reconnect can never falsely satisfy the run-2 cursor assertion.
	expectRestart.Store(true)

	// --- Run 2: Restart daemon and verify WebSocket reconnects with saved cursor ---
	d2, _, _ := env.buildStack(ctx, dataDir, agentCfg, provider, withLocalJS)

	run2Ctx, cancel2 := context.WithCancel(ctx)
	run2Done := make(chan struct{})
	var run2Err error
	go func() {
		defer close(run2Done)
		run2Err = d2.Run(run2Ctx)
	}()
	t.Cleanup(func() {
		cancel2()
		<-run2Done
	})

	select {
	case err := <-wsErrs:
		t.Fatalf("local Jetstream WebSocket error during restart: %v", err)
	case q := <-reconnectSeen:
		if got := q.Get("cursor"); got != "42001" {
			t.Fatalf("reconnect Jetstream cursor query = %q, want 42001 (query=%v)", got, q)
		}
		if cols := q["collections"]; len(cols) == 0 {
			t.Fatalf("reconnect Jetstream query missing collections: %v", q)
		}
		if got := q.Get("kinds"); got != "commit" {
			t.Fatalf("reconnect Jetstream kinds query = %q, want commit (query=%v)", got, q)
		}
	case <-ctx.Done():
		t.Fatalf("timed out waiting for d2.Run() to reconnect to local Jetstream server")
	}
	cancel2()
	<-run2Done
	if run2Err != nil {
		t.Fatalf("d2.Run() returned unexpected error: %v", run2Err)
	}
}
