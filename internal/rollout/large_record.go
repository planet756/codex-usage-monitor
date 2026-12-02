package rollout

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"

	"codex-usage-monitor/internal/jsonprojection"
)

// Image output can exceed the normal record buffer. Verify its JSON and
// retain only envelope fields, so image bytes never enter accounting.
const maxProjectedRecordBytes = 128 << 20

type recordBoundary struct {
	Ordinal *int64 `json:"ordinal"`
	Type    string `json:"type"`
}

type recordEnvelope struct {
	recordBoundary
	Payload struct {
		Type string `json:"type"`
	} `json:"payload"`
}

var envelopeFields = jsonprojection.Fields{"ordinal": nil, "type": nil, "payload": {"type": nil}}

func projectEnvelope(ctx context.Context, f io.ReaderAt, start, end int64) (recordEnvelope, error) {
	var record recordEnvelope
	if start < 0 || end <= start || end-start > maxProjectedRecordBytes {
		return record, ErrHistoryBoundary
	}
	section := io.NewSectionReader(f, start, end-start)
	reader := bufio.NewReaderSize(cancelReader{ctx, section}, 64<<10)
	values, err := jsonprojection.Object(reader, envelopeFields)
	if err != nil {
		if ctx.Err() != nil {
			return record, ctx.Err()
		}
		return record, ErrHistoryBoundary
	}
	raw, err := json.Marshal(values)
	if err != nil || json.Unmarshal(raw, &record) != nil || record.Type == "" || record.Ordinal != nil && *record.Ordinal < 0 {
		return recordEnvelope{}, ErrHistoryBoundary
	}
	if record.Type != "response_item" || record.Payload.Type != "custom_tool_call_output" {
		return recordEnvelope{}, ErrHistoryBoundary
	}
	return record, nil
}

func largeRecordEndingAt(ctx context.Context, f io.ReaderAt, end int64) (recordEnvelope, int64, error) {
	var empty recordEnvelope
	if end <= 0 {
		return empty, 0, ErrHistoryBoundary
	}
	var terminator [1]byte
	if _, err := f.ReadAt(terminator[:], end-1); err != nil || terminator[0] != '\n' {
		return empty, 0, ErrHistoryBoundary
	}
	// A compressed ReaderAt has to decode from the start on every backward
	// seek. Find the final record in one forward pass.
	minimum := max(0, end-maxProjectedRecordBytes)
	at := end - 1
	if _, compressed := f.(*archiveFile); compressed {
		return forwardEnvelopeEndingAt(ctx, f, end)
	}
	var buffer [64 << 10]byte
	for at > minimum {
		if err := ctx.Err(); err != nil {
			return empty, 0, err
		}
		start := max(minimum, at-int64(len(buffer)))
		part := buffer[:at-start]
		if _, err := f.ReadAt(part, start); err != nil {
			return empty, 0, ErrHistoryBoundary
		}
		if i := bytes.LastIndexByte(part, '\n'); i >= 0 {
			start += int64(i) + 1
			record, err := projectEnvelope(ctx, f, start, end)
			return record, start, err
		}
		at = start
	}
	if minimum != 0 {
		return empty, 0, ErrHistoryBoundary
	}
	record, err := projectEnvelope(ctx, f, 0, end)
	return record, 0, err
}

// Find the end of a record whose prefix already overflowed the regular buffer.
func oversizedResponse(ctx context.Context, f io.ReaderAt, start, offset, size int64, complete bool) (recordEnvelope, int64, error) {
	end := offset
	if !complete {
		limit := min(size-offset, maxProjectedRecordBytes-(offset-start))
		if limit <= 0 {
			if size-start < maxProjectedRecordBytes {
				return recordEnvelope{}, 0, io.ErrUnexpectedEOF
			}
			return recordEnvelope{}, 0, ErrHistoryBoundary
		}
		reader := bufio.NewReaderSize(cancelReader{ctx, io.NewSectionReader(f, offset, limit)}, 64<<10)
		for {
			part, err := reader.ReadSlice('\n')
			end += int64(len(part))
			if err == bufio.ErrBufferFull {
				continue
			}
			if err != nil {
				if err == io.EOF && size-start < maxProjectedRecordBytes {
					return recordEnvelope{}, 0, io.ErrUnexpectedEOF
				}
				return recordEnvelope{}, 0, err
			}
			break
		}
	}
	record, err := projectEnvelope(ctx, f, start, end)
	return record, end, err
}

func (r *Reader) observeOversizedResponse(ctx context.Context, source io.ReaderAt, reader *bufio.Reader, part []byte, size int64, complete bool) (bool, error) {
	start := r.Offset - int64(len(r.pending)+len(part))
	record, end, err := oversizedResponse(ctx, source, start, r.Offset, size, complete)
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		// A growing JSON object can still become a valid tool output. Leave
		// it outside the committed prefix and retry after the file grows.
		prefix := bytes.TrimLeft(r.pending, " \t\r")
		if len(prefix) > 0 && prefix[0] == '{' {
			r.pending = nil
			r.Offset = start
			r.waitingSize = size
		}
		return false, nil
	}
	if err != nil || r.ordinalKnown && record.Ordinal == nil {
		return false, nil
	}
	r.feedProofs(r.pending)
	r.feedProofs(part)
	r.pending = nil
	// Include the original bytes in the source proof. Only the projected
	// envelope is submitted to accounting and ordinal validation.
	for r.Offset < end {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		n := int(min(end-r.Offset, int64(reader.Size())))
		tail, err := reader.Peek(n)
		if err != nil {
			return false, err
		}
		r.feedProofs(tail)
		_, _ = reader.Discard(n) // Peek proved all n bytes are buffered.
		r.Offset += int64(n)
	}
	r.lookupEnd = start
	envelope, err := json.Marshal(record)
	if err != nil {
		return false, err
	}
	return true, r.observe(envelope)
}

func forwardEnvelopeEndingAt(ctx context.Context, f io.ReaderAt, end int64) (recordEnvelope, int64, error) {
	reader := bufio.NewReaderSize(cancelReader{ctx, io.NewSectionReader(f, 0, end)}, 64<<10)
	var start, offset int64
	for {
		part, err := reader.ReadSlice('\n')
		offset += int64(len(part))
		if err == bufio.ErrBufferFull {
			continue
		}
		if err != nil {
			return recordEnvelope{}, 0, err
		}
		if offset == end {
			record, err := projectEnvelope(ctx, f, start, end)
			return record, start, err
		}
		start = offset
	}
}

func boundaryOrdinal(ctx context.Context, f io.ReaderAt, end int64) (*int64, error) {
	if history, ok := f.(*historyFile); ok {
		// The byte at end-1 belongs to the record's segment, including when
		// the checkpoint is exactly on a cut. Use that segment's reader so a
		// compressed prefix can take the forward scan for oversized records.
		var segment io.ReaderAt
		for i, start := range history.starts {
			if end > start && end-start <= history.lengths[i] {
				segment, end = history.readers[i], end-start
				break
			}
		}
		if segment == nil {
			return nil, ErrHistoryBoundary
		}
		f = segment
	}
	line, err := lineEndingAt(f, end)
	if err != nil {
		record, _, err := largeRecordEndingAt(ctx, f, end)
		return record.Ordinal, err
	}
	var record recordBoundary
	err = json.Unmarshal(line, &record)
	return record.Ordinal, err
}
