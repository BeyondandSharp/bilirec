package preview

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/bilirec/bilirec/internal/modules/config"
	"github.com/bilirec/bilirec/internal/processors"
	rs "github.com/bilirec/bilirec/internal/record_strategies"
	"github.com/bilirec/bilirec/pkg/flv"
	"github.com/bilirec/bilirec/pkg/logger"
	"github.com/bilirec/bilirec/pkg/pipeline"
	"github.com/bilirec/bilirec/pkg/tailwindow"
	"go.uber.org/fx"
)

func newTestService(t *testing.T) *Service {
	t.Helper()
	return NewService(&config.Config{})
}

func waitForKeyframe(t *testing.T, h *Service, roomID int) {
	t.Helper()
	from := 0.0
	deadline := time.Now().Add(3 * time.Second)
	for {
		info, err := h.Info(roomID, &from)
		if err == nil && info.ResolvedStartSec != nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("room %d keyframe not indexed in time (info=%+v err=%v)", roomID, info, err)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func waitForIndexed(t *testing.T, h *Service, roomID int, want int64) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	var got int64 = -1
	for {
		h.mu.Lock()
		r := h.rooms[roomID]
		if r != nil && r.hist != nil && r.hist.idx != nil {
			idx := r.hist.idx
			idx.mu.Lock()
			got = idx.fedOffset
			idx.mu.Unlock()
		}
		h.mu.Unlock()
		if got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("room %d indexed bytes=%d want %d", roomID, got, want)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func historyOf(t *testing.T, h *Service, roomID int) *segmentHistory {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	r := h.rooms[roomID]
	if r == nil || r.hist == nil {
		t.Fatalf("room %d has no segment history", roomID)
	}
	return r.hist
}

func readExact(t *testing.T, r io.Reader, n int) []byte {
	t.Helper()
	type result struct {
		data []byte
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		buf := make([]byte, n)
		_, err := io.ReadFull(r, buf)
		ch <- result{data: buf, err: err}
	}()
	select {
	case x := <-ch:
		if x.err != nil {
			t.Fatalf("read %d bytes from preview media: %v", n, x.err)
		}
		return x.data
	case <-time.After(5 * time.Second):
		t.Fatalf("timeout reading %d bytes from preview media", n)
		return nil
	}
}

func flvKeyTag(ts uint32, marker byte) []byte {
	return flvTestTag(flv.TagTypeVideo, ts, []byte{0x17, 0x01, 0x00, 0x00, 0x00, marker})
}

func flvInterTag(ts uint32, marker byte) []byte {
	return flvTestTag(flv.TagTypeVideo, ts, []byte{0x27, 0x01, 0x00, 0x00, 0x00, marker})
}

func flvAudioSeqTag() []byte {
	return flvTestTag(flv.TagTypeAudio, 0, []byte{0xaf, 0x00, 0x12, 0x10})
}

func flvAudioRawTag(ts uint32, marker byte) []byte {
	return flvTestTag(flv.TagTypeAudio, ts, []byte{0xaf, 0x01, 0x11, marker})
}

func flvRebasedTag(tag []byte, ts uint32) []byte {
	cp := append([]byte(nil), tag...)
	flv.SetTagTimestamp(cp, ts)
	return cp
}

func mustJoin(parts ...[]byte) []byte {
	var out []byte
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

func TestJoinRequiresBoundPath(t *testing.T) {
	h := newTestService(t)
	pipe := pipeline.New(h.Tap(8, "a.ts", ".ts", false, nil))
	if err := pipe.Open(context.Background()); err != nil {
		t.Fatal(err)
	}
	pipe.Close()
	if _, err := h.Subscribe(8, nil); err != ErrNotRecording {
		t.Fatalf("err=%v", err)
	}
	if _, err := h.OpenMedia(8, nil); err != ErrNotRecording {
		t.Fatalf("err=%v", err)
	}
	from := 0.0
	if _, err := h.Info(8, &from); err != ErrNotRecording {
		t.Fatalf("info err=%v", err)
	}
}

func TestJoinWithoutBind(t *testing.T) {
	h := newTestService(t)
	if _, err := h.Subscribe(1, nil); err != ErrNotRecording {
		t.Fatalf("err=%v", err)
	}
}

func TestTapOpenProcessClose(t *testing.T) {
	h := newTestService(t)
	info := h.Tap(4, "x.ts", ".ts", false, nil)
	pipe := pipeline.New(info)
	if err := pipe.Open(context.Background()); err != nil {
		t.Fatal(err)
	}
	sub, err := h.Subscribe(4, nil)
	if err != nil {
		t.Fatal(err)
	}
	chunk := bytes.Repeat([]byte{'s'}, 10)
	if _, err := pipe.Process(context.Background(), chunk); err != nil {
		t.Fatal(err)
	}
	sub.Leave()
	pipe.Close()
	if _, err := h.Subscribe(4, nil); err != ErrNotRecording {
		t.Fatal("unbind should clear path")
	}
}

func TestZeroSubscribersStillRecordsAndIndexes(t *testing.T) {
	h := newTestService(t)
	pipe := mustTap(t, h, 2, "a.fmp4", ".fmp4", false)
	init := fmp4TestInit([]fmp4TestTrack{{id: 1, timescale: 1000, handler: "vide"}}, nil)
	moof := fmp4TestMoof(fmp4TestTrafBox(1, 0, nil, fmp4TestTrunFirstFlags(0)))
	mustProcess(t, pipe, init)
	mustProcess(t, pipe, moof)
	waitForIndexed(t, h, 2, int64(len(init)+len(moof)))
	waitForKeyframe(t, h, 2)

	media, err := h.OpenMedia(2, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer media.Body.Close()
	if media.Format != "fmp4" || media.MIME != "video/mp4" {
		t.Fatalf("format=%q mime=%q", media.Format, media.MIME)
	}
	want := mustJoin(init, moof)
	got := readExact(t, media.Body, len(want))
	if !bytes.Equal(got, want) {
		t.Fatalf("fMP4 preview body mismatch: got %d want %d bytes, prefix init=%v", len(got), len(want), bytes.HasPrefix(got, init))
	}
}

func TestFMP4WaitsForKeyframeAndBootstrapsInit(t *testing.T) {
	h := newTestService(t)
	pipe := mustTap(t, h, 2, "a.fmp4", ".fmp4", false)
	init := fmp4TestInit([]fmp4TestTrack{{id: 1, timescale: 1000, handler: "vide"}}, nil)
	moof := fmp4TestMoof(fmp4TestTrafBox(1, 0, nil, fmp4TestTrunFirstFlags(0)))

	type openResult struct {
		media Media
		err   error
	}
	done := make(chan openResult, 1)
	go func() {
		m, err := h.OpenMedia(2, nil)
		done <- openResult{m, err}
	}()
	time.Sleep(25 * time.Millisecond)
	select {
	case r := <-done:
		t.Fatalf("OpenMedia returned before keyframe: %+v", r)
	default:
	}
	mustProcess(t, pipe, init)
	mustProcess(t, pipe, moof)
	select {
	case r := <-done:
		if r.err != nil {
			t.Fatal(r.err)
		}
		defer r.media.Body.Close()
		want := mustJoin(init, moof)
		got := readExact(t, r.media.Body, len(want))
		if !bytes.Equal(got, want) {
			t.Fatalf("body mismatch")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("OpenMedia did not return after keyframe")
	}
}

func testTSKeyframeStream(ptsList ...uint64) ([]byte, []int64) {
	pkts := [][]byte{tsTestPAT(tsTestPMTPID), tsTestPMT(tsTestPMTPID, tsTestAVCStreams()...)}
	total := int64(len(pkts[0]) + len(pkts[1]))
	var offs []int64
	for _, pts := range ptsList {
		offs = append(offs, total)
		pes := tsTestAVCPES(pts, true, 100)
		for _, p := range tsTestPacketizePES(tsTestVideoPID, pes) {
			pkts = append(pkts, p)
			total += int64(len(p))
		}
	}
	data, _ := tsTestJoin(pkts...)
	return data, offs
}

func TestTSViewerGetsKeyframeRebased(t *testing.T) {
	h := newTestService(t)
	pipe := mustTap(t, h, 7, "a.ts", ".ts", false)
	stream, offs := testTSKeyframeStream(90_000, 180_000)
	mustProcess(t, pipe, stream)
	waitForIndexed(t, h, 7, int64(len(stream)))
	waitForKeyframe(t, h, 7)

	media, err := h.OpenMedia(7, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer media.Body.Close()
	if media.Format != "ts" || media.MIME != "video/mp2t" {
		t.Fatalf("format=%q mime=%q", media.Format, media.MIME)
	}
	// from == nil resolves the latest keyframe: the second PES.
	wantPESBytes := int(int64(len(stream)) - offs[1])
	// bootstrap = PAT+PMT (376 bytes), then the stream bytes from the keyframe.
	got := readExact(t, media.Body, 2*tsPacketLen+wantPESBytes)
	if got[0] != 0x47 || got[tsPacketLen] != 0x47 {
		t.Fatalf("missing PAT/PMT bootstrap")
	}
	if got[2*tsPacketLen] != 0x47 {
		t.Fatalf("missing PES packet after bootstrap")
	}
	views := tsTestParsePESPackets(t, got[2*tsPacketLen:])
	if len(views) == 0 || !views[0].hasPTS || views[0].pts != 0 {
		t.Fatalf("first PES PTS not rebased to 0: %+v", views)
	}
}

func TestFLVLateJoinStartsAtKeyframe(t *testing.T) {
	h := newTestService(t)
	pipe := mustTap(t, h, 1, "a.flv", ".flv", false)
	seq := flvTestVideoSeq1
	audio := flvAudioSeqTag()
	inter := flvInterTag(1_000, 'E')
	key := flvKeyTag(60_000, 'K')
	stream := mustJoin(flv.NewFileHeaderBytes(), seq, audio, inter, key)
	mustProcess(t, pipe, stream)
	waitForKeyframe(t, h, 1)

	media, err := h.OpenMedia(1, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer media.Body.Close()
	want := mustJoin(
		flv.NewFileHeaderBytes(),
		flvRebasedTag(seq, 0),
		flvRebasedTag(audio, 0),
		flvRebasedTag(key, 0),
	)
	got := readExact(t, media.Body, len(want))
	if !bytes.Equal(got, want) {
		t.Fatalf("late-join stream mismatch: got %d bytes want %d", len(got), len(want))
	}
	if bytes.Contains(got, []byte{'E'}) {
		t.Fatal("inter frame must not appear before keyframe join")
	}
}

func TestOpenMediaFromResolvesKeyframe(t *testing.T) {
	h := newTestService(t)
	pipe := mustTap(t, h, 11, "a.flv", ".flv", false)
	seq := flvTestVideoSeq1
	keyA := flvKeyTag(0, 'A')
	keyB := flvKeyTag(1_000, 'B')
	keyC := flvKeyTag(2_000, 'C')
	keyD := flvKeyTag(3_000, 'D')
	stream := mustJoin(flv.NewFileHeaderBytes(), seq, keyA, keyB, keyC, keyD)
	mustProcess(t, pipe, stream)
	waitForKeyframe(t, h, 11)

	info, err := h.Info(11, nil)
	if err != nil {
		t.Fatal(err)
	}
	origin := info.OriginSec
	bootstrap := mustJoin(flv.NewFileHeaderBytes(), flvRebasedTag(seq, 0))

	// from between B and C resolves to B.
	from := origin + 1.5
	media, err := h.OpenMedia(11, &from)
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(media.StartSec-(origin+1.0)) > 1e-6 {
		t.Fatalf("StartSec=%v want %v", media.StartSec, origin+1.0)
	}
	if math.Abs(media.EdgeSec-(origin+3.0)) > 1e-6 {
		t.Fatalf("EdgeSec=%v want %v", media.EdgeSec, origin+3.0)
	}
	want := mustJoin(
		bootstrap,
		flvRebasedTag(keyB, 0),
		flvRebasedTag(keyC, 1_000),
		flvRebasedTag(keyD, 2_000),
	)
	got := readExact(t, media.Body, len(want))
	media.Body.Close()
	if !bytes.Equal(got, want) {
		t.Fatalf("from mid stream mismatch: got %d want %d bytes", len(got), len(want))
	}

	// from before start clamps to the earliest keyframe A.
	from = -100
	media, err = h.OpenMedia(11, &from)
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(media.StartSec-origin) > 1e-6 {
		t.Fatalf("clamped StartSec=%v want %v", media.StartSec, origin)
	}
	// Consume just the first part (bootstrap + key A) to check the payload.
	got = readExact(t, media.Body, len(bootstrap)+len(keyA))
	media.Body.Close()
	if !bytes.HasSuffix(got, flvRebasedTag(keyA, 0)) {
		t.Fatalf("from before start did not start at keyframe A")
	}

	// from beyond edge clamps to the latest keyframe D.
	from = origin + 1000
	media, err = h.OpenMedia(11, &from)
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(media.StartSec-(origin+3.0)) > 1e-6 {
		t.Fatalf("latest StartSec=%v want %v", media.StartSec, origin+3.0)
	}
	got = readExact(t, media.Body, len(bootstrap)+len(keyD))
	media.Body.Close()
	if !bytes.HasSuffix(got, flvRebasedTag(keyD, 0)) {
		t.Fatalf("from beyond edge did not start at latest keyframe")
	}
}

func TestOpenMediaWaitTimeoutAndUnbind(t *testing.T) {
	t.Run("timeout", func(t *testing.T) {
		h := newTestService(t)
		h.keyframeWaitTimeout = 40 * time.Millisecond
		mustTap(t, h, 3, "a.flv", ".flv", false)
		start := time.Now()
		_, err := h.OpenMedia(3, nil)
		if !errors.Is(err, ErrKeyframeTimeout) {
			t.Fatalf("err=%v want ErrKeyframeTimeout", err)
		}
		if elapsed := time.Since(start); elapsed < 30*time.Millisecond {
			t.Fatalf("returned too early: %v", elapsed)
		}
	})

	t.Run("unbind while waiting", func(t *testing.T) {
		h := newTestService(t)
		h.keyframeWaitTimeout = 5 * time.Second
		pipe := mustTap(t, h, 4, "a.flv", ".flv", false)
		done := make(chan error, 1)
		go func() {
			_, err := h.OpenMedia(4, nil)
			done <- err
		}()
		time.Sleep(20 * time.Millisecond)
		pipe.Close()
		select {
		case err := <-done:
			if !errors.Is(err, ErrNotRecording) {
				t.Fatalf("err=%v want ErrNotRecording", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("OpenMedia did not return after unbind")
		}
	})
}

func TestHistoricalKeyframeReadsRecordingFileBeyondTailWindow(t *testing.T) {
	h := newTestService(t)
	path := filepath.Join(t.TempDir(), "a.flv")
	tail := tailwindow.New(512)
	pipe := openWriterTapPipe(t, h, 12, path, ".flv", false, tail,
		// A 1-byte writer buffer puts every byte on disk immediately so a
		// tiny tail cap can never leave a gap between disk and window.
		processors.WithBufferSize(1),
		processors.WithSkipSmallFlushThreshold(1024),
	)

	seq := flvTestVideoSeq1
	parts := [][]byte{flv.NewFileHeaderBytes(), seq}
	for i := 0; i < 12; i++ {
		ts := uint32(i * 1000)
		parts = append(parts, flvKeyTag(ts, byte('A'+i)))
		// Add filler media (non-keyframe) to grow the segment.
		for j := 0; j < 6; j++ {
			parts = append(parts, flvInterTag(ts+uint32(j*100), byte('a'+i)))
		}
	}
	stream := mustJoin(parts...)
	feedInChunks(t, pipe, stream, 512)
	waitForIndexed(t, h, 12, int64(len(stream)))
	waitForKeyframe(t, h, 12)

	seg := historyOf(t, h, 12)
	kfs := seg.idx.Keyframes()
	if len(kfs) < 2 {
		t.Fatalf("keyframes=%d want >= 2", len(kfs))
	}
	first := kfs[0]
	// Make sure the first keyframe was evicted from the tail window and its
	// bytes are on disk: the reader must take the file branch for it.
	waitForTailPruned(t, tail, first.Offset)
	waitForFileStreamEnd(t, path, tail, tail.Head())

	info, err := h.Info(12, nil)
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(info.StartSec-first.Sec) > 1e-6 {
		t.Fatalf("startSec=%v want first keyframe %v", info.StartSec, first.Sec)
	}

	from := -100.0
	media, err := h.OpenMedia(12, &from)
	if err != nil {
		t.Fatalf("OpenMedia failed: %v", err)
	}
	defer media.Body.Close()
	if math.Abs(media.StartSec-first.Sec) > 1e-6 {
		t.Fatalf("StartSec=%v want first keyframe %v", media.StartSec, first.Sec)
	}
	// The stream starts with an FLV file header and a zero-based media tag.
	boot := seg.idx.Bootstrap(first.Offset)
	wantLen := len(boot) + int(tail.Head()-first.Offset)
	hdr := readExact(t, media.Body, wantLen)
	if !bytes.HasPrefix(hdr, boot) {
		t.Fatal("missing bootstrap prefix")
	}
	rest := hdr[len(boot):]
	tag, _, ok, _ := flv.NextTag(rest)
	if !ok || tag[0] != flv.TagTypeVideo {
		t.Fatal("stream does not start at a video tag")
	}
	if _, isHeader, isKey := flv.ClassifyVideoTag(flv.TagData(tag)); isHeader || !isKey {
		t.Fatal("stream does not start at a video keyframe tag")
	}
}

func TestSlowReaderDisconnectedWhenLagging(t *testing.T) {
	h := newTestService(t)
	h.mediaMaxQueuedBytes = 128
	pipe := mustTap(t, h, 13, "a.flv", ".flv", false)
	seq := flvTestVideoSeq1
	key := flvKeyTag(0, 'K')
	stream := mustJoin(flv.NewFileHeaderBytes(), seq, key)
	mustProcess(t, pipe, stream)
	waitForKeyframe(t, h, 13)

	media, err := h.OpenMedia(13, nil)
	if err != nil {
		t.Fatal(err)
	}
	boot := mustJoin(flv.NewFileHeaderBytes(), flvRebasedTag(seq, 0))
	readExact(t, media.Body, len(boot)+len(key))

	mb := media.Body.(*mediaBody)
	deadline := time.Now().Add(2 * time.Second)
	for {
		if mb.sr.caughtUp.Load() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("reader never caught up to the write head")
		}
		time.Sleep(2 * time.Millisecond)
	}
	// Advance the write head beyond the reader's max lag; the next Read must
	// disconnect the connection (io.EOF) and log a warning.
	mustProcess(t, pipe, bytes.Repeat([]byte{'x'}, 4096))
	got, err := readExactEOF(t, media.Body)
	if err != nil {
		t.Fatalf("expected clean disconnect, got %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("lagging read returned %d bytes, want 0", len(got))
	}
	media.Body.Close()
}

func readExactEOF(t *testing.T, r io.Reader) ([]byte, error) {
	t.Helper()
	type result struct {
		data []byte
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		var buf bytes.Buffer
		_, err := io.Copy(&buf, r)
		ch <- result{data: buf.Bytes(), err: err}
	}()
	select {
	case x := <-ch:
		return x.data, x.err
	case <-time.After(3 * time.Second):
		t.Fatal("timeout waiting for preview media disconnect")
		return nil, nil
	}
}

func TestFLVAudioOnlyLateJoin(t *testing.T) {
	h := newTestService(t)
	pipe := mustTap(t, h, 5, "a.flv", ".flv", true)
	aSeq := flvAudioSeqTag()
	aRaw := flvAudioRawTag(3_000, 'R')
	stream := mustJoin(flv.NewFileHeaderBytes(), aSeq, aRaw)
	mustProcess(t, pipe, stream)
	waitForKeyframe(t, h, 5)

	media, err := h.OpenMedia(5, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer media.Body.Close()
	want := mustJoin(
		flv.NewFileHeaderBytesWithFlags(flv.TypeFlagAudio),
		flvRebasedTag(aSeq, 0),
		flvRebasedTag(aRaw, 0),
	)
	got := readExact(t, media.Body, len(want))
	if !bytes.Equal(got, want) {
		t.Fatalf("audio-only stream mismatch: got %d want %d", len(got), len(want))
	}
}

func TestAudioOnlyHistoryWithoutViewer(t *testing.T) {
	h := newTestService(t)
	pipe := mustTap(t, h, 6, "a.flv", ".flv", true)
	aSeq := flvAudioSeqTag()
	aRaw1 := flvAudioRawTag(3_000, '1')
	aRaw2 := flvAudioRawTag(4_000, '2')
	mustProcess(t, pipe, mustJoin(flv.NewFileHeaderBytes(), aSeq, aRaw1))
	waitForKeyframe(t, h, 6)

	media, err := h.OpenMedia(6, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer media.Body.Close()
	want1 := mustJoin(
		flv.NewFileHeaderBytesWithFlags(flv.TypeFlagAudio),
		flvRebasedTag(aSeq, 0),
		flvRebasedTag(aRaw1, 0),
	)
	got := readExact(t, media.Body, len(want1))
	if !bytes.Equal(got, want1) {
		t.Fatal("audio-only bootstrap/rebaser mismatch")
	}
	mustProcess(t, pipe, aRaw2)
	if !bytes.Equal(readExact(t, media.Body, len(aRaw2)), flvRebasedTag(aRaw2, 1_000)) {
		t.Fatal("live audio tail mismatch")
	}
}

func TestPublishEventDroppedWhenFull(t *testing.T) {
	h := newTestService(t)
	mustTap(t, h, 1, "a.ts", ".ts", false)
	sub, err := h.Subscribe(1, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Leave()
	ch := sub.C
	for i := 0; i < eventChanSize+5; i++ {
		h.PublishEvent(1, []byte(`{"type":"danmaku"}`))
	}
	n := 0
	for {
		select {
		case <-ch:
			n++
		default:
			if n == 0 || n > eventChanSize {
				t.Fatalf("drained %d", n)
			}
			return
		}
	}
}

func TestSubscribeOriginTracksSegmentStart(t *testing.T) {
	h := newTestService(t)
	mustTap(t, h, 9, "a.ts", ".ts", false)
	sub, err := h.Subscribe(9, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Leave()
	if sub.HasFrom() {
		t.Fatal("nil from must be legacy mode")
	}
	if sub.origin < 0 {
		t.Fatal("clock")
	}
}

func TestDegradeStopsHistoryAndDisconnectsMedia(t *testing.T) {
	h := newTestService(t)
	h.keyframeWaitTimeout = 100 * time.Millisecond
	pipe := mustTap(t, h, 14, "a.flv", ".flv", false)
	seq := flvTestVideoSeq1
	key := flvKeyTag(0, 'K')
	mustProcess(t, pipe, mustJoin(flv.NewFileHeaderBytes(), seq, key))
	waitForKeyframe(t, h, 14)

	media, err := h.OpenMedia(14, nil)
	if err != nil {
		t.Fatal(err)
	}
	seg := historyOf(t, h, 14)
	h.degradeSegment(seg, "test degrade")
	// Existing readers observe EOF (after any already-buffered prefix).
	got, err := readExactEOF(t, media.Body)
	if err != nil {
		t.Fatalf("degraded media read: %v", err)
	}
	_ = got
	media.Body.Close()

	if _, err := h.OpenMedia(14, nil); !errors.Is(err, ErrNotRecording) {
		t.Fatalf("OpenMedia after degrade err=%v want ErrNotRecording", err)
	}
	if _, err := h.Info(14, nil); !errors.Is(err, ErrNotRecording) {
		t.Fatalf("Info after degrade err=%v want ErrNotRecording", err)
	}
	// Recording keeps flowing: Process returns the original bytes and no error.
	extra := flvKeyTag(1_000, 'L')
	out, err := pipe.Process(context.Background(), extra)
	if err != nil || !bytes.Equal(out, extra) {
		t.Fatalf("Process after degrade out=%d err=%v", len(out), err)
	}
}

func TestOverflowQueueDegradesRecordingUnaffected(t *testing.T) {
	h := newTestService(t)
	h.historyQueueBytes = 8
	pipe := mustTap(t, h, 15, "a.flv", ".flv", false)
	chunk := flvKeyTag(0, 'K')
	if len(chunk) <= 8 {
		t.Fatal("test chunk must exceed the queue byte budget")
	}
	out, err := pipe.Process(context.Background(), chunk)
	if err != nil {
		t.Fatalf("Process must not fail recording: %v", err)
	}
	if !bytes.Equal(out, chunk) {
		t.Fatal("Process must return the original chunk")
	}
	if _, err := h.Info(15, nil); !errors.Is(err, ErrNotRecording) {
		t.Fatalf("Info after overflow degrade err=%v want ErrNotRecording", err)
	}
	// A second chunk after degradation is dropped without panicking and still
	// leaves the recording pipeline unaffected.
	if out, err := pipe.Process(context.Background(), chunk); err != nil || !bytes.Equal(out, chunk) {
		t.Fatalf("second Process after degrade err=%v", err)
	}
}

func TestUnknownFormatReturnsUnsupportedFormat(t *testing.T) {
	h := newTestService(t)
	mustTap(t, h, 16, "a.mp4", ".mp4", false)
	if _, err := h.OpenMedia(16, nil); !errors.Is(err, ErrUnsupportedFormat) {
		t.Fatalf("OpenMedia err=%v want ErrUnsupportedFormat", err)
	}
	if _, err := h.Info(16, nil); !errors.Is(err, ErrUnsupportedFormat) {
		t.Fatalf("Info err=%v want ErrUnsupportedFormat", err)
	}
}

// openWriterTapPipe builds the test pipeline used by most preview tests: a
// real buffered writer over a temp file with a shared tail window, followed by
// the preview tap. Bytes stay in the tail window (the writer buffer is larger
// than the synthetic streams) unless a test passes writer options that flush
// them to the file.
func openWriterTapPipe(t *testing.T, h *Service, roomID int, path, ext string, audioOnly bool, tail *tailwindow.Window, writerOpts ...processors.BufferedStreamWriterOptions) *pipeline.Pipe[[]byte] {
	t.Helper()
	if !filepath.IsAbs(path) {
		path = filepath.Join(t.TempDir(), path)
	}
	if tail == nil {
		tail = tailwindow.New(tailwindow.DefaultMaxBytes)
	}
	opts := []processors.BufferedStreamWriterOptions{
		processors.WithTail(tail),
		processors.WithBufferSize(64 * 1024),
		processors.WithSkipSmallFlushThreshold(0),
		processors.WithFlushPeriod(time.Hour),
		processors.WithSyncPeriod(0),
		processors.WithColdCacheReleasePeriod(0),
		processors.WithDropFilePageCache(false),
		processors.WithSequentialWrite(false),
	}
	opts = append(opts, writerOpts...)
	pipe := pipeline.New(processors.NewBufferedStreamWriter(path, opts...))
	pipe.AddProcessors(h.Tap(roomID, path, ext, audioOnly, tail))
	if err := pipe.Open(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pipe.Close)
	return pipe
}

func mustTap(t *testing.T, h *Service, roomID int, path, ext string, audioOnly bool) *pipeline.Pipe[[]byte] {
	t.Helper()
	return openWriterTapPipe(t, h, roomID, path, ext, audioOnly, nil)
}

// captureProcessor records the exact stream bytes that entered the writer
// (after any format-specific preprocessing) so tests can verify what the
// preview source must reproduce from the file and tail window.
type captureProcessor struct {
	mu  sync.Mutex
	buf []byte
}

func (c *captureProcessor) Open(context.Context, logger.Logger) error { return nil }

func (c *captureProcessor) Process(_ context.Context, _ logger.Logger, data []byte) ([]byte, error) {
	c.mu.Lock()
	c.buf = append(c.buf, data...)
	c.mu.Unlock()
	return data, nil
}

func (c *captureProcessor) Close() error { return nil }

func (c *captureProcessor) bytes() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]byte(nil), c.buf...)
}

var (
	previewConfigOnce sync.Once
	previewConfigApp  *fx.App
)

// ensurePreviewConfig boots config.ReadOnly once with writer settings that let
// fixture-sized streams reach the recording file while the segment is live: a
// 32 KiB writer buffer and a 1 KiB deferred-file threshold.
func ensurePreviewConfig(t *testing.T) {
	t.Helper()
	previewConfigOnce.Do(func() {
		dir := t.TempDir()
		_ = os.Setenv("OUTPUT_DIR", filepath.Join(dir, "records"))
		_ = os.Setenv("DATABASE_DIR", filepath.Join(dir, "database"))
		_ = os.Setenv("SECRET_DIR", filepath.Join(dir, "secrets"))
		_ = os.Setenv("LIVE_STREAM_WRITER_BUFFER_SIZE", "32768")
		_ = os.Setenv("SKIP_SMALL_FLUSH", "true")
		_ = os.Setenv("SKIP_SMALL_FLUSH_THRESHOLD", "1024")
		_ = os.Setenv("LIVE_STREAM_WRITER_FLUSH_PERIOD_SECS", "1")
		_ = os.Setenv("LIVE_STREAM_WRITER_SYNC_PERIOD_SECS", "0")
		_ = os.Setenv("LIVE_STREAM_WRITER_COLD_CACHE_RELEASE_SECS", "0")
		_ = os.Setenv("DROP_FILE_PAGE_CACHE", "false")
		_ = os.Setenv("SEQUENTIAL_WRITE", "false")
		app := fx.New(config.Module, fx.NopLogger, fx.Invoke(func(*config.Config) {}))
		if err := app.Start(context.Background()); err != nil {
			panic(err)
		}
		previewConfigApp = app
	})
}

// openStrategyTapPipe builds the real record_strategies pipeline (writer with
// the shared tail window) and appends the preview tap, optionally inserting a
// byte-capture processor between the writer and the tap.
func openStrategyTapPipe(t *testing.T, h *Service, roomID int, outputPath, format string, audioOnly, writeMetadata bool, capture *captureProcessor, tailMaxBytes int64) (*pipeline.Pipe[[]byte], *tailwindow.Window, rs.RecordStrategy) {
	t.Helper()
	ensurePreviewConfig(t)
	var strategy rs.RecordStrategy
	switch format {
	case "flv":
		strategy = rs.NewFlvStrategy(10000)
	case "ts":
		strategy = rs.NewHlsTsStrategy(10000)
	case "fmp4":
		strategy = rs.NewHlsFmp4Strategy(10000)
	default:
		t.Fatalf("unsupported format %q", format)
	}
	if tailMaxBytes <= 0 {
		tailMaxBytes = tailwindow.DefaultMaxBytes
	}
	tail := tailwindow.New(tailMaxBytes)
	pipe, err := strategy.BuildPipeline(context.Background(), outputPath, &rs.RotationState{Data: map[string][]byte{}}, rs.PipelineHooks{
		Tail:          tail,
		WriteMetadata: writeMetadata,
	})
	if err != nil {
		_ = strategy.Close()
		t.Fatal(err)
	}
	if capture != nil {
		pipe.AddProcessors(pipeline.NewProcessorInfo("test-capture", capture))
	}
	pipe.AddProcessors(h.Tap(roomID, outputPath, strategy.FileExtension(), audioOnly, tail))
	if err := pipe.Open(context.Background()); err != nil {
		_ = strategy.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pipe.Close()
		_ = strategy.Close()
	})
	return pipe, tail, strategy
}

// waitForFileStreamEnd waits until the recording file contains at least want
// stream bytes (mapped through any inserted FLV metadata tag).
func waitForFileStreamEnd(t *testing.T, path string, tail *tailwindow.Window, want int64) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	var got int64 = -1
	for {
		if st, err := os.Stat(path); err == nil {
			got = tail.StreamOnDisk(st.Size())
		}
		if got >= want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("recording file stream end=%d want >= %d", got, want)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func waitForTailPruned(t *testing.T, tail *tailwindow.Window, offset int64) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !tail.Pruned(offset) {
		if time.Now().After(deadline) {
			t.Fatalf("tail window never evicted stream offset %d (base=%d head=%d)", offset, tail.Base(), tail.Head())
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func mustProcess(t *testing.T, pipe *pipeline.Pipe[[]byte], data []byte) {
	t.Helper()
	if _, err := pipe.Process(context.Background(), data); err != nil {
		t.Fatal(err)
	}
}

func fixturePath(t *testing.T, parts ...string) string {
	t.Helper()
	args := append([]string{"..", "..", "..", "testdata"}, parts...)
	p := filepath.Join(args...)
	if _, err := os.Stat(p); err != nil {
		t.Skipf("fixture %s not available: %v", p, err)
	}
	return p
}

func readFixture(t *testing.T, parts ...string) []byte {
	t.Helper()
	data, err := os.ReadFile(fixturePath(t, parts...))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	return data
}

func feedInChunks(t *testing.T, pipe *pipeline.Pipe[[]byte], data []byte, chunk int) {
	t.Helper()
	for off := 0; off < len(data); off += chunk {
		end := off + chunk
		if end > len(data) {
			end = len(data)
		}
		mustProcess(t, pipe, data[off:end])
	}
}

func TestFixtureEndToEndFLVSeekAndInfo(t *testing.T) {
	data := readFixture(t, "flv", "base", "clean.flv")
	h := newTestService(t)
	path := filepath.Join(t.TempDir(), "rec.flv")
	capture := &captureProcessor{}
	pipe, tail, _ := openStrategyTapPipe(t, h, 20, path, "flv", false, true, capture, 256<<10)
	feedInChunks(t, pipe, data, 32*1024)
	stream := capture.bytes()
	if int64(len(stream)) != tail.Head() {
		t.Fatalf("captured stream=%d bytes, tail head=%d", len(stream), tail.Head())
	}
	waitForIndexed(t, h, 20, int64(len(stream)))
	waitForKeyframe(t, h, 20)

	info, err := h.Info(20, nil)
	if err != nil {
		t.Fatal(err)
	}
	if info.Format != "flv" || info.AudioOnly {
		t.Fatalf("info=%+v", info)
	}
	if info.EdgeSec <= info.StartSec {
		t.Fatalf("edge %v must exceed start %v", info.EdgeSec, info.StartSec)
	}
	seg := historyOf(t, h, 20)
	kfs := seg.idx.Keyframes()
	if len(kfs) < 2 {
		t.Fatalf("clean.flv fixture exposed %d keyframes, want >= 2", len(kfs))
	}
	target := kfs[len(kfs)/2]
	// Force the historical branch: the keyframe bytes must be on disk and
	// already evicted from the bounded tail window.
	waitForFileStreamEnd(t, path, tail, target.Offset+1)
	waitForTailPruned(t, tail, target.Offset)
	from := target.Sec
	resolved, err := h.Info(20, &from)
	if err != nil {
		t.Fatal(err)
	}
	if resolved.ResolvedStartSec == nil || math.Abs(*resolved.ResolvedStartSec-target.Sec) > 1e-6 {
		t.Fatalf("resolvedStartSec=%v want %v", resolved.ResolvedStartSec, target.Sec)
	}
	media, err := h.OpenMedia(20, &from)
	if err != nil {
		t.Fatal(err)
	}
	defer media.Body.Close()
	if media.Format != "flv" || media.MIME != "video/x-flv" {
		t.Fatalf("media format=%q mime=%q", media.Format, media.MIME)
	}
	if math.Abs(media.StartSec-target.Sec) > 1e-6 {
		t.Fatalf("StartSec=%v want %v", media.StartSec, target.Sec)
	}
	boot := seg.idx.Bootstrap(target.Offset)
	wantLen := len(boot) + int(tail.Head()-target.Offset)
	got := readExact(t, media.Body, wantLen)
	if !bytes.HasPrefix(got, boot) {
		t.Fatal("FLV fixture preview missing bootstrap prefix")
	}
	tags := flvTestTags(t, got)
	var firstMedia *flvTestTagView
	for i := range tags {
		if tags[i].typ == flv.TagTypeVideo {
			_, isHeader, isKey := flv.ClassifyVideoTag(tags[i].data)
			if isHeader {
				continue
			}
			firstMedia = &tags[i]
			if !isKey {
				t.Fatalf("first video tag after seek is not a keyframe")
			}
			break
		}
	}
	if firstMedia == nil {
		t.Fatal("no video media tag after seek")
	}
	if firstMedia.ts != 0 {
		t.Fatalf("first media tag ts=%d want 0", firstMedia.ts)
	}

	// WriteMetadata inserted a fixed-size onMetaData tag right after the
	// 13-byte FLV header; stream offsets map past it and preview never emits it.
	if tail.FileOffset(13)-13 <= 0 {
		t.Fatal("FLV metadata tag insertion not published by the writer")
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	hdr := make([]byte, 13)
	if _, err := f.ReadAt(hdr, 0); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(hdr, stream[:13]) {
		t.Fatal("recording file header does not match stream header")
	}
	tagType := make([]byte, 1)
	if _, err := f.ReadAt(tagType, 13); err != nil {
		t.Fatal(err)
	}
	if tagType[0] != flv.TagTypeScript {
		t.Fatalf("file byte at offset 13 type=%d want script tag", tagType[0])
	}
	if stream[13] == flv.TagTypeScript {
		t.Fatal("captured writer stream unexpectedly still contains the source metadata tag")
	}
	st, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	streamOnDisk := tail.StreamOnDisk(st.Size())
	if streamOnDisk <= 13 {
		t.Fatalf("recording file stream end=%d, want > 13", streamOnDisk)
	}
	n := int(streamOnDisk - 13)
	if n > len(stream)-13 {
		n = len(stream) - 13
	}
	disk := make([]byte, n)
	if _, err := f.ReadAt(disk, tail.FileOffset(13)); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(disk, stream[13:13+n]) {
		t.Fatal("stream-to-file offset mapping across the inserted metadata tag mismatch")
	}
}

func TestFixtureEndToEndTSSeekAndInfo(t *testing.T) {
	seg0 := readFixture(t, "hls", "ts", "seg000.ts")
	seg1 := readFixture(t, "hls", "ts", "seg001.ts")
	data := mustJoin(seg0, seg1)
	h := newTestService(t)
	path := filepath.Join(t.TempDir(), "rec.ts")
	capture := &captureProcessor{}
	pipe, tail, _ := openStrategyTapPipe(t, h, 21, path, "ts", false, false, capture, 64<<10)
	feedInChunks(t, pipe, data, 32*1024)
	stream := capture.bytes()
	waitForIndexed(t, h, 21, int64(len(stream)))
	waitForKeyframe(t, h, 21)

	info, err := h.Info(21, nil)
	if err != nil {
		t.Fatal(err)
	}
	if info.Format != "ts" || info.AudioOnly {
		t.Fatalf("info=%+v", info)
	}
	if info.EdgeSec <= info.StartSec {
		t.Fatalf("edge %v must exceed start %v", info.EdgeSec, info.StartSec)
	}
	seg := historyOf(t, h, 21)
	kfs := seg.idx.Keyframes()
	if len(kfs) < 2 {
		t.Fatalf("ts fixtures exposed %d keyframes, want >= 2", len(kfs))
	}
	target := kfs[1]
	waitForFileStreamEnd(t, path, tail, target.Offset+1)
	waitForTailPruned(t, tail, target.Offset)
	from := target.Sec
	resolved, err := h.Info(21, &from)
	if err != nil {
		t.Fatal(err)
	}
	if resolved.ResolvedStartSec == nil || math.Abs(*resolved.ResolvedStartSec-target.Sec) > 1e-6 {
		t.Fatalf("resolvedStartSec=%v want %v", resolved.ResolvedStartSec, target.Sec)
	}
	media, err := h.OpenMedia(21, &from)
	if err != nil {
		t.Fatal(err)
	}
	defer media.Body.Close()
	if media.Format != "ts" || media.MIME != "video/mp2t" {
		t.Fatalf("media format=%q mime=%q", media.Format, media.MIME)
	}
	boot := seg.idx.Bootstrap(target.Offset)
	if len(boot) == 0 {
		t.Fatal("missing TS bootstrap PAT/PMT")
	}
	got := readExact(t, media.Body, len(boot)+int(tail.Head()-target.Offset))
	if !bytes.HasPrefix(got, boot) {
		t.Fatal("TS fixture preview missing PAT/PMT bootstrap")
	}
	pesBytes := got[len(boot):]
	views := tsTestParsePESPackets(t, pesBytes)
	if len(views) == 0 || !views[0].hasPTS || views[0].pts != 0 {
		t.Fatalf("first PES after TS seek not rebased to 0: %+v", views)
	}
}

func TestFixtureEndToEndFMP4SeekAndInfo(t *testing.T) {
	init := readFixture(t, "hls", "fmp4", "init.mp4")
	seg0 := readFixture(t, "hls", "fmp4", "seg000.m4s")
	seg1 := readFixture(t, "hls", "fmp4", "seg001.m4s")
	h := newTestService(t)
	path := filepath.Join(t.TempDir(), "rec.fmp4")
	capture := &captureProcessor{}
	pipe, tail, _ := openStrategyTapPipe(t, h, 22, path, "fmp4", false, false, capture, 64<<10)
	// The HLS fMP4 pipeline expects complete boxes per Process call; feed the
	// playlist's init and media segments as separate chunks.
	for _, seg := range [][]byte{init, seg0, seg1} {
		mustProcess(t, pipe, seg)
	}
	stream := capture.bytes()
	waitForIndexed(t, h, 22, int64(len(stream)))
	waitForKeyframe(t, h, 22)

	info, err := h.Info(22, nil)
	if err != nil {
		t.Fatal(err)
	}
	if info.Format != "fmp4" || info.AudioOnly {
		t.Fatalf("info=%+v", info)
	}
	if info.EdgeSec <= info.StartSec {
		t.Fatalf("edge %v must exceed start %v", info.EdgeSec, info.StartSec)
	}
	seg := historyOf(t, h, 22)
	kfs := seg.idx.Keyframes()
	if len(kfs) < 2 {
		t.Fatalf("fmp4 fixtures exposed %d keyframes, want >= 2", len(kfs))
	}
	target := kfs[1]
	waitForFileStreamEnd(t, path, tail, target.Offset+1)
	waitForTailPruned(t, tail, target.Offset)
	from := target.Sec
	resolved, err := h.Info(22, &from)
	if err != nil {
		t.Fatal(err)
	}
	if resolved.ResolvedStartSec == nil || math.Abs(*resolved.ResolvedStartSec-target.Sec) > 1e-6 {
		t.Fatalf("resolvedStartSec=%v want %v", resolved.ResolvedStartSec, target.Sec)
	}
	media, err := h.OpenMedia(22, &from)
	if err != nil {
		t.Fatal(err)
	}
	defer media.Body.Close()
	if media.Format != "fmp4" || media.MIME != "video/mp4" {
		t.Fatalf("media format=%q mime=%q", media.Format, media.MIME)
	}
	boot := seg.idx.Bootstrap(target.Offset)
	if !bytes.Equal(boot, init) {
		t.Fatalf("fMP4 bootstrap is not the init segment (%d bytes vs %d)", len(boot), len(init))
	}
	got := readExact(t, media.Body, len(boot)+int(tail.Head()-target.Offset))
	if !bytes.HasPrefix(got, init) {
		t.Fatal("fMP4 preview missing init segment")
	}
	rest := got[len(boot):]
	if len(rest) < 8 || string(rest[4:8]) != "moof" {
		t.Fatalf("fMP4 preview does not start at a moof box: %q", rest[:min(8, len(rest))])
	}
}
