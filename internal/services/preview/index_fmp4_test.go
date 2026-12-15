package preview

import (
	"bytes"
	"encoding/binary"
	"math"
	"testing"
)

const fmp4TestNonSync = uint32(0x00010000) // sample_is_non_sync_sample

func fmp4TestBox(typ string, payload []byte) []byte {
	b := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint32(b[0:4], uint32(len(b)))
	copy(b[4:8], typ)
	copy(b[8:], payload)
	return b
}

func fmp4TestExtendedBox(typ string, payload []byte) []byte {
	b := make([]byte, 16+len(payload))
	binary.BigEndian.PutUint32(b[0:4], 1)
	copy(b[4:8], typ)
	binary.BigEndian.PutUint64(b[8:16], uint64(len(b)))
	copy(b[16:], payload)
	return b
}

func fmp4TestCat(parts ...[]byte) []byte {
	var out []byte
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

func fmp4TestFtyp() []byte {
	return fmp4TestBox("ftyp", []byte("isom\x00\x00\x02\x00isomavc1"))
}

func fmp4TestMvhd(timescale uint32) []byte {
	p := make([]byte, 20)
	binary.BigEndian.PutUint32(p[12:16], timescale)
	return fmp4TestBox("mvhd", p)
}

func fmp4TestTkhd(trackID uint32) []byte {
	p := make([]byte, 84)
	binary.BigEndian.PutUint32(p[12:16], trackID)
	return fmp4TestBox("tkhd", p)
}

func fmp4TestMdhd(timescale uint32) []byte {
	p := make([]byte, 24)
	binary.BigEndian.PutUint32(p[12:16], timescale)
	return fmp4TestBox("mdhd", p)
}

func fmp4TestHdlr(handler string) []byte {
	p := make([]byte, 24)
	copy(p[8:12], handler)
	return fmp4TestBox("hdlr", p)
}

func fmp4TestTrex(trackID, defaultFlags uint32) []byte {
	p := make([]byte, 24)
	binary.BigEndian.PutUint32(p[4:8], trackID)
	binary.BigEndian.PutUint32(p[20:24], defaultFlags)
	return fmp4TestBox("trex", p)
}

type fmp4TestTrack struct {
	id        uint32
	timescale uint32
	handler   string
}

type fmp4TestTrexSpec struct {
	trackID uint32
	flags   uint32
}

func fmp4TestInit(tracks []fmp4TestTrack, trex []fmp4TestTrexSpec) []byte {
	ftyp := fmp4TestFtyp()
	moovChildren := fmp4TestMvhd(1000)
	for _, tr := range tracks {
		trak := fmp4TestBox("trak", fmp4TestCat(
			fmp4TestTkhd(tr.id),
			fmp4TestBox("mdia", fmp4TestCat(fmp4TestMdhd(tr.timescale), fmp4TestHdlr(tr.handler))),
		))
		moovChildren = append(moovChildren, trak...)
	}
	if len(trex) > 0 {
		var mx []byte
		for _, tr := range trex {
			mx = append(mx, fmp4TestTrex(tr.trackID, tr.flags)...)
		}
		moovChildren = append(moovChildren, fmp4TestBox("mvex", mx)...)
	}
	moov := fmp4TestBox("moov", moovChildren)
	return fmp4TestCat(ftyp, moov)
}

func fmp4TestTfhd(trackID uint32, defaultFlags *uint32) []byte {
	flags := uint32(0)
	if defaultFlags != nil {
		flags |= 0x20
	}
	p := make([]byte, 8)
	binary.BigEndian.PutUint32(p[0:4], flags)
	binary.BigEndian.PutUint32(p[4:8], trackID)
	if defaultFlags != nil {
		b := make([]byte, 4)
		binary.BigEndian.PutUint32(b, *defaultFlags)
		p = append(p, b...)
	}
	return fmp4TestBox("tfhd", p)
}

func fmp4TestTfdt(t uint32) []byte {
	p := make([]byte, 8)
	binary.BigEndian.PutUint32(p[4:8], t)
	return fmp4TestBox("tfdt", p)
}

func fmp4TestTrunFirstFlags(flags uint32) []byte {
	p := make([]byte, 12)
	binary.BigEndian.PutUint32(p[0:4], 0x000004) // first_sample_flags_present
	binary.BigEndian.PutUint32(p[4:8], 1)
	binary.BigEndian.PutUint32(p[8:12], flags)
	return fmp4TestBox("trun", p)
}

func fmp4TestTrunSampleFlags(flags uint32) []byte {
	p := make([]byte, 12)
	binary.BigEndian.PutUint32(p[0:4], 0x000400) // sample_flags_present
	binary.BigEndian.PutUint32(p[4:8], 1)
	binary.BigEndian.PutUint32(p[8:12], flags)
	return fmp4TestBox("trun", p)
}

func fmp4TestTrunNoFlags() []byte {
	p := make([]byte, 8)
	binary.BigEndian.PutUint32(p[4:8], 1)
	return fmp4TestBox("trun", p)
}

func fmp4TestTrafBox(trackID, tfdt uint32, defaultFlags *uint32, trun []byte) []byte {
	parts := [][]byte{fmp4TestTfhd(trackID, defaultFlags), fmp4TestTfdt(tfdt), trun}
	return fmp4TestBox("traf", fmp4TestCat(parts...))
}

func fmp4TestMoof(trafs ...[]byte) []byte {
	return fmp4TestBox("moof", fmp4TestCat(trafs...))
}

func fmp4TestU32(v uint32) *uint32 { return &v }

func TestFMP4IndexKeyframesTimelineAndResolve(t *testing.T) {
	init := fmp4TestInit([]fmp4TestTrack{
		{id: 1, timescale: 1000, handler: "vide"},
		{id: 2, timescale: 44100, handler: "soun"},
	}, nil)
	moof1 := fmp4TestMoof(fmp4TestTrafBox(1, 5000, nil, fmp4TestTrunFirstFlags(0)))
	mdat1 := fmp4TestBox("mdat", []byte("mdat-one-payload"))
	// Audio traf comes first and is sync, but the video traf is non-sync: the
	// moof must be evaluated on the video track only.
	moof2 := fmp4TestMoof(
		fmp4TestTrafBox(2, 8000, nil, fmp4TestTrunFirstFlags(0)),
		fmp4TestTrafBox(1, 7000, nil, fmp4TestTrunFirstFlags(fmp4TestNonSync)),
	)
	mdat2 := fmp4TestBox("mdat", []byte("mdat-two-payload"))
	moof3 := fmp4TestMoof(fmp4TestTrafBox(1, 9000, nil, fmp4TestTrunFirstFlags(0)))

	var build []byte
	build = append(build, init...)
	offMoof1 := int64(len(build))
	build = append(build, moof1...)
	build = append(build, mdat1...)
	build = append(build, moof2...)
	build = append(build, mdat2...)
	offMoof3 := int64(len(build))
	build = append(build, moof3...)

	idx := NewIndex(FormatFMP4, IndexOptions{OriginSec: 1})
	idx.Feed(fmp4TestCat(init, moof1, mdat1, moof2))
	// After the second moof (non-sync video, audio traf first with a different
	// timescale), the edge must still come from the video traf's tfdt (2s).
	if edge := idx.EdgeSec(); math.Abs(edge-3.0) > 1e-9 {
		t.Fatalf("EdgeSec after moof2=%v want 3.0 (video tfdt 7000 @1000)", edge)
	}
	idx.Feed(fmp4TestCat(mdat2, moof3))

	kfs := idx.Keyframes()
	if len(kfs) != 2 {
		t.Fatalf("keyframes=%+v want 2", kfs)
	}
	if kfs[0].Offset != offMoof1 || math.Abs(kfs[0].Sec-1.0) > 1e-9 {
		t.Fatalf("keyframe0=%+v want offset=%d sec=1", kfs[0], offMoof1)
	}
	if kfs[1].Offset != offMoof3 || math.Abs(kfs[1].Sec-5.0) > 1e-9 {
		t.Fatalf("keyframe1=%+v want offset=%d sec=5", kfs[1], offMoof3)
	}
	if edge := idx.EdgeSec(); math.Abs(edge-5.0) > 1e-9 {
		t.Fatalf("EdgeSec=%v want 5.0", edge)
	}

	cases := []struct {
		from float64
		want int64
	}{
		{0, offMoof1},
		{1.0, offMoof1},
		{2.0, offMoof1},
		{4.99, offMoof1},
		{5.0, offMoof3},
		{6.0, offMoof3},
		{100, offMoof3},
	}
	for _, tc := range cases {
		got, ok := idx.Resolve(tc.from)
		if !ok || got.Offset != tc.want {
			t.Fatalf("Resolve(%v)=%+v ok=%v want offset=%d", tc.from, got, ok, tc.want)
		}
	}

	if boot := idx.Bootstrap(offMoof1); !bytes.Equal(boot, init) {
		t.Fatalf("bootstrap != init (%d vs %d bytes)", len(boot), len(init))
	}
	if boot := idx.Bootstrap(offMoof3); !bytes.Equal(boot, init) {
		t.Fatalf("bootstrap at moof3 != init")
	}

	whole := idx
	byByte := NewIndex(FormatFMP4, IndexOptions{OriginSec: 1})
	for i := range build {
		byByte.Feed(build[i : i+1])
	}
	compareFMP4Index(t, "byte-by-byte", whole, byByte, offMoof1, offMoof3)

	chunked := NewIndex(FormatFMP4, IndexOptions{OriginSec: 1})
	feedIndexInChunks(chunked, build, 7)
	compareFMP4Index(t, "7-byte chunks", whole, chunked, offMoof1, offMoof3)
}

func compareFMP4Index(t *testing.T, label string, want, got *Index, bootOffsets ...int64) {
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
	ws, wok := want.StartSec()
	gs, gok := got.StartSec()
	if wok != gok || ws != gs {
		t.Fatalf("%s: StartSec=%v,%v want %v,%v", label, gs, gok, ws, wok)
	}
	if we, ge := want.EdgeSec(), got.EdgeSec(); we != ge {
		t.Fatalf("%s: EdgeSec=%v want %v", label, ge, we)
	}
	for _, off := range bootOffsets {
		wb, gb := want.Bootstrap(off), got.Bootstrap(off)
		if !bytes.Equal(wb, gb) {
			t.Fatalf("%s: bootstrap at %d differs", label, off)
		}
	}
}

func TestFMP4IndexSyncSampleFlagPrecedence(t *testing.T) {
	video := []fmp4TestTrack{{id: 1, timescale: 1000, handler: "vide"}}
	trexNonSync := []fmp4TestTrexSpec{{trackID: 1, flags: fmp4TestNonSync}}
	trexSync := []fmp4TestTrexSpec{{trackID: 1, flags: 0}}

	cases := []struct {
		name         string
		trex         []fmp4TestTrexSpec
		tfhdDefault  *uint32
		trun         []byte
		wantKeyframe bool
	}{
		{"trun first_sample_flags sync", nil, nil, fmp4TestTrunFirstFlags(0), true},
		{"trun first_sample_flags non-sync", nil, nil, fmp4TestTrunFirstFlags(fmp4TestNonSync), false},
		{"trun per-sample flags sync", nil, nil, fmp4TestTrunSampleFlags(0), true},
		{"trun per-sample flags non-sync", nil, nil, fmp4TestTrunSampleFlags(fmp4TestNonSync), false},
		{"tfhd default non-sync", nil, fmp4TestU32(fmp4TestNonSync), fmp4TestTrunNoFlags(), false},
		{"tfhd default sync", nil, fmp4TestU32(0), fmp4TestTrunNoFlags(), true},
		{"trex default non-sync", trexNonSync, nil, fmp4TestTrunNoFlags(), false},
		{"trex default sync", trexSync, nil, fmp4TestTrunNoFlags(), true},
		{"no flags anywhere defaults to sync", nil, nil, fmp4TestTrunNoFlags(), true},
		{"first_sample_flags overrides tfhd non-sync", nil, fmp4TestU32(fmp4TestNonSync), fmp4TestTrunFirstFlags(0), true},
		{"per-sample flags overrides tfhd non-sync", nil, fmp4TestU32(fmp4TestNonSync), fmp4TestTrunSampleFlags(0), true},
		{"per-sample flags overrides tfhd sync", nil, fmp4TestU32(0), fmp4TestTrunSampleFlags(fmp4TestNonSync), false},
		{"first_sample_flags overrides trex non-sync", trexNonSync, nil, fmp4TestTrunFirstFlags(0), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			init := fmp4TestInit(video, tc.trex)
			moof := fmp4TestMoof(fmp4TestTrafBox(1, 1000, tc.tfhdDefault, tc.trun))
			stream := fmp4TestCat(init, moof)
			idx := NewIndex(FormatFMP4, IndexOptions{OriginSec: 0.5})
			idx.Feed(stream)
			kfs := idx.Keyframes()
			if tc.wantKeyframe {
				if len(kfs) != 1 {
					t.Fatalf("keyframes=%+v want 1", kfs)
				}
				if kfs[0].Offset != int64(len(init)) || math.Abs(kfs[0].Sec-0.5) > 1e-9 {
					t.Fatalf("keyframe=%+v want offset=%d sec=0.5", kfs[0], len(init))
				}
			} else if len(kfs) != 0 {
				t.Fatalf("keyframes=%+v want none", kfs)
			}
			if edge := idx.EdgeSec(); math.Abs(edge-0.5) > 1e-9 {
				t.Fatalf("EdgeSec=%v want 0.5", edge)
			}
			if boot := idx.Bootstrap(int64(len(init))); !bytes.Equal(boot, init) {
				t.Fatalf("bootstrap != init")
			}
		})
	}
}

