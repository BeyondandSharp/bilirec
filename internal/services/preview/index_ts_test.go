package preview

import (
	"bytes"
	"math"
	"testing"
)

const (
	tsTestPMTPID   = 0x100
	tsTestVideoPID = 0x101
	tsTestAudioPID = 0x102
)

type tsTestStream struct {
	streamType byte
	pid        uint16
}

func tsTestJoin(pkts ...[]byte) ([]byte, []int64) {
	var out []byte
	offs := make([]int64, len(pkts))
	for i, p := range pkts {
		offs[i] = int64(len(out))
		out = append(out, p...)
	}
	return out, offs
}

func tsTestPacket(pid uint16, pusi bool, payload []byte) []byte {
	if len(payload) > tsPacketLen-4 {
		panic("ts test payload too large")
	}
	pkt := make([]byte, tsPacketLen)
	pkt[0] = 0x47
	pkt[1] = byte((pid >> 8) & 0x1F)
	pkt[2] = byte(pid & 0xFF)
	if pusi {
		pkt[1] |= 0x40
	}
	pkt[3] = 0x10
	copy(pkt[4:], payload)
	for i := 4 + len(payload); i < tsPacketLen; i++ {
		pkt[i] = 0xFF
	}
	return pkt
}

// tsTestPacketWithAF builds a TS packet with an adaptation field, leaving
// exactly len(payload) payload bytes at the end of the packet.
func tsTestPacketWithAF(pid uint16, pusi, rai bool, payload []byte) []byte {
	if len(payload) > tsPacketLen-5 {
		panic("ts test payload too large for adaptation packet")
	}
	adaptLen := tsPacketLen - 5 - len(payload)
	if rai && adaptLen < 1 {
		panic("ts test RAI needs adaptation field flags byte")
	}
	pkt := make([]byte, tsPacketLen)
	pkt[0] = 0x47
	pkt[1] = byte((pid >> 8) & 0x1F)
	pkt[2] = byte(pid & 0xFF)
	if pusi {
		pkt[1] |= 0x40
	}
	pkt[3] = 0x30
	pkt[4] = byte(adaptLen)
	if adaptLen >= 1 {
		if rai {
			pkt[5] = 0x40
		}
		for i := 6; i < 5+adaptLen; i++ {
			pkt[i] = 0xFF
		}
	}
	copy(pkt[5+adaptLen:], payload)
	return pkt
}

func tsTestPacketizePES(pid uint16, pes []byte) [][]byte {
	var pkts [][]byte
	for off := 0; off < len(pes); off += tsPacketLen - 4 {
		end := off + tsPacketLen - 4
		if end > len(pes) {
			end = len(pes)
		}
		pkts = append(pkts, tsTestPacket(pid, off == 0, pes[off:end]))
	}
	return pkts
}

func tsTestPESTime(v uint64, prefix byte) []byte {
	b := make([]byte, 5)
	b[0] = prefix
	encodePESTime(b, v)
	return b
}

// tsTestPES builds a PES packet with PTS only.
func tsTestPES(streamID byte, pts uint64, payload []byte) []byte {
	pes := []byte{0x00, 0x00, 0x01, streamID, 0x00, 0x00, 0x80, 0x80, 0x05}
	pes = append(pes, tsTestPESTime(pts, 0x21)...)
	return append(pes, payload...)
}

// tsTestPESWithDTS builds a PES packet with both PTS and DTS.
func tsTestPESWithDTS(streamID byte, pts, dts uint64, payload []byte) []byte {
	pes := []byte{0x00, 0x00, 0x01, streamID, 0x00, 0x00, 0x80, 0xC0, 0x0A}
	pes = append(pes, tsTestPESTime(pts, 0x31)...)
	pes = append(pes, tsTestPESTime(dts, 0x11)...)
	return append(pes, payload...)
}

func tsTestAnnexB(header []byte, payload []byte) []byte {
	out := []byte{0x00, 0x00, 0x00, 0x01}
	out = append(out, header...)
	return append(out, payload...)
}

// tsTestAVCPES builds an AVC PES with an IDR (or non-IDR) slice NAL.
func tsTestAVCPES(pts uint64, idr bool, extra int) []byte {
	nals := []byte{0x00, 0x00, 0x00, 0x01, 0x09, 0xF0}
	hdr := byte(0x41)
	if idr {
		hdr = 0x65
	}
	nals = append(nals, 0x00, 0x00, 0x00, 0x01, hdr)
	nals = append(nals, bytes.Repeat([]byte{0xAB}, extra)...)
	return tsTestPES(0xE0, pts, nals)
}

