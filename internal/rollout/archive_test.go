package rollout

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

func compressFixture(t testing.TB, path string, remove bool) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	e, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1))
	if err != nil {
		t.Fatal(err)
	}
	data := e.EncodeAll(raw, nil)
	e.Close()
	out := path + ".zst"
	if err := os.WriteFile(out, data, 0600); err != nil {
		t.Fatal(err)
	}
	if remove {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	return out
}

func TestCompressedHistoryBoundaryRecoveryAndCheckpoint(t *testing.T) {
	for _, headCompressed := range []bool{false, true} {
		t.Run(map[bool]string{false: "plain_head", true: "compressed_head"}[headCompressed], func(t *testing.T) {
			home := t.TempDir()
			root := fixtureHistory(t, home, locateChat, locateChat, 0, nil, fixtureTurn("a", 1000, 1000, 100)...)
			ref := root.ref(len(root.offsets) - 1)
			head := fixtureHistory(t, home, locateChat, locateOther, *ref.Ordinal, ref, fixtureTurn("b", 10000, 2000, 200)...)
			want := readFixture(t, resolveFixture(t, home, locateChat)).State.Snapshot()
			if err := os.WriteFile(root.path, []byte(strings.ReplaceAll(string(root.data), `"type":`, `"type" : `)), 0600); err != nil {
				t.Fatal(err)
			}
			compressFixture(t, root.path, true)
			if headCompressed {
				compressFixture(t, head.path, true)
			}
			bc := &BoundaryCache{}
			locator := fixtureLocator{Home: home, Boundaries: bc}
			h, err := locator.Resolve(context.Background(), locateChat)
			if err != nil {
				t.Fatal(err)
			}
			r := readFixture(t, h)
			if !r.State.Snapshot().Equal(want) || r.RecoveredBoundaries() != 1 {
				t.Fatal("compressed history changed accounting")
			}
			cache := filepath.Join(t.TempDir(), "checkpoint.json")
			if err := r.SaveCheckpoint(cache); err != nil {
				t.Fatal(err)
			}
			next := NewHistory(h)
			defer next.Close()
			if !next.RestoreCheckpoint(cache) {
				t.Fatal("compressed checkpoint rejected")
			}
			if changed, err := next.Update(context.Background()); err != nil || changed || !next.State.Snapshot().Equal(want) {
				t.Fatalf("compressed checkpoint mismatch: %v", err)
			}
			mapping := filepath.Join(t.TempDir(), "sources.json")
			if err := bc.Save(mapping); err != nil {
				t.Fatal(err)
			}
			loaded := &BoundaryCache{}
			if !loaded.Load(mapping) {
				t.Fatal("archive metadata did not persist")
			}
			fresh, err := (fixtureLocator{Home: home, Boundaries: loaded}).Resolve(context.Background(), locateChat)
			if err != nil || fresh.key() != h.key() {
				t.Fatalf("source mapping changed: %v", err)
			}
		})
	}
}

func TestCompressedHistoryWithOversizedImageToolOutput(t *testing.T) {
	home := t.TempDir()
	records := fixtureTurn("before-image", 1000, 1000, 100)
	records = append(records, oversizedImageFixture(), testRecord{"event_msg", map[string]any{"type": "thread_settings_applied"}, 6000})
	root := fixtureHistory(t, home, locateChat, locateChat, 0, nil, records...)
	ref := root.ref(len(root.offsets) - 1)
	fixtureHistory(t, home, locateChat, locateOther, *ref.Ordinal, ref, fixtureTurn("after-image", 10000, 2000, 200)...)
	// Re-serialization shifts the saved byte offset, so archive recovery must
	// find the exact referenced ordinal beyond the large image carrier.
	if err := os.WriteFile(root.path, bytes.ReplaceAll(root.data, []byte("\"type\":"), []byte("\"type\" : ")), 0o600); err != nil {
		t.Fatal(err)
	}
	compressFixture(t, root.path, true)
	h := resolveFixture(t, home, locateChat)
	r := readFixture(t, h)
	s := r.State.Snapshot()
	if !s.HasUsage || !s.HistoryComplete || !s.CountsComplete || s.Oversized != 0 || s.Total != 10200 ||
		s.TPS == nil || *s.TPS != 100 || s.DecodeSamples != 2 || r.RecoveredBoundaries() != 1 {
		t.Fatalf("image tool output disrupted verified history: %+v", s)
	}
}

