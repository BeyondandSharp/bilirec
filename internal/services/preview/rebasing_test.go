package preview

import (
	"bytes"
	"testing"

	"github.com/bilirec/bilirec/pkg/flv"
)

type tsTestPESView struct {
	pid      uint16
	hasPTS   bool
	hasDTS   bool
	pts      uint64
	dts      uint64
	flags2   byte
	headerLn byte
}

// tsTestParsePESPackets scans a TS byte stream and parses the PES header at
// every PUSI payload (for tests where each PES header fits one packet).
func tsTestParsePESPackets(t *testing.T, stream []byte) []tsTestPESView {
	t.Helper()
	if len(stream)%tsPacketLen != 0 {
		t.Fatalf("TS stream length %d is not a multiple of %d", len(stream), tsPacketLen)
	}
	var out []tsTestPESView
	for off := 0; off < len(stream); off += tsPacketLen {
		pkt := stream[off : off+tsPacketLen]
		h, ok := parseTSHeader(pkt)
		if !ok {
			t.Fatalf("invalid TS packet at %d", off)
		}
		if !h.pusi || !h.hasPayload {
			continue
		}
		payload := pkt[h.payloadStart:]
		if len(payload) < 9 || payload[0] != 0 || payload[1] != 0 || payload[2] != 1 {
			continue
		}
		pts, dts, hasPTS, hasDTS, _, ok := parsePESHeaderPrefix(payload)
		if !ok {
			continue
		}
		out = append(out, tsTestPESView{
			pid: h.pid, hasPTS: hasPTS, hasDTS: hasDTS, pts: pts, dts: dts,
			flags2: payload[7], headerLn: payload[8],
		})
	}
	return out
}

// tsTestPIDPayload concatenates the payload bytes of every TS packet for pid.
func tsTestPIDPayload(t *testing.T, stream []byte, pid uint16) []byte {
	t.Helper()
	if len(stream)%tsPacketLen != 0 {
		t.Fatalf("TS stream length %d is not a multiple of %d", len(stream), tsPacketLen)
	}
	var out []byte
	for off := 0; off < len(stream); off += tsPacketLen {
		pkt := stream[off : off+tsPacketLen]
		h, ok := parseTSHeader(pkt)
		if !ok {
			t.Fatalf("invalid TS packet at %d", off)
		}
		if h.pid == pid && h.hasPayload {
			out = append(out, pkt[h.payloadStart:]...)
		}
	}
	return out
}

func feedRebaserInChunks(r Rebaser, data []byte, step int) []byte {
	var out []byte
	for i := 0; i < len(data); i += step {
		end := i + step
		if end > len(data) {
			end = len(data)
		}
		out = append(out, r.Feed(data[i:end])...)
	}
	return out
}

func TestFLVRebaserZeroesFirstMediaUnitAndHandlesChunkBoundaries(t *testing.T) {
	key1 := flvTestTag(flv.TagTypeVideo, 60000, []byte{0x17, 0x01, 0x00, 0x00, 0x00, 'K'})
	audio := flvTestTag(flv.TagTypeAudio, 60040, []byte{0xAF, 0x01, 0x00, 0x00, 'A'})
	seq := flvTestTag(flv.TagTypeVideo, 50000, []byte{0x17, 0x00, 0x00, 0x00, 0x00, 0x01})
	inter := flvTestTag(flv.TagTypeVideo, 60100, []byte{0x27, 0x01, 0x00, 0x00, 0x00, 'I'})
	script := flvTestTag(flv.TagTypeScript, 61000, []byte{0x02, 0x00, 0x04, 'm', 'e', 't', 'a'})
	key2 := flvTestTag(flv.TagTypeVideo, 61200, []byte{0x17, 0x01, 0x00, 0x00, 0x00, 'L'})

	stream := bytes.Join([][]byte{key1, audio, seq, inter, script, key2}, nil)
	orig := append([]byte(nil), stream...)

	whole := NewRebaser(FormatFLV).Feed(stream)
	if !bytes.Equal(stream, orig) {
		t.Fatal("rebaser mutated its input")
	}
	if len(whole) != len(stream) {
		t.Fatalf("output length %d want %d", len(whole), len(stream))
	}
	wantTS := []uint32{0, 40, 0, 100, 1000, 1200}
	wantTypes := []byte{flv.TagTypeVideo, flv.TagTypeAudio, flv.TagTypeVideo, flv.TagTypeVideo, flv.TagTypeScript, flv.TagTypeVideo}
	tags := flvTestTags(t, whole)
	if len(tags) != len(wantTS) {
		t.Fatalf("output tags=%d want %d", len(tags), len(wantTS))
	}
	for i, tag := range tags {
		if tag.typ != wantTypes[i] || tag.ts != wantTS[i] {
			t.Fatalf("tag[%d] type=%#x ts=%d want type=%#x ts=%d", i, tag.typ, tag.ts, wantTypes[i], wantTS[i])
		}
	}
	// Payload bytes must be preserved.
	if !bytes.Equal(tags[0].data, flv.TagData(key1)) || !bytes.Equal(tags[5].data, flv.TagData(key2)) {
		t.Fatal("tag payloads changed")
	}

	// Feeding one byte at a time must produce byte-identical output.
	byByte := feedRebaserInChunks(NewRebaser(FormatFLV), stream, 1)
	if !bytes.Equal(byByte, whole) {
		t.Fatal("byte-by-byte FLV rebasing differs from whole-feed output")
	}
	chunked := feedRebaserInChunks(NewRebaser(FormatFLV), stream, 7)
	if !bytes.Equal(chunked, whole) {
		t.Fatal("7-byte chunked FLV rebasing differs from whole-feed output")
	}
}