// tsTestHEVCPES builds an HEVC PES whose sole video NAL has nalType.
func tsTestHEVCPES(pts uint64, nalType byte, extra int) []byte {
	nals := tsTestAnnexB([]byte{nalType << 1, 0x01}, bytes.Repeat([]byte{0xCD}, extra))
	return tsTestPES(0xE0, pts, nals)
}

func tsTestAudioPES(pts uint64) []byte {
	return tsTestPES(0xC0, pts, []byte{0xFF, 0xF1, 0x50, 0x80, 0x02, 0x1F, 0xFC, 0x00, 0x00})
}

func tsTestWrapPSI(section []byte, pointer byte) []byte {
	payload := make([]byte, 1+int(pointer)+len(section))
	payload[0] = pointer
	for i := 0; i < int(pointer); i++ {
		payload[1+i] = 0xFF
	}
	copy(payload[1+int(pointer):], section)
	return payload
}

func tsTestPATVersion(pmtPID uint16, version byte) []byte {
	section := []byte{
		0x00, 0xB0, 0x0D,
		0x00, 0x01,
		version,
		0x00, 0x00,
		0x00, 0x01,
		byte(0xE0 | ((pmtPID >> 8) & 0x1F)), byte(pmtPID & 0xFF),
		0, 0, 0, 0,
	}
	return tsTestPacket(0, true, tsTestWrapPSI(section, 0))
}

func tsTestPAT(pmtPID uint16) []byte { return tsTestPATVersion(pmtPID, 0xC1) }

func tsTestPMTVersion(pmtPID uint16, version byte, streams ...tsTestStream) []byte {
	sectionLen := 13 + 5*len(streams)
	pcrPID := uint16(0x1FFF)
	if len(streams) > 0 {
		pcrPID = streams[0].pid
	}
	section := []byte{
		0x02, 0xB0 | byte((sectionLen>>8)&0x0F), byte(sectionLen),
		0x00, 0x01,
		version,
		0x00, 0x00,
		byte(0xE0 | ((pcrPID >> 8) & 0x1F)), byte(pcrPID & 0xFF),
		0xF0, 0x00,
	}
	for _, st := range streams {
		section = append(section,
			st.streamType,
			byte(0xE0|((st.pid>>8)&0x1F)), byte(st.pid&0xFF),
			0xF0, 0x00,
		)
	}
	section = append(section, 0, 0, 0, 0)
	return tsTestPacket(pmtPID, true, tsTestWrapPSI(section, 0))
}

func tsTestPMT(pmtPID uint16, streams ...tsTestStream) []byte {
	return tsTestPMTVersion(pmtPID, 0xC1, streams...)
}

func tsTestAVCStreams() []tsTestStream {
	return []tsTestStream{
		{streamType: 0x1B, pid: tsTestVideoPID},
		{streamType: 0x0F, pid: tsTestAudioPID},
	}
}

func feedIndexInChunks(idx *Index, data []byte, step int) {
	for i := 0; i < len(data); i += step {
		end := i + step
		if end > len(data) {
			end = len(data)
		}
		idx.Feed(data[i:end])
	}
}

func compareTSIndex(t *testing.T, label string, want, got *Index, bootOffsets ...int64) {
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
			t.Fatalf("%s: bootstrap at %d differs (got %d bytes want %d)", label, off, len(gb), len(wb))
		}
	}
}

