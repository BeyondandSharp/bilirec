package preview

import "github.com/bilirec/bilirec/pkg/flv"

// Rebaser is a streaming timestamp normalizer for a seek output stream. The
// input stream must start exactly at the resolved keyframe (the bootstrap
// prefix, returned by Index.Bootstrap, is delivered separately and must not be
// fed to Feed). It rewrites container timestamps so the first media unit has
// timestamp zero:
//   - FLV: tag timestamps subtract the first media unit's tag timestamp.
//   - TS: PES PTS/DTS subtract the first PES PTS with 33-bit wrap handling.
//   - fMP4: bytes are passed through unchanged (the client normalizes with
//     timestampOffset using the first tfdt).
//
// Chunk boundaries may fall anywhere, including inside a tag, PES header or TS
// packet; state is carried across Feed calls. A Rebaser is single-stream and
// not safe for concurrent use. The slice returned by Feed is only valid until
// the next Feed call.
type Rebaser interface {
	Feed(chunk []byte) []byte
}

// NewRebaser returns a Rebaser for format. Unknown formats and fMP4 pass bytes
// through unchanged.
func NewRebaser(format Format) Rebaser {
	switch format {
	case FormatFLV:
		return &flvRebaser{}
	case FormatTS:
		return &tsRebaser{step: tsRebaserDefaultStep}
	default:
		return passThroughRebaser{}
	}
}

type passThroughRebaser struct{}

func (passThroughRebaser) Feed(chunk []byte) []byte { return chunk }

// flvTagIsMediaUnit reports whether tag is a media-bearing FLV tag: a video tag
// that is not a sequence header, or an audio tag that is not an AAC sequence
// header. Script tags and sequence headers are not media units.
func flvTagIsMediaUnit(tag []byte) bool {
	if len(tag) < flv.TagHeaderSize {
		return false
	}
	switch tag[0] {
	case flv.TagTypeVideo:
		_, isHeader, _ := flv.ClassifyVideoTag(flv.TagData(tag))
		return !isHeader
	case flv.TagTypeAudio:
		isAAC, isSeq := flv.ClassifyAudioTag(flv.TagData(tag))
		return !(isAAC && isSeq)
	}
	return false
}

// flvRebaser normalizes FLV tag timestamps relative to the first media unit.
type flvRebaser struct {
	pending []byte
	baseSet bool
	base    uint32
	out     []byte
}

func (r *flvRebaser) Feed(chunk []byte) []byte {
	if len(chunk) == 0 {
		return nil
	}
	r.out = r.out[:0]
	var data []byte
	if len(r.pending) > 0 {
		r.pending = append(r.pending, chunk...)
		data = r.pending
	} else {
		data = chunk
	}
	i := 0
	for {
		tag, rest, ok, skip := flv.NextTag(data[i:])
		if skip {
			i++
			continue
		}
		if !ok {
			break
		}
		tagLen := len(data) - i - len(rest)
		start := len(r.out)
		r.out = append(r.out, tag...)
		r.rebaseTag(r.out[start:])
		i += tagLen
	}
	if i < len(data) {
		r.pending = append([]byte(nil), data[i:]...)
	} else {
		r.pending = nil
	}
	return r.out
}

func (r *flvRebaser) rebaseTag(tag []byte) {
	if !r.baseSet {
		if flvTagIsMediaUnit(tag) {
			r.base = flv.TagTimestamp(tag)
			r.baseSet = true
		} else {
			// Nothing precedes the first media unit in a seek stream, but if a
			// non-media tag shows up (e.g. a sequence header) zero it and wait.
			flv.SetTagTimestamp(tag, 0)
			return
		}
	}
	ts := flv.TagTimestamp(tag)
	if ts >= r.base {
		flv.SetTagTimestamp(tag, ts-r.base)
	} else {
		flv.SetTagTimestamp(tag, 0)
	}
}

