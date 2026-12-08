package spindle

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"pgregory.net/rapid"

	"github.com/alyraffauf/thimble/internal/xrpcclient"
)

// countingConn counts bytes the client pulls off the socket.
type countingConn struct {
	net.Conn

	read *atomic.Int64
}

func (c countingConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.read.Add(int64(n))
	return n, err
}

// TestPropCollectLogsWireConsumptionBounded checks, independently of the
// retention/stop-reason oracle, that CollectLogs never pulls a whole oversized
// WebSocket message off the wire once MaxReadBytes is exhausted.
func TestPropCollectLogsWireConsumptionBounded(t *testing.T) {
	t.Parallel()

	var frames atomic.Pointer[[][]byte]
	var emptyFrames [][]byte
	frames.Store(&emptyFrames)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		for _, f := range *frames.Load() {
			if err := conn.Write(ctx, websocket.MessageBinary, f); err != nil {
				return
			}
		}
		_ = conn.Close(websocket.StatusNormalClosure, "done")
	}))
	defer srv.Close()

	var consumed atomic.Int64
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	httpClient := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := dialer.DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			return countingConn{Conn: conn, read: &consumed}, nil
		},
		DisableKeepAlives: true,
	}}
	client, err := New(srv.URL, Options{HTTPClient: httpClient, AllowPrivateDestinations: true})
	if err != nil {
		t.Fatalf("spindle.New: %v", err)
	}

	const (
		wsFrameOverhead    = 14       // max server->client frame header
		handshakeAllowance = 4 << 10  // HTTP upgrade response
		readAheadSlack     = 64 << 10 // transport/bufio read-ahead
	)

	rapid.Check(t, func(t *rapid.T) {
		nSmall := rapid.IntRange(0, 4).Draw(t, "n_small")
		var script [][]byte
		smallTotal := 0
		for range nSmall {
			f := encodeDataFrame(PipelineLogData{Step: 1, Stream: "stdout", Content: "x", Workflow: "ci"})
			script = append(script, f)
			smallTotal += len(f)
		}
		bigLen := rapid.IntRange(512<<10, 2<<20).Draw(t, "big_len")
		big := append(encodeUnknownFrame("#blob"), bytes.Repeat([]byte{0}, bigLen)...)
		script = append(script, big)
		maxRead := smallTotal + rapid.IntRange(1, 4096).Draw(t, "budget_slack")
		frames.Store(&script)

		consumed.Store(0)
		res, err := client.CollectLogs(context.Background(), "did:plc:repo", "pipe", LogCollectionOptions{
			MaxReadBytes:  maxRead,
			MaxReadEvents: 100,
			MaxEvents:     100,
			MaxBytes:      1 << 20,
			Timeout:       5 * time.Second,
		})
		if err != nil {
			t.Fatalf("CollectLogs: %v", err)
		}
		if res.StopReason != "max_read_bytes" || res.BytesRead != maxRead+1 {
			t.Fatalf("stop=%q bytesRead=%d want max_read_bytes/%d", res.StopReason, res.BytesRead, maxRead+1)
		}
		limit := int64(maxRead + 1 + (nSmall+1)*wsFrameOverhead + handshakeAllowance + readAheadSlack)
		if got := consumed.Load(); got > limit {
			t.Fatalf("client consumed %d wire bytes for MaxReadBytes=%d (limit %d, message %d bytes)", got, maxRead, limit, len(big))
		}
	})
}

// TestQueryPipelinesRejectsPaddedResponses sends a valid JSON value followed
// by padding past the byte cap and a second value, over both Content-Length
// and chunked encodings, and expects rejection through the public API.
func TestQueryPipelinesRejectsPaddedResponses(t *testing.T) {
	t.Parallel()
	valid, err := json.Marshal(QueryPipelinesOutput{Pipelines: []Pipeline{{ID: "p1", Commit: "abc", Workflows: []Workflow{}}}, Total: 1})
	if err != nil {
		t.Fatal(err)
	}
	const limit = 1024
	cases := []struct {
		name string
		body []byte
		want error
	}{
		{"padding past cap", append(append(bytes.Clone(valid), bytes.Repeat([]byte(" "), limit)...), "{}"...), ErrResponseTooLarge},
		{"trailing value within cap", append(bytes.Clone(valid), "{}"...), xrpcclient.ErrResponseDecode},
	}
	for _, chunked := range []bool{false, true} {
		for _, tc := range cases {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if !chunked {
					w.Header().Set("Content-Length", strconv.Itoa(len(tc.body)))
					_, _ = w.Write(tc.body)
					return
				}
				_, _ = w.Write(tc.body[:len(tc.body)/2])
				if flusher, ok := w.(http.Flusher); ok {
					flusher.Flush()
				}
				_, _ = w.Write(tc.body[len(tc.body)/2:])
			}))
			client, err := New(srv.URL, Options{AllowPrivateDestinations: true, MaxResponseBytes: limit})
			if err != nil {
				t.Fatal(err)
			}
			out, err := client.QueryPipelines(context.Background(), "did:plc:repo", "", 10)
			srv.Close()
			if err == nil {
				t.Fatalf("%s (chunked=%v): accepted %+v", tc.name, chunked, out)
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("%s (chunked=%v): want %v, got %v", tc.name, chunked, tc.want, err)
			}
		}
	}
}
