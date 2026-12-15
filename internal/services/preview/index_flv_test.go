package preview

import (
	"bytes"
	"io"
	"math"
	"testing"

	"github.com/bilirec/bilirec/pkg/flv"
)

type flvTestTagView struct {
	typ  byte
	ts   uint32
	data []byte
}

func flvTestTags(t *testing.T, buf []byte) []flvTestTagView {
	t.Helper()
	if len(buf) >= flv.FlvHeaderSize+flv.PrevTagSizeBytes && string(buf[:3]) == "FLV" {
		buf = buf[flv.FlvHeaderSize+flv.PrevTagSizeBytes:]
	}
	var out []flvTestTagView
	for len(buf) > 0 {
		tag, rest, ok, skip := flv.NextTag(buf)
		if skip {
			t.Fatalf("test stream contains invalid tag bytes")
		}
		if !ok {
			t.Fatalf("test stream contains incomplete tag")
		}
		out = append(out, flvTestTagView{
			typ:  tag[0],
			ts:   flv.TagTimestamp(tag),
			data: append([]byte(nil), flv.TagData(tag)...),
		})
		buf = rest
	}
	return out
}

func flvTestTag(tagType byte, ts uint32, data []byte) []byte {
	tag := flv.NewTagBytes(tagType, data)
	flv.SetTagTimestamp(tag, ts)
	return tag
}

func flvTestStreamWithHeader(tags ...[]byte) ([]byte, []int64) {
	out := flv.NewFileHeaderBytes()
	offs := make([]int64, len(tags))
	for i, tag := range tags {
		offs[i] = int64(len(out))
		out = append(out, tag...)
	}
	return out, offs
}

var (
	flvTestVideoSeq1 = flvTestTag(flv.TagTypeVideo, 0, []byte{0x17, 0x00, 0x00, 0x00, 0x00, 0x01})
	flvTestVideoSeq2 = flvTestTag(flv.TagTypeVideo, 0, []byte{0x17, 0x00, 0x00, 0x00, 0x00, 0x02, 0x03})
)

