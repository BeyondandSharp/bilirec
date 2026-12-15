package preview

import (
	"bytes"
	"sort"

	"github.com/bilirec/bilirec/pkg/flv"
)

const (
	// flvAudioOnlyConfirmSec is how much audio media time (since the first audio
	// unit) must elapse without any video tag before a non-AudioOnly FLV stream
	// is confirmed as audio-only and its provisional audio keyframes are exposed.
	flvAudioOnlyConfirmSec = 5.0
	// maxFLVSeqHeaders bounds each sequence-header snapshot history (video and
	// audio) so it cannot grow without bound.
	maxFLVSeqHeaders = 64
)

// flvIndexParser incrementally indexes FLV tap bytes.
type flvIndexParser struct {
	idx          *Index
	audioOnlyOpt bool

	pending    []byte
	pendingOff int64

	headerChecked bool
	haveFirstTS   bool
	firstTS       uint32

	// FLV streams that are not explicitly AudioOnly hold audio keyframes in
	// pendingAudio until either a video tag appears (then they are discarded;
	// they were never visible to the Index) or five seconds of audio media time
	// confirm an audio-only stream (then they are committed at once).
	videoSeen          bool
	confirmedAudioOnly bool
	haveFirstAudio     bool
	firstAudioSec      float64
	pendingAudio       []keyframePoint

	videoSeqs []flvSeqHeader
	audioSeqs []flvSeqHeader
}

type flvSeqHeader struct {
	offset int64
	tag    []byte
}

func newFLVIndexParser(idx *Index, audioOnly bool) *flvIndexParser {
	return &flvIndexParser{idx: idx, audioOnlyOpt: audioOnly}
}

func (p *flvIndexParser) feed(chunk []byte, offset int64) {
	if len(p.pending) > 0 {
		p.pending = append(p.pending, chunk...)
		n := p.process(p.pending, p.pendingOff)
		p.retain(p.pending, p.pendingOff, n)
		return
	}
	n := p.process(chunk, offset)
	p.retain(chunk, offset, n)
}

func (p *flvIndexParser) retain(data []byte, base int64, n int) {
	if n >= len(data) {
		p.pending = nil
		p.pendingOff = base + int64(n)
		return
	}
	p.pending = append([]byte(nil), data[n:]...)
	p.pendingOff = base + int64(n)
}

// process consumes complete FLV tags from data and returns the number of bytes
// consumed, starting with the optional 13-byte FLV file preamble.
func (p *flvIndexParser) process(data []byte, base int64) int {
	i := 0
	if !p.headerChecked {
		if len(data) < 3 {
			return 0
		}
		if string(data[:3]) == "FLV" {
			if len(data) < flv.FlvHeaderSize+flv.PrevTagSizeBytes {
				return 0
			}
			i = flv.FlvHeaderSize + flv.PrevTagSizeBytes
		}
		p.headerChecked = true
	}
	for i < len(data) {
		tag, rest, ok, skip := flv.NextTag(data[i:])
		if skip {
			i++
			continue
		}
		if !ok {
			break
		}
		tagLen := len(data) - i - len(rest)
		p.onTag(tag, base+int64(i))
		i += tagLen
	}
	return i
}

func (p *flvIndexParser) onTag(tag []byte, tagOff int64) {
	switch tag[0] {
	case flv.TagTypeVideo:
		if p.audioOnlyOpt || p.confirmedAudioOnly {
			return
		}
		if !p.videoSeen {
			p.videoSeen = true
			// Provisional audio keyframes are discarded now that video appeared;
			// they were never visible to the Index (no retraction needed).
			p.pendingAudio = nil
		}
		_, isHeader, isKey := flv.ClassifyVideoTag(flv.TagData(tag))
		if isHeader {
			p.videoSeqs = appendFLVSeqHeader(p.videoSeqs, tagOff, tag)
			return
		}
		mediaSec := p.noteMedia(flv.TagTimestamp(tag))
		if isKey {
			p.idx.addKeyframeLocked(mediaSec, tagOff)
		}
	case flv.TagTypeAudio:
		isAAC, isSeq := flv.ClassifyAudioTag(flv.TagData(tag))
		if isAAC && isSeq {
			p.audioSeqs = appendFLVSeqHeader(p.audioSeqs, tagOff, tag)
			return
		}
		mediaSec := p.noteMedia(flv.TagTimestamp(tag))
		if p.audioOnlyOpt || p.confirmedAudioOnly {
			// Explicitly audio-only (or already confirmed): every non-sequence-
			// header audio tag is immediately a visible keyframe.
			p.idx.addKeyframeLocked(mediaSec, tagOff)
			return
		}
		if p.videoSeen {
			return
		}
		// No video tag yet and AudioOnly was not requested: keep keyframes
		// provisional until five seconds of audio media time confirm the stream
		// is audio-only.
		if !p.haveFirstAudio {
			p.haveFirstAudio = true
			p.firstAudioSec = mediaSec
		}
		p.queueAudioKeyframe(mediaSec, tagOff)
		if mediaSec-p.firstAudioSec >= flvAudioOnlyConfirmSec {
			p.confirmAudioOnly()
		}
	case flv.TagTypeScript:
		// Metadata / script tags are not media units.
	}
}