func TestTSIndexKeyframesTimelineAndResolve(t *testing.T) {
	pat := tsTestPAT(tsTestPMTPID)
	pmt := tsTestPMT(tsTestPMTPID, tsTestAVCStreams()...)
	key1 := tsTestPacket(tsTestVideoPID, true, tsTestAVCPES(900000, true, 8))
	audio := tsTestPacket(tsTestAudioPID, true, tsTestAudioPES(900000))
	inter := tsTestPacket(tsTestVideoPID, true, tsTestAVCPES(903000, false, 8))
	key2 := tsTestPacket(tsTestVideoPID, true, tsTestAVCPES(909000, true, 8))
	stream, offs := tsTestJoin(pat, pmt, key1, audio, inter, key2)

	idx := NewIndex(FormatTS, IndexOptions{OriginSec: 2})
	idx.Feed(stream)
	kfs := idx.Keyframes()
	if len(kfs) != 2 {
		t.Fatalf("keyframes=%+v want 2", kfs)
	}
	if math.Abs(kfs[0].Sec-2.0) > 1e-9 || kfs[0].Offset != offs[2] {
		t.Fatalf("keyframe0=%+v want sec=2 offset=%d", kfs[0], offs[2])
	}
	if math.Abs(kfs[1].Sec-2.1) > 1e-9 || kfs[1].Offset != offs[5] {
		t.Fatalf("keyframe1=%+v want sec=2.1 offset=%d", kfs[1], offs[5])
	}
	if edge := idx.EdgeSec(); math.Abs(edge-2.1) > 1e-9 {
		t.Fatalf("EdgeSec=%v want 2.1", edge)
	}

	cases := []struct {
		from float64
		want int64
	}{
		{0, offs[2]},
		{2.0, offs[2]},
		{2.05, offs[2]},
		{2.1, offs[5]},
		{2.2, offs[5]},
		{100, offs[5]},
	}
	for _, tc := range cases {
		got, ok := idx.Resolve(tc.from)
		if !ok || got.Offset != tc.want {
			t.Fatalf("Resolve(%v)=%+v ok=%v want offset=%d", tc.from, got, ok, tc.want)
		}
	}

	wantBoot := append(append([]byte(nil), pat...), pmt...)
	for _, off := range []int64{offs[2], offs[5], offs[4]} {
		if got := idx.Bootstrap(off); !bytes.Equal(got, wantBoot) {
			t.Fatalf("Bootstrap(%d)=%d bytes want PAT+PMT (%d bytes)", off, len(got), len(wantBoot))
		}
	}
}

func TestTSIndexBootstrapPicksLatestPATPMTBeforeStart(t *testing.T) {
	pat1 := tsTestPATVersion(tsTestPMTPID, 0xC1)
	pmt1 := tsTestPMTVersion(tsTestPMTPID, 0xC1, tsTestAVCStreams()...)
	key1 := tsTestPacket(tsTestVideoPID, true, tsTestAVCPES(90000, true, 4))
	pat2 := tsTestPATVersion(tsTestPMTPID, 0xC3)
	pmt2 := tsTestPMTVersion(tsTestPMTPID, 0xC3, tsTestAVCStreams()...)
	key2 := tsTestPacket(tsTestVideoPID, true, tsTestAVCPES(180000, true, 4))
	stream, offs := tsTestJoin(pat1, pmt1, key1, pat2, pmt2, key2)

	idx := NewIndex(FormatTS, IndexOptions{})
	idx.Feed(stream)
	kfs := idx.Keyframes()
	if len(kfs) != 2 {
		t.Fatalf("keyframes=%+v want 2", kfs)
	}
	if kfs[0].Offset != offs[2] || kfs[1].Offset != offs[5] {
		t.Fatalf("keyframe offsets=%d,%d want %d,%d", kfs[0].Offset, kfs[1].Offset, offs[2], offs[5])
	}
	if math.Abs(kfs[1].Sec-1.0) > 1e-9 {
		t.Fatalf("keyframe1=%+v want sec=1.0", kfs[1])
	}

	pair1 := append(append([]byte(nil), pat1...), pmt1...)
	pair2 := append(append([]byte(nil), pat2...), pmt2...)
	if got := idx.Bootstrap(offs[2]); !bytes.Equal(got, pair1) {
		t.Fatalf("Bootstrap(key1) used wrong PSI packets")
	}
	if got := idx.Bootstrap(offs[5]); !bytes.Equal(got, pair2) {
		t.Fatalf("Bootstrap(key2) used wrong PSI packets")
	}
	// No PSI precedes offset 0: fall back to the earliest snapshots.
	if got := idx.Bootstrap(0); !bytes.Equal(got, pair1) {
		t.Fatalf("Bootstrap(0) fallback used wrong PSI packets")
	}
}