func TestFMP4IndexAudioOnlyForcesSync(t *testing.T) {
	init := fmp4TestInit([]fmp4TestTrack{{id: 2, timescale: 44100, handler: "soun"}}, nil)
	moof1 := fmp4TestMoof(fmp4TestTrafBox(2, 10000, nil, fmp4TestTrunFirstFlags(fmp4TestNonSync)))
	moof2 := fmp4TestMoof(fmp4TestTrafBox(2, 54100, nil, fmp4TestTrunFirstFlags(fmp4TestNonSync)))
	stream := fmp4TestCat(init, moof1, moof2)
	idx := NewIndex(FormatFMP4, IndexOptions{OriginSec: 0.5, AudioOnly: true})
	idx.Feed(stream)
	kfs := idx.Keyframes()
	if len(kfs) != 2 {
		t.Fatalf("audio-only keyframes=%+v want 2", kfs)
	}
	if kfs[0].Offset != int64(len(init)) || math.Abs(kfs[0].Sec-0.5) > 1e-9 {
		t.Fatalf("keyframe0=%+v want offset=%d sec=0.5", kfs[0], len(init))
	}
	if kfs[1].Offset != int64(len(init)+len(moof1)) || math.Abs(kfs[1].Sec-1.5) > 1e-9 {
		t.Fatalf("keyframe1=%+v want sec=1.5", kfs[1])
	}
	if edge := idx.EdgeSec(); math.Abs(edge-1.5) > 1e-9 {
		t.Fatalf("EdgeSec=%v want 1.5", edge)
	}
}