func TestFLVRebaserLeadingNonMediaTagThenFirstMedia(t *testing.T) {
	seq := flvTestTag(flv.TagTypeVideo, 500, []byte{0x17, 0x00, 0x00, 0x00, 0x00, 0x01})
	key := flvTestTag(flv.TagTypeVideo, 1000, []byte{0x17, 0x01, 0x00, 0x00, 0x00, 'K'})
	audio := flvTestTag(flv.TagTypeAudio, 1050, []byte{0xAF, 0x01, 0x00, 0x00, 'A'})
	stream := bytes.Join([][]byte{seq, key, audio}, nil)
	out := NewRebaser(FormatFLV).Feed(stream)
	tags := flvTestTags(t, out)
	if len(tags) != 3 {
		t.Fatalf("tags=%d want 3", len(tags))
	}
	if tags[0].ts != 0 || tags[1].ts != 0 || tags[2].ts != 50 {
		t.Fatalf("timestamps=%d,%d,%d want 0,0,50", tags[0].ts, tags[1].ts, tags[2].ts)
	}
}

func TestTSRebaserRewritesPESWith33BitWrap(t *testing.T) {
	base := uint64(1<<33) - 90000
	videoNAL := tsTestAnnexB([]byte{0x65}, []byte{0x11, 0x22, 0x33})
	audioPayload := []byte{0xFF, 0xF1, 0x50, 0x80, 0x02}
	pes1 := tsTestPESWithDTS(0xE0, base, base, videoNAL)
	pes2 := tsTestPESWithDTS(0xE0, (base+270000)&tsPTSMask, (base+180000)&tsPTSMask, videoNAL)
	pes3 := tsTestPES(0xC0, (base+360000)&tsPTSMask, audioPayload)
	pkts := [][]byte{
		tsTestPacket(tsTestVideoPID, true, pes1),
		tsTestPacket(tsTestVideoPID, true, pes2),
		tsTestPacket(tsTestAudioPID, true, pes3),
	}
	stream, _ := tsTestJoin(pkts...)
	orig := append([]byte(nil), stream...)

	whole := NewRebaser(FormatTS).Feed(stream)
	if !bytes.Equal(stream, orig) {
		t.Fatal("TS rebaser mutated its input")
	}
	if len(whole) != len(stream) {
		t.Fatalf("output length %d want %d", len(whole), len(stream))
	}
	views := tsTestParsePESPackets(t, whole)
	if len(views) != 3 {
		t.Fatalf("parsed %d PES packets want 3", len(views))
	}
	if views[0].pid != tsTestVideoPID || !views[0].hasPTS || !views[0].hasDTS || views[0].pts != 0 || views[0].dts != 0 {
		t.Fatalf("pes1=%+v want video pts=0 dts=0", views[0])
	}
	if views[0].flags2 != 0xC0 || views[0].headerLn != 10 {
		t.Fatalf("pes1 header flags changed: flags2=%#x headerLen=%d", views[0].flags2, views[0].headerLn)
	}
	if views[1].pid != tsTestVideoPID || views[1].pts != 270000 || views[1].dts != 180000 {
		t.Fatalf("pes2=%+v want pts=270000 dts=180000", views[1])
	}
	if views[2].pid != tsTestAudioPID || !views[2].hasPTS || views[2].hasDTS || views[2].pts != 360000 {
		t.Fatalf("pes3=%+v want audio pts=360000 no dts", views[2])
	}
	if views[2].flags2 != 0x80 || views[2].headerLn != 5 {
		t.Fatalf("pes3 header flags changed: flags2=%#x headerLen=%d", views[2].flags2, views[2].headerLn)
	}

	byByte := feedRebaserInChunks(NewRebaser(FormatTS), stream, 1)
	if !bytes.Equal(byByte, whole) {
		t.Fatal("byte-by-byte TS rebasing differs from whole-feed output")
	}
	chunked := feedRebaserInChunks(NewRebaser(FormatTS), stream, 37)
	if !bytes.Equal(chunked, whole) {
		t.Fatal("37-byte chunked TS rebasing differs from whole-feed output")
	}
}