func TestFLVIndexKeyframesAndTimeline(t *testing.T) {
	audioSeq := flvTestTag(flv.TagTypeAudio, 0, []byte{0xAF, 0x00, 0x12, 0x10})
	audioRaw := flvTestTag(flv.TagTypeAudio, 100, []byte{0xAF, 0x01, 0x00, 0x00, 'A'})
	// Distinct video key tags by content are not needed; timestamps differ.
	key1 := flvTestTag(flv.TagTypeVideo, 200, []byte{0x17, 0x01, 0x00, 0x00, 0x00, 'K'})
	inter := flvTestTag(flv.TagTypeVideo, 400, []byte{0x27, 0x01, 0x00, 0x00, 0x00, 'I'})
	key2 := flvTestTag(flv.TagTypeVideo, 500, []byte{0x17, 0x01, 0x00, 0x00, 0x00, 'L'})
	audioRaw2 := flvTestTag(flv.TagTypeAudio, 100, []byte{0xAF, 0x01, 0x00, 0x00, 'B'})
	audioRaw3 := flvTestTag(flv.TagTypeAudio, 600, []byte{0xAF, 0x01, 0x00, 0x00, 'C'})
	script := flvTestTag(flv.TagTypeScript, 999, []byte{0x02, 0x00, 0x0A, 'o', 'n', 'M', 'e', 't', 'a', 'D', 'a', 't', 'a'})

	stream, offs := flvTestStreamWithHeader(
		script,
		flvTestVideoSeq1,
		audioSeq,
		audioRaw,  // ts 100: first media unit
		key1,      // ts 200 -> media 0.1
		audioRaw2, // ts 100 (audio continues)
		inter,     // ts 400
		key2,      // ts 500 -> media 0.4
		audioRaw3, // ts 600
	)
	idx := NewIndex(FormatFLV, IndexOptions{OriginSec: 1.5})
	idx.Feed(stream)

	kfs := idx.Keyframes()
	if len(kfs) != 2 {
		t.Fatalf("keyframes=%+v want 2", kfs)
	}
	if math.Abs(kfs[0].Sec-1.6) > 1e-9 || kfs[0].Offset != offs[4] {
		t.Fatalf("keyframe0=%+v want sec=1.6 offset=%d", kfs[0], offs[4])
	}
	if math.Abs(kfs[1].Sec-1.9) > 1e-9 || kfs[1].Offset != offs[7] {
		t.Fatalf("keyframe1=%+v want sec=1.9 offset=%d", kfs[1], offs[7])
	}
	if start, ok := idx.StartSec(); !ok || math.Abs(start-1.6) > 1e-9 {
		t.Fatalf("StartSec=%v ok=%v", start, ok)
	}
	if edge := idx.EdgeSec(); math.Abs(edge-2.0) > 1e-9 {
		t.Fatalf("EdgeSec=%v want 2.0", edge)
	}

	resolveCases := []struct {
		from float64
		want int64
	}{
		{0, offs[4]},
		{1.0, offs[4]},
		{1.6, offs[4]},
		{1.7, offs[4]},
		{1.9, offs[7]},
		{1.95, offs[7]},
		{10, offs[7]},
	}
	for _, tc := range resolveCases {
		got, ok := idx.Resolve(tc.from)
		if !ok || got.Offset != tc.want {
			t.Fatalf("Resolve(%v)=%+v ok=%v want offset=%d", tc.from, got, ok, tc.want)
		}
	}

	// Bootstrap: FLV preamble + latest video/audio sequence header at or before
	// the keyframe, both zeroed.
	boot := idx.Bootstrap(offs[4])
	if !bytes.HasPrefix(boot, flv.NewFileHeaderBytes()) {
		t.Fatal("bootstrap missing FLV file header")
	}
	tags := flvTestTags(t, boot)
	if len(tags) != 2 {
		t.Fatalf("bootstrap tags=%d want 2", len(tags))
	}
	if tags[0].typ != flv.TagTypeVideo || tags[0].ts != 0 || !bytes.Equal(tags[0].data, flv.TagData(flvTestVideoSeq1)) {
		t.Fatalf("bootstrap video seq=%+v", tags[0])
	}
	if tags[1].typ != flv.TagTypeAudio || tags[1].ts != 0 || !bytes.Equal(tags[1].data, flv.TagData(audioSeq)) {
		t.Fatalf("bootstrap audio seq=%+v", tags[1])
	}
}

func TestFLVIndexAudioOnlyOption(t *testing.T) {
	audioSeq := flvTestTag(flv.TagTypeAudio, 0, []byte{0xAF, 0x00, 0x12, 0x10})
	f1 := flvTestTag(flv.TagTypeAudio, 0, []byte{0xAF, 0x01, 0x11, 0x22})
	f2 := flvTestTag(flv.TagTypeAudio, 40, []byte{0xAF, 0x01, 0x11, 0x23})
	f3 := flvTestTag(flv.TagTypeAudio, 80, []byte{0xAF, 0x01, 0x11, 0x24})
	stream, offs := flvTestStreamWithHeader(audioSeq, f1, f2, f3)
	idx := NewIndex(FormatFLV, IndexOptions{OriginSec: 2, AudioOnly: true})
	idx.Feed(stream)
	kfs := idx.Keyframes()
	if len(kfs) != 3 {
		t.Fatalf("audio-only keyframes=%+v want 3", kfs)
	}
	wantSec := []float64{2, 2.04, 2.08}
	for i, k := range kfs {
		if math.Abs(k.Sec-wantSec[i]) > 1e-9 || k.Offset != offs[1+i] {
			t.Fatalf("keyframe[%d]=%+v want sec=%v offset=%d", i, k, wantSec[i], offs[1+i])
		}
	}
	if edge := idx.EdgeSec(); math.Abs(edge-2.08) > 1e-9 {
		t.Fatalf("EdgeSec=%v want 2.08", edge)
	}
	boot := idx.Bootstrap(offs[1])
	if !bytes.HasPrefix(boot, flv.NewFileHeaderBytesWithFlags(flv.TypeFlagAudio)) {
		t.Fatal("audio-only bootstrap must use audio-only FLV header")
	}
	tags := flvTestTags(t, boot)
	if len(tags) != 1 || tags[0].typ != flv.TagTypeAudio || tags[0].ts != 0 || !bytes.Equal(tags[0].data, flv.TagData(audioSeq)) {
		t.Fatalf("audio-only bootstrap tags=%+v", tags)
	}
}

