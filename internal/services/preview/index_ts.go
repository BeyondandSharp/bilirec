package preview

import (
	"bytes"
	"sort"
)

const (
	tsPacketLen = 188
	// tsPTSMask is the 33-bit PTS/DTS counter mask (90 kHz clock, wraps ~26.5h).
	tsPTSMask = (uint64(1) << 33) - 1
	tsClock   = 90000.0
	// tsBackwardToleranceSec is how far a PES timestamp may fall behind the
	// already observed media time (e.g. B-frame PTS reordering) before it is
	// treated as a discontinuity instead of being ignored.
	tsBackwardToleranceSec = 2.0
	// maxPSISnapshots bounds PAT and PMT snapshot histories independently.
	maxPSISnapshots = 64
)

// tsPacketHeader is the subset of a TS packet header needed by the preview
// indexer and TS timestamp rebaser.
type tsPacketHeader struct {
	pid          uint16
	pusi         bool
	hasPayload   bool
	payloadStart int
	rai          bool // adaptation field random_access_indicator
}

// parseTSHeader parses a complete 188-byte TS packet. ok is false when the
// packet is not a valid sync-aligned TS packet.
func parseTSHeader(pkt []byte) (tsPacketHeader, bool) {
	var h tsPacketHeader
	if len(pkt) < tsPacketLen || pkt[0] != 0x47 {
		return h, false
	}
	h.pid = uint16(pkt[1]&0x1F)<<8 | uint16(pkt[2])
	h.pusi = pkt[1]&0x40 != 0
	afc := (pkt[3] >> 4) & 0x03
	if afc == 0 {
		return h, false
	}
	idx := 4
	if afc&0x02 != 0 {
		if idx >= tsPacketLen {
			return h, false
		}
		adaptLen := int(pkt[4])
		if adaptLen >= 1 && idx+1 < tsPacketLen {
			h.rai = pkt[idx+1]&0x40 != 0
		}
		idx = 5 + adaptLen
	}
	if idx > tsPacketLen {
		idx = tsPacketLen
	}
	h.payloadStart = idx
	h.hasPayload = afc&0x01 != 0 && idx < tsPacketLen
	return h, true
}

// tsPSISection extracts a PSI section from a PUSI payload, tolerating sources
// that omit the pointer_field (payload starts directly with table_id).
func tsPSISection(payload []byte, tableID byte) []byte {
	if len(payload) == 0 {
		return nil
	}
	ptr := int(payload[0])
	if 1+ptr < len(payload) && payload[1+ptr] == tableID {
		return payload[1+ptr:]
	}
	if payload[0] == tableID {
		return payload
	}
	return nil
}

// parseTSPATSection parses a PAT section and returns the first non-zero
// program's PMT PID.
func parseTSPATSection(payload []byte) (pmtPID uint16, ok bool) {
	sec := tsPSISection(payload, 0x00)
	if len(sec) < 12 || sec[0] != 0x00 {
		return 0, false
	}
	secLen := int(sec[1]&0x0F)<<8 | int(sec[2])
	if secLen < 9 || 3+secLen > len(sec) {
		return 0, false
	}
	end := 3 + secLen - 4 // exclude CRC
	for i := 8; i+4 <= end; i += 4 {
		program := uint16(sec[i])<<8 | uint16(sec[i+1])
		pid := uint16(sec[i+2]&0x1F)<<8 | uint16(sec[i+3])
		if program != 0 {
			return pid, true
		}
	}
	return 0, false
}

func isVideoStreamType(st byte) bool {
	switch st {
	case 0x01, 0x02, 0x10, 0x1B, 0x24:
		return true
	}
	return false
}

func isAudioStreamType(st byte) bool {
	switch st {
	case 0x03, 0x04, 0x0F, 0x11:
		return true
	}
	return false
}