func TestTSRebaserPESHeaderSplitAcrossPacketsAndPIDs(t *testing.T) {
	base := uint64(900000)
	videoPES := tsTestPESWithDTS(0xE0, base, base, bytes.Repeat([]byte{0xAB}, 100))
	audioPES := tsTestPES(0xC0, 1_000_000, []byte{0xFF, 0xF1, 0x50, 0x80})

	pat := tsTestPAT(tsTestPMTPID)
	videoFirst := tsTestPacketWithAF(tsTestVideoPID, true, false, videoPES[:8])
	audioPkt := tsTestPacket(tsTestAudioPID, true, audioPES)
	videoRest := tsTestPacket(tsTestVideoPID, false, videoPES[8:])
	stream, _ := tsTestJoin(pat, videoFirst, audioPkt, videoRest)

	whole := NewRebaser(FormatTS).Feed(stream)
	if len(whole) != len(stream) {
		t.Fatalf("output length %d want %d (all packets must be emitted)", len(whole), len(stream))
	}

	videoPayload := tsTestPIDPayload(t, whole, tsTestVideoPID)
	if len(videoPayload) < 19 {
		t.Fatalf("video payload too short: %d", len(videoPayload))
	}
	pts, dts, hasPTS, hasDTS, _, ok := parsePESHeaderPrefix(videoPayload[:19])
	if !ok || !hasPTS || !hasDTS {
		t.Fatalf("video PES header not parseable: ok=%v pts=%v dts=%v", ok, hasPTS, hasDTS)
	}
	if pts != 0 || dts != 0 {
		t.Fatalf("video pts=%d dts=%d want 0,0 (base must anchor at first PES start)", pts, dts)
	}
	audioPayload := tsTestPIDPayload(t, whole, tsTestAudioPID)
	apts, _, aHasPTS, _, _, aok := parsePESHeaderPrefix(audioPayload[:14])
	if !aok || !aHasPTS {
		t.Fatalf("audio PES header not parseable")
	}
	if apts != 100_000 {
		t.Fatalf("audio pts=%d want 100000 (1_000_000 - 900_000)", apts)
	}

	// PAT packet bytes pass through untouched at the start of the output.
	if !bytes.Equal(whole[:tsPacketLen], pat) {
		t.Fatal("PAT packet was modified")
	}

	byByte := feedRebaserInChunks(NewRebaser(FormatTS), stream, 1)
	if !bytes.Equal(byByte, whole) {
		t.Fatal("byte-by-byte split-PES rebasing differs from whole-feed output")
	}
}

