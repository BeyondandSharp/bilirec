package preview

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeSidecar(t *testing.T, videoPath, body string) string {
	t.Helper()
	sidecar := strings.TrimSuffix(videoPath, filepath.Ext(videoPath)) + ".jsonl"
	if err := os.WriteFile(sidecar, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return sidecar
}

func TestSubscribeFromReplaysAbsoluteTsAndDedupesLiveBoundary(t *testing.T) {
	dir := t.TempDir()
	videoPath := filepath.Join(dir, "a.flv")
	dupLine := `{"type":"gift","ts":10,"user":"u"}`
	body := "" +
		`{"type":"meta","name":"x"}` + "\n" +
		`{"type":"gift","ts":1,"user":"old"}` + "\n" +
		`{"type":"danmaku","ts":5,"text":"at-from"}` + "\n" +
		dupLine + "\n" +
		dupLine + "\n" +
		`{"type":"danmaku","ts":99,"text":"incomplete"` // no trailing newline
	writeSidecar(t, videoPath, body)

	h := newTestService(t)
	mustTap(t, h, 1, videoPath, ".flv", false)
	from := 5.0
	sub, err := h.Subscribe(1, &from)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Leave()
	if !sub.HasFrom() || sub.From() != 5 {
		t.Fatalf("HasFrom=%v From=%v", sub.HasFrom(), sub.From())
	}

	var replayed [][]byte
	if err := sub.Replay(func(line []byte) error {
		replayed = append(replayed, append([]byte(nil), line...))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	want := []string{
		`{"type":"danmaku","ts":5,"text":"at-from"}`,
		dupLine,
		dupLine,
	}
	if len(replayed) != len(want) {
		t.Fatalf("replayed %d lines, want %d: %q", len(replayed), len(want), replayed)
	}
	for i := range want {
		if string(replayed[i]) != want[i] {
			t.Fatalf("replayed[%d]=%s want %s", i, replayed[i], want[i])
		}
	}

	// Replay is streaming: yielding an error stops reading immediately.
	early := errors.New("stop")
	n := 0
	err = sub.Replay(func(line []byte) error {
		n++
		return early
	})
	if !errors.Is(err, early) || n != 1 {
		t.Fatalf("early stop err=%v n=%d", err, n)
	}

	// A fresh subscription replays and then drops live duplicates at the
	// boundary (counted per identical line), while new and segment lines pass.
	from2 := 5.0
	sub2, err := h.Subscribe(1, &from2)
	if err != nil {
		t.Fatal(err)
	}
	defer sub2.Leave()
	if err := sub2.Replay(func([]byte) error { return nil }); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if sub2.AcceptLive([]byte(dupLine)) {
			t.Fatalf("replayed duplicate #%d was not dropped", i)
		}
	}
	if !sub2.AcceptLive([]byte(dupLine)) {
		t.Fatal("third identical live line should be accepted (dedup counts exhausted)")
	}
	newLine := []byte(`{"type":"danmaku","ts":11,"text":"live"}`)
	if !sub2.AcceptLive(newLine) {
		t.Fatal("new live line must be accepted")
	}
	if !sub2.AcceptLive([]byte(`{"type":"segment"}`)) {
		t.Fatal("segment event must never be deduped")
	}

	// Live publish still reaches the subscriber channel.
	h.PublishEvent(1, newLine)
	select {
	case got := <-sub2.C:
		if !bytes.Equal(bytes.TrimSpace(got), newLine) {
			t.Fatalf("live line=%s want %s", got, newLine)
		}
	case <-time.After(time.Second):
		t.Fatal("live event not delivered")
	}
}

func TestReplayDedupWindowEvictsOldFingerprints(t *testing.T) {
	d := newReplayDedup()
	for i := 0; i < replayDedupWindow+88; i++ {
		d.record([]byte(`{"type":"x","n":` + itoa(i) + `}`))
	}
	if d.consume([]byte(`{"type":"x","n":50}`)) {
		t.Fatal("evicted fingerprint must not match")
	}
	last := []byte(`{"type":"x","n":` + itoa(replayDedupWindow+87) + `}`)
	if !d.consume(last) {
		t.Fatal("recent fingerprint must match once")
	}
	if d.consume(last) {
		t.Fatal("fingerprint count must be consumed")
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

func TestSubscribeFromMissingSidecarReplayIsNoop(t *testing.T) {
	dir := t.TempDir()
	h := newTestService(t)
	mustTap(t, h, 2, filepath.Join(dir, "a.flv"), ".flv", false)
	from := 1.0
	sub, err := h.Subscribe(2, &from)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Leave()
	called := false
	if err := sub.Replay(func([]byte) error { called = true; return nil }); err != nil {
		t.Fatalf("missing sidecar must not error: %v", err)
	}
	if called {
		t.Fatal("missing sidecar replayed lines")
	}
	if !sub.AcceptLive([]byte(`{"type":"gift","ts":2}`)) {
		t.Fatal("live line must pass when nothing was replayed")
	}
}

func TestSubscribeNoFromKeepsLegacyBehavior(t *testing.T) {
	dir := t.TempDir()
	videoPath := filepath.Join(dir, "a.flv")
	writeSidecar(t, videoPath, `{"type":"gift","ts":10,"user":"u"}`+"\n")
	h := newTestService(t)
	pipe := mustTap(t, h, 3, videoPath, ".flv", false)
	sub, err := h.Subscribe(3, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Leave()
	if sub.HasFrom() {
		t.Fatal("nil from must use legacy mode")
	}
	called := false
	if err := sub.Replay(func([]byte) error { called = true; return nil }); err != nil {
		t.Fatal(err)
	}
	if called {
		t.Fatal("legacy subscription must not use from-replay")
	}
	if !sub.AcceptLive([]byte(`{"type":"gift","ts":10}`)) {
		t.Fatal("legacy subscription must not dedupe live lines")
	}
	// Legacy mode rebases ts by the subscription join clock (segment elapsed).
	sub.origin = 8
	got := sub.Rebase([]byte(`{"type":"gift","ts":10}`))
	if !bytes.Contains(got, []byte(`"ts":2`)) {
		t.Fatalf("legacy rebase failed: %s", got)
	}
	pipe.Close()
}

// countingReaderAt wraps an io.ReaderAt and records how many bytes and calls
// were served, so tests can assert the reverse scan reads bounded blocks.
type countingReaderAt struct {
	r         io.ReaderAt
	bytesRead int64
	reads     int
}

func (c *countingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	n, err := c.r.ReadAt(p, off)
	c.bytesRead += int64(n)
	c.reads++
	return n, err
}

// collectReplay runs streamSidecarFromReader over data and returns the yielded
// trimmed lines together with the counting reader's stats.
func collectReplay(t *testing.T, data []byte, from float64) ([]string, *countingReaderAt) {
	t.Helper()
	cr := &countingReaderAt{r: bytes.NewReader(data)}
	var out []string
	err := streamSidecarFromReader(cr, int64(len(data)), from, func(line []byte) error {
		out = append(out, string(line))
		return nil
	})
	if err != nil {
		t.Fatalf("streamSidecarFromReader(from=%v): %v", from, err)
	}
	return out, cr
}

// referenceReplay implements the old full-scan semantics: read from the start,
// keep complete non-empty lines whose ts >= from.
func referenceReplay(data []byte, from float64) []string {
	var out []string
	rest := data
	for {
		i := bytes.IndexByte(rest, '\n')
		if i < 0 {
			break // incomplete trailing line is ignored
		}
		line := bytes.TrimSpace(rest[:i])
		rest = rest[i+1:]
		if len(line) == 0 {
			continue
		}
		var row struct {
			Ts *float64 `json:"ts"`
		}
		if err := json.Unmarshal(line, &row); err == nil && row.Ts != nil && *row.Ts >= from {
			out = append(out, string(line))
		}
	}
	return out
}

func assertLinesEqual(t *testing.T, got, want []string, ctx string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: got %d lines, want %d\ngot=%q\nwant=%q", ctx, len(got), len(want), got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("%s: line %d = %q, want %q", ctx, i, got[i], want[i])
		}
	}
}

// makeLargeSidecar builds lines rows with strictly increasing ts (1-based) and
// returns the body plus the longest line length.
func makeLargeSidecar(lines int) ([]byte, int) {
	var b strings.Builder
	maxLine := 0
	for i := 0; i < lines; i++ {
		line := fmt.Sprintf(`{"type":"danmaku","ts":%d,"text":"msg-%d"}`, i+1, i)
		if len(line) > maxLine {
			maxLine = len(line)
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return []byte(b.String()), maxLine
}

func TestReverseScanReadsBoundedBytesNearEnd(t *testing.T) {
	const totalLines = 20000
	data, maxLine := makeLargeSidecar(totalLines)
	from := float64(totalLines - 29) // ts is 1-based: 30 trailing lines qualify
	got, cr := collectReplay(t, data, from)
	want := referenceReplay(data, from)
	assertLinesEqual(t, got, want, "near-end replay")
	if len(got) != 30 {
		t.Fatalf("near-end replay got %d lines, want 30", len(got))
	}
	limit := int64(4*sidecarScanChunkSize) + int64(maxLine)
	if cr.bytesRead > limit {
		t.Fatalf("near-end replay read %d bytes in %d reads, want <= %d (4 blocks + one line)",
			cr.bytesRead, cr.reads, limit)
	}
}

func TestReverseScanMatchesFullScan(t *testing.T) {
	data, _ := makeLargeSidecar(20000)
	cases := []struct {
		name string
		from float64
	}{
		{"file-head-zero", 0},
		{"file-head-negative", -123.5},
		{"file-head-first-ts", 1},
		{"just-after-first-ts", 2},
		{"file-middle-fraction", 10000.5},
		{"file-middle", 10000},
		{"near-end", 19971},
		{"last-ts", 20000},
		{"just-past-end", 20001},
		{"far-past-end", 1e9},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := collectReplay(t, data, tc.from)
			want := referenceReplay(data, tc.from)
			assertLinesEqual(t, got, want, tc.name)
		})
	}
}

func TestReverseScanBlockBoundariesSplitLines(t *testing.T) {
	// Lines are ~750 bytes of multibyte text so several 64 KiB block
	// boundaries fall in the middle of a line (and possibly mid-rune).
	var b strings.Builder
	const totalLines = 320
	text := strings.Repeat("弹幕测试", 60)
	var ends []int
	offset := 0
	for i := 0; i < totalLines; i++ {
		line := fmt.Sprintf(`{"type":"danmaku","ts":%d,"text":"%s"}`, i+1, text)
		b.WriteString(line)
		b.WriteByte('\n')
		offset += len(line) + 1
		ends = append(ends, offset)
	}
	data := []byte(b.String())

	// Sanity: multiple block boundaries must land inside a line.
	crossing := 0
	start := 0
	for _, end := range ends {
		for boundary := sidecarScanChunkSize; boundary < len(data); boundary += sidecarScanChunkSize {
			if start < boundary && boundary < end {
				crossing++
			}
		}
		start = end
	}
	if crossing < 2 {
		t.Fatalf("test data has only %d block-boundary line crossings, want >= 2", crossing)
	}

	for _, from := range []float64{-1, 0, 1, 50, 100, 102, 150, 200, 250, 319, 320, 321, 1e9} {
		got, _ := collectReplay(t, data, from)
		want := referenceReplay(data, from)
		assertLinesEqual(t, got, want, fmt.Sprintf("from=%v", from))
	}
}

func TestReverseScanEdgeCases(t *testing.T) {
	t.Run("empty-reader", func(t *testing.T) {
		got, cr := collectReplay(t, nil, 0)
		assertLinesEqual(t, got, nil, "empty reader")
		if cr.bytesRead != 0 {
			t.Fatalf("empty reader read %d bytes", cr.bytesRead)
		}
	})

	t.Run("empty-file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "empty.jsonl")
		if err := os.WriteFile(path, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		called := false
		if err := streamSidecarFrom(path, 0, func([]byte) error { called = true; return nil }); err != nil {
			t.Fatalf("empty file: %v", err)
		}
		if called {
			t.Fatal("empty file yielded a line")
		}
	})

	t.Run("only-incomplete-tail", func(t *testing.T) {
		data := []byte(`{"type":"danmaku","ts":5,"text":"cut"`)
		for _, from := range []float64{0, 5, 10} {
			got, _ := collectReplay(t, data, from)
			assertLinesEqual(t, got, nil, fmt.Sprintf("incomplete tail from=%v", from))
		}
	})

	t.Run("incomplete-tail-spanning-blocks", func(t *testing.T) {
		data := []byte(`{"type":"danmaku","ts":1,"text":"ok"}` + "\n" + strings.Repeat("x", 2*sidecarScanChunkSize+17))
		for _, from := range []float64{0, 1, 2} {
			got, _ := collectReplay(t, data, from)
			want := referenceReplay(data, from)
			assertLinesEqual(t, got, want, fmt.Sprintf("multi-block incomplete tail from=%v", from))
		}
	})

	t.Run("complete-line-spanning-blocks", func(t *testing.T) {
		huge := `{"type":"danmaku","ts":2,"text":"` + strings.Repeat("长文本", 2*sidecarScanChunkSize/9) + `"}`
		body := "" +
			`{"type":"danmaku","ts":1,"text":"before"}` + "\n" +
			huge + "\n" +
			`{"type":"danmaku","ts":3,"text":"after"}` + "\n"
		data := []byte(body)
		for _, from := range []float64{-1, 0, 1, 2, 3, 4, 1e9} {
			got, _ := collectReplay(t, data, from)
			want := referenceReplay(data, from)
			assertLinesEqual(t, got, want, fmt.Sprintf("multi-block complete line from=%v", from))
		}
	})

	t.Run("no-ts-and-malformed-lines", func(t *testing.T) {
		data := []byte("" +
			`{"type":"meta","name":"x"}` + "\n" +
			`{"gift":true}` + "\n" +
			`not-json` + "\n" +
			"\n" +
			`{"type":"danmaku","ts":5,"text":"keep"}` + "\n" +
			`{"type":"meta","after":true}` + "\n")
		got, _ := collectReplay(t, data, 0)
		assertLinesEqual(t, got, []string{`{"type":"danmaku","ts":5,"text":"keep"}`}, "no-ts from=0")
		got, _ = collectReplay(t, data, 6)
		assertLinesEqual(t, got, nil, "no-ts from=6")
	})

	t.Run("missing-file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "missing.jsonl")
		called := false
		if err := streamSidecarFrom(path, 0, func([]byte) error { called = true; return nil }); err != nil {
			t.Fatalf("missing file must not error: %v", err)
		}
		if called {
			t.Fatal("missing file yielded a line")
		}
	})
}

func TestReverseScanYieldAbortStopsImmediately(t *testing.T) {
	data, _ := makeLargeSidecar(200)
	stop := errors.New("stop")
	for _, from := range []float64{0, 150} {
		cr := &countingReaderAt{r: bytes.NewReader(data)}
		yielded := 0
		err := streamSidecarFromReader(cr, int64(len(data)), from, func(line []byte) error {
			yielded++
			return stop
		})
		if !errors.Is(err, stop) {
			t.Fatalf("from=%v err=%v, want stop", from, err)
		}
		if yielded != 1 {
			t.Fatalf("from=%v yielded %d lines after abort, want 1", from, yielded)
		}
	}
}

func TestReverseScanNonMonotonicUsesReverseBoundary(t *testing.T) {
	// ts is not monotonic; the reverse-located boundary (after the rightmost
	// ts < from line) governs, so earlier ts >= from lines are not replayed.
	body := "" +
		`{"type":"x","ts":10}` + "\n" +
		`{"type":"x","ts":1}` + "\n" +
		`{"type":"x","ts":20}` + "\n" +
		`{"type":"x","ts":2}` + "\n" +
		`{"type":"x","ts":30}` + "\n"
	got, _ := collectReplay(t, []byte(body), 5)
	assertLinesEqual(t, got, []string{`{"type":"x","ts":30}`}, "non-monotonic from=5")
}