// parseTSPMTSection parses a PMT section and returns the first video and audio
// elementary PIDs (and their stream types).
func parseTSPMTSection(payload []byte) (videoPID, audioPID uint16, videoType, audioType byte, ok bool) {
	sec := tsPSISection(payload, 0x02)
	if len(sec) < 16 || sec[0] != 0x02 {
		return 0, 0, 0, 0, false
	}
	secLen := int(sec[1]&0x0F)<<8 | int(sec[2])
	if secLen < 13 || 3+secLen > len(sec) {
		return 0, 0, 0, 0, false
	}
	end := 3 + secLen - 4
	progInfoLen := int(sec[10]&0x0F)<<8 | int(sec[11])
	i := 12 + progInfoLen
	for i+5 <= end {
		st := sec[i]
		pid := uint16(sec[i+1]&0x1F)<<8 | uint16(sec[i+2])
		esLen := int(sec[i+3]&0x0F)<<8 | int(sec[i+4])
		if videoPID == 0 && isVideoStreamType(st) {
			videoPID = pid
			videoType = st
		}
		if audioPID == 0 && isAudioStreamType(st) {
			audioPID = pid
			audioType = st
		}
		i += 5 + esLen
	}
	return videoPID, audioPID, videoType, audioType, true
}

// parsePESHeaderPrefix parses the fixed PES header fields and any PTS/DTS from
// hdr (which must start at the PES start code and include the PTS/DTS bytes).
func parsePESHeaderPrefix(hdr []byte) (pts, dts uint64, hasPTS, hasDTS bool, headerLen int, ok bool) {
	if len(hdr) < 9 {
		return 0, 0, false, false, 0, false
	}
	if hdr[0] != 0 || hdr[1] != 0 || hdr[2] != 1 {
		return 0, 0, false, false, 0, false
	}
	headerLen = 9 + int(hdr[8])
	flags := hdr[7] >> 6
	if flags&0x2 != 0 && len(hdr) >= 14 {
		pts = decodePESTime(hdr[9:14])
		hasPTS = true
	}
	if flags == 0x3 && len(hdr) >= 19 {
		dts = decodePESTime(hdr[14:19])
		hasDTS = true
	}
	return pts, dts, hasPTS, hasDTS, headerLen, true
}

// decodePESTime decodes a 5-byte PES PTS/DTS field into its 33-bit value.
func decodePESTime(b []byte) uint64 {
	if len(b) < 5 {
		return 0
	}
	v := (uint64(b[0]>>1)&0x07)<<30 |
		uint64(b[1])<<22 |
		(uint64(b[2])>>1)<<15 |
		uint64(b[3])<<7 |
		(uint64(b[4]) >> 1)
	return v & tsPTSMask
}

// encodePESTime writes v into a 5-byte PES PTS/DTS field, preserving the
// field's prefix nibble and marker bits already in dst.
func encodePESTime(dst []byte, v uint64) {
	if len(dst) < 5 {
		return
	}
	v &= tsPTSMask
	dst[0] = (dst[0] & 0xF1) | byte((v>>29)&0x0E)
	dst[1] = byte(v >> 22)
	dst[2] = byte(0x01 | ((v >> 14) & 0xFE))
	dst[3] = byte(v >> 7)
	dst[4] = byte(0x01 | ((v << 1) & 0xFE))
}

type psiSnapshot struct {
	offset int64
	pkt    []byte
	// section is the PSI section content (table_id through CRC, excluding the
	// pointer_field, TS stuffing and TS header) used for duplicate detection.
	section []byte
}

// tsPSISectionExact returns the exact PSI section bytes (3-byte header plus
// section_length bytes, i.e. including CRC) or nil when malformed.
func tsPSISectionExact(payload []byte, tableID byte) []byte {
	sec := tsPSISection(payload, tableID)
	if len(sec) < 3 {
		return nil
	}
	secLen := int(sec[1]&0x0F)<<8 | int(sec[2])
	total := 3 + secLen
	if total < 3 || total > len(sec) {
		return nil
	}
	return sec[:total]
}

// appendPSISnapshot records a PAT/PMT packet snapshot. Duplicates are detected
// by section content, so resends with an incremented continuity_counter (or
// different pointer_field stuffing) do not grow the history. Each history keeps
// at most maxPSISnapshots recent entries.
func appendPSISnapshot(snaps []psiSnapshot, off int64, pkt, section []byte) []psiSnapshot {
	if n := len(snaps); n > 0 && bytes.Equal(snaps[n-1].section, section) {
		return snaps
	}
	snaps = append(snaps, psiSnapshot{
		offset:  off,
		pkt:     append([]byte(nil), pkt...),
		section: append([]byte(nil), section...),
	})
	if len(snaps) > maxPSISnapshots {
		snaps = append([]psiSnapshot(nil), snaps[len(snaps)-maxPSISnapshots:]...)
	}
	return snaps
}