func TestTSRebaserNoPTSStartAnchorsAtFirstPTS(t *testing.T) {
	noPTS := append([]byte{0x00, 0x00, 0x01, 0xE0, 0x00, 0x00, 0x80, 0x00, 0x00}, []byte{0x00, 0x00, 0x00, 0x01, 0x41, 0x11}...)
	withPTS := tsTestPES(0xE0, 500000, []byte{0x00, 0x00, 0x00, 0x01, 0x65, 0x22})
	pktNoPTS := tsTestPacket(tsTestVideoPID, true, noPTS)
	pktPTS := tsTestPacket(tsTestVideoPID, true, withPTS)
	stream, _ := tsTestJoin(pktNoPTS, pktPTS)

	whole := NewRebaser(FormatTS).Feed(stream)
	if len(whole) != len(stream) {
		t.Fatalf("output length %d want %d", len(whole), len(stream))
	}
	if !bytes.Equal(whole[:tsPacketLen], pktNoPTS) {
		t.Fatal("PES without PTS must pass through unchanged")
	}
	views := tsTestParsePESPackets(t, whole)
	if len(views) != 2 {
		t.Fatalf("parsed %d PES want 2", len(views))
	}
	if views[0].hasPTS || views[0].hasDTS {
		t.Fatalf("first PES unexpectedly has timestamps: %+v", views[0])
	}
	if !views[1].hasPTS || views[1].pts != 0 {
		t.Fatalf("second PES=%+v want pts=0", views[1])
	}

	byByte := feedRebaserInChunks(NewRebaser(FormatTS), stream, 1)
	if !bytes.Equal(byByte, whole) {
		t.Fatal("byte-by-byte no-PTS rebasing differs from whole-feed output")
	}
}

func TestFMP4RebaserPassThrough(t *testing.T) {
	init := fmp4TestInit([]fmp4TestTrack{{id: 1, timescale: 1000, handler: "vide"}}, nil)
	moof := fmp4TestMoof(fmp4TestTrafBox(1, 3000, nil, fmp4TestTrunFirstFlags(0)))
	mdat := fmp4TestBox("mdat", bytes.Repeat([]byte{0x5A}, 1000))
	stream := fmp4TestCat(init, moof, mdat)

	for _, format := range []Format{FormatFMP4, FormatUnknown} {
		out := NewRebaser(format).Feed(stream)
		if !bytes.Equal(out, stream) {
			t.Fatalf("format %v: fMP4/pass-through rebaser changed bytes", format)
		}
		chunked := feedRebaserInChunks(NewRebaser(format), stream, 3)
		if !bytes.Equal(chunked, stream) {
			t.Fatalf("format %v: chunked pass-through changed bytes", format)
		}
	}
}

func TestRebaserWireFormatSanity(t *testing.T) {
	// Guard against accidental regressions in the shared PES time helpers: encode
	// and decode must round-trip 33-bit values including values above 2^32.
	for _, v := range []uint64{0, 1, 90000, 1 << 32, (1 << 33) - 1, 0x1ABCDEF01} {
		enc := tsTestPESTime(v, 0x21)
		if got := decodePESTime(enc); got != v&tsPTSMask {
			t.Fatalf("PES time round-trip %d -> %d", v, got)
		}
	}
}

func TestTSRebaserLongConnectionBeyond2To32Ticks(t *testing.T) {
	const (
		basePTS  = uint64(1_000_000)
		stepPTS  = uint64(90000) // 1 second per PES
		maxTicks = uint64(1<<32) + 900000
	)
	kMax := maxTicks / stepPTS
	for kMax*stepPTS <= maxTicks {
		kMax++
	}
	count := int(kMax) + 1 // k = 0 .. kMax

	stream := make([]byte, 0, count*tsPacketLen)
	for k := uint64(0); k <= kMax; k++ {
		pes := tsTestPES(0xE0, basePTS+k*stepPTS, []byte{0x00, 0x00, 0x00, 0x01, 0x65, 0x00})
		stream = append(stream, tsTestPacket(tsTestVideoPID, true, pes)...)
	}

	reb := NewRebaser(FormatTS)
	out := make([]byte, 0, len(stream))
	const chunkPackets = 37
	for i := 0; i < len(stream); i += chunkPackets * tsPacketLen {
		end := i + chunkPackets*tsPacketLen
		if end > len(stream) {
			end = len(stream)
		}
		out = append(out, reb.Feed(stream[i:end])...)
	}
	if len(out) != len(stream) {
		t.Fatalf("output length=%d want %d (all packets must be emitted)", len(out), len(stream))
	}
	views := tsTestParsePESPackets(t, out)
	if len(views) != count {
		t.Fatalf("parsed %d PES want %d", len(views), count)
	}
	for k, v := range views {
		want := uint64(k) * stepPTS
		if !v.hasPTS || v.pts != want {
			t.Fatalf("k=%d pts=%d want %d (must not clamp or drift past 2^32)", k, v.pts, want)
		}
		if k > 0 && v.pts <= views[k-1].pts {
			t.Fatalf("k=%d pts=%d not strictly increasing after %d", k, v.pts, views[k-1].pts)
		}
		if k > 0 && v.pts == 0 {
			t.Fatalf("k=%d pts was clamped to 0", k)
		}
	}
	if views[count-1].pts <= maxTicks {
		t.Fatalf("final pts=%d did not pass 2^32+900000=%d", views[count-1].pts, maxTicks)
	}
}