// queueAudioKeyframe buffers a provisional audio keyframe (monotonic guard
// keeps the pending queue small even if media time stalls).
func (p *flvIndexParser) queueAudioKeyframe(mediaSec float64, off int64) {
	if n := len(p.pendingAudio); n > 0 && mediaSec <= p.pendingAudio[n-1].mediaSec+resolveEpsilon {
		return
	}
	p.pendingAudio = append(p.pendingAudio, keyframePoint{mediaSec: mediaSec, offset: off})
}

// confirmAudioOnly commits all provisional audio keyframes to the Index.
func (p *flvIndexParser) confirmAudioOnly() {
	if p.confirmedAudioOnly {
		return
	}
	p.confirmedAudioOnly = true
	for _, k := range p.pendingAudio {
		p.idx.addKeyframeLocked(k.mediaSec, k.offset)
	}
	p.pendingAudio = nil
}

func (p *flvIndexParser) noteMedia(ts uint32) float64 {
	if !p.haveFirstTS {
		p.firstTS = ts
		p.haveFirstTS = true
	}
	mediaSec := float64(int64(ts)-int64(p.firstTS)) / 1000.0
	p.idx.observeMediaLocked(mediaSec)
	return mediaSec
}

// appendFLVSeqHeader records a sequence header snapshot. Duplicates are detected
// by tag payload only (sequence header timestamps may be rewritten by upstream
// fixers), and the history keeps at most maxFLVSeqHeaders recent snapshots.
func appendFLVSeqHeader(list []flvSeqHeader, off int64, tag []byte) []flvSeqHeader {
	data := flv.TagData(tag)
	if n := len(list); n > 0 && bytes.Equal(flv.TagData(list[n-1].tag), data) {
		return list
	}
	list = append(list, flvSeqHeader{offset: off, tag: append([]byte(nil), tag...)})
	if len(list) > maxFLVSeqHeaders {
		list = append([]flvSeqHeader(nil), list[len(list)-maxFLVSeqHeaders:]...)
	}
	return list
}

// pickFLVSeqHeader returns the latest sequence header at or before startOffset,
// or nil when none precedes it.
func pickFLVSeqHeader(list []flvSeqHeader, startOffset int64) []byte {
	if len(list) == 0 {
		return nil
	}
	i := sort.Search(len(list), func(i int) bool { return list[i].offset > startOffset })
	if i == 0 {
		return nil
	}
	return list[i-1].tag
}

func (p *flvIndexParser) bootstrap(startOffset int64) []byte {
	videoSeq := pickFLVSeqHeader(p.videoSeqs, startOffset)
	audioSeq := pickFLVSeqHeader(p.audioSeqs, startOffset)
	audioOnly := p.audioOnlyOpt || p.confirmedAudioOnly || !p.videoSeen
	if audioOnly {
		out := flv.NewFileHeaderBytesWithFlags(flv.TypeFlagAudio)
		if len(audioSeq) > 0 {
			out = append(out, flv.ZeroTagTimestamp(audioSeq)...)
		}
		return out
	}
	out := flv.NewFileHeaderBytes()
	if len(videoSeq) > 0 {
		out = append(out, flv.ZeroTagTimestamp(videoSeq)...)
	}
	if len(audioSeq) > 0 {
		out = append(out, flv.ZeroTagTimestamp(audioSeq)...)
	}
	return out
}
