package preview

import (
	"encoding/binary"
	"math"

	"github.com/bilirec/bilirec/pkg/hls"
)

// MAX_TRUN_SAMPLES 是单个 trun 允许的最大样本数。正常分片只有数十至数百帧；
// 设上限是为了拒绝 0xFFFFFFFF 之类的畸形 sample_count，避免按外部计数循环
// 或做无界表长度计算。
const MAX_TRUN_SAMPLES = 1_000_000

// fmp4IndexParser incrementally indexes fMP4 (fragmented MP4) tap bytes.
type fmp4IndexParser struct {
	idx          *Index
	audioOnlyOpt bool

	pending       []byte
	pendingOff    int64
	skipRemaining int64

	// Init segment state learned from moov (and bytes captured for bootstrap).
	initBuf         []byte
	sawMoof         bool
	trackTimescales map[uint32]uint32
	videoTrackID    uint32
	audioTrackID    uint32
	mvhdTimescale   uint32
	trexFlags       map[uint32]uint32
	trexDur         map[uint32]uint32

	haveFirst  bool
	firstTicks uint64
	lastTfdt   map[uint32]uint64
}

func newFMP4IndexParser(idx *Index, audioOnly bool) *fmp4IndexParser {
	return &fmp4IndexParser{
		idx:             idx,
		audioOnlyOpt:    audioOnly,
		trackTimescales: make(map[uint32]uint32),
		trexFlags:       make(map[uint32]uint32),
		trexDur:         make(map[uint32]uint32),
		lastTfdt:        make(map[uint32]uint64),
	}
}

func (p *fmp4IndexParser) feed(chunk []byte, offset int64) {
	if len(p.pending) > 0 {
		p.pending = append(p.pending, chunk...)
		n := p.process(p.pending, p.pendingOff)
		p.retain(p.pending, p.pendingOff, n)
		return
	}
	n := p.process(chunk, offset)
	p.retain(chunk, offset, n)
}

func (p *fmp4IndexParser) retain(data []byte, base int64, n int) {
	if n >= len(data) {
		p.pending = nil
		p.pendingOff = base + int64(n)
		return
	}
	p.pending = append([]byte(nil), data[n:]...)
	p.pendingOff = base + int64(n)
}

// process consumes complete top-level boxes from data and returns the number of
// bytes consumed. Large payload boxes (mdat, free, ...) are skipped without
// being buffered; ftyp/moov/moof are buffered until complete.
func (p *fmp4IndexParser) process(data []byte, base int64) int {
	i := 0
	for {
		if p.skipRemaining > 0 {
			take := int64(len(data) - i)
			if take > p.skipRemaining {
				take = p.skipRemaining
			}
			i += int(take)
			p.skipRemaining -= take
			if p.skipRemaining > 0 {
				return i
			}
			continue
		}
		if len(data)-i < 8 {
			return i
		}
		size32 := binary.BigEndian.Uint32(data[i : i+4])
		typ := string(data[i+4 : i+8])
		hdrLen := 8
		size := int64(size32)
		if size32 == 1 {
			if len(data)-i < 16 {
				return i
			}
			size = int64(binary.BigEndian.Uint64(data[i+8 : i+16]))
			hdrLen = 16
		} else if size32 == 0 {
			// Box extends to end of stream (not delimited); resync one byte.
			i++
			continue
		}
		if size < int64(hdrLen) {
			i++
			continue
		}
		switch typ {
		case "ftyp", "moov", "moof":
			if int64(len(data)-i) < size {
				return i
			}
			box := data[i : i+int(size)]
			p.processBox(typ, base+int64(i), box)
			i += int(size)
		default:
			p.skipRemaining = size - int64(hdrLen)
			i += hdrLen
		}
	}
}

func (p *fmp4IndexParser) processBox(typ string, boxStart int64, box []byte) {
	switch typ {
	case "ftyp", "moov":
		if !p.sawMoof {
			p.initBuf = append(p.initBuf, box...)
		}
		if typ == "moov" {
			p.parseMoov(box)
		}
	case "moof":
		p.sawMoof = true
		p.processMoof(box, boxStart)
	}
}

