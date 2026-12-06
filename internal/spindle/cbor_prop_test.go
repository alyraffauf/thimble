package spindle_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"strings"
	"testing"

	"github.com/alyraffauf/thimble/internal/spindle"
	"github.com/fxamacker/cbor/v2"
	"pgregory.net/rapid"
)

func encodeCBORMap(t interface{ Fatalf(string, ...any) }, kv map[string]any) []byte {
	raw, err := cbor.Marshal(kv)
	if err != nil {
		t.Fatalf("cbor.Marshal error = %v", err)
	}
	return raw
}

func TestDecodeLogEventRoundTripsDataAndControlFrames(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		isControl := rapid.Bool().Draw(t, "isControl")
		step := rapid.OneOf(
			rapid.Int64Range(-1000, 100000),
			rapid.SampledFrom([]int64{math.MinInt64, math.MinInt64 + 1, -1, 0, 1, math.MaxInt64 - 1, math.MaxInt64}),
		).Draw(t, "step")
		ts := rapid.StringN(0, 32, -1).Draw(t, "time")
		workflow := rapid.StringN(0, 32, -1).Draw(t, "workflow")
		content := rapid.StringN(0, 256, -1).Draw(t, "content")

		if isControl {
			outcome := rapid.SampledFrom([]string{"", "success", "failure", "cancelled"}).Draw(t, "outcome")
			kind := rapid.SampledFrom([]string{"", "step_start", "step_end"}).Draw(t, "kind")
			status := rapid.SampledFrom([]string{"", "running", "passed", "failed"}).Draw(t, "status")
			command := rapid.StringN(0, 64, -1).Draw(t, "command")

			body := map[string]any{
				"outcome":  outcome,
				"kind":     kind,
				"step":     step,
				"time":     ts,
				"status":   status,
				"content":  content,
				"workflow": workflow,
				"command":  command,
				"ignoredB": rapid.Bool().Draw(t, "extraBool"),
				"ignoredN": nil,
			}
			frame := append(encodeCBORMap(t, map[string]any{"op": int64(1), "t": "#control"}), encodeCBORMap(t, body)...)

			ev, err := spindle.DecodeLogEvent(frame)
			if err != nil {
				t.Fatalf("DecodeLogEvent(#control) error = %v", err)
			}
			if ev == nil || ev.Type != "control" || ev.Control == nil {
				t.Fatalf("unexpected decoded event: %+v", ev)
			}
			c := ev.Control
			if c.Outcome != outcome || c.Kind != kind || c.Step != step || c.Time != ts || c.Status != status || c.Content != content || c.Workflow != workflow {
				t.Fatalf("control mismatch: got %+v", c)
			}
			if command == "" && c.Command != nil {
				t.Fatalf("expected nil Command for empty string, got %q", *c.Command)
			}
			if command != "" && (c.Command == nil || *c.Command != command) {
				t.Fatalf("Command mismatch: got %v, want %q", c.Command, command)
			}
			return
		}

		stream := rapid.SampledFrom([]string{"stdout", "stderr", ""}).Draw(t, "stream")
		body := map[string]any{
			"step":     step,
			"time":     ts,
			"stream":   stream,
			"content":  content,
			"workflow": workflow,
		}
		frame := append(encodeCBORMap(t, map[string]any{"op": int64(1), "t": "#data"}), encodeCBORMap(t, body)...)

		ev, err := spindle.DecodeLogEvent(frame)
		if err != nil {
			t.Fatalf("DecodeLogEvent(#data) error = %v", err)
		}
		if ev == nil || ev.Type != "data" || ev.Data == nil {
			t.Fatalf("unexpected decoded event: %+v", ev)
		}
		d := ev.Data
		if d.Step != step || d.Time != ts || d.Stream != stream || d.Content != content || d.Workflow != workflow {
			t.Fatalf("data mismatch: got %+v", d)
		}
	})
}