func TestFMP4IndexSkipsPayloadBoxesAndExtendedSizes(t *testing.T) {
	ftyp := fmp4TestFtyp()
	free := fmp4TestBox("free", []byte("free-box-payload"))
	moov := fmp4TestInit([]fmp4TestTrack{{id: 1, timescale: 1000, handler: "vide"}}, nil)
	// Strip the ftyp from the helper's init so we can interleave a free box.
	initOnlyMoov := moov[len(ftyp):]
	bigPayload := bytes.Repeat([]byte{0x00, 0x00, 0x01, 0x47, 'm', 'o', 'o', 'f'}, 4096)
	extMdat := fmp4TestExtendedBox("mdat", bigPayload)
	moof1 := fmp4TestMoof(fmp4TestTrafBox(1, 3000, nil, fmp4TestTrunFirstFlags(0)))
	mdat := fmp4TestBox("mdat", []byte("small-mdat"))
	moof2 := fmp4TestMoof(fmp4TestTrafBox(1, 5000, nil, fmp4TestTrunFirstFlags(fmp4TestNonSync)))

	var build []byte
	build = append(build, ftyp...)
	build = append(build, free...)
	build = append(build, initOnlyMoov...)
	build = append(build, extMdat...)
	offMoof1 := int64(len(build))
	build = append(build, moof1...)
	build = append(build, mdat...)
	build = append(build, moof2...)

	idx := NewIndex(FormatFMP4, IndexOptions{})
	idx.Feed(build)
	kfs := idx.Keyframes()
	if len(kfs) != 1 {
		t.Fatalf("keyframes=%+v want 1 (moof2 is non-sync)", kfs)
	}
	if kfs[0].Offset != offMoof1 || math.Abs(kfs[0].Sec) > 1e-9 {
		t.Fatalf("keyframe0=%+v want offset=%d sec=0", kfs[0], offMoof1)
	}
	if edge := idx.EdgeSec(); math.Abs(edge-2.0) > 1e-9 {
		t.Fatalf("EdgeSec=%v want 2.0", edge)
	}
	// Bootstrap captures ftyp+moov from the file start, without the free box.
	wantInit := fmp4TestCat(ftyp, initOnlyMoov)
	if boot := idx.Bootstrap(offMoof1); !bytes.Equal(boot, wantInit) {
		t.Fatalf("bootstrap=%d bytes want ftyp+moov (%d bytes)", len(boot), len(wantInit))
	}
	if boot := idx.Bootstrap(0); !bytes.Equal(boot, wantInit) {
		t.Fatalf("bootstrap at 0 does not equal ftyp+moov")
	}

	byByte := NewIndex(FormatFMP4, IndexOptions{})
	for i := range build {
		byByte.Feed(build[i : i+1])
	}
	compareFMP4Index(t, "byte-by-byte", idx, byByte, offMoof1)
	chunked := NewIndex(FormatFMP4, IndexOptions{})
	feedIndexInChunks(chunked, build, 4093)
	compareFMP4Index(t, "4093-byte chunks", idx, chunked, offMoof1)
}

