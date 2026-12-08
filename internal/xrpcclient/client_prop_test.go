package xrpcclient

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bluesky-social/indigo/atproto/atclient"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"pgregory.net/rapid"
)

type wireMode int

const (
	modeContentLength wireMode = iota
	modeChunked
	modeShortContentLength // declares more bytes than it sends, then closes
)

type serverReply struct {
	status int
	body   []byte
	mode   wireMode
}

func newScriptedServer(t interface{ Cleanup(func()) }, reply *atomic.Pointer[serverReply]) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		rep := reply.Load()
		switch rep.mode {
		case modeContentLength:
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Length", strconv.Itoa(len(rep.body)))
			w.WriteHeader(rep.status)
			_, _ = w.Write(rep.body)
		case modeChunked:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(rep.status)
			half := len(rep.body) / 2
			_, _ = w.Write(rep.body[:half])
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			_, _ = w.Write(rep.body[half:])
		case modeShortContentLength:
			hijacker, ok := w.(http.Hijacker)
			if !ok {
				return
			}
			conn, buf, err := hijacker.Hijack()
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			_, _ = fmt.Fprintf(buf, "HTTP/1.1 %d OK\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n", rep.status, len(rep.body)+64)
			_, _ = buf.Write(rep.body)
			_ = buf.Flush()
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

type sample struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
}

func TestPropStrictBoundedDecode(t *testing.T) {
	t.Parallel()
	var reply atomic.Pointer[serverReply]
	reply.Store(&serverReply{status: 200, body: []byte(`{}`)})
	srv := newScriptedServer(t, &reply)

	rapid.Check(t, func(t *rapid.T) {
		valid, _ := json.Marshal(sample{Name: rapid.StringN(0, 24, -1).Draw(t, "name"), Count: rapid.IntRange(-5, 5).Draw(t, "count")})
		limit := int64(len(valid) + rapid.IntRange(0, 64).Draw(t, "slack"))
		mode := rapid.SampledFrom([]wireMode{modeContentLength, modeChunked}).Draw(t, "mode")
		kind := rapid.IntRange(0, 5).Draw(t, "kind")

		body := valid
		var want error // nil = success
		switch kind {
		case 0: // exact JSON value
		case 1: // trailing whitespace within limit is allowed
			body = append(bytes.Clone(valid), []byte(strings.Repeat(" ", int(limit)-len(valid)))...)
		case 2: // trailing JSON value within limit
			body = append(bytes.Clone(valid), []byte("{}")...)
			limit = int64(len(body))
			want = ErrResponseDecode
		case 3: // valid value + whitespace padding past the cap + trailing {}
			body = append(append(bytes.Clone(valid), bytes.Repeat([]byte(" "), int(limit))...), []byte("{}")...)
			want = ErrResponseTooLarge
		case 4: // truncated JSON syntax with an honest length
			body = valid[:rapid.IntRange(0, len(valid)-1).Draw(t, "cut")]
			want = ErrResponseDecode
		case 5: // exactly one byte past the cap
			body = append(bytes.Clone(valid), ' ')
			limit = int64(len(valid))
			want = ErrResponseTooLarge
		}
		reply.Store(&serverReply{status: 200, body: body, mode: mode})

		c := &Client{Host: srv.URL, MaxResponseBytes: limit}
		var out sample
		err := c.Get(context.Background(), syntax.NSID("com.example.test.get"), map[string]any{"q": "1"}, &out)
		if want == nil {
			if err != nil {
				t.Fatalf("kind=%d mode=%d body=%q limit=%d: unexpected error %v", kind, mode, body, limit, err)
			}
			var ref sample
			_ = json.Unmarshal(valid, &ref)
			if out != ref {
				t.Fatalf("decoded %+v want %+v", out, ref)
			}
			return
		}
		if !errors.Is(err, want) {
			t.Fatalf("kind=%d mode=%d body=%q limit=%d: want %v, got %v", kind, mode, body, limit, want, err)
		}
		if errors.Is(err, ErrResponseDecode) && errors.Is(err, ErrResponseTooLarge) {
			t.Fatalf("error classified as both decode and size failure: %v", err)
		}
	})
}