// pickPSISnapshot returns the latest snapshot at or before startOffset, falling
// back to the earliest snapshot when none precedes it.
func pickPSISnapshot(snaps []psiSnapshot, startOffset int64) []byte {
	if len(snaps) == 0 {
		return nil
	}
	i := sort.Search(len(snaps), func(i int) bool { return snaps[i].offset > startOffset })
	if i > 0 {
		return snaps[i-1].pkt
	}
	return snaps[0].pkt
}

type tsPESIndexState struct {
	active      bool
	startOffset int64
	keyframe    bool
	emitted     bool
	ptsKnown    bool
	mediaSec    float64
	validPES    bool
	hdr         []byte
	hdrComplete bool
	nalCarry    []byte
}

type tsIndexParser struct {
	idx          *Index
	audioOnlyOpt bool

	pending    []byte
	pendingOff int64

	havePAT  bool
	pmtPID   uint16
	patSnaps []psiSnapshot
	pmtSnaps []psiSnapshot

	videoPID  uint16
	audioPID  uint16
	videoType byte
	targetPID uint16

	// Timeline mapping state: pts -> mediaSec is anchored at anchorPTS ->
	// anchorMediaSec using a signed 33-bit difference. The edge is monotonic.
	timelineAnchored bool
	anchorPTS        uint64
	anchorMediaSec   float64
	edgeMediaSec     float64

	pes tsPESIndexState
}

func newTSIndexParser(idx *Index, audioOnly bool) *tsIndexParser {
	return &tsIndexParser{idx: idx, audioOnlyOpt: audioOnly}
}

func (p *tsIndexParser) feed(chunk []byte, offset int64) {
	if len(p.pending) > 0 {
		p.pending = append(p.pending, chunk...)
		n := p.process(p.pending, p.pendingOff)
		p.retain(p.pending, p.pendingOff, n)
		return
	}
	n := p.process(chunk, offset)
	p.retain(chunk, offset, n)
}

func (p *tsIndexParser) retain(data []byte, base int64, n int) {
	if n >= len(data) {
		p.pending = nil
		p.pendingOff = base + int64(n)
		return
	}
	p.pending = append([]byte(nil), data[n:]...)
	p.pendingOff = base + int64(n)
}

func (p *tsIndexParser) process(data []byte, base int64) int {
	i := 0
	for i+tsPacketLen <= len(data) {
		if data[i] != 0x47 {
			i++
			continue
		}
		p.onPacket(data[i:i+tsPacketLen], base+int64(i))
		i += tsPacketLen
	}
	return i
}

func (p *tsIndexParser) onPacket(pkt []byte, off int64) {
	h, ok := parseTSHeader(pkt)
	if !ok {
		return
	}
	if h.pid == 0 {
		if h.hasPayload && h.pusi {
			p.tryPAT(pkt, h, off)
		}
		return
	}
	if p.havePAT && h.pid == p.pmtPID {
		if h.hasPayload && h.pusi {
			p.tryPMT(pkt, h, off)
		}
		return
	}
	if p.targetPID == 0 || h.pid != p.targetPID {
		return
	}
	p.onTargetPacket(pkt, h, off)
}

func (p *tsIndexParser) tryPAT(pkt []byte, h tsPacketHeader, off int64) {
	payload := pkt[h.payloadStart:]
	pmtPID, ok := parseTSPATSection(payload)
	if !ok {
		return
	}
	if section := tsPSISectionExact(payload, 0x00); len(section) > 0 {
		p.patSnaps = appendPSISnapshot(p.patSnaps, off, pkt, section)
	}
	p.pmtPID = pmtPID
	p.havePAT = true
}

func (p *tsIndexParser) tryPMT(pkt []byte, h tsPacketHeader, off int64) {
	payload := pkt[h.payloadStart:]
	videoPID, audioPID, videoType, _, ok := parseTSPMTSection(payload)
	if !ok {
		return
	}
	if section := tsPSISectionExact(payload, 0x02); len(section) > 0 {
		p.pmtSnaps = appendPSISnapshot(p.pmtSnaps, off, pkt, section)
	}
	p.videoPID = videoPID
	p.audioPID = audioPID
	p.videoType = videoType
	p.selectTarget()
}