func fmp4TestTfhdWithDur(trackID, dur uint32, hasDur bool, defaultFlags *uint32) []byte {
	flags := uint32(0)
	if hasDur {
		flags |= 0x8
	}
	if defaultFlags != nil {
		flags |= 0x20
	}
	p := make([]byte, 8)
	binary.BigEndian.PutUint32(p[0:4], flags)
	binary.BigEndian.PutUint32(p[4:8], trackID)
	if hasDur {
		b := make([]byte, 4)
		binary.BigEndian.PutUint32(b, dur)
		p = append(p, b...)
	}
	if defaultFlags != nil {
		b := make([]byte, 4)
		binary.BigEndian.PutUint32(b, *defaultFlags)
		p = append(p, b...)
	}
	return fmp4TestBox("tfhd", p)
}

func fmp4TestTrunWithDurations(durs []uint32) []byte {
	p := make([]byte, 12)
	binary.BigEndian.PutUint32(p[0:4], 0x104) // per-sample duration + first_sample_flags
	binary.BigEndian.PutUint32(p[4:8], uint32(len(durs)))
	binary.BigEndian.PutUint32(p[8:12], 0) // first sample is sync
	for _, d := range durs {
		b := make([]byte, 4)
		binary.BigEndian.PutUint32(b, d)
		p = append(p, b...)
	}
	return fmp4TestBox("trun", p)
}

