package ipc

import (
	"bufio"
	"encoding/json"
	"io"

	"codex-usage-monitor/internal/jsonprojection"
)

// Large snapshots need only these fields to identify the current source.
var sourceSchema = jsonprojection.Fields{
	"type": nil, "method": nil, "sourceClientId": nil, "targetClientIds": nil, "version": nil,
	"params": {"conversationId": nil, "hostId": nil,
		"change": {"type": nil, "revision": nil, "baseRevision": nil,
			"conversationState": {"rolloutPath": nil}}},
}

func projectLargeSource(source io.Reader, n int) (*Frame, error) {
	limited := &io.LimitedReader{R: source, N: int64(n)}
	reader := bufio.NewReaderSize(limited, 32<<10)
	v, err := jsonprojection.Object(reader, sourceSchema)
	// A rejected projection still consumes precisely its frame.
	if _, drainErr := io.Copy(io.Discard, reader); drainErr != nil {
		return nil, drainErr
	}
	if limited.N != 0 {
		return nil, io.ErrUnexpectedEOF
	}
	if err != nil {
		return nil, ErrFrameOversized
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, ErrFrameOversized
	}
	f, err := Decode(b)
	if err != nil || f.Type != "broadcast" || f.Method != "thread-stream-state-changed" || f.Params.Change.Type != "snapshot" && f.Params.Change.Type != "patches" {
		return nil, ErrFrameOversized
	}
	f.SourceOnly = true
	return f, nil
}
