package spindle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"

	"github.com/coder/websocket"
)

const (
	maxPipelineLogMessageBytes = 8 << 20
	minLogDialTimeout          = 10 * time.Second
)

// PipelineLogControl marks the start or end of a workflow step.
type PipelineLogControl struct {
	Outcome  string  `json:"outcome,omitempty" cbor:"outcome,omitempty"`
	Kind     string  `json:"kind" cbor:"kind"`
	Step     int64   `json:"step" cbor:"step"`
	Time     string  `json:"time" cbor:"time"`
	Status   string  `json:"status,omitempty" cbor:"status,omitempty"`
	Content  string  `json:"content" cbor:"content"`
	Workflow string  `json:"workflow" cbor:"workflow"`
	Command  *string `json:"command,omitempty" cbor:"command,omitempty"`
}

// PipelineLogData carries one line of workflow stdout/stderr output.
type PipelineLogData struct {
	Step     int64  `json:"step" cbor:"step"`
	Time     string `json:"time" cbor:"time"`
	Stream   string `json:"stream" cbor:"stream"`
	Content  string `json:"content" cbor:"content"`
	Workflow string `json:"workflow" cbor:"workflow"`
}

// PipelineLogEvent is one decoded event from a spindle log subscription.
type PipelineLogEvent struct {
	Type    string              `json:"type"`
	Control *PipelineLogControl `json:"control,omitempty"`
	Data    *PipelineLogData    `json:"data,omitempty"`
}

// LogCollectionOptions bounds how many log events, bytes, and seconds CollectLogs gathers.
// MaxEvents and MaxBytes bound the retained JSON output. MaxReadEvents and
// MaxReadBytes bound total raw WebSocket frames and message bytes read in both
// head and tail modes (including skipped unknown frames); at most one message
// byte past MaxReadBytes is consumed. Timeout bounds the streaming phase after
// the WebSocket upgrade completes.
type LogCollectionOptions struct {
	Workflows     []string
	MaxEvents     int
	MaxBytes      int
	Tail          bool
	MaxReadEvents int
	MaxReadBytes  int
	Timeout       time.Duration
}

// LogCollectionResult is returned by CollectLogs for callers.
type LogCollectionResult struct {
	Events      []PipelineLogEvent `json:"events"`
	EventCount  int                `json:"event_count"`
	Truncated   bool               `json:"truncated"`
	StopReason  string             `json:"stop_reason"`
	BytesRead   int                `json:"bytes_read"`
	PipelineID  string             `json:"pipeline_id,omitempty"`
	Description string             `json:"description,omitempty"`
}

type logBudgets struct {
	maxEvents     int
	maxBytes      int
	maxReadEvents int
	maxReadBytes  int
	timeout       time.Duration
	tail          bool
}