func fmp4TestTrunCount(count uint32) []byte {
	p := make([]byte, 12)
	binary.BigEndian.PutUint32(p[0:4], 0x4) // first_sample_flags only
	binary.BigEndian.PutUint32(p[4:8], count)
	binary.BigEndian.PutUint32(p[8:12], 0) // first sample is sync
	return fmp4TestBox("trun", p)
}

func fmp4TestTrunFixtureLike(count uint32, sampleSize uint32) []byte {
	// data_offset + first_sample_flags + per-sample sample_size, no per-sample duration.
	p := make([]byte, 16)
	binary.BigEndian.PutUint32(p[0:4], 0x205)
	binary.BigEndian.PutUint32(p[4:8], count)
	binary.BigEndian.PutUint32(p[8:12], 0)  // data_offset
	binary.BigEndian.PutUint32(p[12:16], 0) // first_sample_flags (sync)
	for i := uint32(0); i < count; i++ {
		b := make([]byte, 4)
		binary.BigEndian.PutUint32(b, sampleSize)
		p = append(p, b...)
	}
	return fmp4TestBox("trun", p)
}

func fmp4TestTrexFull(trackID, dur, flags uint32) []byte {
	p := make([]byte, 24)
	binary.BigEndian.PutUint32(p[4:8], trackID)
	binary.BigEndian.PutUint32(p[12:16], dur)
	binary.BigEndian.PutUint32(p[20:24], flags)
	return fmp4TestBox("trex", p)
}