func TestTSIndexRAIAndNALKeyframes(t *testing.T) {
	pat := tsTestPAT(tsTestPMTPID)
	pmt := tsTestPMT(tsTestPMTPID, tsTestAVCStreams()...)

	// PES A: non-IDR, split across two TS packets with random_access_indicator
	// set on the continuation packet only.
	pesA := tsTestAVCPES(90000, false, 120)
	pktA1 := tsTestPacketWithAF(tsTestVideoPID, true, false, pesA[:100])
	pktA2 := tsTestPacketWithAF(tsTestVideoPID, false, true, pesA[100:120])
	// PES B: non-IDR without RAI, not a keyframe.
	pktB := tsTestPacket(tsTestVideoPID, true, tsTestAVCPES(180000, false, 12))
	// PES C: IDR, keyframe.
	pktC := tsTestPacket(tsTestVideoPID, true, tsTestAVCPES(270000, true, 12))
	stream, offs := tsTestJoin(pat, pmt, pktA1, pktA2, pktB, pktC)

	idx := NewIndex(FormatTS, IndexOptions{})
	idx.Feed(stream)
	kfs := idx.Keyframes()
	if len(kfs) != 2 {
		t.Fatalf("AVC keyframes=%+v want 2", kfs)
	}
	if kfs[0].Offset != offs[2] || math.Abs(kfs[0].Sec) > 1e-9 {
		t.Fatalf("AVC keyframe0=%+v want offset=%d sec=0", kfs[0], offs[2])
	}
	if kfs[1].Offset != offs[5] || math.Abs(kfs[1].Sec-2.0) > 1e-9 {
		t.Fatalf("AVC keyframe1=%+v want offset=%d sec=2", kfs[1], offs[5])
	}

	// HEVC: IRAP NAL types 16..23 are keyframes, TRAIL is not.
	hevcPMT := tsTestPMT(tsTestPMTPID, tsTestStream{streamType: 0x24, pid: tsTestVideoPID})
	h1 := tsTestPacket(tsTestVideoPID, true, tsTestHEVCPES(90000, 19, 8))
	h2 := tsTestPacket(tsTestVideoPID, true, tsTestHEVCPES(180000, 1, 8))
	h3 := tsTestPacket(tsTestVideoPID, true, tsTestHEVCPES(270000, 16, 8))
	hevcStream, hevcOffs := tsTestJoin(pat, hevcPMT, h1, h2, h3)
	hevc := NewIndex(FormatTS, IndexOptions{OriginSec: 1})
	hevc.Feed(hevcStream)
	hk := hevc.Keyframes()
	if len(hk) != 2 {
		t.Fatalf("HEVC keyframes=%+v want 2", hk)
	}
	if hk[0].Offset != hevcOffs[2] || math.Abs(hk[0].Sec-1.0) > 1e-9 {
		t.Fatalf("HEVC keyframe0=%+v want offset=%d sec=1", hk[0], hevcOffs[2])
	}
	if hk[1].Offset != hevcOffs[4] || math.Abs(hk[1].Sec-3.0) > 1e-9 {
		t.Fatalf("HEVC keyframe1=%+v want offset=%d sec=3", hk[1], hevcOffs[4])
	}
}

func TestTSIndexPESHeaderAndNALAcrossPacketsAndChunks(t *testing.T) {
	pat := tsTestPAT(tsTestPMTPID)
	pmt := tsTestPMT(tsTestPMTPID, tsTestAVCStreams()...)

	// Keyframe PES: header spans TS packets (first packet only carries 8 bytes
	// of PES, so PTS bytes cross into the next packet) and the IDR NAL spans
	// multiple packets.
	pes1 := tsTestAVCPES(900000, true, 500)
	pes2 := tsTestPacket(tsTestVideoPID, true, tsTestAVCPES(909000, false, 8))
	pkts := [][]byte{pat, pmt, tsTestPacketWithAF(tsTestVideoPID, true, false, pes1[:8])}
	for off := 8; off < len(pes1); off += 180 {
		end := off + 180
		if end > len(pes1) {
			end = len(pes1)
		}
		pkts = append(pkts, tsTestPacket(tsTestVideoPID, false, pes1[off:end]))
	}
	pkts = append(pkts, pes2)
	stream, offs := tsTestJoin(pkts...)

	whole := NewIndex(FormatTS, IndexOptions{OriginSec: 1})
	whole.Feed(stream)
	kfs := whole.Keyframes()
	if len(kfs) != 1 {
		t.Fatalf("keyframes=%+v want 1", kfs)
	}
	if kfs[0].Offset != offs[2] || math.Abs(kfs[0].Sec-1.0) > 1e-9 {
		t.Fatalf("keyframe=%+v want offset=%d sec=1", kfs[0], offs[2])
	}
	if edge := whole.EdgeSec(); math.Abs(edge-1.1) > 1e-9 {
		t.Fatalf("EdgeSec=%v want 1.1", edge)
	}

	byByte := NewIndex(FormatTS, IndexOptions{OriginSec: 1})
	for i := range stream {
		byByte.Feed(stream[i : i+1])
	}
	compareTSIndex(t, "byte-by-byte", whole, byByte, offs[2])

	chunked := NewIndex(FormatTS, IndexOptions{OriginSec: 1})
	feedIndexInChunks(chunked, stream, 17)
	compareTSIndex(t, "17-byte chunks", whole, chunked, offs[2])
}