const (
	// tsRebaserMod is the 33-bit PTS/DTS modulus.
	tsRebaserMod = uint64(1) << 33
	// tsRebaserNegWindow: an output timestamp within this window below 2^33 is
	// treated as a small negative value just before the start PTS (e.g. a
	// B-frame DTS/PTS preceding the base) and clamped to 0.
	tsRebaserNegWindow = 10 * 90000 // 10 seconds
	// tsRebaserMaxBack: a PTS that falls more than this far behind lastOut is a
	// timestamp discontinuity and is re-anchored.
	tsRebaserMaxBack = 10 * 90000 // 10 seconds
	// tsRebaserMaxStep: only adjacent positive PTS intervals up to 1 second are
	// remembered as the re-anchor step.
	tsRebaserMaxStep = 90000 // 1 second
	// tsRebaserDefaultStep is used when no adjacent positive PTS interval has
	// been observed yet.
	tsRebaserDefaultStep = 3003
)

// tsRebaserPacket is one buffered TS packet with its parsed header.
type tsRebaserPacket struct {
	pkt []byte
	hdr tsPacketHeader
	ok  bool
}

// tsRebaser rewrites PES PTS/DTS of a TS stream relative to the first PES PTS.
// It is a strict in-order streaming state machine: while the PES header that
// starts at the queue front is incomplete, every later packet (regardless of
// PID) stays buffered, so output packet order always matches input packet
// order. This also guarantees that no PES is emitted before the base PTS (taken
// from the first PES with a PTS, in stream order) is known.
type tsRebaser struct {
	pending []byte
	queue   []tsRebaserPacket

	// Timestamp mapping state.
	baseSet     bool
	base        uint64 // 33-bit anchor: out = (v - base) mod 2^33
	haveLastPTS bool
	lastOut     uint64 // last emitted output PTS
	step        uint64 // last adjacent positive PTS interval (<= 1s) or default

	out []byte
}

func (r *tsRebaser) Feed(chunk []byte) []byte {
	if len(chunk) == 0 {
		return nil
	}
	r.out = r.out[:0]
	var data []byte
	if len(r.pending) > 0 {
		r.pending = append(r.pending, chunk...)
		data = r.pending
	} else {
		data = chunk
	}
	i := 0
	for i+tsPacketLen <= len(data) {
		pkt := append([]byte(nil), data[i:i+tsPacketLen]...)
		h, ok := parseTSHeader(pkt)
		r.queue = append(r.queue, tsRebaserPacket{pkt: pkt, hdr: h, ok: ok})
		i += tsPacketLen
	}
	if i < len(data) {
		r.pending = append([]byte(nil), data[i:]...)
	} else {
		r.pending = nil
	}
	r.drain()
	return r.out
}

func (r *tsRebaser) emitFront() {
	r.out = append(r.out, r.queue[0].pkt...)
	r.queue = r.queue[1:]
}

func (r *tsRebaser) drain() {
	for len(r.queue) > 0 {
		if !r.processFront() {
			return
		}
	}
}

// processFront resolves the packet at the queue front. It returns false when
// more packets are needed before the front packet can be emitted; in that case
// nothing later is emitted either.
func (r *tsRebaser) processFront() bool {
	front := &r.queue[0]
	if !front.ok {
		r.emitFront()
		return true
	}
	h := front.hdr
	if !h.pusi || !h.hasPayload {
		r.emitFront()
		return true
	}

	// Collect the PES header bytes starting at the front packet. Header bytes
	// may continue in later packets of the same PID; packets of other PIDs are
	// skipped for header collection but stay queued in arrival order. A new
	// PUSI on the same PID means the front header is truncated: emit it
	// unchanged and let the new PES be processed at its turn.
	hdr := make([]byte, 0, 19)
	contrib := make([]int, 0, 4)
	truncated := false
	for idx := 0; idx < len(r.queue); idx++ {
		q := &r.queue[idx]
		if idx > 0 {
			if !q.ok || q.hdr.pid != h.pid {
				continue
			}
			if q.hdr.pusi {
				truncated = true
				break
			}
		}
		if !q.hdr.hasPayload {
			continue
		}
		ps := q.hdr.payloadStart
		take := tsPacketLen - ps
		if take > 19-len(hdr) {
			take = 19 - len(hdr)
		}
		if take <= 0 {
			break
		}
		hdr = append(hdr, q.pkt[ps:ps+take]...)
		contrib = append(contrib, idx)
		if len(hdr) >= 19 {
			break
		}
	}

	// Decide whether the front packet starts a PES with PTS/DTS.
	if len(hdr) < 3 {
		if truncated {
			r.emitFront()
			return true
		}
		return false
	}
	if hdr[0] != 0 || hdr[1] != 0 || hdr[2] != 1 {
		r.emitFront()
		return true
	}
	if len(hdr) < 9 {
		if truncated {
			r.emitFront()
			return true
		}
		return false
	}
	flags := hdr[7] >> 6
	if flags&0x2 == 0 {
		// No PTS (and no DTS) to rewrite.
		r.emitFront()
		return true
	}
	need := 14
	if flags == 0x3 {
		need = 19
	}
	if int(hdr[8]) < need-9 {
		r.emitFront()
		return true
	}
	if len(hdr) < need {
		if truncated {
			r.emitFront()
			return true
		}
		return false
	}

	pts := decodePESTime(hdr[9:14])
	outPTS := r.mapPTS(pts)
	patched := append([]byte(nil), hdr...)
	encodePESTime(patched[9:14], outPTS)
	if flags == 0x3 {
		dts := decodePESTime(hdr[14:19])
		// DTS uses the (possibly just re-anchored) base and only the small
		// negative clamp; it never triggers re-anchoring itself.
		encodePESTime(patched[14:19], r.mapDTS(dts))
	}
	// Patch the queued packets that carry this PES header. Later contributing
	// packets stay queued (in order) and will be emitted as ordinary non-PUSI
	// packets when they reach the front.
	patchQueuedTS(r.queue, contrib, patched, 9, need)
	r.emitFront()
	return true
}