func (p *tsIndexParser) selectTarget() {
	next := uint16(0)
	if p.audioOnlyOpt {
		next = p.audioPID
	} else if p.videoPID != 0 {
		next = p.videoPID
	} else {
		next = p.audioPID
	}
	if next != p.targetPID {
		p.finishPES()
		p.targetPID = next
	}
}

func (p *tsIndexParser) tracksVideo() bool {
	return !p.audioOnlyOpt && p.videoPID != 0 && p.targetPID == p.videoPID
}

func (p *tsIndexParser) onTargetPacket(pkt []byte, h tsPacketHeader, off int64) {
	audioMode := !p.tracksVideo()
	if h.pusi {
		p.finishPES()
		if !h.hasPayload {
			// A PUSI packet without payload cannot start a parseable PES; drop
			// the previous PES and wait for the next PES start.
			return
		}
		p.pes = tsPESIndexState{
			active:      true,
			startOffset: off,
			keyframe:    audioMode || h.rai,
		}
		p.feedPESPayload(pkt[h.payloadStart:])
		return
	}
	if !p.pes.active {
		return
	}
	if h.rai && p.tracksVideo() {
		p.pes.keyframe = true
		p.maybeEmitKeyframe()
	}
	if h.hasPayload {
		p.feedPESPayload(pkt[h.payloadStart:])
	}
}

func (p *tsIndexParser) finishPES() {
	if p.pes.active {
		p.maybeEmitKeyframe()
	}
	p.pes = tsPESIndexState{}
}

// feedPESPayload accumulates the PES header across TS packets (and chunk
// boundaries) and scans the elementary stream for IDR/IRAP NALs afterwards.
func (p *tsIndexParser) feedPESPayload(payload []byte) {
	pes := &p.pes
	off := 0
	for off < len(payload) && !pes.hdrComplete {
		if len(pes.hdr) < 9 {
			take := 9 - len(pes.hdr)
			if take > len(payload)-off {
				take = len(payload) - off
			}
			pes.hdr = append(pes.hdr, payload[off:off+take]...)
			off += take
			if len(pes.hdr) < 9 {
				continue
			}
			if pes.hdr[0] != 0 || pes.hdr[1] != 0 || pes.hdr[2] != 1 {
				// Not a PES packet; release without touching payload.
				pes.hdrComplete = true
				break
			}
		}
		total := 9 + int(pes.hdr[8])
		if len(pes.hdr) < total {
			take := total - len(pes.hdr)
			if take > len(payload)-off {
				take = len(payload) - off
			}
			pes.hdr = append(pes.hdr, payload[off:off+take]...)
			off += take
			if len(pes.hdr) < total {
				continue
			}
		}
		pes.hdrComplete = true
		p.onPESHeader()
	}
	if off < len(payload) && pes.hdrComplete && pes.validPES {
		p.scanPESNals(payload[off:])
	}
}

func (p *tsIndexParser) onPESHeader() {
	pes := &p.pes
	pts, _, hasPTS, _, _, ok := parsePESHeaderPrefix(pes.hdr)
	if !ok {
		return
	}
	pes.validPES = true
	if !hasPTS {
		return
	}
	mediaSec, accepted := p.tsMediaSec(pts)
	if !accepted {
		// Reordered unit (small backward PTS step): do not advance the edge and
		// do not index a keyframe for it. ptsKnown stays false so later NAL/RAI
		// keyframe marks for this PES cannot be emitted either.
		return
	}
	pes.ptsKnown = true
	pes.mediaSec = mediaSec
	p.idx.observeMediaLocked(mediaSec)
	p.maybeEmitKeyframe()
}