func TestTSIndexPTS33BitWrap(t *testing.T) {
	pat := tsTestPAT(tsTestPMTPID)
	pmt := tsTestPMT(tsTestPMTPID, tsTestAVCStreams()...)
	base := uint64(1<<33) - 90000
	key1 := tsTestPacket(tsTestVideoPID, true, tsTestAVCPES(base, true, 4))
	key2 := tsTestPacket(tsTestVideoPID, true, tsTestAVCPES(45000, true, 4)) // wrapped: base + 135000
	stream, offs := tsTestJoin(pat, pmt, key1, key2)

	idx := NewIndex(FormatTS, IndexOptions{OriginSec: 0.5})
	idx.Feed(stream)
	kfs := idx.Keyframes()
	if len(kfs) != 2 {
		t.Fatalf("keyframes=%+v want 2", kfs)
	}
	if math.Abs(kfs[0].Sec-0.5) > 1e-9 {
		t.Fatalf("keyframe0=%+v want sec=0.5", kfs[0])
	}
	if math.Abs(kfs[1].Sec-2.0) > 1e-9 || kfs[1].Offset != offs[3] {
		t.Fatalf("keyframe1=%+v want sec=2.0 offset=%d", kfs[1], offs[3])
	}
	if edge := idx.EdgeSec(); math.Abs(edge-2.0) > 1e-9 {
		t.Fatalf("EdgeSec=%v want 2.0", edge)
	}
	if got, _ := idx.Resolve(1.2); got.Offset != offs[2] {
		t.Fatalf("Resolve(1.2)=%+v want offset=%d", got, offs[2])
	}
	if got, _ := idx.Resolve(2.0); got.Offset != offs[3] {
		t.Fatalf("Resolve(2.0)=%+v want offset=%d", got, offs[3])
	}
}

func TestTSIndexAudioOnlyFallback(t *testing.T) {
	pat := tsTestPAT(tsTestPMTPID)
	pmt := tsTestPMT(tsTestPMTPID, tsTestStream{streamType: 0x0F, pid: tsTestAudioPID})
	a1 := tsTestPacket(tsTestAudioPID, true, tsTestAudioPES(90000))
	a2 := tsTestPacket(tsTestAudioPID, true, tsTestAudioPES(93600))
	stream, offs := tsTestJoin(pat, pmt, a1, a2)

	idx := NewIndex(FormatTS, IndexOptions{})
	idx.Feed(stream)
	kfs := idx.Keyframes()
	if len(kfs) != 2 {
		t.Fatalf("audio-only keyframes=%+v want 2", kfs)
	}
	if kfs[0].Offset != offs[2] || math.Abs(kfs[0].Sec) > 1e-9 {
		t.Fatalf("audio keyframe0=%+v want offset=%d sec=0", kfs[0], offs[2])
	}
	if kfs[1].Offset != offs[3] || math.Abs(kfs[1].Sec-0.04) > 1e-9 {
		t.Fatalf("audio keyframe1=%+v want offset=%d sec=0.04", kfs[1], offs[3])
	}
	if edge := idx.EdgeSec(); math.Abs(edge-0.04) > 1e-9 {
		t.Fatalf("audio EdgeSec=%v want 0.04", edge)
	}
	wantBoot := append(append([]byte(nil), pat...), pmt...)
	if got := idx.Bootstrap(offs[2]); !bytes.Equal(got, wantBoot) {
		t.Fatalf("audio-only bootstrap mismatch")
	}

	// AudioOnly option forces audio keyframes even when the PMT also lists video.
	pmtBoth := tsTestPMT(tsTestPMTPID, tsTestAVCStreams()...)
	vkey := tsTestPacket(tsTestVideoPID, true, tsTestAVCPES(90000, true, 4))
	a3 := tsTestPacket(tsTestAudioPID, true, tsTestAudioPES(90000))
	a4 := tsTestPacket(tsTestAudioPID, true, tsTestAudioPES(93600))
	bothStream, bothOffs := tsTestJoin(pat, pmtBoth, vkey, a3, a4)
	audioOnly := NewIndex(FormatTS, IndexOptions{AudioOnly: true})
	audioOnly.Feed(bothStream)
	ak := audioOnly.Keyframes()
	if len(ak) != 2 {
		t.Fatalf("AudioOnly keyframes=%+v want 2 audio PES starts", ak)
	}
	if ak[0].Offset != bothOffs[3] || ak[1].Offset != bothOffs[4] {
		t.Fatalf("AudioOnly keyframe offsets=%d,%d want %d,%d", ak[0].Offset, ak[1].Offset, bothOffs[3], bothOffs[4])
	}
}