func TestFMP4IndexEdgeUsesSampleDurations(t *testing.T) {
	video := []fmp4TestTrack{{id: 1, timescale: 1000, handler: "vide"}}

	makeMoof := func(tfdt uint32, tfhd, trun []byte) []byte {
		traf := fmp4TestBox("traf", fmp4TestCat(tfhd, fmp4TestTfdt(tfdt), trun))
		return fmp4TestMoof(traf)
	}

	cases := []struct {
		name     string
		tfhd     []byte
		trun     []byte
		trex     []byte // optional full trex box in init
		wantEdge float64
	}{
		{
			name:     "trun per-sample durations",
			tfhd:     fmp4TestTfhdWithDur(1, 0, false, nil),
			trun:     fmp4TestTrunWithDurations([]uint32{100, 100, 100}),
			wantEdge: 0.3, // end of last sample: tfdt + 300 ticks
		},
		{
			name:     "tfhd default duration",
			tfhd:     fmp4TestTfhdWithDur(1, 100, true, nil),
			trun:     fmp4TestTrunCount(4),
			wantEdge: 0.4,
		},
		{
			name:     "trex default duration",
			tfhd:     fmp4TestTfhdWithDur(1, 0, false, nil),
			trun:     fmp4TestTrunCount(4),
			trex:     fmp4TestTrexFull(1, 100, 0),
			wantEdge: 0.4,
		},
		{
			name:     "fixture-like trun with sample_size and data_offset",
			tfhd:     fmp4TestTfhdWithDur(1, 100, true, nil),
			trun:     fmp4TestTrunFixtureLike(4, 50),
			wantEdge: 0.4,
		},
		{
			name:     "no durations falls back to tfdt",
			tfhd:     fmp4TestTfhdWithDur(1, 0, false, nil),
			trun:     fmp4TestTrunCount(4),
			wantEdge: 0,
		},
		{
			name:     "single sample trun duration advances edge",
			tfhd:     fmp4TestTfhdWithDur(1, 0, false, nil),
			trun:     fmp4TestTrunWithDurations([]uint32{100}),
			wantEdge: 0.1,
		},
		{
			name:     "single sample tfhd default duration advances edge",
			tfhd:     fmp4TestTfhdWithDur(1, 100, true, nil),
			trun:     fmp4TestTrunCount(1),
			wantEdge: 0.1,
		},
		{
			name:     "single sample trex default duration advances edge",
			tfhd:     fmp4TestTfhdWithDur(1, 0, false, nil),
			trun:     fmp4TestTrunCount(1),
			trex:     fmp4TestTrexFull(1, 100, 0),
			wantEdge: 0.1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var init []byte
			if tc.trex != nil {
				ftyp := fmp4TestFtyp()
				moovChildren := fmp4TestMvhd(1000)
				moovChildren = append(moovChildren, fmp4TestBox("trak", fmp4TestCat(
					fmp4TestTkhd(1),
					fmp4TestBox("mdia", fmp4TestCat(fmp4TestMdhd(1000), fmp4TestHdlr("vide"))),
				))...)
				moovChildren = append(moovChildren, fmp4TestBox("mvex", tc.trex)...)
				init = fmp4TestCat(ftyp, fmp4TestBox("moov", moovChildren))
			} else {
				init = fmp4TestInit(video, nil)
			}
			moof := makeMoof(5000, tc.tfhd, tc.trun)
			idx := NewIndex(FormatFMP4, IndexOptions{})
			idx.Feed(fmp4TestCat(init, moof))
			if got := idx.EdgeSec(); math.Abs(got-tc.wantEdge) > 1e-9 {
				t.Fatalf("EdgeSec=%v want %v", got, tc.wantEdge)
			}
			if kfs := idx.Keyframes(); len(kfs) != 1 || math.Abs(kfs[0].Sec) > 1e-9 {
				t.Fatalf("keyframes=%+v want one at sec=0", kfs)
			}
		})
	}

	// Two fragments: edge is measured relative to the first fragment's tfdt.
	init := fmp4TestInit(video, nil)
	moof1 := makeMoof(5000, fmp4TestTfhdWithDur(1, 0, false, nil), fmp4TestTrunWithDurations([]uint32{100, 100, 100}))
	moof2 := makeMoof(5200, fmp4TestTfhdWithDur(1, 0, false, nil), fmp4TestTrunWithDurations([]uint32{100, 100, 100}))
	idx := NewIndex(FormatFMP4, IndexOptions{})
	idx.Feed(fmp4TestCat(init, moof1))
	if got := idx.EdgeSec(); math.Abs(got-0.3) > 1e-9 {
		t.Fatalf("EdgeSec after first fragment=%v want 0.3", got)
	}
	idx.Feed(moof2)
	if got := idx.EdgeSec(); math.Abs(got-0.5) > 1e-9 {
		t.Fatalf("EdgeSec after second fragment=%v want 0.5", got)
	}
}