func TestDecodeLogEventSecurityAndProtocolErrors(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		raw := rapid.SliceOfN(rapid.Byte(), 0, 512).Draw(t, "raw")
		_, _ = spindle.DecodeLogEvent(raw)
	})

	// Oversized CBOR map header must fail with map-entry limit error.
	var hugeMap bytes.Buffer
	hugeMap.WriteByte(0xba)
	_ = binary.Write(&hugeMap, binary.BigEndian, uint32(1_000_000))
	if _, err := spindle.DecodeLogEvent(hugeMap.Bytes()); err == nil || !strings.Contains(err.Error(), "exceeded max number of key-value pairs") {
		t.Fatalf("oversized map err = %v, want max map pairs error", err)
	}

	// Truncated string claiming more bytes than remain in buffer must fail with unexpected EOF before allocation.
	var truncStr bytes.Buffer
	truncStr.WriteByte(0xa1)
	truncStr.WriteByte(0x79)
	_ = binary.Write(&truncStr, binary.BigEndian, uint16(4096))
	truncStr.WriteString("short")
	if _, err := spindle.DecodeLogEvent(truncStr.Bytes()); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated string err = %v, want io.ErrUnexpectedEOF", err)
	}

	// Uint64 > math.MaxInt64 in step field must be rejected cleanly.
	overflowFrame := append(
		encodeCBORMap(t, map[string]any{"op": int64(1), "t": "#data"}),
		encodeCBORMap(t, map[string]any{"step": uint64(math.MaxUint64)})...,
	)
	if _, err := spindle.DecodeLogEvent(overflowFrame); err == nil {
		t.Fatalf("overflow uint in step field unexpectedly succeeded")
	}

	// XRPC op=-1 error frame must surface an error rather than returning nil.
	errFrame := append(
		encodeCBORMap(t, map[string]any{"op": int64(-1)}),
		encodeCBORMap(t, map[string]any{"error": "FutureCursor", "message": "cursor ahead"})...,
	)
	if _, err := spindle.DecodeLogEvent(errFrame); err == nil || !strings.Contains(err.Error(), "FutureCursor") {
		t.Fatalf("op=-1 error frame err = %v, want FutureCursor", err)
	}

	// Empty frame must be rejected.
	if _, err := spindle.DecodeLogEvent(nil); err == nil {
		t.Fatalf("empty frame unexpectedly succeeded")
	}

	// Header without body (including error header) must be rejected.
	if _, err := spindle.DecodeLogEvent(encodeCBORMap(t, map[string]any{"op": int64(1), "t": "#data"})); err == nil || !strings.Contains(err.Error(), "missing body") {
		t.Fatalf("missing body err = %v, want missing body", err)
	}
	if _, err := spindle.DecodeLogEvent(encodeCBORMap(t, map[string]any{"op": int64(-1)})); err == nil || !strings.Contains(err.Error(), "missing body") {
		t.Fatalf("missing error body err = %v, want missing body", err)
	}

	// Missing or unsupported op must be rejected.
	missingOp := append(
		encodeCBORMap(t, map[string]any{"t": "#data"}),
		encodeCBORMap(t, map[string]any{"content": "ok"})...,
	)
	if _, err := spindle.DecodeLogEvent(missingOp); err == nil || !strings.Contains(err.Error(), "missing op") {
		t.Fatalf("missing op err = %v, want missing op", err)
	}
	badOp := append(
		encodeCBORMap(t, map[string]any{"op": int64(2), "t": "#data"}),
		encodeCBORMap(t, map[string]any{"content": "ok"})...,
	)
	if _, err := spindle.DecodeLogEvent(badOp); err == nil || !strings.Contains(err.Error(), "unsupported op") {
		t.Fatalf("unsupported op err = %v, want unsupported op", err)
	}

	// Trailing bytes after the 2 CBOR maps must be rejected.
	trailing := append(
		encodeCBORMap(t, map[string]any{"op": int64(1), "t": "#data"}),
		encodeCBORMap(t, map[string]any{"content": "ok"})...,
	)
	trailing = append(trailing, 0xa0)
	var extraErr *cbor.ExtraneousDataError
	if _, err := spindle.DecodeLogEvent(trailing); !errors.As(err, &extraErr) {
		t.Fatalf("trailing frame err = %v, want *cbor.ExtraneousDataError", err)
	}

	// Non-map header (e.g. CBOR null or array) must be rejected.
	if _, err := spindle.DecodeLogEvent([]byte{0xf6}); err == nil || !strings.Contains(err.Error(), "expected CBOR map") {
		t.Fatalf("null header err = %v, want expected CBOR map", err)
	}

	// Indefinite-length CBOR map must be rejected.
	if _, err := spindle.DecodeLogEvent([]byte{0xbf, 0xff}); err == nil {
		t.Fatalf("indefinite-length map unexpectedly succeeded")
	}

	// Unknown op=1 header type with well-formed body returns (nil, nil), malformed body fails.
	goodUnknownBody := append(
		encodeCBORMap(t, map[string]any{"op": int64(1), "t": "#unknown"}),
		encodeCBORMap(t, map[string]any{"ignored": true})...,
	)
	if ev, err := spindle.DecodeLogEvent(goodUnknownBody); err != nil || ev != nil {
		t.Fatalf("well-formed unknown event = (%+v, %v), want (nil, nil)", ev, err)
	}
	badUnknownBody := append(encodeCBORMap(t, map[string]any{"op": int64(1), "t": "#unknown"}), 0x80)
	if _, err := spindle.DecodeLogEvent(badUnknownBody); err == nil || !strings.Contains(err.Error(), "expected CBOR map") {
		t.Fatalf("non-map body for unknown header err = %v, want expected CBOR map", err)
	}
}