func TestFLVIndexProvisionalAudioHiddenUntilVideoOrConfirmed(t *testing.T) {
	t.Run("audio keyframes hidden then discarded when video appears", func(t *testing.T) {
		audioSeq := flvTestTag(flv.TagTypeAudio, 0, []byte{0xAF, 0x00, 0x12, 0x10})
		a0 := flvTestTag(flv.TagTypeAudio, 0, []byte{0xAF, 0x01, 'a'})
		a1 := flvTestTag(flv.TagTypeAudio, 40, []byte{0xAF, 0x01, 'b'})
		authPrefix, _ := flvTestStreamWithHeader(audioSeq, a0, a1)
		videoSeq := flvTestTag(flv.TagTypeVideo, 100, []byte{0x17, 0x00, 0x00, 0x00, 0x00, 0x01})
		vkey := flvTestTag(flv.TagTypeVideo, 100, []byte{0x17, 0x01, 0x00, 0x00, 0x00, 'K'})
		vinter := flvTestTag(flv.TagTypeVideo, 200, []byte{0x27, 0x01, 0x00, 0x00, 0x00, 'I'})
		rest := bytes.Join([][]byte{videoSeq, vkey, vinter}, nil)
		vkeyOff := int64(len(authPrefix) + len(videoSeq))

		idx := NewIndex(FormatFLV, IndexOptions{OriginSec: 1})
		idx.Feed(authPrefix)
		if kfs := idx.Keyframes(); len(kfs) != 0 {
			t.Fatalf("provisional audio keyframes visible before video: %+v", kfs)
		}
		if _, ok := idx.StartSec(); ok {
			t.Fatal("StartSec must be unavailable while only provisional audio keyframes exist")
		}
		if _, ok := idx.Resolve(1); ok {
			t.Fatal("Resolve must fail while only provisional audio keyframes exist")
		}
		if !idx.HasMedia() {
			t.Fatal("audio media units should still mark HasMedia")
		}
		if edge := idx.EdgeSec(); math.Abs(edge-1.04) > 1e-9 {
			t.Fatalf("EdgeSec=%v want 1.04 (audio media still advances edge)", edge)
		}
		idx.Feed(rest)
		kfs := idx.Keyframes()
		if len(kfs) != 1 {
			t.Fatalf("keyframes=%+v want only the video keyframe", kfs)
		}
		if kfs[0].Offset != vkeyOff || math.Abs(kfs[0].Sec-1.1) > 1e-9 {
			t.Fatalf("keyframe=%+v want offset=%d sec=1.1", kfs[0], vkeyOff)
		}
		if edge := idx.EdgeSec(); math.Abs(edge-1.2) > 1e-9 {
			t.Fatalf("EdgeSec=%v want 1.2", edge)
		}
		boot := idx.Bootstrap(vkeyOff)
		if !bytes.HasPrefix(boot, flv.NewFileHeaderBytes()) {
			t.Fatal("video bootstrap must use audio+video FLV header")
		}
	})

	t.Run("audio-only confirmed after five seconds of audio media", func(t *testing.T) {
		audioSeq := flvTestTag(flv.TagTypeAudio, 0, []byte{0xAF, 0x00, 0x12, 0x10})
		var frames [][]byte
		for _, ts := range []uint32{0, 1000, 2000, 3000, 4000, 5000, 5040} {
			frames = append(frames, flvTestTag(flv.TagTypeAudio, ts, []byte{0xAF, 0x01, byte(ts >> 8), byte(ts)}))
		}
		prefixTags := append([][]byte{audioSeq}, frames[:5]...) // through ts 4000 (< 5s)
		prefix, _ := flvTestStreamWithHeader(prefixTags...)
		confirmTag := frames[5] // ts 5000: media time 5.0s since first audio unit
		afterTag := frames[6]   // ts 5040: immediate once confirmed
		confirmOff := int64(len(prefix))
		rest := append(append([]byte(nil), confirmTag...), afterTag...)

		idx := NewIndex(FormatFLV, IndexOptions{OriginSec: 2})
		idx.Feed(prefix)
		if kfs := idx.Keyframes(); len(kfs) != 0 {
			t.Fatalf("audio keyframes visible before 5s confirmation: %+v", kfs)
		}
		if edge := idx.EdgeSec(); math.Abs(edge-6.0) > 1e-9 {
			t.Fatalf("EdgeSec before confirmation=%v want 6.0", edge)
		}
		idx.Feed(rest)
		kfs := idx.Keyframes()
		if len(kfs) != 7 {
			t.Fatalf("keyframes=%+v want 7 after confirmation", kfs)
		}
		wantSec := []float64{2, 3, 4, 5, 6, 7, 7.04}
		for i, k := range kfs {
			if math.Abs(k.Sec-wantSec[i]) > 1e-9 {
				t.Fatalf("keyframe[%d]=%+v want sec=%v", i, k, wantSec[i])
			}
		}
		if kfs[0].Offset != int64(13+len(audioSeq)) {
			t.Fatalf("first committed keyframe offset=%d want %d", kfs[0].Offset, 13+len(audioSeq))
		}
		wantConfirmOff := 13 + len(audioSeq) + (len(frames[0]) * 5)
		if int64(wantConfirmOff) != confirmOff {
			t.Fatalf("test offset sanity: %d != %d", wantConfirmOff, confirmOff)
		}
		if kfs[5].Offset != confirmOff {
			t.Fatalf("confirmation keyframe offset=%d want %d", kfs[5].Offset, confirmOff)
		}
		if edge := idx.EdgeSec(); math.Abs(edge-7.04) > 1e-9 {
			t.Fatalf("EdgeSec after confirmation=%v want 7.04", edge)
		}
		// Once confirmed, the bootstrap switches to the audio-only FLV header.
		boot := idx.Bootstrap(kfs[0].Offset)
		if !bytes.HasPrefix(boot, flv.NewFileHeaderBytesWithFlags(flv.TypeFlagAudio)) {
			t.Fatal("confirmed audio-only bootstrap must use audio-only FLV header")
		}

		// With the AudioOnly option the same frames are visible immediately.
		immediate := NewIndex(FormatFLV, IndexOptions{OriginSec: 2, AudioOnly: true})
		immediate.Feed(prefix)
		if got := immediate.Keyframes(); len(got) != 5 {
			t.Fatalf("AudioOnly immediate keyframes=%+v want 5", got)
		}
	})
}

