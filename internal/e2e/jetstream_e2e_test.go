package e2e_test

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alyraffauf/thimble/internal/agent"
	"github.com/alyraffauf/thimble/internal/atpauth"
	"github.com/alyraffauf/thimble/internal/config"
	"github.com/alyraffauf/thimble/internal/lex"
)

type errRecordPutter struct{}

func (errRecordPutter) PutRecord(context.Context, atpauth.PutRecordInput) error {
	return errors.New("simulated pre-restart PDS outage")
}

const wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

// writeWSTextFrame writes a single unmasked server-to-client RFC 6455 text frame.
func writeWSTextFrame(w io.Writer, payload []byte) error {
	header := []byte{0x81} // FIN=1, opcode=text
	n := len(payload)
	switch {
	case n < 126:
		header = append(header, byte(n))
	case n <= 0xffff:
		header = append(header, 126, byte(n>>8), byte(n))
	default:
		var ext [8]byte
		binary.BigEndian.PutUint64(ext[:], uint64(n))
		header = append(header, 127)
		header = append(header, ext[:]...)
	}
	if _, err := w.Write(header); err != nil {
		return err
	}
	_, err := w.Write(payload)
	return err
}

func acceptWebSocket(w http.ResponseWriter, r *http.Request) (io.ReadWriteCloser, error) {
	key := r.Header.Get("Sec-WebSocket-Key")
	sum := sha1.Sum([]byte(key + wsGUID))
	accept := base64.StdEncoding.EncodeToString(sum[:])

	hj, ok := w.(http.Hijacker)
	if !ok {
		return nil, io.ErrUnexpectedEOF
	}
	conn, buf, err := hj.Hijack()
	if err != nil {
		return nil, err
	}

	var resp strings.Builder
	resp.WriteString("HTTP/1.1 101 Switching Protocols\r\n")
	resp.WriteString("Upgrade: websocket\r\n")
	resp.WriteString("Connection: Upgrade\r\n")
	resp.WriteString("Sec-WebSocket-Accept: " + accept + "\r\n")
	if protos := r.Header.Get("Sec-WebSocket-Protocol"); protos != "" {
		first := strings.TrimSpace(strings.Split(protos, ",")[0])
		if first != "" {
			resp.WriteString("Sec-WebSocket-Protocol: " + first + "\r\n")
		}
	}
	resp.WriteString("\r\n")

	if _, err := buf.WriteString(resp.String()); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if err := buf.Flush(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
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
	ctx := context.Background()
	env := newTangledEnv(t)
	defer env.close()

	dataDir := t.TempDir()

	// Seed a pending attestation on disk before Daemon.Run starts to verify
	// startup retry drains it automatically.
	const staleAttestURI = "at://did:web:repo.alice.example.com/org.tangled.feed.comment/3lf4prequeued"
	q := atpauth.NewAttestationQueue(filepath.Join(dataDir, "attestations"), nil)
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
		jsMu          sync.Mutex
		jsQueries     []url.Values
		reconnectSeen = make(chan url.Values, 2)
		activeConns   []io.Closer
	)
	jsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/xrpc/network.bsky.jetstream.subscribeEvents" {
			http.NotFound(w, r)
			return
		}
		conn, err := acceptWebSocket(w, r)
		if err != nil {
			return
		}
		jsMu.Lock()
		callNum := len(jsQueries) + 1
		qCopy := r.URL.Query()
		jsQueries = append(jsQueries, qCopy)
		activeConns = append(activeConns, conn)
		jsMu.Unlock()

		if callNum == 1 {
			_ = writeWSTextFrame(conn, ticketFrame)
		} else {
			select {
			case reconnectSeen <- qCopy:
			default:
			}
		}

		// Hold the socket open until the client closes or test finishes.
		var sink [256]byte
		for {
			if _, err := conn.Read(sink[:]); err != nil {
				_ = conn.Close()
				return
			}
		}
	}))
	defer func() {
		jsMu.Lock()
		for _, c := range activeConns {
			_ = c.Close()
		}
		jsMu.Unlock()
		jsSrv.Close()
	}()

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
	defer llmSrv.Close()

	agentCfg := config.AgentConfig{
		Provider:       config.ProviderAnthropic,
		Model:          "claude-sonnet-4-5",
		BaseURL:        llmSrv.URL,
		MaxTurns:       4,
		MaxTokens:      1024,
		ResumeSessions: true,
	}
	provider := agent.NewAnthropicProvider("sk-ant-ws", llmSrv.URL, llmSrv.Client())
	withLocalJS := func(cfg *config.Config) {
		cfg.Jetstream.Host = jsSrv.URL
		cfg.Jetstream.FailoverHosts = nil
		cfg.Jetstream.Zstd = false
	}

	// --- Run 1: Startup attestation retry + live WebSocket event + cursor save ---
	d1, st1, _ := env.buildStack(ctx, dataDir, agentCfg, provider, withLocalJS)
	run1Ctx, cancel1 := context.WithTimeout(ctx, 15*time.Second)
	defer cancel1()
	run1Done := make(chan error, 1)
	go func() {
		run1Done <- d1.Run(run1Ctx)
	}()

	// Wait until the live event review, PDS attestation, and SQLite cursor save all complete.
	streamKey := "jetstream-v2-seq:" + jsSrv.URL
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if len(env.snapshotPosted()) >= 1 && len(env.snapshotAttestations()) >= 2 {
			if saved, err := st1.GetCursor(ctx, streamKey); err == nil && saved.Seq == ticketSeq {
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	cancel1()
	if err := <-run1Done; err != nil {
		t.Fatalf("d1.Run() returned unexpected error: %v", err)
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

	// --- Run 2: Restart daemon and verify WebSocket reconnects with saved cursor ---
	d2, st2, _ := env.buildStack(ctx, dataDir, agentCfg, provider, withLocalJS)
	defer func() { _ = st2.Close() }()

	run2Ctx, cancel2 := context.WithTimeout(ctx, 10*time.Second)
	run2Done := make(chan error, 1)
	go func() {
		run2Done <- d2.Run(run2Ctx)
	}()
	defer func() {
		cancel2()
		<-run2Done
	}()

	select {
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
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for d2.Run() to reconnect to local Jetstream server")
	}
	cancel2()
	if err := <-run2Done; err != nil {
		t.Fatalf("d2.Run() returned unexpected error: %v", err)
	}
	// Avoid double-receive in deferred cleanup.
	run2Done = make(chan error, 1)
	run2Done <- nil
}