// tsMediaSec maps a 33-bit PES PTS to media time (seconds since the first media
// unit) using a signed 33-bit difference from the timeline anchor:
//   - a backward step of at most tsBackwardToleranceSec (e.g. B-frame PTS
//     reordering) is ignored: accepted is false and the edge is not advanced;
//   - a larger backward step, or a jump of more than 2^32 ticks, is treated as
//     a discontinuity and the timeline is re-anchored at the current edge, so
//     the edge stays monotonic and never jumps by ~26.5h;
//   - a normal forward step advances the edge.
func (p *tsIndexParser) tsMediaSec(pts uint64) (mediaSec float64, accepted bool) {
	if !p.timelineAnchored {
		p.timelineAnchored = true
		p.anchorPTS = pts
		p.anchorMediaSec = 0
		p.edgeMediaSec = 0
		return 0, true
	}
	raw := (pts - p.anchorPTS) & tsPTSMask
	var delta int64
	if raw >= 1<<32 {
		// Signed 33-bit difference in [-2^32, 2^32). A forward jump of more than
		// 2^32 ticks also lands here (it is indistinguishable from a wrap) and
		// is handled by the discontinuity branch below.
		delta = int64(raw) - int64(1<<33)
	} else {
		delta = int64(raw)
	}
	candidate := p.anchorMediaSec + float64(delta)/tsClock
	if candidate < p.edgeMediaSec {
		if p.edgeMediaSec-candidate <= tsBackwardToleranceSec {
			return 0, false
		}
		// Discontinuity: continue the timeline from the current edge.
		p.anchorPTS = pts
		p.anchorMediaSec = p.edgeMediaSec
		return p.edgeMediaSec, true
	}
	if candidate-p.edgeMediaSec > (1<<32)/tsClock {
		// Defensive: a forward jump beyond 2^32 ticks is a discontinuity too.
		p.anchorPTS = pts
		p.anchorMediaSec = p.edgeMediaSec
		return p.edgeMediaSec, true
	}
	p.edgeMediaSec = candidate
	return candidate, true
}

func (p *tsIndexParser) maybeEmitKeyframe() {
	pes := &p.pes
	if !pes.active || !pes.ptsKnown || pes.emitted || !pes.keyframe {
		return
	}
	pes.emitted = true
	p.idx.addKeyframeLocked(pes.mediaSec, pes.startOffset)
}

// scanPESNals detects AVC IDR (NAL type 5) or HEVC IRAP (NAL types 16..23)
// start codes in the PES payload, streaming across TS packets.
func (p *tsIndexParser) scanPESNals(payload []byte) {
	pes := &p.pes
	if !pes.active || pes.keyframe || !p.tracksVideo() {
		return
	}
	if p.videoType != 0x1B && p.videoType != 0x24 {
		return
	}
	buf := make([]byte, 0, len(pes.nalCarry)+len(payload))
	buf = append(buf, pes.nalCarry...)
	buf = append(buf, payload...)

	i := 0
	pendingStart := -1
	for {
		rel := bytes.Index(buf[i:], []byte{0, 0, 1})
		if rel < 0 {
			break
		}
		scStart := i + rel
		hdrPos := scStart + 3
		if hdrPos >= len(buf) {
			pendingStart = scStart
			break
		}
		if tsNALIsKeyframe(p.videoType, buf[hdrPos]) {
			pes.keyframe = true
			p.maybeEmitKeyframe()
			pes.nalCarry = nil
			return
		}
		i = hdrPos + 1
	}
	if pendingStart >= 0 {
		pes.nalCarry = append([]byte(nil), buf[pendingStart:]...)
		return
	}
	keep := 0
	if n := len(buf); n >= 1 && buf[n-1] == 0 {
		keep = 1
		if n >= 2 && buf[n-2] == 0 {
			keep = 2
		}
	}
	if keep == 0 {
		pes.nalCarry = nil
	} else {
		pes.nalCarry = append([]byte(nil), buf[len(buf)-keep:]...)
	}
}

func tsNALIsKeyframe(streamType, nalHeader byte) bool {
	switch streamType {
	case 0x24: // HEVC: IRAP pictures are 16..23
		t := (nalHeader >> 1) & 0x3F
		return t >= 16 && t <= 23
	default: // H.264 / AVC: IDR slice NAL type 5
		return nalHeader&0x1F == 5
	}
}

func (p *tsIndexParser) bootstrap(startOffset int64) []byte {
	pat := pickPSISnapshot(p.patSnaps, startOffset)
	pmt := pickPSISnapshot(p.pmtSnaps, startOffset)
	if len(pat) == 0 && len(pmt) == 0 {
		return nil
	}
	out := make([]byte, 0, len(pat)+len(pmt))
	out = append(out, pat...)
	out = append(out, pmt...)
	return out
}