func (p *fmp4IndexParser) parseMoov(box []byte) {
	p.trackTimescales = make(map[uint32]uint32)
	p.trexFlags = make(map[uint32]uint32)
	p.trexDur = make(map[uint32]uint32)
	p.videoTrackID = 0
	p.audioTrackID = 0
	p.mvhdTimescale = 0

	_, _, moovHdr, ok := hls.ReadBoxHeader(box, 0)
	if !ok {
		return
	}
	for off := moovHdr; off < len(box); {
		size, typ, hdrLen, ok := hls.ReadBoxHeader(box, off)
		if !ok {
			break
		}
		end := off + size
		if end > len(box) || end < off {
			break
		}
		payload := off + hdrLen
		if payload > end {
			break
		}
		switch typ {
		case "mvhd":
			if ts := parseFMP4MvhdTimescale(box, payload, end); ts > 0 {
				p.mvhdTimescale = ts
			}
		case "trak":
			trackID, timescale, handler := parseFMP4Trak(box, off, end)
			if trackID != 0 {
				if timescale > 0 {
					p.trackTimescales[trackID] = timescale
				}
				switch handler {
				case "vide":
					if p.videoTrackID == 0 {
						p.videoTrackID = trackID
					}
				case "soun":
					if p.audioTrackID == 0 {
						p.audioTrackID = trackID
					}
				}
			}
		case "mvex":
			for o := payload; o < end; {
				sz, t, hdr, ok2 := hls.ReadBoxHeader(box, o)
				if !ok2 {
					break
				}
				e := o + sz
				if e > end || e < o {
					break
				}
				tp := o + hdr
				if t == "trex" && tp <= e && e-tp >= 24 {
					trackID := binary.BigEndian.Uint32(box[tp+4 : tp+8])
					dur := binary.BigEndian.Uint32(box[tp+12 : tp+16])
					flags := binary.BigEndian.Uint32(box[tp+20 : tp+24])
					if trackID != 0 {
						p.trexFlags[trackID] = flags
						if dur > 0 {
							p.trexDur[trackID] = dur
						}
					}
				}
				o = e
			}
		}
		off = end
	}
}

// parseFMP4MvhdTimescale reads mvhd's timescale. payload is the start of the
// box payload (after the box header, which may be 8 or 16 bytes).
func parseFMP4MvhdTimescale(data []byte, payload, end int) uint32 {
	if end-payload < 4 {
		return 0
	}
	if data[payload] == 1 {
		if end-payload < 24 {
			return 0
		}
		return binary.BigEndian.Uint32(data[payload+20 : payload+24])
	}
	if end-payload < 16 {
		return 0
	}
	return binary.BigEndian.Uint32(data[payload+12 : payload+16])
}

// parseFMP4TkhdTrackID reads track_ID from a tkhd payload.
func parseFMP4TkhdTrackID(data []byte, payload, end int) (uint32, bool) {
	if end-payload < 4 {
		return 0, false
	}
	var id uint32
	if data[payload] == 1 {
		if end-payload < 24 {
			return 0, false
		}
		id = binary.BigEndian.Uint32(data[payload+20 : payload+24])
	} else {
		if end-payload < 16 {
			return 0, false
		}
		id = binary.BigEndian.Uint32(data[payload+12 : payload+16])
	}
	return id, id != 0
}

func parseFMP4Trak(data []byte, start, end int) (trackID, timescale uint32, handler string) {
	_, _, trakHdr, ok := hls.ReadBoxHeader(data, start)
	if !ok {
		return 0, 0, ""
	}
	for off := start + trakHdr; off < end; {
		size, typ, hdrLen, ok := hls.ReadBoxHeader(data, off)
		if !ok {
			break
		}
		boxEnd := off + size
		if boxEnd > end || boxEnd < off {
			break
		}
		payload := off + hdrLen
		if payload > boxEnd {
			break
		}
		switch typ {
		case "tkhd":
			if id, okID := parseFMP4TkhdTrackID(data, payload, boxEnd); okID {
				trackID = id
			}
		case "mdia":
			for o := payload; o < boxEnd; {
				sz, t, h, ok2 := hls.ReadBoxHeader(data, o)
				if !ok2 {
					break
				}
				e := o + sz
				if e > boxEnd || e < o {
					break
				}
				p := o + h
				if p > e {
					break
				}
				switch t {
				case "mdhd":
					if ts := parseFMP4MdhdTimescale(data, p, e); ts > 0 {
						timescale = ts
					}
				case "hdlr":
					if e-p >= 12 {
						handler = string(data[p+8 : p+12])
					}
				}
				o = e
			}
		}
		off = boxEnd
	}
	return trackID, timescale, handler
}