func TestTSRebaserPTSBackwardJumpReanchors(t *testing.T) {
	const basePTS = uint64(400_000_000)
	const secTicks = uint64(90_000)
	const hourTicks = 3600 * secTicks

	t.Run("continues from lastOut plus the previous adjacent step", func(t *testing.T) {
		pts := []uint64{
			basePTS,
			basePTS + secTicks,
			basePTS + secTicks - hourTicks, // sudden 1 hour rewind
			basePTS + secTicks - hourTicks + secTicks,
		}
		var stream []byte
		for _, p := range pts {
			stream = append(stream, tsTestPacket(tsTestVideoPID, true, tsTestPES(0xE0, p, []byte{0x00, 0x00, 0x00, 0x01, 0x65, 0x00}))...)
		}
		out := NewRebaser(FormatTS).Feed(stream)
		views := tsTestParsePESPackets(t, out)
		if len(views) != len(pts) {
			t.Fatalf("parsed %d PES want %d", len(views), len(pts))
		}
		want := []uint64{0, secTicks, 2 * secTicks, 3 * secTicks}
		for i, w := range want {
			if views[i].pts != w {
				t.Fatalf("pes[%d] pts=%d want %d (step=%d tick)", i, views[i].pts, w, secTicks)
			}
		}
		if views[2].pts > 1_000_000 {
			t.Fatalf("rewind output jumped to %d ticks instead of lastOut+step", views[2].pts)
		}
	})

	t.Run("default step when no adjacent interval was seen", func(t *testing.T) {
		pts := []uint64{basePTS, basePTS - hourTicks}
		var stream []byte
		for _, p := range pts {
			stream = append(stream, tsTestPacket(tsTestVideoPID, true, tsTestPES(0xE0, p, []byte{0x00, 0x00, 0x00, 0x01, 0x65, 0x00}))...)
		}
		out := NewRebaser(FormatTS).Feed(stream)
		views := tsTestParsePESPackets(t, out)
		if len(views) != len(pts) {
			t.Fatalf("parsed %d PES want %d", len(views), len(pts))
		}
		if views[0].pts != 0 {
			t.Fatalf("pes[0] pts=%d want 0", views[0].pts)
		}
		if views[1].pts != tsRebaserDefaultStep {
			t.Fatalf("pes[1] pts=%d want default step %d", views[1].pts, tsRebaserDefaultStep)
		}
	})
}

func TestTSRebaserClampsTimestampsBeforeBase(t *testing.T) {
	base := uint64(900000)
	videoNAL := tsTestAnnexB([]byte{0x65}, []byte{0x11, 0x22, 0x33})
	pes1 := tsTestPESWithDTS(0xE0, base, base-3000, videoNAL) // DTS 897000 precedes base 900000
	pes2 := tsTestPESWithDTS(0xE0, base+9000, base+6000, videoNAL)
	stream, _ := tsTestJoin(
		tsTestPacket(tsTestVideoPID, true, pes1),
		tsTestPacket(tsTestVideoPID, true, pes2),
	)
	out := NewRebaser(FormatTS).Feed(stream)
	if len(out) != len(stream) {
		t.Fatalf("output length %d want %d", len(out), len(stream))
	}
	views := tsTestParsePESPackets(t, out)
	if len(views) != 2 {
		t.Fatalf("parsed %d PES want 2", len(views))
	}
	if views[0].pts != 0 || views[0].dts != 0 {
		t.Fatalf("pes1 pts=%d dts=%d want 0,0 (negative DTS must clamp, not wrap)", views[0].pts, views[0].dts)
	}
	if views[1].pts != 9000 || views[1].dts != 6000 {
		t.Fatalf("pes2 pts=%d dts=%d want 9000,6000", views[1].pts, views[1].dts)
	}
	byByte := feedRebaserInChunks(NewRebaser(FormatTS), stream, 1)
	if !bytes.Equal(byByte, out) {
		t.Fatal("byte-by-byte negative-DTS rebasing differs from whole-feed output")
	}
}

