package preview

import (
	"math"
	"sort"
	"strings"
	"sync"
)

// Format identifies the preview media container format.
type Format uint8

const (
	FormatUnknown Format = iota
	FormatFLV
	FormatTS
	FormatFMP4
)

// FormatFromExt maps a recording file extension to a Format.
func FormatFromExt(ext string) Format {
	switch strings.ToLower(ext) {
	case ".flv":
		return FormatFLV
	case ".ts":
		return FormatTS
	case ".fmp4":
		return FormatFMP4
	default:
		return FormatUnknown
	}
}

// IndexOptions configures an Index.
type IndexOptions struct {
	// OriginSec is the fixed wall-clock offset (seconds since segment start) at
	// which the first media unit was observed. T = OriginSec + mediaTs.
	OriginSec float64
	// AudioOnly marks an audio-only recording. For FLV and TS this makes audio
	// media units the keyframes; for fMP4 it makes every fragment a keyframe.
	// FLV also auto-detects a stream that never contains video tags.
	AudioOnly bool
}

// Keyframe is one seek point in the segment timeline.
type Keyframe struct {
	// Sec is the segment time T in seconds (>= 0, originSec + mediaTs).
	Sec float64
	// Offset is the global spool offset of the first byte of the playable stream
	// starting at this keyframe (FLV tag start, TS PES start packet, fMP4 moof start).
	Offset int64
}

// resolveEpsilon absorbs floating point noise when comparing a requested T with
// a keyframe T derived from the same numbers.
const resolveEpsilon = 1e-9

type keyframePoint struct {
	mediaSec float64
	offset   int64
}

// indexParser incrementally parses one container format and reports media units
// and keyframes into its owning Index. feed receives contiguous chunks starting
// at the given global spool offset; bootstrap returns the format-specific
// stream prefix for a stream starting at startOffset.
type indexParser interface {
	feed(chunk []byte, offset int64)
	bootstrap(startOffset int64) []byte
}

// Index incrementally indexes a segment's keyframes as tap bytes are appended
// to a Spool. It maintains T (segment time) -> spool offset for keyframes, the
// live edge T, and the bootstrap prefix needed to start playback at a keyframe.
//
// The index is safe for concurrent Feed/Resolve/Prune/Bootstrap calls.
type Index struct {
	mu        sync.Mutex
	format    Format
	originSec float64
	audioOnly bool
	parser    indexParser

	keyframes    []keyframePoint // strictly increasing mediaSec, append-only
	edgeMediaSec float64
	hasMedia     bool
	fedOffset    int64
}

// NewIndex creates an empty index for format. Feed must be called with the
// segment's bytes from spool offset 0, in order, without gaps.
func NewIndex(format Format, opts IndexOptions) *Index {
	idx := &Index{
		format:    format,
		originSec: opts.OriginSec,
		audioOnly: opts.AudioOnly,
	}
	switch format {
	case FormatFLV:
		idx.parser = newFLVIndexParser(idx, opts.AudioOnly)
	case FormatTS:
		idx.parser = newTSIndexParser(idx, opts.AudioOnly)
	case FormatFMP4:
		idx.parser = newFMP4IndexParser(idx, opts.AudioOnly)
	}
	return idx
}

// Format returns the indexed container format.
func (idx *Index) Format() Format {
	return idx.format
}

// Feed parses the next contiguous chunk of the segment stream. Chunks must be
// fed in spool order starting from offset 0; the index tracks the offsets itself.
func (idx *Index) Feed(chunk []byte) {
	if len(chunk) == 0 {
		return
	}
	idx.mu.Lock()
	defer idx.mu.Unlock()
	offset := idx.fedOffset
	idx.fedOffset += int64(len(chunk))
	if idx.parser != nil {
		idx.parser.feed(chunk, offset)
	}
}

// SetOrigin updates the fixed originSec used to convert media time to segment
// time T. It shifts every reported T uniformly and is intended to be called
// once, at segment start, before consumers observe times.
func (idx *Index) SetOrigin(originSec float64) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	idx.originSec = originSec
}

// OriginSec returns the fixed originSec.
func (idx *Index) OriginSec() float64 {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	return idx.originSec
}

