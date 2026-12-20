package preview

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// EventSub is one preview SSE subscription.
//
// With from == nil the subscription keeps the legacy behavior: the controller
// replays the last ~60s via Catchup and rebases every line with Rebase.
// With from != nil the controller streams Replay (sidecar lines with ts >= from)
// and then forwards live lines gated by AcceptLive; timestamps are absolute T.
type EventSub struct {
	C     <-chan []byte
	Leave func()

	origin float64

	from    *float64
	sidecar string
	dedup   *replayDedup
}

// PublishEvent fans a live jsonl sidecar line out to all event subscribers of
// the room. Slow subscribers drop lines (existing behavior).
func (s *Service) PublishEvent(roomID int, line []byte) {
	if len(line) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.rooms[roomID]
	if r == nil || len(r.eventSubs) == 0 {
		return
	}
	cp := append([]byte(nil), line...)
	s.broadcastLocked(r, cp)
}

// Subscribe registers an event stream for the room. from != nil selects the
// absolute-timeline mode (replay lines with ts >= from, no rebase); nil keeps
// the legacy catchup + rebase behavior.
func (s *Service) Subscribe(roomID int, from *float64) (EventSub, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.rooms[roomID]
	if r == nil || r.path == "" {
		return EventSub{}, ErrNotRecording
	}
	id := r.nextSub + 1
	r.nextSub = id
	ch := make(chan []byte, eventChanSize)
	r.eventSubs[id] = ch
	sub := EventSub{
		C:     ch,
		Leave: func() { s.unsubscribeEvents(roomID, id) },
	}
	if from != nil {
		f := *from
		sub.from = &f
		sub.sidecar = sidecarPath(r.path)
		sub.dedup = newReplayDedup()
	} else {
		sub.origin = joinClock(r)
	}
	return sub, nil
}

// Rebase shifts line's ts by the subscription join clock (legacy no-from mode).
func (e EventSub) Rebase(line []byte) []byte {
	return rebasePreviewTs(line, e.origin)
}

// HasFrom reports whether the subscription replays from an absolute T.
func (e EventSub) HasFrom() bool { return e.from != nil }

// From returns the requested replay start T (0 when HasFrom is false).
func (e EventSub) From() float64 {
	if e.from == nil {
		return 0
	}
	return *e.from
}

// Replay streams the segment's sidecar jsonl lines whose ts >= From into yield,
// in file order. It is a no-op for legacy subscriptions. Fingerprints of
// delivered lines are remembered so live duplicates at the replay/live boundary
// can be dropped by AcceptLive.
func (e EventSub) Replay(yield func([]byte) error) error {
	if e.from == nil {
		return nil
	}
	return streamSidecarFrom(e.sidecar, *e.from, func(line []byte) error {
		if err := yield(line); err != nil {
			return err
		}
		if e.dedup != nil {
			e.dedup.record(line)
		}
		return nil
	})
}

// AcceptLive reports whether a live line should be delivered. In from mode a
// live line whose fingerprint matches a recently replayed line is dropped;
// legacy subscriptions accept everything. Segment events are never deduped.
func (e EventSub) AcceptLive(line []byte) bool {
	if e.from == nil || e.dedup == nil {
		return true
	}
	if isSegmentEvent(line) {
		return true
	}
	return !e.dedup.consume(line)
}

func isSegmentEvent(line []byte) bool {
	var row struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(line), &row); err != nil {
		return false
	}
	return row.Type == "segment"
}

// sidecarPath returns the jsonl sidecar path for a recording segment path.
func sidecarPath(videoPath string) string {
	return strings.TrimSuffix(videoPath, filepath.Ext(videoPath)) + ".jsonl"
}

// sidecarScanChunkSize is the block size used for the backwards start-location
// scan and for forward streaming of the jsonl sidecar.
const sidecarScanChunkSize = 64 * 1024