// mapPTS converts a source PES PTS into the seek output timeline:
//
//  1. out = (pts - base) mod 2^33;
//  2. out within NEG_WINDOW of 2^33 is a small negative value just before the
//     start PTS and is clamped to 0;
//  3. otherwise, when a previous output PTS exists and the signed 33-bit
//     difference (out - lastOut) is below -MAX_BACK, this is a timestamp
//     rewind discontinuity: out = lastOut + step and base = (pts - out) mod 2^33,
//     where step is the last adjacent positive PTS interval (if <= 1s) or 3003;
//  4. everything else (normal forward progress, including absolute output
//     timestamps beyond 2^32 ticks, and forward stalls) keeps out unchanged.
//
// It updates lastOut/step for subsequent PTS conversions.
func (r *tsRebaser) mapPTS(pts uint64) uint64 {
	if !r.baseSet {
		r.baseSet = true
		r.base = pts
	}
	out := (pts - r.base) & tsPTSMask
	if out >= tsRebaserMod-tsRebaserNegWindow {
		out = 0
	} else if r.haveLastPTS {
		raw := (out - r.lastOut) & tsPTSMask
		var delta int64
		if raw >= 1<<32 {
			delta = int64(raw) - int64(tsRebaserMod)
		} else {
			delta = int64(raw)
		}
		if delta < -tsRebaserMaxBack {
			if r.step == 0 {
				r.step = tsRebaserDefaultStep
			}
			out = (r.lastOut + r.step) & tsPTSMask
			r.base = (pts - out) & tsPTSMask
		} else if delta > 0 && delta <= tsRebaserMaxStep {
			// Remember the last adjacent positive PTS interval for re-anchoring.
			r.step = uint64(delta)
		}
	}
	r.lastOut = out
	r.haveLastPTS = true
	return out
}

// mapDTS converts a source PES DTS using the current base and applies only the
// small-negative clamp from rule 2. It never triggers re-anchoring and does not
// update the PTS state.
func (r *tsRebaser) mapDTS(dts uint64) uint64 {
	out := (dts - r.base) & tsPTSMask
	if out >= tsRebaserMod-tsRebaserNegWindow {
		return 0
	}
	return out
}

// patchQueuedTS copies header bytes newHdr[from:to] into the payloads of the
// queued packets that contributed those header bytes, mapping header byte
// positions across packet payload boundaries.
func patchQueuedTS(queue []tsRebaserPacket, contrib []int, newHdr []byte, from, to int) {
	acc := 0
	for _, idx := range contrib {
		ps := queue[idx].hdr.payloadStart
		plen := tsPacketLen - ps
		if plen < 0 {
			plen = 0
		}
		for k := from; k < to; k++ {
			if k >= acc && k < acc+plen {
				queue[idx].pkt[ps+(k-acc)] = newHdr[k]
			}
		}
		acc += plen
		if acc >= to {
			return
		}
	}
}