// A body cut short by the connection (Content-Length promises more bytes) is a
// transport failure, never ErrResponseDecode.
func TestShortBodyIsTransportError(t *testing.T) {
	t.Parallel()
	var reply atomic.Pointer[serverReply]
	reply.Store(&serverReply{status: 200, body: []byte(`{"name":"x","count":1}`), mode: modeShortContentLength})
	srv := newScriptedServer(t, &reply)
	c := &Client{Host: srv.URL}
	var out sample
	err := c.Get(context.Background(), syntax.NSID("com.example.test.get"), nil, &out)
	if err == nil || errors.Is(err, ErrResponseDecode) || errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("short body: want transport error, got %v", err)
	}
}

func TestPropErrorStatusAndProcedure(t *testing.T) {
	t.Parallel()
	var reply atomic.Pointer[serverReply]
	reply.Store(&serverReply{status: 200, body: []byte(`{}`)})
	var lastBody atomic.Pointer[[]byte]
	var emptyBody []byte
	lastBody.Store(&emptyBody)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw := new(bytes.Buffer)
		_, _ = raw.ReadFrom(bufio.NewReader(r.Body))
		b := raw.Bytes()
		lastBody.Store(&b)
		rep := reply.Load()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(rep.status)
		_, _ = w.Write(rep.body)
	}))
	defer srv.Close()

	rapid.Check(t, func(t *rapid.T) {
		status := rapid.SampledFrom([]int{400, 401, 404, 409, 500, 502}).Draw(t, "status")
		name := rapid.SampledFrom([]string{"InvalidRequest", "RecordNotFound", "RecordAlreadyExists"}).Draw(t, "name")
		malformed := rapid.Bool().Draw(t, "malformed_error_body")
		body, _ := json.Marshal(map[string]string{"error": name, "message": "m"})
		if malformed {
			body = []byte("<html>gateway</html>")
		}
		reply.Store(&serverReply{status: status, body: body})
		c := &Client{Host: srv.URL, MaxResponseBytes: 1 << 10}
		input := map[string]any{"k": rapid.StringN(0, 8, -1).Draw(t, "v")}
		err := c.Post(context.Background(), syntax.NSID("com.example.test.post"), input, nil)
		var apiErr *atclient.APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != status {
			t.Fatalf("want APIError status %d, got %v", status, err)
		}
		if !malformed && apiErr.Name != name {
			t.Fatalf("APIError name=%q want %q", apiErr.Name, name)
		}
		var echoed map[string]any
		if err := json.Unmarshal(*lastBody.Load(), &echoed); err != nil || echoed["k"] != input["k"] {
			t.Fatalf("procedure body not sent as JSON: %q", *lastBody.Load())
		}
	})
}

func FuzzDecodeJSON(f *testing.F) {
	f.Add([]byte(`{"name":"a","count":1}`))
	f.Add([]byte(`{"name":"a"}{}`))
	f.Add([]byte(`{"name":"a"}   `))
	f.Add([]byte(`{"name":`))
	f.Add([]byte(``))
	f.Fuzz(func(t *testing.T, raw []byte) {
		var out any
		err := DecodeJSON(raw, &out)
		if (err == nil) != json.Valid(raw) {
			t.Fatalf("DecodeJSON(%q) err=%v but json.Valid=%v", raw, err, json.Valid(raw))
		}
		if err != nil && !errors.Is(err, ErrResponseDecode) {
			t.Fatalf("decode failure must wrap ErrResponseDecode: %v", err)
		}
		got, rerr := ReadBounded(bytes.NewReader(raw), int64(len(raw)))
		if rerr != nil || !bytes.Equal(got, raw) {
			t.Fatalf("ReadBounded at exact limit: %v", rerr)
		}
		if len(raw) > 1 { // a limit of 0 selects DefaultMaxResponseBytes
			if _, rerr := ReadBounded(bytes.NewReader(raw), int64(len(raw)-1)); !errors.Is(rerr, ErrResponseTooLarge) {
				t.Fatalf("ReadBounded one byte over limit: %v", rerr)
			}
		}
	})
}