func TestFLVIndexAudioCandidatesDroppedWhenVideoAppears(t *testing.T) {
	audioSeq := flvTestTag(flv.TagTypeAudio, 0, []byte{0xAF, 0x00, 0x12, 0x10})
	a1 := flvTestTag(flv.TagTypeAudio, 0, []byte{0xAF, 0x01, 'a'})
	a2 := flvTestTag(flv.TagTypeAudio, 40, []byte{0xAF, 0x01, 'b'})
	videoSeq := flvTestTag(flv.TagTypeVideo, 100, []byte{0x17, 0x00, 0x00, 0x00, 0x00, 0x01})
	vkey := flvTestTag(flv.TagTypeVideo, 100, []byte{0x17, 0x01, 0x00, 0x00, 0x00, 'K'})
	vinter := flvTestTag(flv.TagTypeVideo, 200, []byte{0x27, 0x01, 0x00, 0x00, 0x00, 'I'})
	stream, offs := flvTestStreamWithHeader(audioSeq, a1, a2, videoSeq, vkey, vinter)
	idx := NewIndex(FormatFLV, IndexOptions{})
	idx.Feed(stream)
	kfs := idx.Keyframes()
	if len(kfs) != 1 {
		t.Fatalf("keyframes=%+v want only the video keyframe", kfs)
	}
	if kfs[0].Offset != offs[4] || math.Abs(kfs[0].Sec-0.1) > 1e-9 {
		t.Fatalf("keyframe=%+v want offset=%d sec=0.1", kfs[0], offs[4])
	}
	if edge := idx.EdgeSec(); math.Abs(edge-0.2) > 1e-9 {
		t.Fatalf("EdgeSec=%v want 0.2", edge)
	}
	boot := idx.Bootstrap(offs[4])
	if !bytes.HasPrefix(boot, flv.NewFileHeaderBytes()) {
		t.Fatal("video bootstrap must use audio+video FLV header")
	}
	tags := flvTestTags(t, boot)
	if len(tags) != 2 || tags[0].typ != flv.TagTypeVideo || tags[1].typ != flv.TagTypeAudio {
		t.Fatalf("bootstrap tags=%+v want video then audio sequence headers", tags)
	}
}