// parseFMP4MdhdTimescale reads mdhd's timescale. payload is the start of the
// box payload (after the box header).
func parseFMP4MdhdTimescale(data []byte, payload, end int) uint32 {
	if end-payload < 4 {
		return 0
	}
	if data[payload] == 1 {
		if end-payload < 24 {
			return 0
		}
		return binary.BigEndian.Uint32(data[payload+20 : payload+24])
	}
	if end-payload < 16 {
		return 0
	}
	return binary.BigEndian.Uint32(data[payload+12 : payload+16])
}

type fmp4TrafInfo struct {
	trackID             uint32
	tfdt                uint64
	haveTfdt            bool
	defaultFlags        uint32
	haveDefaultFlags    bool
	defaultDuration     uint32
	haveDefaultDuration bool
	trunStart           int
	trunEnd             int
	haveTrun            bool
}

// processMoof evaluates a moof box: it picks the video (or audio-only) traf,
// derives its media time from tfdt and decides whether the first sample is a
// sync sample, making the moof a seek keyframe.
func (p *fmp4IndexParser) processMoof(box []byte, boxStart int64) {
	_, _, moofHdr, okBox := hls.ReadBoxHeader(box, 0)
	if !okBox {
		return
	}
	var preferred []uint32
	if p.audioOnlyOpt {
		preferred = []uint32{p.audioTrackID, p.videoTrackID}
	} else {
		preferred = []uint32{p.videoTrackID, p.audioTrackID}
	}

	var trafs []fmp4TrafInfo
	for off := moofHdr; off < len(box); {
		size, typ, _, ok := hls.ReadBoxHeader(box, off)
		if !ok {
			break
		}
		end := off + size
		if end > len(box) || end < off {
			break
		}
		if typ == "traf" {
			trafs = append(trafs, parseFMP4Traf(box, off, end))
		}
		off = end
	}
	if len(trafs) == 0 {
		return
	}

	// Select the traf of the preferred track (video, or audio for audio-only)
	// regardless of the order trafs appear in the moof; without init track info
	// fall back to the first traf.
	selected := fmp4TrafInfo{}
	found := false
	for _, want := range preferred {
		if want == 0 {
			continue
		}
		for _, t := range trafs {
			if t.trackID == want {
				selected = t
				found = true
				break
			}
		}
		if found {
			break
		}
	}
	if !found {
		if preferred[0] != 0 || (len(preferred) > 1 && preferred[1] != 0) {
			return
		}
		selected = trafs[0]
	}
	if selected.trunEnd == 0 {
		return
	}

	timescale := p.trackTimescales[selected.trackID]
	if timescale == 0 {
		timescale = p.mvhdTimescale
	}
	if timescale == 0 {
		timescale = 1000
	}
	base := selected.tfdt
	if selected.haveTfdt {
		p.lastTfdt[selected.trackID] = selected.tfdt
	} else if last, ok := p.lastTfdt[selected.trackID]; ok {
		base = last
	}

	trexDefault, haveTrex := p.trexFlags[selected.trackID]
	flags, haveFlags := fmp4FirstSampleFlags(box, selected, trexDefault, haveTrex)
	sync := true
	if haveFlags {
		sync = flags&0x00010000 == 0 // sample_is_non_sync_sample
	}
	// Audio samples are independently decodable; never rely on sample flags for
	// an audio-only track.
	if selected.trackID == p.audioTrackID && selected.trackID != p.videoTrackID {
		sync = true
	}

	if !p.haveFirst {
		p.haveFirst = true
		p.firstTicks = base
	}
	mediaSec := float64(int64(base)-int64(p.firstTicks)) / float64(timescale)
	if sync {
		p.idx.addKeyframeLocked(mediaSec, boxStart)
	}
	// Advance the live edge to the end of the fragment's last sample when sample
	// durations are available (trun per-sample duration, else tfhd default,
	// else trex default); otherwise the fragment's tfdt is the latest media
	// time we know. Including the last sample's duration makes single-sample
	// fragments advance the edge too.
	edgeTicks := base
	trexSampleDur, haveTrexDur := p.trexDur[selected.trackID]
	if duration, okDur := fmp4SamplesDurationTicks(box, selected, trexSampleDur, haveTrexDur); okDur {
		edgeTicks = saturatingAdd(base, duration)
	}
	edgeSec := float64(int64(edgeTicks)-int64(p.firstTicks)) / float64(timescale)
	p.idx.observeMediaLocked(edgeSec)
}