// streamSidecarFrom opens path's jsonl sidecar and replays its complete
// non-empty lines with ts >= from. A missing file yields nothing and is not an
// error.
func streamSidecarFrom(path string, from float64, yield func([]byte) error) error {
	if path == "" {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	return streamSidecarFromReader(f, info.Size(), from, yield)
}

// streamSidecarFromReader yields complete non-empty jsonl lines with ts >= from
// from the sidecar held by r (size bytes), in file order. Unlike a scan from
// the file start, it first reads 64 KiB blocks backwards from the end to locate
// the rightmost complete line with ts < from, and only then streams forward
// from just after that line. When joined near the live edge this reads a few
// blocks instead of the whole segment.
//
// Skipped: bytes after the last '\n' (an incomplete trailing line), lines with
// ts < from, and lines without a ts (e.g. meta). A line fragment split by a
// block boundary is carried into the previous block so no line is dropped or
// emitted twice. Returning an error from yield stops immediately.
//
// The backwards scan assumes ts values are non-decreasing. If they are not
// monotonic, the reverse-located boundary wins: lines before the rightmost
// ts < from line are not replayed even when their ts >= from, while lines after
// that boundary are still filtered by ts >= from in the forward pass.
func streamSidecarFromReader(r io.ReaderAt, size int64, from float64, yield func([]byte) error) error {
	if size <= 0 {
		return nil
	}
	start, err := findSidecarStart(r, size, from)
	if err != nil {
		return err
	}
	if start < 0 {
		start = 0
	}
	if start >= size {
		return nil
	}
	return streamSidecarRange(r, start, size, from, yield)
}

// findSidecarStart returns the byte offset just after the rightmost complete
// line whose ts < from, or 0 when no such line exists. Blocks are read
// backwards from the end; complete lines within a block are examined right to
// left and a leading partial line is carried over into the next (earlier)
// block. The incomplete trailing line after the last '\n' is discarded.
func findSidecarStart(r io.ReaderAt, size int64, from float64) (int64, error) {
	pos := size
	var buf []byte
	skipTail := true // drop the incomplete trailing line (bytes after the last '\n')
	for pos > 0 {
		chunkStart := pos - sidecarScanChunkSize
		if chunkStart < 0 {
			chunkStart = 0
		}
		chunk := make([]byte, pos-chunkStart)
		n, err := r.ReadAt(chunk, chunkStart)
		if err != nil && !errors.Is(err, io.EOF) {
			return 0, err
		}
		chunk = chunk[:n]
		pos = chunkStart
		// Prepend the freshly read block to the leading fragment carried over
		// from the block to its right; buf now covers [chunkStart, ...).
		buf = append(chunk, buf...)

		if skipTail {
			idx := bytes.LastIndexByte(buf, '\n')
			if idx < 0 {
				// Everything read so far belongs to the incomplete trailing line.
				buf = buf[:0]
				continue
			}
			buf = buf[:idx+1]
			skipTail = false
		}

		// buf ends with '\n'. Walk complete lines right to left; a leading line
		// fragment that starts before chunkStart is carried to the next block.
		for searchEnd := len(buf) - 1; searchEnd >= 0; {
			prev := bytes.LastIndexByte(buf[:searchEnd], '\n')
			if prev < 0 {
				if chunkStart == 0 {
					if sidecarLineBefore(buf[:searchEnd+1], from) {
						return int64(searchEnd + 1), nil
					}
				}
				buf = buf[:searchEnd+1]
				break
			}
			if sidecarLineBefore(buf[prev+1:searchEnd+1], from) {
				return chunkStart + int64(searchEnd+1), nil
			}
			searchEnd = prev
		}
		if chunkStart == 0 {
			break
		}
	}
	return 0, nil
}

// sidecarLineBefore reports whether line is a valid jsonl row with ts < from.
// Empty lines, malformed json and rows without a ts never count.
func sidecarLineBefore(line []byte, from float64) bool {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 {
		return false
	}
	var row struct {
		Ts *float64 `json:"ts"`
	}
	if err := json.Unmarshal(trimmed, &row); err != nil || row.Ts == nil {
		return false
	}
	return *row.Ts < from
}

// streamSidecarRange streams complete lines from offset start up to size,
// yielding those with ts >= from. Trailing bytes without a '\n' are ignored.
func streamSidecarRange(r io.ReaderAt, start, size int64, from float64, yield func([]byte) error) error {
	if start >= size {
		return nil
	}
	br := bufio.NewReaderSize(io.NewSectionReader(r, start, size-start), sidecarScanChunkSize)
	for {
		line, readErr := br.ReadBytes('\n')
		if len(line) > 0 && line[len(line)-1] == '\n' {
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 {
				var row struct {
					Ts *float64 `json:"ts"`
				}
				if err := json.Unmarshal(trimmed, &row); err == nil && row.Ts != nil && *row.Ts >= from {
					if err := yield(trimmed); err != nil {
						return err
					}
				}
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return nil
			}
			return readErr
		}
	}
}

// replayDedupWindow is the number of replayed line fingerprints remembered for
// replay/live boundary deduplication.
const replayDedupWindow = 512

// replayDedup tracks fingerprints of recently replayed lines with counts so a
// live duplicate is dropped once while a genuinely repeated identical line can
// still be delivered later.
type replayDedup struct {
	mu     sync.Mutex
	order  []replayDedupEntry
	counts map[uint64]int
}

type replayDedupEntry struct {
	fp   uint64
	live bool
}

func newReplayDedup() *replayDedup {
	return &replayDedup{counts: make(map[uint64]int)}
}

// lineFingerprint is FNV-1a 64-bit over the trimmed line bytes.
func lineFingerprint(line []byte) uint64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	h := uint64(offset64)
	for _, b := range bytes.TrimSpace(line) {
		h ^= uint64(b)
		h *= prime64
	}
	return h
}

func (d *replayDedup) record(line []byte) {
	fp := lineFingerprint(line)
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.order) >= replayDedupWindow {
		old := d.order[0]
		d.order = d.order[1:]
		if old.live {
			if c := d.counts[old.fp] - 1; c <= 0 {
				delete(d.counts, old.fp)
			} else {
				d.counts[old.fp] = c
			}
		}
	}
	d.order = append(d.order, replayDedupEntry{fp: fp, live: true})
	d.counts[fp]++
}

// consume reports whether a live line matched a remembered replayed line.
func (d *replayDedup) consume(line []byte) bool {
	fp := lineFingerprint(line)
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.counts[fp] <= 0 {
		return false
	}
	if c := d.counts[fp] - 1; c <= 0 {
		delete(d.counts, fp)
	} else {
		d.counts[fp] = c
	}
	for i := range d.order {
		if d.order[i].live && d.order[i].fp == fp {
			d.order[i].live = false
			break
		}
	}
	return true
}

func (s *Service) unsubscribeEvents(roomID int, id uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.rooms[roomID]
	if r == nil {
		return
	}
	ch, ok := r.eventSubs[id]
	if !ok {
		return
	}
	delete(r.eventSubs, id)
	close(ch)
	s.maybeDeleteLocked(roomID, r)
}

func (s *Service) broadcastLocked(r *roomState, line []byte) {
	for _, ch := range r.eventSubs {
		select {
		case ch <- line:
		default:
		}
	}
}