func TestFLVIndexBootstrapPicksLatestSequenceHeaderBeforeStart(t *testing.T) {
	audioSeq1 := flvTestTag(flv.TagTypeAudio, 0, []byte{0xAF, 0x00, 0x12, 0x10})
	audioSeq2 := flvTestTag(flv.TagTypeAudio, 0, []byte{0xAF, 0x00, 0x12, 0x11})
	key1 := flvTestTag(flv.TagTypeVideo, 0, []byte{0x17, 0x01, 0x00, 0x00, 0x00, '1'})
	key2 := flvTestTag(flv.TagTypeVideo, 2000, []byte{0x17, 0x01, 0x00, 0x00, 0x00, '2'})
	stream, offs := flvTestStreamWithHeader(
		flvTestVideoSeq1, audioSeq1, key1,
		flvTestVideoSeq2, audioSeq2, key2,
	)
	idx := NewIndex(FormatFLV, IndexOptions{})
	idx.Feed(stream)
	kfs := idx.Keyframes()
	if len(kfs) != 2 || math.Abs(kfs[1].Sec-2.0) > 1e-9 {
		t.Fatalf("keyframes=%+v", kfs)
	}
	if kfs[0].Offset != offs[2] || kfs[1].Offset != offs[5] {
		t.Fatalf("keyframe offsets=%d,%d want %d,%d", kfs[0].Offset, kfs[1].Offset, offs[2], offs[5])
	}

	boot1 := flvTestTags(t, idx.Bootstrap(offs[2]))
	if len(boot1) != 2 {
		t.Fatalf("bootstrap1 tags=%d want 2", len(boot1))
	}
	if !bytes.Equal(boot1[0].data, flv.TagData(flvTestVideoSeq1)) || !bytes.Equal(boot1[1].data, flv.TagData(audioSeq1)) {
		t.Fatalf("bootstrap1 used wrong sequence headers: %+v", boot1)
	}
	for _, tag := range boot1 {
		if tag.ts != 0 {
			t.Fatalf("bootstrap1 tag ts=%d want 0", tag.ts)
		}
	}

	boot2 := flvTestTags(t, idx.Bootstrap(offs[5]))
	if len(boot2) != 2 {
		t.Fatalf("bootstrap2 tags=%d want 2", len(boot2))
	}
	if !bytes.Equal(boot2[0].data, flv.TagData(flvTestVideoSeq2)) || !bytes.Equal(boot2[1].data, flv.TagData(audioSeq2)) {
		t.Fatalf("bootstrap2 used wrong sequence headers: %+v", boot2)
	}
	for _, tag := range boot2 {
		if tag.ts != 0 {
			t.Fatalf("bootstrap2 tag ts=%d want 0", tag.ts)
		}
	}
}