func TestTSIndexResyncAndChunkBoundaries(t *testing.T) {
	pat := tsTestPAT(tsTestPMTPID)
	pmt := tsTestPMT(tsTestPMTPID, tsTestAVCStreams()...)
	key := tsTestPacket(tsTestVideoPID, true, tsTestAVCPES(90000, true, 20))
	inter := tsTestPacket(tsTestVideoPID, true, tsTestAVCPES(180000, false, 20))
	stream, offs := tsTestJoin(pat, pmt, key, inter)
	garbage := []byte{0x11, 0x22, 0x33}
	full := append(append([]byte(nil), garbage...), stream...)

	whole := NewIndex(FormatTS, IndexOptions{OriginSec: 3})
	whole.Feed(full)
	kfs := whole.Keyframes()
	if len(kfs) != 1 {
		t.Fatalf("keyframes=%+v want 1", kfs)
	}
	wantOff := int64(len(garbage)) + offs[2]
	if kfs[0].Offset != wantOff || math.Abs(kfs[0].Sec-3.0) > 1e-9 {
		t.Fatalf("keyframe=%+v want offset=%d sec=3", kfs[0], wantOff)
	}
	if edge := whole.EdgeSec(); math.Abs(edge-4.0) > 1e-9 {
		t.Fatalf("EdgeSec=%v want 4.0", edge)
	}

	byByte := NewIndex(FormatTS, IndexOptions{OriginSec: 3})
	for i := range full {
		byByte.Feed(full[i : i+1])
	}
	compareTSIndex(t, "byte-by-byte", whole, byByte, wantOff)

	chunked := NewIndex(FormatTS, IndexOptions{OriginSec: 3})
	feedIndexInChunks(chunked, full, 13)
	compareTSIndex(t, "13-byte chunks", whole, chunked, wantOff)

	// No PSI at all means no bootstrap prefix.
	empty := NewIndex(FormatTS, IndexOptions{})
	if got := empty.Bootstrap(0); got != nil {
		t.Fatalf("empty TS bootstrap=%v want nil", got)
	}
}

func tsTestSetCC(pkt []byte, cc byte) []byte {
	cp := append([]byte(nil), pkt...)
	cp[3] = (cp[3] & 0xF0) | (cc & 0x0F)
	return cp
}

// tsTestMutatePSILastByte changes the last CRC byte of a single-packet PAT/PMT
// so the section content differs while the table stays parseable.
func tsTestMutatePSILastByte(pkt []byte, b byte) []byte {
	cp := append([]byte(nil), pkt...)
	if len(cp) < 8 {
		return cp
	}
	secLen := int(cp[6]&0x0F)<<8 | int(cp[7])
	last := 5 + 3 + secLen - 1
	if last >= 5 && last < len(cp) {
		cp[last] = b
	}
	return cp
}

