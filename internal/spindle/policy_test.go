package spindle

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/fxamacker/cbor/v2"
)

type staticResolver struct {
	ips map[string][]net.IPAddr
}

func (r staticResolver) LookupIPAddr(_ context.Context, host string) ([]net.IPAddr, error) {
	return r.ips[host], nil
}

func TestOutboundDestinationPolicy(t *testing.T) {
	// Plain HTTP and private/loopback hostnames must be rejected by default.
	for _, host := range []string{
		"http://spindle.example.com",
		"https://127.0.0.1",
		"https://localhost",
		"https://169.254.169.254",
		"https://10.0.0.1",
		"https://100.64.0.1",
		"https://[::1]",
		"https://[::ffff:127.0.0.1]",
		"https://metadata.internal",
	} {
		if _, err := New(host, Options{}); !errors.Is(err, ErrDestinationBlocked) {
			t.Errorf("New(%q) err = %v, want ErrDestinationBlocked", host, err)
		}
	}

	// DNS rebinding / mixed public+private resolution must be blocked before dialing.
	dialFn := safeDialContext(&net.Dialer{Timeout: time.Second}, staticResolver{
		ips: map[string][]net.IPAddr{
			"rebind.example.com": {
				{IP: net.ParseIP("93.184.216.34")},
				{IP: net.ParseIP("169.254.169.254")},
			},
			"cgnat.example.com": {
				{IP: net.ParseIP("100.64.1.2")},
			},
		},
	})
	if _, err := dialFn(context.Background(), "tcp", "rebind.example.com:443"); !errors.Is(err, ErrDestinationBlocked) {
		t.Fatalf("mixed public+private dial err = %v, want ErrDestinationBlocked", err)
	}
	if _, err := dialFn(context.Background(), "tcp", "cgnat.example.com:443"); !errors.Is(err, ErrDestinationBlocked) {
		t.Fatalf("CGNAT dial err = %v, want ErrDestinationBlocked", err)
	}
}

func TestSpindleBoundsResponseBodyAndBlocksRedirects(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/xrpc/org.tangled.ci.queryPipelines", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("repo") == "did:plc:redirect" {
			http.Redirect(w, r, "/other", http.StatusFound)
			return
		}
		if r.URL.Query().Get("repo") == "did:plc:huge" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"pipelines": []map[string]any{
					{"id": strings.Repeat("a", 2048)},
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"pipelines": []map[string]any{},
			"total":     0,
		})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	cli, err := New(srv.URL, Options{
		HTTPClient:               srv.Client(),
		AllowPrivateDestinations: true,
		MaxResponseBytes:         512,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := cli.QueryPipelines(context.Background(), "did:plc:redirect", "", 10); !errors.Is(err, ErrDestinationBlocked) {
		t.Fatalf("redirect err = %v, want ErrDestinationBlocked", err)
	}
	if _, err := cli.QueryPipelines(context.Background(), "did:plc:huge", "", 10); !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("oversized err = %v, want ErrResponseTooLarge", err)
	}
}

func TestCollectLogsRejectsTextFramesAndCountsUnknownFrames(t *testing.T) {
	unknownFrame := func() []byte {
		h, _ := cbor.Marshal(map[string]any{"op": int64(1), "t": "#keepalive"})
		b, _ := cbor.Marshal(map[string]any{"n": int64(1)})
		return append(h, b...)
	}

	t.Run("non-binary frame fails stream", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = conn.CloseNow() }()
			_ = conn.Write(r.Context(), websocket.MessageText, []byte("not-cbor"))
		}))
		defer srv.Close()

		cli, err := New(srv.URL, Options{HTTPClient: srv.Client(), AllowPrivateDestinations: true})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if _, err := cli.CollectLogs(context.Background(), "did:plc:repo1", "pipe-1", LogCollectionOptions{Timeout: time.Second}); err == nil || !strings.Contains(err.Error(), "expected binary frame") {
			t.Fatalf("text frame err = %v, want expected binary frame", err)
		}
	})

	t.Run("unknown frames hit max_read_events in non-tail mode", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = conn.CloseNow() }()
			frame := unknownFrame()
			for i := 0; i < 20; i++ {
				if err := conn.Write(r.Context(), websocket.MessageBinary, frame); err != nil {
					return
				}
			}
		}))
		defer srv.Close()

		cli, err := New(srv.URL, Options{HTTPClient: srv.Client(), AllowPrivateDestinations: true})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		res, err := cli.CollectLogs(context.Background(), "did:plc:repo1", "pipe-1", LogCollectionOptions{
			MaxEvents:     10,
			MaxBytes:      64 * 1024,
			MaxReadEvents: 3,
			Timeout:       2 * time.Second,
		})
		if err != nil {
			t.Fatalf("CollectLogs error = %v", err)
		}
		if !res.Truncated || res.StopReason != "max_read_events" || res.BytesRead == 0 {
			t.Fatalf("unexpected result: %+v", res)
		}
	})
}