func TestFMP4IndexShortBoxesDoNotPanic(t *testing.T) {
	// 22-byte mvhd (box total < 24) used to panic reading a 4-byte timescale at
	// payload offset 12. It must simply yield no mvhd timescale.
	ftyp := fmp4TestFtyp()
	shortMvhd := fmp4TestBox("mvhd", make([]byte, 14))
	moovChildren := append([]byte(nil), shortMvhd...)
	moovChildren = append(moovChildren, fmp4TestBox("trak", fmp4TestCat(
		fmp4TestTkhd(1),
		fmp4TestBox("mdia", fmp4TestCat(fmp4TestMdhd(1000), fmp4TestHdlr("vide"))),
	))...)
	init := fmp4TestCat(ftyp, fmp4TestBox("moov", moovChildren))
	moof := fmp4TestMoof(fmp4TestTrafBox(1, 3000, nil, fmp4TestTrunFirstFlags(0)))
	idx := NewIndex(FormatFMP4, IndexOptions{})
	idx.Feed(fmp4TestCat(init, moof))
	kfs := idx.Keyframes()
	if len(kfs) != 1 || kfs[0].Offset != int64(len(init)) || math.Abs(kfs[0].Sec) > 1e-9 {
		t.Fatalf("short mvhd keyframes=%+v want one at offset=%d sec=0", kfs, len(init))
	}

	// 22-byte mdhd (box total < 24): mdhd timescale is unavailable and the
	// parser must fall back to mvhd's timescale (1000) without panicking.
	shortMdhd := fmp4TestBox("mdhd", make([]byte, 14))
	moovChildren = append([]byte(nil), fmp4TestMvhd(1000)...)
	moovChildren = append(moovChildren, fmp4TestBox("trak", fmp4TestCat(
		fmp4TestTkhd(1),
		fmp4TestBox("mdia", fmp4TestCat(shortMdhd, fmp4TestHdlr("vide"))),
	))...)
	init2 := fmp4TestCat(ftyp, fmp4TestBox("moov", moovChildren))
	idx2 := NewIndex(FormatFMP4, IndexOptions{})
	idx2.Feed(fmp4TestCat(init2, moof))
	kfs2 := idx2.Keyframes()
	if len(kfs2) != 1 || kfs2[0].Offset != int64(len(init2)) || math.Abs(kfs2[0].Sec) > 1e-9 {
		t.Fatalf("short mdhd keyframes=%+v want one at offset=%d sec=0", kfs2, len(init2))
	}
	// Feeding a second fragment 2000 ticks later must advance the edge by 2s
	// using the 1000 fallback timescale.
	moof2 := fmp4TestMoof(fmp4TestTrafBox(1, 5000, nil, fmp4TestTrunFirstFlags(0)))
	idx2.Feed(moof2)
	if edge := idx2.EdgeSec(); math.Abs(edge-2.0) > 1e-9 {
		t.Fatalf("short mdhd EdgeSec=%v want 2.0 (mvhd timescale fallback)", edge)
	}
}