func TestFLVIndexChunkBoundariesAndNoHeader(t *testing.T) {
	build := func(withHeader bool) ([]byte, []int64) {
		audioSeq := flvTestTag(flv.TagTypeAudio, 0, []byte{0xAF, 0x00, 0x12, 0x10})
		audioRaw := flvTestTag(flv.TagTypeAudio, 0, []byte{0xAF, 0x01, 'a'})
		vseq := flvTestTag(flv.TagTypeVideo, 0, []byte{0x17, 0x00, 0x00, 0x00, 0x00, 0x01})
		key1 := flvTestTag(flv.TagTypeVideo, 100, []byte{0x17, 0x01, 0x00, 0x00, 0x00, 'K'})
		inter := flvTestTag(flv.TagTypeVideo, 200, []byte{0x27, 0x01, 0x00, 0x00, 0x00, 'I'})
		key2 := flvTestTag(flv.TagTypeVideo, 300, []byte{0x17, 0x01, 0x00, 0x00, 0x00, 'L'})
		audioRaw2 := flvTestTag(flv.TagTypeAudio, 350, []byte{0xAF, 0x01, 'b'})
		if withHeader {
			return flvTestStreamWithHeader(vseq, audioSeq, audioRaw, key1, inter, key2, audioRaw2)
		}
		var out []byte
		offs := make([]int64, 0, 7)
		for _, tag := range [][]byte{vseq, audioSeq, audioRaw, key1, inter, key2, audioRaw2} {
			offs = append(offs, int64(len(out)))
			out = append(out, tag...)
		}
		return out, offs
	}

	for _, withHeader := range []bool{true, false} {
		stream, offs := build(withHeader)
		whole := NewIndex(FormatFLV, IndexOptions{OriginSec: 1})
		whole.Feed(stream)

		byByte := NewIndex(FormatFLV, IndexOptions{OriginSec: 1})
		for i := 0; i < len(stream); i++ {
			byByte.Feed(stream[i : i+1])
		}
		compareFLVIndex(t, "byte-by-byte", whole, byByte, offs[3], offs[5])

		step := NewIndex(FormatFLV, IndexOptions{OriginSec: 1})
		for i := 0; i < len(stream); i += 7 {
			end := i + 7
			if end > len(stream) {
				end = len(stream)
			}
			step.Feed(stream[i:end])
		}
		compareFLVIndex(t, "7-byte chunks", whole, step, offs[3], offs[5])
	}
}

func compareFLVIndex(t *testing.T, label string, want, got *Index, offset1, offset2 int64) {
	t.Helper()
	wk, gk := want.Keyframes(), got.Keyframes()
	if len(wk) != len(gk) {
		t.Fatalf("%s: keyframes=%+v want %+v", label, gk, wk)
	}
	for i := range wk {
		if wk[i] != gk[i] {
			t.Fatalf("%s: keyframe[%d]=%+v want %+v", label, i, gk[i], wk[i])
		}
	}
	ws, _ := want.StartSec()
	gs, _ := got.StartSec()
	if ws != gs {
		t.Fatalf("%s: StartSec=%v want %v", label, gs, ws)
	}
	if we, ge := want.EdgeSec(), got.EdgeSec(); we != ge {
		t.Fatalf("%s: EdgeSec=%v want %v", label, ge, we)
	}
	if wb, gb := want.Bootstrap(offset1), got.Bootstrap(offset1); !bytes.Equal(wb, gb) {
		t.Fatalf("%s: bootstrap differs", label)
	}
	if wb, gb := want.Bootstrap(offset2), got.Bootstrap(offset2); !bytes.Equal(wb, gb) {
		t.Fatalf("%s: bootstrap2 differs", label)
	}
}

