package spindle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/coder/websocket"
)

const maxPipelineLogMessageBytes = 8 << 20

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
// When Tail is true, CollectLogs retains a rolling tail of the most recent
// events within MaxEvents and MaxBytes while capping total streamed volume with
// MaxReadEvents and MaxReadBytes.
type LogCollectionOptions struct {
	Workflows     []string
	MaxEvents     int
	MaxBytes      int
	Tail          bool
	MaxReadEvents int
	MaxReadBytes  int
	Timeout       time.Duration
}

// LogCollectionResult is returned by CollectLogs for MCP callers.
type LogCollectionResult struct {
	Events      []PipelineLogEvent `json:"events"`
	EventCount  int                `json:"event_count"`
	Truncated   bool               `json:"truncated"`
	StopReason  string             `json:"stop_reason"`
	BytesRead   int                `json:"bytes_read"`
	PipelineID  string             `json:"pipeline_id,omitempty"`
	Description string             `json:"description,omitempty"`
}

// CollectLogs streams CBOR pipeline log events over WebSocket until the stream
// finishes, the timeout elapses, or maxEvents / maxBytes limits are reached.
func (c *Client) CollectLogs(ctx context.Context, repoDID, pipelineID string, opts LogCollectionOptions) (*LogCollectionResult, error) {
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

	wsURL, err := c.logsWebSocketURL(repoDID, pipelineID, opts.Workflows)
	if err != nil {
		return nil, err
	}

	streamCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	conn, _, err := websocket.Dial(streamCtx, wsURL, &websocket.DialOptions{
		HTTPClient: c.httpClient,
	})
	if err != nil {
		return nil, fmt.Errorf("connect pipeline log subscription: %w", err)
	}
	defer conn.CloseNow()
	conn.SetReadLimit(maxPipelineLogMessageBytes)

	result := &LogCollectionResult{
		Events:     make([]PipelineLogEvent, 0),
		StopReason: "eof",
		PipelineID: pipelineID,
	}

	var (
		retainedSizes []int
		retainedBytes int
		totalEvents   int
		totalBytes    int
	)

	for {
		_, data, err := conn.Read(streamCtx)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(streamCtx.Err(), context.DeadlineExceeded) {
				result.Truncated = true
				result.StopReason = "timeout"
				break
			}
			closeStatus := websocket.CloseStatus(err)
			if closeStatus == websocket.StatusNormalClosure {
				result.StopReason = "eof"
				break
			}
			if closeStatus == websocket.StatusGoingAway {
				result.Truncated = true
				result.StopReason = "closed"
				break
			}
			return nil, fmt.Errorf("read pipeline log stream: %w", err)
		}

		event, err := DecodeLogEvent(data)
		if err != nil {
			return nil, err
		}
		if event == nil {
			continue
		}

		encoded, err := json.Marshal(event)
		if err != nil {
			return nil, fmt.Errorf("marshal pipeline log event: %w", err)
		}
		evBytes := len(encoded)

		if opts.Tail {
			totalEvents++
			totalBytes += evBytes
			if evBytes <= maxBytes {
				for len(result.Events) > 0 && (len(result.Events) >= maxEvents || retainedBytes+evBytes > maxBytes) {
					result.Events = result.Events[1:]
					retainedBytes -= retainedSizes[0]
					retainedSizes = retainedSizes[1:]
					result.Truncated = true
				}
				result.Events = append(result.Events, *event)
				retainedSizes = append(retainedSizes, evBytes)
				retainedBytes += evBytes
			} else {
				result.Truncated = true
			}
			result.BytesRead = retainedBytes
			if totalBytes >= maxReadBytes {
				result.Truncated = true
				result.StopReason = "max_read_bytes"
				break
			}
			if totalEvents >= maxReadEvents {
				result.Truncated = true
				result.StopReason = "max_read_events"
				break
			}
			continue
		}

		if result.BytesRead+evBytes > maxBytes {
			result.Truncated = true
			result.StopReason = "max_bytes"
			break
		}
		result.Events = append(result.Events, *event)
		result.BytesRead += evBytes
		if len(result.Events) >= maxEvents {
			result.Truncated = true
			result.StopReason = "max_events"
			break
		}
	}

	result.EventCount = len(result.Events)
	return result, nil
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