func TestTSRebaserPreservesPacketOrderWhileBufferingIncompletePES(t *testing.T) {
	base := uint64(900000)
	videoPES := tsTestPESWithDTS(0xE0, base, base, bytes.Repeat([]byte{0xAB}, 100))
	audio1 := tsTestPES(0xC0, 1_000_000, []byte{0xFF, 0xF1, 0x50, 0x80})
	audio2 := tsTestPES(0xC0, 1_100_000, []byte{0xFF, 0xF1, 0x50, 0x81})
	// The video PES header spans two TS packets (only 8 PES bytes in the first).
	v1 := tsTestPacketWithAF(tsTestVideoPID, true, false, videoPES[:8])
	v2 := tsTestPacket(tsTestVideoPID, false, videoPES[8:])
	a1 := tsTestPacket(tsTestAudioPID, true, audio1)
	a2 := tsTestPacket(tsTestAudioPID, true, audio2)

	cases := []struct {
		name string
		pkts [][]byte
	}{
		{"video header completes before audio PES", [][]byte{v1, v2, a1, a2}},
		{"audio arrives while video header is incomplete", [][]byte{v1, a1, v2, a2}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stream, _ := tsTestJoin(tc.pkts...)
			whole := NewRebaser(FormatTS).Feed(stream)
			if len(whole) != len(stream) {
				t.Fatalf("output length %d want %d (all packets must be emitted)", len(whole), len(stream))
			}
			// Output packet order (PID/PUSI/adaptation layout) must match input.
			for i, in := range tc.pkts {
				out := whole[i*tsPacketLen : (i+1)*tsPacketLen]
				inH, inOK := parseTSHeader(in)
				outH, outOK := parseTSHeader(out)
				if !inOK || !outOK || inH.pid != outH.pid || inH.pusi != outH.pusi ||
					inH.payloadStart != outH.payloadStart || inH.rai != outH.rai {
					t.Fatalf("packet %d order/header changed: in pid=%#x pusi=%v out pid=%#x pusi=%v",
						i, inH.pid, inH.pusi, outH.pid, outH.pusi)
				}
			}
			// Video PES header (across v1+v2) is rebased relative to base.
			videoPayload := tsTestPIDPayload(t, whole, tsTestVideoPID)
			pts, dts, hasPTS, hasDTS, _, ok := parsePESHeaderPrefix(videoPayload[:19])
			if !ok || !hasPTS || !hasDTS || pts != 0 || dts != 0 {
				t.Fatalf("video PES pts=%d dts=%d ok=%v want 0,0 (base anchored at first PES start)", pts, dts, ok)
			}
			if !bytes.Equal(videoPayload[19:len(videoPES)], videoPES[19:]) {
				t.Fatal("video payload after PES header changed")
			}
			// Both audio PES packets come after the video PES in stream order and
			// must be rebased relative to the video base (not to each other).
			views := tsTestParsePESPackets(t, whole)
			var audioViews []tsTestPESView
			for _, v := range views {
				if v.pid == tsTestAudioPID {
					audioViews = append(audioViews, v)
				}
			}
			if len(audioViews) != 2 {
				t.Fatalf("parsed %d audio PES want 2", len(audioViews))
			}
			if audioViews[0].pts != 100_000 || audioViews[1].pts != 200_000 {
				t.Fatalf("audio pts=%d,%d want 100000,200000", audioViews[0].pts, audioViews[1].pts)
			}
			byByte := feedRebaserInChunks(NewRebaser(FormatTS), stream, 1)
			if !bytes.Equal(byByte, whole) {
				t.Fatal("byte-by-byte buffering rebasing differs from whole-feed output")
			}
		})
	}
}