func parseFMP4Traf(data []byte, start, end int) fmp4TrafInfo {
	var info fmp4TrafInfo
	_, _, trafHdr, ok := hls.ReadBoxHeader(data, start)
	if !ok {
		return info
	}
	for off := start + trafHdr; off < end; {
		size, typ, hdrLen, ok := hls.ReadBoxHeader(data, off)
		if !ok {
			break
		}
		boxEnd := off + size
		if boxEnd > end || boxEnd < off {
			break
		}
		payload := off + hdrLen
		if payload > boxEnd {
			break
		}
		switch typ {
		case "tfhd":
			if boxEnd-payload >= 8 {
				full := binary.BigEndian.Uint32(data[payload : payload+4])
				flags := full & 0xFFFFFF
				id := binary.BigEndian.Uint32(data[payload+4 : payload+8])
				if id != 0 {
					info.trackID = id
				}
				pos := payload + 8
				if flags&0x1 != 0 { // base_data_offset
					pos += 8
				}
				if flags&0x2 != 0 { // sample_description_index
					pos += 4
				}
				if flags&0x8 != 0 { // default_sample_duration
					if pos+4 <= boxEnd {
						info.defaultDuration = binary.BigEndian.Uint32(data[pos : pos+4])
						info.haveDefaultDuration = true
					}
					pos += 4
				}
				if flags&0x10 != 0 { // default_sample_size
					pos += 4
				}
				if flags&0x20 != 0 && pos+4 <= boxEnd { // default_sample_flags
					info.defaultFlags = binary.BigEndian.Uint32(data[pos : pos+4])
					info.haveDefaultFlags = true
				}
			}
		case "tfdt":
			if boxEnd-payload >= 8 {
				if data[payload] == 1 && boxEnd-payload >= 12 {
					info.tfdt = binary.BigEndian.Uint64(data[payload+4 : payload+12])
				} else {
					info.tfdt = uint64(binary.BigEndian.Uint32(data[payload+4 : payload+8]))
				}
				info.haveTfdt = true
			}
		case "trun":
			if !info.haveTrun && boxEnd-payload >= 8 {
				info.trunStart = payload
				info.trunEnd = boxEnd
				info.haveTrun = true
			}
		}
		off = boxEnd
	}
	return info
}

// fmp4TrunHeader is the validated geometry of a traf's first trun box.
type fmp4TrunHeader struct {
	flags       uint32
	sampleCount uint32
	tableStart  int
	tableEntry  int // per-sample entry size in bytes (0 with no per-sample fields)
}

// parseFMP4TrunHeader validates the trun full-box header and the per-sample
// table extent before any per-sample field is read. A truncated header, an
// over-limit sample_count, or a table that would run past the box is treated
// as a malformed trun (ok=false). The table multiplication is done in uint64
// so an untrusted count cannot overflow it.
func parseFMP4TrunHeader(data []byte, info fmp4TrafInfo) (fmp4TrunHeader, bool) {
	if !info.haveTrun || info.trunStart < 0 || info.trunEnd > len(data) || info.trunEnd-info.trunStart < 8 {
		return fmp4TrunHeader{}, false
	}
	start, end := info.trunStart, info.trunEnd
	flags := binary.BigEndian.Uint32(data[start:start+4]) & 0xFFFFFF
	count := binary.BigEndian.Uint32(data[start+4 : start+8])
	if count > MAX_TRUN_SAMPLES {
		return fmp4TrunHeader{}, false
	}
	off := start + 8
	if flags&0x1 != 0 { // data_offset
		off += 4
	}
	if flags&0x4 != 0 { // first_sample_flags
		off += 4
	}
	if off > end {
		return fmp4TrunHeader{}, false
	}
	entry := 0
	for _, bit := range []uint32{0x100, 0x200, 0x400, 0x800} {
		if flags&bit != 0 {
			entry += 4
		}
	}
	tableBytes := uint64(count) * uint64(entry)
	if tableBytes > uint64(end-off) {
		return fmp4TrunHeader{}, false
	}
	return fmp4TrunHeader{flags: flags, sampleCount: count, tableStart: off, tableEntry: entry}, true
}