func TestCheckpointRestoresAtOversizedImageInCompressedAncestor(t *testing.T) {
	home, cache := t.TempDir(), t.TempDir()
	root := fixtureHistory(t, home, locateChat, locateChat, 0, nil, fixtureTurn("before-image", 1000, 1000, 100)...)
	rootCut := root.ref(len(root.offsets) - 1)
	parent := fixtureHistory(t, home, locateChat, locateOther, *rootCut.Ordinal, rootCut, oversizedImageFixture())
	parentCut := parent.ref(len(parent.offsets) - 1)
	compressFixture(t, parent.path, true)
	fixtureHistory(t, home, locateChat, locateThird, *parentCut.Ordinal, parentCut, fixtureTurn("after-image", 10000, 2000, 200)...)
	h := resolveFixture(t, home, locateChat)

	r := NewHistory(h)
	defer r.Close()
	cut := *rootCut.Bytes + *parentCut.Bytes
	for r.Offset < cut {
		if _, err := r.UpdateChunk(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if r.Boundary() != 2 || r.Offset != cut {
		t.Fatalf("did not reach the archived image cut: offset=%d boundary=%d", r.Offset, r.Boundary())
	}
	if err := r.SaveBoundary(t.Context(), cache); err != nil {
		t.Fatal(err)
	}

	next := NewHistory(h)
	defer next.Close()
	if mode, ok := next.RestoreBest(t.Context(), cache); !ok || mode != "prefix" || next.Offset != cut {
		t.Fatalf("did not restore the archived image cut: %s %t offset=%d", mode, ok, next.Offset)
	}
	if _, err := next.Update(t.Context()); err != nil {
		t.Fatal(err)
	}
	want := readFixture(t, h).State.Snapshot()
	if got := next.State.Snapshot(); !got.Equal(want) || got.Total != 10200 || !got.HistoryComplete {
		t.Fatal("checkpoint restore changed accounting")
	}
}

func oversizedImageFixture() testRecord {
	return testRecord{"response_item", map[string]any{
		"type": "custom_tool_call_output",
		"id":   "image-tool-result",
		"output": []map[string]string{
			{"type": "input_image", "image_url": "data:image/png;base64," + strings.Repeat("A", MaxRecordBytes+1024)},
		},
	}, 5000}
}

func TestCompressedBoundaryAcceptsOpaqueResponsePayload(t *testing.T) {
	home := t.TempDir()
	root := fixtureHistory(t, home, locateChat, locateChat, 0, nil,
		testRecord{"response_item", map[string]any{"marker": "body"}, 1},
		testRecord{"event_msg", map[string]any{"type": "thread_settings_applied"}, 2})
	ref := root.ref(len(root.offsets) - 1)
	fixtureHistory(t, home, locateChat, locateOther, *ref.Ordinal, ref, fixtureTurn("child", 10000, 2000, 200)...)
	rewritten := bytes.ReplaceAll(root.data, []byte("{\"marker\":\"body\"}"), []byte("\"opaque payload\""))
	if err := os.WriteFile(root.path, rewritten, 0600); err != nil {
		t.Fatal(err)
	}
	compressFixture(t, root.path, true)
	r := readFixture(t, resolveFixture(t, home, locateChat))
	if s := r.State.Snapshot(); !s.HasUsage || !s.HistoryComplete || r.RecoveredBoundaries() != 1 {
		t.Fatalf("opaque response payload interfered with boundary recovery: %+v", s)
	}
}

func TestRecoveryCopiesCompareOversizedImageWithoutDroppingAccounting(t *testing.T) {
	for _, example := range []string{"identical", "smaller copy", "usage conflict"} {
		t.Run(example, func(t *testing.T) {
			home := t.TempDir()
			records := append(fixtureTurn("a", 1000, 1000, 100), oversizedImageFixture(), testRecord{"event_msg", map[string]any{"type": "thread_settings_applied"}, 6000})
			root := fixtureHistory(t, home, locateChat, locateChat, 0, nil, records...)
			base := root.ref(len(root.offsets) - 1)
			copy := root.data
			switch example {
			case "smaller copy":
				copy = bytes.ReplaceAll(copy, []byte(strings.Repeat("A", MaxRecordBytes+1024)), []byte("AA=="))
			case "usage conflict":
				copy = bytes.ReplaceAll(copy, []byte("\"output_tokens\":100"), []byte("\"output_tokens\":900"))
			}
			plainDigest, err := accountingDigest(t.Context(), bytes.NewReader(root.data), int64(len(root.data)), *base.Ordinal)
			if err != nil {
				t.Fatal(err)
			}
			copyDigest, err := accountingDigest(t.Context(), bytes.NewReader(copy), int64(len(copy)), *base.Ordinal)
			if err != nil {
				t.Fatal(err)
			}
			if (plainDigest != copyDigest) != (example == "usage conflict") {
				t.Fatal("full-prefix comparison disagreed with the accounting fields")
			}
			dir := filepath.Join(home, "sessions", "recovered")
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			alternate := filepath.Join(dir, filepath.Base(root.path))
			if err := os.WriteFile(alternate, copy, 0600); err != nil {
				t.Fatal(err)
			}
			compressFixture(t, alternate, true)
			fixtureHistory(t, home, locateChat, locateOther, *base.Ordinal, base, fixtureTurn("b", 10000, 2000, 200)...)
			h := resolveFixture(t, home, locateChat)
			r := NewHistory(h)
			defer r.Close()
			_, err = r.Update(t.Context())
			if example == "usage conflict" {
				if !errors.Is(err, ErrLogAmbiguous) {
					t.Fatalf("conflicting accounting accepted: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if s := r.State.Snapshot(); !s.HistoryComplete || !s.HasUsage || s.Steps != 2 || s.Total != 10200 {
				t.Fatalf("equivalent source changed accounting: %+v", s)
			}
		})
	}
}

func TestOversizedImageAppendResumesWithoutMarkingHistoryIncomplete(t *testing.T) {
	for _, restore := range []bool{false, true} {
		t.Run(map[bool]string{false: "same reader", true: "checkpoint"}[restore], func(t *testing.T) {
			home := t.TempDir()
			records := append(fixtureTurn("a", 1000, 1000, 100), oversizedImageFixture())
			records = append(records, fixtureTurn("b", 10000, 2000, 200)...)
			root := fixtureHistory(t, home, locateChat, locateChat, 0, nil, records...)
			cut := root.offsets[8] - 512
			if err := os.WriteFile(root.path, root.data[:cut], 0600); err != nil {
				t.Fatal(err)
			}
			h := resolveFixture(t, home, locateChat)
			r := readFixture(t, h)
			if !r.State.HistoryComplete || r.Offset != root.offsets[7] || r.Loading() || len(r.pending) != 0 {
				t.Fatal("unfinished image did not stop at the last verified record")
			}
			if changed, err := r.Update(t.Context()); err != nil || changed || r.Loading() {
				t.Fatalf("unchanged file restarted loading: %t %v", changed, err)
			}
			if restore {
				checkpoint := filepath.Join(t.TempDir(), "image.json")
				if err := r.SaveCheckpoint(checkpoint); err != nil {
					t.Fatal(err)
				}
				r = NewHistory(h)
				defer r.Close()
				if !r.RestoreCheckpoint(checkpoint) {
					t.Fatal("last verified prefix was not restored")
				}
			}
			appendFile(t, root.path, string(root.data[cut:]))
			if changed, err := r.Update(t.Context()); err != nil || !changed {
				t.Fatalf("completed image did not resume: %t %v", changed, err)
			}
			if s := r.State.Snapshot(); !s.HistoryComplete || !s.CountsComplete || s.Oversized != 0 || !s.HasUsage || s.Total != 10200 {
				t.Fatalf("completed image changed accounting: %+v", s)
			}
		})
	}
}

func TestCompressedHistoryCorruptionCancellationAndSiblingRules(t *testing.T) {
	for _, mode := range []string{"checksum", "truncated", "cancelled", "plain_sibling"} {
		t.Run(mode, func(t *testing.T) {
			home := t.TempDir()
			f := fixtureHistory(t, home, locateChat, locateChat, 0, nil, fixtureTurn("a", 1000, 1000, 100)...)
			z := compressFixture(t, f.path, mode != "plain_sibling")
			b, err := os.ReadFile(z)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "truncated" {
				b = b[:len(b)-3]
			} else {
				b[len(b)-1] ^= 1
			}
			if err := os.WriteFile(z, b, 0600); err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			if mode == "cancelled" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			h, err := (fixtureLocator{Home: home}).Resolve(ctx, locateChat)
			if mode == "plain_sibling" {
				if err != nil || h.Head != f.path {
					t.Fatalf("native plain sibling precedence lost: %v", err)
				}
				return
			}
			if mode == "cancelled" {
				if !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
			} else if !errors.Is(err, ErrArchiveInvalid) {
				t.Fatalf("damaged archive accepted: %v", err)
			}
		})
	}
}

func TestDuplicateCompressedAncestorRequiresIdenticalContent(t *testing.T) {
	home := t.TempDir()
	root := fixtureHistory(t, home, locateChat, locateChat, 0, nil, fixtureTurn("a", 1000, 1000, 100)...)
	base := root.ref(len(root.offsets) - 1)
	archive := compressFixture(t, root.path, true)
	data, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	copies := filepath.Join(home, "archived_sessions")
	if err := os.MkdirAll(copies, 0700); err != nil {
		t.Fatal(err)
	}
	copyPath := filepath.Join(copies, filepath.Base(archive))
	if err = os.WriteFile(copyPath, data, 0600); err != nil {
		t.Fatal(err)
	}
	head := fixtureHistory(t, home, locateChat, locateOther, *base.Ordinal, base)
	locator := Locator{Home: home, ActivePath: head.path, Boundaries: &BoundaryCache{}}
	history, err := locator.Resolve(context.Background(), locateChat)
	if err != nil {
		t.Fatal(err)
	}
	if got := readFixture(t, history).State.Snapshot(); got.Turns != 1 || got.Steps != 1 {
		t.Fatalf("equivalent ancestor was counted more than once: %+v", got)
	}
	encoder, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1), zstd.WithEncoderCRC(false))
	if err != nil {
		t.Fatal(err)
	}
	recompressed := encoder.EncodeAll(root.data, nil)
	encoder.Close()
	if bytes.Equal(data, recompressed) {
		t.Fatal("fixture must use different compressed bytes")
	}
	if err = os.WriteFile(copyPath, recompressed, 0600); err != nil {
		t.Fatal(err)
	}
	history, err = locator.Resolve(context.Background(), locateChat)
	if err != nil {
		t.Fatal("recompressed copy did not verify", err)
	}
	if got := readFixture(t, history).State.Snapshot(); got.Turns != 1 || got.Steps != 1 {
		t.Fatalf("recompressed ancestor was counted more than once: %+v", got)
	}
	changed := strings.ReplaceAll(string(root.data), `"output_tokens":100`, `"output_tokens":900`)
	if err = os.WriteFile(plainArchivePath(copyPath), []byte(changed), 0600); err != nil {
		t.Fatal(err)
	}
	compressFixture(t, plainArchivePath(copyPath), true)
	if _, err = locator.Resolve(context.Background(), locateChat); !errors.Is(err, ErrLogAmbiguous) {
		t.Fatalf("different archive was accepted after proof was cached: %v", err)
	}
}

func TestRecoveryCopyRequiresEquivalentAccounting(t *testing.T) {
	for _, conflict := range []bool{false, true} {
		t.Run(map[bool]string{false: "equivalent", true: "conflicting"}[conflict], func(t *testing.T) {
			home := t.TempDir()
			root := fixtureHistory(t, home, locateChat, locateChat, 0, nil, fixtureTurn("a", 1000, 1000, 100)...)
			base := root.ref(len(root.offsets) - 1)
			compressFixture(t, root.path, false)
			dir := filepath.Join(home, "sessions", "recovered")
			os.MkdirAll(dir, 0700)
			plain := filepath.Join(dir, filepath.Base(root.path))
			if err := os.Rename(root.path, plain); err != nil {
				t.Fatal(err)
			}
			if conflict {
				data := strings.ReplaceAll(string(root.data), `"output_tokens":100`, `"output_tokens":900`)
				os.WriteFile(plain, []byte(data), 0600)
			}
			head := fixtureHistory(t, home, locateChat, locateOther, *base.Ordinal, base)
			h, err := (Locator{Home: home, ActivePath: head.path}).Resolve(context.Background(), locateChat)
			if err == nil {
				r := NewHistory(h)
				defer r.Close()
				_, err = r.Update(context.Background())
				if !conflict && (r.State.StepCount != 1 || r.State.TurnCount != 1) {
					t.Fatal("representation was double counted")
				}
			}
			if conflict && !errors.Is(err, ErrLogAmbiguous) {
				t.Fatal("conflicting ancestor accepted", err)
			}
			if !conflict && err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestUppercaseArchiveAndConcatenatedFrames(t *testing.T) {
	home := t.TempDir()
	f := fixtureHistory(t, home, locateChat, locateChat, 0, nil, fixtureTurn("a", 1000, 1000, 100)...)
	want := readFixture(t, resolveFixture(t, home, locateChat)).State.Snapshot()
	e, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1))
	if err != nil {
		t.Fatal(err)
	}
	cut := f.offsets[3]
	data := e.EncodeAll(f.data[:cut], nil)
	data = append(data, e.EncodeAll(f.data[cut:], nil)...)
	e.Close()
	if err := os.WriteFile(f.path+".ZST", data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(f.path); err != nil {
		t.Fatal(err)
	}
	selectFixture(home, locateChat, f.path+".ZST")
	r := readFixture(t, resolveFixture(t, home, locateChat))
	if !r.State.Snapshot().Equal(want) {
		t.Fatal("uppercase or concatenated archive changed accounting")
	}
}

func TestCompressedHeadCannotCertifyUnfinishedRecord(t *testing.T) {
	home := t.TempDir()
	f := fixtureHistory(t, home, locateChat, locateChat, 0, nil, fixtureTurn("a", 1000, 1000, 100)...)
	if err := os.WriteFile(f.path, f.data[:len(f.data)-1], 0600); err != nil {
		t.Fatal(err)
	}
	compressFixture(t, f.path, true)
	r := NewHistory(resolveFixture(t, home, locateChat))
	defer r.Close()
	if _, err := r.Update(context.Background()); !errors.Is(err, ErrArchiveInvalid) || r.State.Snapshot().HistoryComplete {
		t.Fatalf("unfinished archived record certified complete: %v", err)
	}
}

func TestCachedCopyProofCannotCoverAnUnseenRewrite(t *testing.T) {
	home := t.TempDir()
	records := fixtureTurn("a", 1000, 1000, 100)
	records = append(records, testRecord{"response_item", map[string]any{"padding": strings.Repeat("x", 200000)}, 9000})
	records = append(records, fixtureTurn("b", 10000, 1000, 200)...)
	f := fixtureHistory(t, home, locateChat, locateChat, 0, nil, records...)
	compressFixture(t, f.path, false)
	dir := filepath.Join(home, "sessions", "recovered")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	plain := filepath.Join(dir, filepath.Base(f.path))
	if err := os.Rename(f.path, plain); err != nil {
		t.Fatal(err)
	}
	base := f.ref(len(f.offsets) - 1)
	fixtureHistory(t, home, locateChat, locateOther, *base.Ordinal, base)
	h := resolveFixture(t, home, locateChat)
	readFixture(t, h)
	r := NewHistory(h)
	defer r.Close()
	ctx := &auditMutatingContext{Context: context.Background(), reader: r, mutate: func() {
		updated := strings.ReplaceAll(string(f.data), `"output_tokens":200`, `"output_tokens":900`)
		if err := os.WriteFile(plain, []byte(updated), 0600); err != nil {
			t.Fatal(err)
		}
	}}
	if _, err := r.Update(ctx); !ctx.fired || err == nil {
		t.Fatal("cached equivalence certified newly changed, unread data")
	}
	if _, err := r.Update(context.Background()); !errors.Is(err, ErrLogAmbiguous) {
		t.Fatalf("changed copy was not checked: %v", err)
	}
}

func TestArchiveDecoderPoolIsDrainedAfterReadAndClose(t *testing.T) {
	home := t.TempDir()
	f := fixtureHistory(t, home, locateChat, locateChat, 0, nil, fixtureTurn("a", 1000, 1000, 100)...)
	compressFixture(t, f.path, true)
	r := readFixture(t, resolveFixture(t, home, locateChat))
	r.Close()
	decoderReuse.Lock()
	n := len(decoderReuse.idle)
	decoderReuse.Unlock()
	if n != 0 {
		t.Fatal("decoded history buffers retained while idle")
	}
}
