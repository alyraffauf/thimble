package spindle

import (
	"errors"
	"fmt"

	"github.com/fxamacker/cbor/v2"
)

const (
	maxCBORMapEntries   = 256
	maxCBORArrayItems   = 256
	maxCBORNestedLevels = 8
)

var logCBORMode = mustLogCBORMode()

func mustLogCBORMode() cbor.DecMode {
	mode, err := cbor.DecOptions{
		MaxNestedLevels:   maxCBORNestedLevels,
		MaxArrayElements:  maxCBORArrayItems,
		MaxMapPairs:       maxCBORMapEntries,
		IndefLength:       cbor.IndefLengthForbidden,
		FieldNameMatching: cbor.FieldNameMatchingCaseSensitive,
		UTF8:              cbor.UTF8DecodeInvalid,
		// Reject duplicate map keys in both header and body so a later
		// {op: 1} cannot shadow an earlier {op: -1} stream error.
		DupMapKey: cbor.DupMapKeyEnforcedAPF,
	}.DecMode()
	if err != nil {
		panic(fmt.Sprintf("spindle: init CBOR decode mode: %v", err))
	}
	return mode
}

type logFrameHeader struct {
	Op *int64 `cbor:"op"`
	T  string `cbor:"t"`
}

type streamErrorBody struct {
	Error   string `cbor:"error"`
	Message string `cbor:"message"`
}

func expectCBORMap(data []byte) error {
	if majorType := data[0] >> 5; majorType != 5 {
		return fmt.Errorf("expected CBOR map, got major type %d", majorType)
	}
	return nil
}

// ErrUnknownLogEventType is returned by DecodeLogEvent for well-formed op=1
// frames whose header type is not a recognized control or data event.
var ErrUnknownLogEventType = errors.New("unknown pipeline log event type")

// DecodeLogEvent decodes one binary WebSocket frame from
// org.tangled.ci.subscribePipelineLogs (one header CBOR map followed by one
// body CBOR map). Unknown well-formed op=1 header types return (nil,
// ErrUnknownLogEventType).
func DecodeLogEvent(data []byte) (*PipelineLogEvent, error) {
	if len(data) == 0 {
		return nil, errors.New("decode pipeline log frame: empty frame")
	}
	if len(data) > maxPipelineLogMessageBytes {
		return nil, fmt.Errorf("pipeline log frame has %d bytes; maximum is %d", len(data), maxPipelineLogMessageBytes)
	}
	if err := expectCBORMap(data); err != nil {
		return nil, fmt.Errorf("decode pipeline log header: %w", err)
	}
	var header logFrameHeader
	rest, err := logCBORMode.UnmarshalFirst(data, &header)
	if err != nil {
		return nil, fmt.Errorf("decode pipeline log header: %w", err)
	}
	if len(rest) == 0 {
		return nil, errors.New("decode pipeline log frame: missing body")
	}
	if err := expectCBORMap(rest); err != nil {
		return nil, fmt.Errorf("decode pipeline log body: %w", err)
	}
	if header.Op == nil {
		return nil, errors.New("decode pipeline log header: missing op")
	}

	switch *header.Op {
	case -1:
		// XRPC event streams signal protocol errors with header op == -1.
		var body streamErrorBody
		if err := logCBORMode.Unmarshal(rest, &body); err != nil {
			return nil, fmt.Errorf("decode pipeline log error body: %w", err)
		}
		errName := body.Error
		if errName == "" {
			errName = "StreamError"
		}
		if body.Message != "" {
			return nil, fmt.Errorf("spindle stream error (%s): %s", errName, body.Message)
		}
		return nil, fmt.Errorf("spindle stream error (%s)", errName)
	case 1:
	default:
		return nil, fmt.Errorf("decode pipeline log header: unsupported op %d", *header.Op)
	}

	switch header.T {
	case "#control":
		var ctrl PipelineLogControl
		if err := logCBORMode.Unmarshal(rest, &ctrl); err != nil {
			return nil, fmt.Errorf("decode pipeline log control body: %w", err)
		}
		if ctrl.Command != nil && *ctrl.Command == "" {
			ctrl.Command = nil
		}
		return &PipelineLogEvent{
			Type:    "control",
			Control: &ctrl,
		}, nil
	case "#data":
		var payload PipelineLogData
		if err := logCBORMode.Unmarshal(rest, &payload); err != nil {
			return nil, fmt.Errorf("decode pipeline log data body: %w", err)
		}
		return &PipelineLogEvent{
			Type: "data",
			Data: &payload,
		}, nil
	default:
		if err := logCBORMode.Wellformed(rest); err != nil {
			return nil, fmt.Errorf("decode pipeline log body: %w", err)
		}
		return nil, ErrUnknownLogEventType
	}
}