func TestTSIndexSignedTimelineAndDiscontinuities(t *testing.T) {
	pat := tsTestPAT(tsTestPMTPID)
	pmt := tsTestPMT(tsTestPMTPID, tsTestAVCStreams()...)

	t.Run("small backward PTS step is ignored", func(t *testing.T) {
		p1 := tsTestPacket(tsTestVideoPID, true, tsTestAVCPES(900000, false, 4))
		p2 := tsTestPacket(tsTestVideoPID, true, tsTestAVCPES(897000, true, 4)) // -33ms IDR must not be indexed
		p3 := tsTestPacket(tsTestVideoPID, true, tsTestAVCPES(903600, true, 4)) // +40ms IDR
		stream, offs := tsTestJoin(pat, pmt, p1, p2, p3)
		idx := NewIndex(FormatTS, IndexOptions{OriginSec: 1})
		idx.Feed(stream)
		kfs := idx.Keyframes()
		if len(kfs) != 1 {
			t.Fatalf("keyframes=%+v want only the p3 keyframe", kfs)
		}
		if kfs[0].Offset != offs[4] || math.Abs(kfs[0].Sec-1.04) > 1e-9 {
			t.Fatalf("keyframe=%+v want offset=%d sec=1.04", kfs[0], offs[4])
		}
		if edge := idx.EdgeSec(); math.Abs(edge-1.04) > 1e-9 {
			t.Fatalf("EdgeSec=%v want 1.04", edge)
		}
	})

	t.Run("backward jump over two seconds reanchors at edge", func(t *testing.T) {
		p1 := tsTestPacket(tsTestVideoPID, true, tsTestAVCPES(900000, false, 4))
		p2 := tsTestPacket(tsTestVideoPID, true, tsTestAVCPES(100000, true, 4)) // -8.9s
		p3 := tsTestPacket(tsTestVideoPID, true, tsTestAVCPES(190000, false, 4))
		stream, offs := tsTestJoin(pat, pmt, p1, p2, p3)
		idx := NewIndex(FormatTS, IndexOptions{OriginSec: 2})
		idx.Feed(stream)
		kfs := idx.Keyframes()
		if len(kfs) != 1 {
			t.Fatalf("keyframes=%+v want 1 (reanchored keyframe)", kfs)
		}
		if kfs[0].Offset != offs[3] || math.Abs(kfs[0].Sec-2.0) > 1e-9 {
			t.Fatalf("keyframe=%+v want offset=%d sec=2.0", kfs[0], offs[3])
		}
		if edge := idx.EdgeSec(); math.Abs(edge-3.0) > 1e-9 {
			t.Fatalf("EdgeSec=%v want 3.0 (reanchored at edge, then +1s)", edge)
		}
	})

	t.Run("forward jump beyond 2^32 ticks reanchors at edge", func(t *testing.T) {
		huge := uint64(900000) + (1 << 32) + 9000
		p1 := tsTestPacket(tsTestVideoPID, true, tsTestAVCPES(900000, true, 4))
		p2 := tsTestPacket(tsTestVideoPID, true, tsTestAVCPES(huge, true, 4))
		p3 := tsTestPacket(tsTestVideoPID, true, tsTestAVCPES(huge+9000, true, 4))
		stream, offs := tsTestJoin(pat, pmt, p1, p2, p3)
		idx := NewIndex(FormatTS, IndexOptions{})
		idx.Feed(stream)
		kfs := idx.Keyframes()
		if len(kfs) != 2 {
			t.Fatalf("keyframes=%+v want 2", kfs)
		}
		if kfs[0].Offset != offs[2] || math.Abs(kfs[0].Sec) > 1e-9 {
			t.Fatalf("keyframe0=%+v want offset=%d sec=0", kfs[0], offs[2])
		}
		if kfs[1].Offset != offs[4] || math.Abs(kfs[1].Sec-0.1) > 1e-9 {
			t.Fatalf("keyframe1=%+v want offset=%d sec=0.1", kfs[1], offs[4])
		}
		if edge := idx.EdgeSec(); math.Abs(edge-0.1) > 1e-9 {
			t.Fatalf("EdgeSec=%v want 0.1 (must not jump by ~26h or ~13h)", edge)
		}
	})

	t.Run("normal forward PTS still advances", func(t *testing.T) {
		p1 := tsTestPacket(tsTestVideoPID, true, tsTestAVCPES(900000, true, 4))
		p2 := tsTestPacket(tsTestVideoPID, true, tsTestAVCPES(945000, true, 4))
		stream, _ := tsTestJoin(pat, pmt, p1, p2)
		idx := NewIndex(FormatTS, IndexOptions{})
		idx.Feed(stream)
		if edge := idx.EdgeSec(); math.Abs(edge-0.5) > 1e-9 {
			t.Fatalf("EdgeSec=%v want 0.5", edge)
		}
	})
}