// observeMediaLocked records the media time of a media unit and advances the
// live edge (which is monotonic even for non-monotonic container timestamps).
func (idx *Index) observeMediaLocked(mediaSec float64) {
	if math.IsNaN(mediaSec) || math.IsInf(mediaSec, 0) {
		return
	}
	if !idx.hasMedia || mediaSec > idx.edgeMediaSec {
		idx.edgeMediaSec = mediaSec
	}
	idx.hasMedia = true
}

// addKeyframeLocked appends a keyframe if its media time advances the timeline.
// Keyframes that would not be strictly later than the previous keyframe are
// ignored, which keeps Resolve stable (already-published keyframes never change).
func (idx *Index) addKeyframeLocked(mediaSec float64, offset int64) {
	if math.IsNaN(mediaSec) || math.IsInf(mediaSec, 0) {
		return
	}
	if n := len(idx.keyframes); n > 0 && mediaSec <= idx.keyframes[n-1].mediaSec+resolveEpsilon {
		return
	}
	idx.keyframes = append(idx.keyframes, keyframePoint{mediaSec: mediaSec, offset: offset})
}

// Prune drops keyframes whose spool offset is older than earliestOffset. Call
// it after the Spool deletes old chunks; StartSec then moves to the first
// retained keyframe.
func (idx *Index) Prune(earliestOffset int64) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	i := 0
	for i < len(idx.keyframes) && idx.keyframes[i].offset < earliestOffset {
		i++
	}
	if i == 0 {
		return
	}
	idx.keyframes = append([]keyframePoint(nil), idx.keyframes[i:]...)
}

// Resolve returns the keyframe used for a seek to from (segment time T, seconds).
// It is the latest keyframe with Sec <= from; a from earlier than the earliest
// retained keyframe resolves to the earliest keyframe, and a from later than the
// latest keyframe resolves to the latest keyframe. The result is stable for a
// given from as new keyframes are appended (new keyframes arrive at the live
// edge, after existing from values).
func (idx *Index) Resolve(from float64) (Keyframe, bool) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	n := len(idx.keyframes)
	if n == 0 {
		return Keyframe{}, false
	}
	target := from - idx.originSec
	i := sort.Search(n, func(i int) bool {
		return idx.keyframes[i].mediaSec > target+resolveEpsilon
	})
	if i == 0 {
		i = 1
	}
	k := idx.keyframes[i-1]
	return Keyframe{Sec: idx.originSec + k.mediaSec, Offset: k.offset}, true
}

// StartSec returns the T of the earliest retained keyframe.
func (idx *Index) StartSec() (float64, bool) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if len(idx.keyframes) == 0 {
		return 0, false
	}
	return idx.originSec + idx.keyframes[0].mediaSec, true
}

// EdgeSec returns the live edge T: the T of the latest media unit observed so
// far (originSec when no media unit has been seen yet).
func (idx *Index) EdgeSec() float64 {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	return idx.originSec + idx.edgeMediaSec
}

// HasMedia reports whether at least one media unit has been observed. Callers
// can use it to measure originSec at the moment the first media unit is seen
// (e.g. after Feed: if !seen && idx.HasMedia() { idx.SetOrigin(now) }).
func (idx *Index) HasMedia() bool {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	return idx.hasMedia
}

// Keyframes returns a copy of the retained keyframes in chronological order.
func (idx *Index) Keyframes() []Keyframe {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	out := make([]Keyframe, len(idx.keyframes))
	for i, k := range idx.keyframes {
		out[i] = Keyframe{Sec: idx.originSec + k.mediaSec, Offset: k.offset}
	}
	return out
}

// Bootstrap returns the format-specific prefix bytes needed before the stream
// bytes at startOffset (normally a keyframe offset returned by Resolve):
//   - FLV: file header + latest video/audio sequence header tags at or before
//     startOffset, with their timestamps zeroed.
//   - TS: latest PAT and PMT packets at or before startOffset (falling back to
//     the earliest seen ones when none precede it), PAT first.
//   - fMP4: the init bytes at the start of the stream (bytes before the first moof).
//
// The returned slice is freshly allocated.
func (idx *Index) Bootstrap(startOffset int64) []byte {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if idx.parser == nil {
		return nil
	}
	return idx.parser.bootstrap(startOffset)
}
