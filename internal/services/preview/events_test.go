package preview

import (
	"bytes"
	"errors"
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