func TestFMP4IndexExtendedSizeBoxes(t *testing.T) {
	init := fmp4TestInit([]fmp4TestTrack{{id: 1, timescale: 1000, handler: "vide"}}, nil)
	tfhd := fmp4TestTfhd(1, nil)
	tfdt := fmp4TestTfdt(3000)
	trun := fmp4TestTrunFirstFlags(0)
	traf := fmp4TestBox("traf", fmp4TestCat(tfhd, tfdt, trun))

	extMoof := func(innerTraf []byte) []byte {
		stdMoof := fmp4TestMoof(innerTraf)
		return fmp4TestExtendedBox("moof", stdMoof[8:])
	}
	cases := []struct {
		name string
		moof []byte
	}{
		{"extended moof header", extMoof(traf)},
		{"extended traf header", fmp4TestMoof(fmp4TestExtendedBox("traf", traf[8:]))},
		{"extended trun header", fmp4TestMoof(fmp4TestBox("traf", fmp4TestCat(
			tfhd, tfdt, fmp4TestExtendedBox("trun", trun[8:]),
		)))},
		{"extended moof and traf headers", extMoof(fmp4TestExtendedBox("traf", traf[8:]))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stream := fmp4TestCat(init, tc.moof)
			idx := NewIndex(FormatFMP4, IndexOptions{})
			idx.Feed(stream)
			kfs := idx.Keyframes()
			if len(kfs) != 1 {
				t.Fatalf("keyframes=%+v want 1", kfs)
			}
			if kfs[0].Offset != int64(len(init)) || math.Abs(kfs[0].Sec) > 1e-9 {
				t.Fatalf("keyframe=%+v want offset=%d sec=0", kfs[0], len(init))
			}
			// Byte-by-byte feeding must produce the same result.
			byByte := NewIndex(FormatFMP4, IndexOptions{})
			for i := range stream {
				byByte.Feed(stream[i : i+1])
			}
			compareFMP4Index(t, "byte-by-byte", idx, byByte, int64(len(init)))
		})
	}
}
