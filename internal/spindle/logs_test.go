package spindle_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/alyraffauf/thimble/internal/spindle"
	"github.com/coder/websocket"
)

func dataFrame(t *testing.T, workflow, content string) []byte {
	t.Helper()
	return append(
		encodeCBORMap(t, map[string]any{"op": int64(1), "t": "#data"}),
		encodeCBORMap(t, map[string]any{
			"step":     int64(1),
			"time":     "2026-12-05T00:00:00Z",
			"stream":   "stdout",
			"content":  content,
			"workflow": workflow,
		})...,
	)
}

func startLogServer(t *testing.T, handler func(ctx context.Context, conn *websocket.Conn)) (*httptest.Server, *spindle.Client) {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/xrpc/org.tangled.ci.subscribePipelineLogs", func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		handler(r.Context(), conn)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	cli, err := spindle.New(srv.URL, spindle.Options{
		HTTPClient:               srv.Client(),
		AllowPrivateDestinations: true,
	})
	if err != nil {
		t.Fatalf("spindle.New: %v", err)
	}
	return srv, cli
}

func TestCollectLogsBoundsAndTerminationReasons(t *testing.T) {
	const (
		repoDID    = "did:plc:repo11111111111111111111"
		pipelineID = "pipe-1"
	)

	t.Run("normal close ends with eof and not truncated", func(t *testing.T) {
		_, cli := startLogServer(t, func(ctx context.Context, conn *websocket.Conn) {
			_ = conn.Write(ctx, websocket.MessageBinary, dataFrame(t, "test", "hello"))
			_ = conn.Close(websocket.StatusNormalClosure, "done")
		})
		res, err := cli.CollectLogs(context.Background(), repoDID, pipelineID, spindle.LogCollectionOptions{
			MaxEvents: 10,
			MaxBytes:  64 * 1024,
			Timeout:   2 * time.Second,
		})
		if err != nil {
			t.Fatalf("CollectLogs error = %v", err)
		}
		if res.Truncated || res.StopReason != "eof" || len(res.Events) != 1 || res.Events[0].Data.Content != "hello" {
			t.Fatalf("unexpected result: %+v", res)
		}
	})

	t.Run("abnormal close marks truncated closed", func(t *testing.T) {
		_, cli := startLogServer(t, func(ctx context.Context, conn *websocket.Conn) {
			_ = conn.Write(ctx, websocket.MessageBinary, dataFrame(t, "test", "partial"))
			_ = conn.Close(websocket.StatusGoingAway, "restarting")
		})
		res, err := cli.CollectLogs(context.Background(), repoDID, pipelineID, spindle.LogCollectionOptions{
			MaxEvents: 10,
			MaxBytes:  64 * 1024,
			Timeout:   2 * time.Second,
		})
		if err != nil {
			t.Fatalf("CollectLogs error = %v", err)
		}
		if !res.Truncated || res.StopReason != "closed" || len(res.Events) != 1 {
			t.Fatalf("unexpected result: %+v", res)
		}
	})

	t.Run("max_events stops cleanly", func(t *testing.T) {
		_, cli := startLogServer(t, func(ctx context.Context, conn *websocket.Conn) {
			for i := 0; i < 5; i++ {
				_ = conn.Write(ctx, websocket.MessageBinary, dataFrame(t, "test", "line"))
			}
			_ = conn.Close(websocket.StatusNormalClosure, "done")
		})
		res, err := cli.CollectLogs(context.Background(), repoDID, pipelineID, spindle.LogCollectionOptions{
			MaxEvents: 2,
			MaxBytes:  64 * 1024,
			Timeout:   2 * time.Second,
		})
		if err != nil {
			t.Fatalf("CollectLogs error = %v", err)
		}
		if !res.Truncated || res.StopReason != "max_events" || len(res.Events) != 2 {
			t.Fatalf("unexpected result: %+v", res)
		}
	})

	t.Run("max_bytes allows exact fit and rejects next frame", func(t *testing.T) {
		sample := spindle.PipelineLogEvent{
			Type: "data",
			Data: &spindle.PipelineLogData{
				Step:     1,
				Time:     "2026-12-05T00:00:00Z",
				Stream:   "stdout",
				Content:  "exact",
				Workflow: "test",
			},
		}
		raw, err := json.Marshal(sample)
		if err != nil {
			t.Fatal(err)
		}
		_, cli := startLogServer(t, func(ctx context.Context, conn *websocket.Conn) {
			_ = conn.Write(ctx, websocket.MessageBinary, dataFrame(t, "test", "exact"))
			_ = conn.Write(ctx, websocket.MessageBinary, dataFrame(t, "test", "overflow"))
			_ = conn.Close(websocket.StatusNormalClosure, "done")
		})
		res, err := cli.CollectLogs(context.Background(), repoDID, pipelineID, spindle.LogCollectionOptions{
			MaxEvents: 10,
			MaxBytes:  len(raw),
			Timeout:   2 * time.Second,
		})
		if err != nil {
			t.Fatalf("CollectLogs error = %v", err)
		}
		if !res.Truncated || res.StopReason != "max_bytes" || len(res.Events) != 1 {
			t.Fatalf("unexpected result: %+v (first frame len=%d)", res, len(raw))
		}
	})

	t.Run("timeout and parent context cancellation", func(t *testing.T) {
		_, cli := startLogServer(t, func(ctx context.Context, conn *websocket.Conn) {
			<-ctx.Done()
		})
		resTimeout, err := cli.CollectLogs(context.Background(), repoDID, pipelineID, spindle.LogCollectionOptions{
			MaxEvents: 10,
			MaxBytes:  64 * 1024,
			Timeout:   80 * time.Millisecond,
		})
		if err != nil || !resTimeout.Truncated || resTimeout.StopReason != "timeout" {
			t.Fatalf("timeout result = (%+v, %v)", resTimeout, err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(60 * time.Millisecond)
			cancel()
		}()
		resCancel, err := cli.CollectLogs(ctx, repoDID, pipelineID, spindle.LogCollectionOptions{
			MaxEvents: 10,
			MaxBytes:  64 * 1024,
			Timeout:   2 * time.Second,
		})
		if err != context.Canceled || resCancel != nil {
			t.Fatalf("cancel result = (%+v, %v), want (nil, context.Canceled)", resCancel, err)
		}
	})

	t.Run("rolling tail keeps failure lines after earlier startup output exceeds cap", func(t *testing.T) {
		_, cli := startLogServer(t, func(ctx context.Context, conn *websocket.Conn) {
			for i := 0; i < 6; i++ {
				_ = conn.Write(ctx, websocket.MessageBinary, dataFrame(t, "unit.yml", "startup"))
			}
			_ = conn.Write(ctx, websocket.MessageBinary, dataFrame(t, "unit.yml", "FAIL: TestBoom"))
			_ = conn.Write(ctx, websocket.MessageBinary, dataFrame(t, "unit.yml", "exit status 1"))
			_ = conn.Close(websocket.StatusNormalClosure, "done")
		})
		res, err := cli.CollectLogs(context.Background(), repoDID, pipelineID, spindle.LogCollectionOptions{
			Workflows: []string{"unit.yml"},
			MaxEvents: 2,
			MaxBytes:  64 * 1024,
			Tail:      true,
			Timeout:   2 * time.Second,
		})
		if err != nil {
			t.Fatalf("CollectLogs(Tail=true) error = %v", err)
		}
		if !res.Truncated || res.StopReason != "eof" || len(res.Events) != 2 {
			t.Fatalf("unexpected tail result: %+v", res)
		}
		if res.Events[0].Data.Content != "FAIL: TestBoom" || res.Events[1].Data.Content != "exit status 1" {
			t.Fatalf("tail events = [%q, %q], want failure tail", res.Events[0].Data.Content, res.Events[1].Data.Content)
		}
	})
}