func resolveLogBudgets(opts LogCollectionOptions) logBudgets {
	maxEvents := opts.MaxEvents
	if maxEvents <= 0 {
		maxEvents = 500
	}
	maxBytes := opts.MaxBytes
	if maxBytes <= 0 {
		maxBytes = 262144
	}
	maxReadEvents := opts.MaxReadEvents
	if maxReadEvents <= 0 {
		maxReadEvents = max(maxEvents*20, 5000)
	}
	maxReadBytes := opts.MaxReadBytes
	if maxReadBytes <= 0 {
		maxReadBytes = max(maxBytes*64, 2<<20)
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	return logBudgets{
		maxEvents:     maxEvents,
		maxBytes:      maxBytes,
		maxReadEvents: maxReadEvents,
		maxReadBytes:  maxReadBytes,
		timeout:       timeout,
		tail:          opts.Tail,
	}
}

type logCollector struct {
	budgets        logBudgets
	result         *LogCollectionResult
	retainedSizes  []int
	retainedBytes  int
	totalFrames    int
	totalWireBytes int
}

func (lc *logCollector) handleReadError(ctx, streamCtx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(streamCtx.Err(), context.DeadlineExceeded) {
		lc.result.Truncated = true
		lc.result.StopReason = "timeout"
		return nil
	}
	closeStatus := websocket.CloseStatus(err)
	if closeStatus == websocket.StatusNormalClosure {
		lc.result.StopReason = "eof"
		return nil
	}
	if closeStatus == websocket.StatusGoingAway {
		lc.result.Truncated = true
		lc.result.StopReason = "closed"
		return nil
	}
	return fmt.Errorf("read pipeline log stream: %w", err)
}

func (lc *logCollector) recordWireFrame(size int, conn *websocket.Conn) bool {
	lc.totalFrames++
	lc.totalWireBytes += size
	lc.result.BytesRead = lc.totalWireBytes
	if lc.totalWireBytes > lc.budgets.maxReadBytes {
		lc.result.Truncated = true
		lc.result.StopReason = "max_read_bytes"
		_ = conn.CloseNow()
		return true
	}
	if lc.totalFrames > lc.budgets.maxReadEvents {
		lc.result.Truncated = true
		lc.result.StopReason = "max_read_events"
		return true
	}
	return false
}

func (lc *logCollector) readBudgetExhausted() bool {
	if lc.totalWireBytes >= lc.budgets.maxReadBytes {
		lc.result.Truncated = true
		lc.result.StopReason = "max_read_bytes"
		return true
	}
	if lc.totalFrames >= lc.budgets.maxReadEvents {
		lc.result.Truncated = true
		lc.result.StopReason = "max_read_events"
		return true
	}
	return false
}

func (lc *logCollector) retainEvent(event PipelineLogEvent, evBytes int) bool {
	if lc.budgets.tail {
		if evBytes <= lc.budgets.maxBytes {
			for len(lc.result.Events) > 0 && (len(lc.result.Events) >= lc.budgets.maxEvents || lc.retainedBytes+evBytes > lc.budgets.maxBytes) {
				lc.result.Events[0] = PipelineLogEvent{}
				lc.result.Events = lc.result.Events[1:]
				lc.retainedBytes -= lc.retainedSizes[0]
				lc.retainedSizes = lc.retainedSizes[1:]
				lc.result.Truncated = true
			}
			lc.result.Events = append(lc.result.Events, event)
			lc.retainedSizes = append(lc.retainedSizes, evBytes)
			lc.retainedBytes += evBytes
		} else {
			lc.result.Truncated = true
		}
		return lc.readBudgetExhausted()
	}

	if lc.retainedBytes+evBytes > lc.budgets.maxBytes {
		lc.result.Truncated = true
		lc.result.StopReason = "max_bytes"
		return true
	}
	lc.result.Events = append(lc.result.Events, event)
	lc.retainedBytes += evBytes
	if len(lc.result.Events) >= lc.budgets.maxEvents {
		lc.result.Truncated = true
		lc.result.StopReason = "max_events"
		return true
	}
	return lc.readBudgetExhausted()
}

// CollectLogs streams CBOR pipeline log events over WebSocket until the stream
// finishes, the timeout elapses, or output / read limits are reached.
func (c *Client) CollectLogs(ctx context.Context, repoDID, pipelineID string, opts LogCollectionOptions) (*LogCollectionResult, error) {
	budgets := resolveLogBudgets(opts)

	wsURL, err := c.logsWebSocketURL(repoDID, pipelineID, opts.Workflows)
	if err != nil {
		return nil, err
	}

	// The handshake gets its own bound so a slow upgrade cannot consume the
	// streaming budget; Timeout applies only once the subscription is open.
	dialCtx, cancelDial := context.WithTimeout(ctx, max(budgets.timeout, minLogDialTimeout))
	conn, resp, err := websocket.Dial(dialCtx, wsURL, &websocket.DialOptions{
		HTTPClient: c.httpClient,
	})
	cancelDial()
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		return nil, fmt.Errorf("connect pipeline log subscription: %w", err)
	}
	defer func() { _ = conn.CloseNow() }()
	conn.SetReadLimit(maxPipelineLogMessageBytes)

	streamCtx, cancel := context.WithTimeout(ctx, budgets.timeout)
	defer cancel()

	lc := &logCollector{
		budgets: budgets,
		result: &LogCollectionResult{
			Events:     make([]PipelineLogEvent, 0),
			StopReason: "eof",
			PipelineID: pipelineID,
		},
	}

	for {
		// Read at most one byte past the remaining budget so an oversized
		// message cannot pull a full maxPipelineLogMessageBytes off the wire.
		remaining := budgets.maxReadBytes - lc.totalWireBytes
		msgType, data, readErr := readLogMessage(streamCtx, conn, min(int64(maxPipelineLogMessageBytes), int64(remaining)+1))
		if readErr != nil {
			if retErr := lc.handleReadError(ctx, streamCtx, readErr); retErr != nil {
				return nil, retErr
			}
			break
		}
		if msgType != websocket.MessageBinary {
			return nil, fmt.Errorf("read pipeline log stream: expected binary frame, got %s", msgType.String())
		}

		// Account for every raw frame and wire byte before decoding so unknown
		// frames and both head/tail modes honor the stream read budgets.
		if lc.recordWireFrame(len(data), conn) {
			break
		}

		event, decodeErr := DecodeLogEvent(data)
		if errors.Is(decodeErr, ErrUnknownLogEventType) {
			if lc.readBudgetExhausted() {
				break
			}
			continue
		}
		if decodeErr != nil {
			return nil, decodeErr
		}

		encoded, marshalErr := json.Marshal(event)
		if marshalErr != nil {
			return nil, fmt.Errorf("marshal pipeline log event: %w", marshalErr)
		}

		if lc.retainEvent(*event, len(encoded)) {
			break
		}
	}

	lc.result.EventCount = len(lc.result.Events)
	return lc.result, nil
}

// readLogMessage reads the next WebSocket message, consuming at most limit
// bytes of its payload. A message longer than limit is returned truncated to
// limit bytes; callers treat len(data) == limit as budget exhaustion.
func readLogMessage(ctx context.Context, conn *websocket.Conn, limit int64) (websocket.MessageType, []byte, error) {
	msgType, r, err := conn.Reader(ctx)
	if err != nil {
		return 0, nil, err
	}
	if msgType != websocket.MessageBinary {
		return msgType, nil, nil
	}
	data, err := io.ReadAll(io.LimitReader(r, limit))
	if err != nil {
		return 0, nil, err
	}
	return msgType, data, nil
}

func (c *Client) logsWebSocketURL(repoDID, pipelineID string, workflows []string) (string, error) {
	parsed, err := url.Parse(c.host)
	if err != nil {
		return "", fmt.Errorf("parse spindle host: %w", err)
	}
	switch strings.ToLower(parsed.Scheme) {
	case "https":
		parsed.Scheme = "wss"
	case "http":
		parsed.Scheme = "ws"
	default:
		return "", fmt.Errorf("spindle host must be http or https, got %q", parsed.Scheme)
	}
	parsed.Path = "/xrpc/" + nsidSubscribeLogs.String()
	query := url.Values{"pipeline": []string{pipelineID}}
	if repoDID != "" {
		query.Set("repo", repoDID)
	}
	if len(workflows) > 0 {
		query["workflows"] = workflows
	}
	parsed.RawQuery = query.Encode()
	return parsed.String(), nil
}