func TestSpoolIndexRebaserFLVCompose(t *testing.T) {
	audioSeq := flvTestTag(flv.TagTypeAudio, 0, []byte{0xAF, 0x00, 0x12, 0x10})
	key1 := flvTestTag(flv.TagTypeVideo, 1000, []byte{0x17, 0x01, 0x00, 0x00, 0x00, 'K'})
	audio := flvTestTag(flv.TagTypeAudio, 1040, []byte{0xAF, 0x01, 'a'})
	inter := flvTestTag(flv.TagTypeVideo, 1080, []byte{0x27, 0x01, 0x00, 0x00, 0x00, 'I'})
	key2 := flvTestTag(flv.TagTypeVideo, 2000, []byte{0x17, 0x01, 0x00, 0x00, 0x00, 'L'})
	audio2 := flvTestTag(flv.TagTypeAudio, 2040, []byte{0xAF, 0x01, 'b'})
	stream, offs := flvTestStreamWithHeader(flvTestVideoSeq1, audioSeq, key1, audio, inter, key2, audio2)

	spool, err := NewSpool(t.TempDir(), SpoolOptions{ChunkBytes: 5, MaxBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer spool.Close()
	idx := NewIndex(FormatFLV, IndexOptions{OriginSec: 1})
	// Write/feed in pieces that do not line up with spool chunks or FLV tags.
	for i := 0; i < len(stream); i += 7 {
		end := i + 7
		if end > len(stream) {
			end = len(stream)
		}
		if _, err := spool.Write(stream[i:end]); err != nil {
			t.Fatal(err)
		}
		idx.Feed(stream[i:end])
	}
	kfs := idx.Keyframes()
	if len(kfs) != 2 {
		t.Fatalf("keyframes=%+v want 2", kfs)
	}
	if kfs[0].Offset != offs[2] || kfs[1].Offset != offs[5] {
		t.Fatalf("keyframe offsets=%d,%d want %d,%d", kfs[0].Offset, kfs[1].Offset, offs[2], offs[5])
	}
	kf, ok := idx.Resolve(1.5)
	if !ok || kf.Offset != offs[2] {
		t.Fatalf("Resolve(1.5)=%+v ok=%v want offset=%d", kf, ok, offs[2])
	}
	boot := idx.Bootstrap(kf.Offset)

	r, err := spool.OpenReader(kf.Offset, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	tail := make([]byte, spool.Written()-kf.Offset)
	if _, err := io.ReadFull(r, tail); err != nil {
		t.Fatal(err)
	}
	// Bootstrap + rebased tail must start at timestamp zero.
	reb := NewRebaser(FormatFLV)
	out := append([]byte(nil), reb.Feed(boot)...)
	for i := 0; i < len(tail); i += 3 {
		end := i + 3
		if end > len(tail) {
			end = len(tail)
		}
		out = append(out, reb.Feed(tail[i:end])...)
	}
	tags := flvTestTags(t, out)
	wantTS := []uint32{0, 0, 0, 40, 80, 1000, 1040}
	if len(tags) != len(wantTS) {
		t.Fatalf("output tags=%d want %d", len(tags), len(wantTS))
	}
	for i, want := range wantTS {
		if tags[i].ts != want {
			t.Fatalf("tag[%d] ts=%d want %d", i, tags[i].ts, want)
		}
	}
	if !bytes.Equal(tags[2].data, flv.TagData(key1)) {
		t.Fatal("first output media tag is not the resolved keyframe")
	}
}

func TestFLVIndexSequenceHeaderSnapshotDedupAndCap(t *testing.T) {
	// Consecutive sequence headers with identical payloads but rewritten
	// timestamps collapse to a single snapshot.
	var tags [][]byte
	for _, ts := range []uint32{0, 100, 200, 300, 400} {
		tags = append(tags, flvTestTag(flv.TagTypeVideo, ts, []byte{0x17, 0x00, 0x00, 0x00, 0x00, 0x01}))
	}
	for _, ts := range []uint32{0, 50, 100, 150, 200} {
		tags = append(tags, flvTestTag(flv.TagTypeAudio, ts, []byte{0xAF, 0x00, 0x12, 0x10}))
	}
	stream, _ := flvTestStreamWithHeader(tags...)
	idx := NewIndex(FormatFLV, IndexOptions{})
	idx.Feed(stream)
	p := idx.parser.(*flvIndexParser)
	if len(p.videoSeqs) != 1 || len(p.audioSeqs) != 1 {
		t.Fatalf("dedup failed: videoSeqs=%d audioSeqs=%d want 1,1", len(p.videoSeqs), len(p.audioSeqs))
	}

	// Distinct sequence headers are capped at maxFLVSeqHeaders each, keeping the
	// most recent snapshots.
	var capTags [][]byte
	for i := 0; i < 70; i++ {
		capTags = append(capTags, flvTestTag(flv.TagTypeVideo, uint32(i*10), []byte{0x17, 0x00, 0x00, 0x00, 0x00, byte(i + 1)}))
	}
	for i := 0; i < 70; i++ {
		capTags = append(capTags, flvTestTag(flv.TagTypeAudio, uint32(i*10), []byte{0xAF, 0x00, 0x12, byte(i + 1)}))
	}
	capStream, offs := flvTestStreamWithHeader(capTags...)
	capIdx := NewIndex(FormatFLV, IndexOptions{})
	capIdx.Feed(capStream)
	cp := capIdx.parser.(*flvIndexParser)
	if len(cp.videoSeqs) != maxFLVSeqHeaders {
		t.Fatalf("videoSeqs=%d want cap %d", len(cp.videoSeqs), maxFLVSeqHeaders)
	}
	if len(cp.audioSeqs) != maxFLVSeqHeaders {
		t.Fatalf("audioSeqs=%d want cap %d", len(cp.audioSeqs), maxFLVSeqHeaders)
	}
	if cp.videoSeqs[0].offset != offs[70-maxFLVSeqHeaders] {
		t.Fatalf("videoSeqs first offset=%d want %d", cp.videoSeqs[0].offset, offs[70-maxFLVSeqHeaders])
	}
	if cp.videoSeqs[len(cp.videoSeqs)-1].offset != offs[69] {
		t.Fatalf("videoSeqs last offset=%d want %d", cp.videoSeqs[len(cp.videoSeqs)-1].offset, offs[69])
	}
	if cp.audioSeqs[0].offset != offs[70+70-maxFLVSeqHeaders] {
		t.Fatalf("audioSeqs first offset=%d want %d", cp.audioSeqs[0].offset, offs[70+70-maxFLVSeqHeaders])
	}
	if cp.audioSeqs[len(cp.audioSeqs)-1].offset != offs[139] {
		t.Fatalf("audioSeqs last offset=%d want %d", cp.audioSeqs[len(cp.audioSeqs)-1].offset, offs[139])
	}
	// Bootstrap picks the most recent video sequence header (payload marker 70)
	// before a start offset at the end of the stream.
	boot := capIdx.Bootstrap(offs[139] + int64(len(capTags[139])))
	btags := flvTestTags(t, boot)
	if len(btags) != 2 || !bytes.Equal(btags[0].data, flv.TagData(capTags[69])) || !bytes.Equal(btags[1].data, flv.TagData(capTags[139])) {
		t.Fatalf("bootstrap did not pick latest sequence headers: %+v", btags)
	}
}