// fmp4SamplesDurationTicks returns the total duration (in track timescale ticks)
// of all samples in the selected traf's first trun. ok is false when durations
// cannot be determined from trun per-sample durations, tfhd defaults or trex
// defaults, or when the trun is malformed.
func fmp4SamplesDurationTicks(data []byte, info fmp4TrafInfo, trexDur uint32, haveTrexDur bool) (uint64, bool) {
	trun, ok := parseFMP4TrunHeader(data, info)
	if !ok || trun.sampleCount == 0 {
		return 0, false
	}
	perSampleDur := trun.flags&0x100 != 0
	if !perSampleDur && !info.haveDefaultDuration && !haveTrexDur {
		return 0, false
	}
	if !perSampleDur {
		// Every sample contributes the same default duration; no need to walk
		// the table (which may be absent entirely).
		defaultDur := uint64(trexDur)
		if info.haveDefaultDuration {
			defaultDur = uint64(info.defaultDuration)
		}
		return saturatingMul(uint64(trun.sampleCount), defaultDur), true
	}
	// The table extent was validated above, so each per-sample duration read
	// stays inside the box and the offset advances on every iteration.
	off := trun.tableStart
	var total uint64
	for i := uint32(0); i < trun.sampleCount; i++ {
		total = saturatingAdd(total, uint64(binary.BigEndian.Uint32(data[off:off+4])))
		off += trun.tableEntry
	}
	return total, true
}

// fmp4FirstSampleFlags resolves the sample flags of the first sample following
// the ISO BMFF precedence: trun first_sample_flags > trun per-sample
// sample_flags > tfhd default_sample_flags > trex default_sample_flags.
// haveFlags is false when no source specifies flags ("cannot determine") or
// when the trun is malformed.
func fmp4FirstSampleFlags(data []byte, info fmp4TrafInfo, trexDefault uint32, haveTrex bool) (flags uint32, haveFlags bool) {
	if info.haveTrun && info.trunEnd-info.trunStart >= 8 {
		trun, ok := parseFMP4TrunHeader(data, info)
		if !ok || trun.sampleCount == 0 {
			return 0, false
		}
		if trun.flags&0x4 != 0 { // first_sample_flags
			off := info.trunStart + 8
			if trun.flags&0x1 != 0 { // data_offset precedes it
				off += 4
			}
			return binary.BigEndian.Uint32(data[off : off+4]), true
		}
		off := trun.tableStart
		if trun.flags&0x100 != 0 { // sample_duration of first sample
			off += 4
		}
		if trun.flags&0x200 != 0 { // sample_size of first sample
			off += 4
		}
		if trun.flags&0x400 != 0 { // sample_flags of first sample
			return binary.BigEndian.Uint32(data[off : off+4]), true
		}
	}
	if info.haveDefaultFlags {
		return info.defaultFlags, true
	}
	if haveTrex {
		return trexDefault, true
	}
	return 0, false
}

func saturatingAdd(a, b uint64) uint64 {
	if a > math.MaxUint64-b {
		return math.MaxUint64
	}
	return a + b
}

func saturatingMul(a, b uint64) uint64 {
	if a == 0 || b == 0 {
		return 0
	}
	if a > math.MaxUint64/b {
		return math.MaxUint64
	}
	return a * b
}

func (p *fmp4IndexParser) bootstrap(startOffset int64) []byte {
	_ = startOffset
	if len(p.initBuf) == 0 {
		return nil
	}
	return append([]byte(nil), p.initBuf...)
}