func TestTSIndexPSISnapshotDedupAndCap(t *testing.T) {
	pat := tsTestPAT(tsTestPMTPID)
	pmt := tsTestPMT(tsTestPMTPID, tsTestAVCStreams()...)

	// Same PAT resent 5 times with an incremented continuity_counter: only one
	// snapshot is kept.
	var patResends [][]byte
	for cc := 0; cc < 5; cc++ {
		patResends = append(patResends, tsTestSetCC(pat, byte(cc)))
	}
	stream, _ := tsTestJoin(patResends...)
	idx := NewIndex(FormatTS, IndexOptions{})
	idx.Feed(stream)
	p := idx.parser.(*tsIndexParser)
	if len(p.patSnaps) != 1 {
		t.Fatalf("PAT resends stored %d snapshots want 1", len(p.patSnaps))
	}
	if !bytes.Equal(p.patSnaps[0].pkt, patResends[0]) {
		t.Fatal("first PAT snapshot bytes changed")
	}

	// Same PMT resent with varying continuity_counter: only one snapshot.
	pmtPkts := [][]byte{pat}
	for cc := 0; cc < 5; cc++ {
		pmtPkts = append(pmtPkts, tsTestSetCC(pmt, byte(cc)))
	}
	pmtStream, _ := tsTestJoin(pmtPkts...)
	idxPMT := NewIndex(FormatTS, IndexOptions{})
	idxPMT.Feed(pmtStream)
	pPMT := idxPMT.parser.(*tsIndexParser)
	if len(pPMT.pmtSnaps) != 1 {
		t.Fatalf("PMT resends stored %d snapshots want 1", len(pPMT.pmtSnaps))
	}

	// 70 distinct PAT sections: history is capped at the most recent 64.
	var distinctPATs [][]byte
	for i := 0; i < 70; i++ {
		distinctPATs = append(distinctPATs, tsTestMutatePSILastByte(pat, byte(i+1)))
	}
	patCapStream, patCapOffs := tsTestJoin(distinctPATs...)
	patCapIdx := NewIndex(FormatTS, IndexOptions{})
	patCapIdx.Feed(patCapStream)
	pc := patCapIdx.parser.(*tsIndexParser)
	if len(pc.patSnaps) != maxPSISnapshots {
		t.Fatalf("PAT snapshots=%d want cap %d", len(pc.patSnaps), maxPSISnapshots)
	}
	if pc.patSnaps[0].offset != patCapOffs[70-maxPSISnapshots] {
		t.Fatalf("PAT first retained offset=%d want %d", pc.patSnaps[0].offset, patCapOffs[70-maxPSISnapshots])
	}
	if pc.patSnaps[len(pc.patSnaps)-1].offset != patCapOffs[69] {
		t.Fatalf("PAT last offset=%d want %d", pc.patSnaps[len(pc.patSnaps)-1].offset, patCapOffs[69])
	}

	// 70 distinct PMT sections after one PAT: PMT history is capped at 64 too.
	pmtCapPkts := [][]byte{pat}
	for i := 0; i < 70; i++ {
		pmtCapPkts = append(pmtCapPkts, tsTestMutatePSILastByte(pmt, byte(i+1)))
	}
	pmtCapStream, pmtCapOffs := tsTestJoin(pmtCapPkts...)
	pmtCapIdx := NewIndex(FormatTS, IndexOptions{})
	pmtCapIdx.Feed(pmtCapStream)
	pm := pmtCapIdx.parser.(*tsIndexParser)
	if len(pm.pmtSnaps) != maxPSISnapshots {
		t.Fatalf("PMT snapshots=%d want cap %d", len(pm.pmtSnaps), maxPSISnapshots)
	}
	if pm.pmtSnaps[0].offset != pmtCapOffs[1+70-maxPSISnapshots] {
		t.Fatalf("PMT first retained offset=%d want %d", pm.pmtSnaps[0].offset, pmtCapOffs[1+70-maxPSISnapshots])
	}
	if pm.pmtSnaps[len(pm.pmtSnaps)-1].offset != pmtCapOffs[70] {
		t.Fatalf("PMT last offset=%d want %d", pm.pmtSnaps[len(pm.pmtSnaps)-1].offset, pmtCapOffs[70])
	}
	// Bootstrap at the end of the stream uses the latest retained snapshots.
	boot := pmtCapIdx.Bootstrap(pmtCapOffs[70] + tsPacketLen)
	wantBoot := append(append([]byte(nil), pat...), pmtCapPkts[70]...)
	if !bytes.Equal(boot, wantBoot) {
		t.Fatalf("bootstrap did not use retained latest PAT+PMT")
	}
}
