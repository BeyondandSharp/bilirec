// Package tailwindow provides a bounded, concurrency-safe in-memory window
// over the tail of a recording's stream bytes.
//
// The recording writer appends pooled buffers to the window right after they
// are enqueued for disk I/O, and evicts segments once their bytes are known to
// be on disk. Until then the window owns those buffers and releases them back
// to the pool through a callback (on eviction, on the memory cap, or on Close).
// Preview readers copy bytes out while holding the window lock, so they never
// hold a reference to a pooled buffer after it is returned to the pool.
//
// The window is independent of the rest of the project: it only uses the
// standard library and keeps no references to files or processors.
package tailwindow

import (
	"errors"
	"sort"
	"sync"
)

// DefaultMaxBytes is the default memory cap for a tail window (128 MiB).
const DefaultMaxBytes int64 = 128 << 20

// ErrPruned reports that a reader asked for a stream offset that has already
// been evicted from the window. Readers can detect the same condition with
// pos < Base().
var ErrPruned = errors.New("tailwindow: 请求的流偏移已被淘汰")

type segment struct {
	off  int64
	data []byte
}

// Window is a bounded, concurrency-safe tail window over stream bytes.
//
// Stream offsets are the offsets of the bytes as they enter the recording
// pipeline. File offsets differ when an FLV metadata tag is inserted after the
// 13-byte file header; SetInserted records that insertion so readers can map
// between the two coordinate spaces.
type Window struct {
	mu   sync.Mutex
	cond *sync.Cond

	maxBytes int64

	// segments[front:] are the live segments in arrival order. front advances
	// as the oldest segments are evicted; the slice is compacted/reset so its
	// backing array does not retain evicted data references.
	segments []segment
	front    int

	base       int64 // earliest retained stream offset
	head       int64 // write head: total stream bytes appended so far
	totalBytes int64 // sum of len(data) over live segments

	// Single insertion point: the file has insertedLen extra bytes at stream
	// offset insertedAfter (FLV onMetaData tag at 13). Disabled when !hasInsert.
	insertedAfter int64
	insertedLen   int64
	hasInsert     bool

	release func([]byte)

	closed bool
	gen    uint64 // bumped on every state change readers care about
	// waiters counts goroutines currently parked in Wait; used only by tests
	// to observe that a waiter has entered the wait.
	waiters int
}

// New creates a tail window that retains at most maxBytes of appended bytes.
// A maxBytes <= 0 disables the memory cap (the writer/recorder always passes
// a positive bound).
func New(maxBytes int64) *Window {
	w := &Window{maxBytes: maxBytes}
	w.cond = sync.NewCond(&w.mu)
	return w
}

// SetRelease registers the callback used to return evicted buffers to their
// owner (typically the writer's size-bucketed bytes pool). It should be set
// before any data is appended so the first eviction can release buffers.
func (w *Window) SetRelease(release func([]byte)) {
	w.mu.Lock()
	w.release = release
	w.mu.Unlock()
}

// Append adds data at stream offset off. It never blocks on I/O and never
// fails. On success the window takes ownership of data until it is evicted or
// the window is closed.
//
// If the memory cap is exceeded, the oldest segments are evicted (and their
// buffers released) immediately. Appending to a closed window releases data
// through the registered callback so ownership never leaks.
func (w *Window) Append(off int64, data []byte) {
	if len(data) == 0 {
		return
	}
	var evicted [][]byte
	w.mu.Lock()
	if w.closed {
		rel := w.release
		w.mu.Unlock()
		releaseBuffers(rel, [][]byte{data})
		return
	}
	if off < w.base {
		// Older than everything retained (already pruned): release and ignore
		// so the window never holds bytes before its base.
		rel := w.release
		w.mu.Unlock()
		releaseBuffers(rel, [][]byte{data})
		return
	}
	if w.front == len(w.segments) && off > w.base {
		// First data after an empty window that starts later than base: move
		// base forward so it always names the earliest retained offset.
		w.base = off
	}
	w.segments = append(w.segments, segment{off: off, data: data})
	w.totalBytes += int64(len(data))
	if end := off + int64(len(data)); end > w.head {
		w.head = end
	}

	if w.maxBytes > 0 {
		for w.totalBytes > w.maxBytes && w.front < len(w.segments) {
			seg := &w.segments[w.front]
			end := seg.off + int64(len(seg.data))
			if end > w.base {
				w.base = end
			}
			w.totalBytes -= int64(len(seg.data))
			evicted = append(evicted, seg.data)
			*seg = segment{}
			w.front++
		}
	}
	w.compactLocked()
	w.gen++
	w.cond.Broadcast()
	rel := w.release
	w.mu.Unlock()
	releaseBuffers(rel, evicted)
}

// EvictBefore evicts every segment whose end offset is <= onDisk and releases
// its buffer. onDisk is a stream offset (use StreamOnDisk to convert a file
// size). Segments that straddle onDisk are kept.
func (w *Window) EvictBefore(onDisk int64) {
	var evicted [][]byte
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	for w.front < len(w.segments) {
		seg := &w.segments[w.front]
		end := seg.off + int64(len(seg.data))
		if end > onDisk {
			break
		}
		if end > w.base {
			w.base = end
		}
		w.totalBytes -= int64(len(seg.data))
		evicted = append(evicted, seg.data)
		*seg = segment{}
		w.front++
	}
	if len(evicted) == 0 {
		w.mu.Unlock()
		return
	}
	w.compactLocked()
	w.gen++
	w.cond.Broadcast()
	rel := w.release
	w.mu.Unlock()
	releaseBuffers(rel, evicted)
}

// SetInserted records that the on-disk file contains n extra bytes at stream
// offset after (the FLV onMetaData tag inserted right after the 13-byte file
// header). It must be called before the inserted bytes are written. Passing
// n <= 0 disables the insertion (identity mapping).
func (w *Window) SetInserted(after, n int64) {
	if n < 0 {
		n = 0
	}
	w.mu.Lock()
	w.insertedAfter = after
	w.insertedLen = n
	w.hasInsert = n > 0
	w.mu.Unlock()
}

// Close marks the window closed, wakes every waiter, and releases all retained
// buffers through release (or the callback registered with SetRelease when
// release is nil). It is safe to call more than once; only the first call
// releases buffers.
func (w *Window) Close(release func([]byte)) {
	var all [][]byte
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	w.closed = true
	if release == nil {
		release = w.release
	}
	for i := w.front; i < len(w.segments); i++ {
		if w.segments[i].data != nil {
			all = append(all, w.segments[i].data)
		}
		w.segments[i] = segment{}
	}
	w.segments = w.segments[:0]
	w.front = 0
	w.totalBytes = 0
	w.base = w.head
	w.gen++
	w.cond.Broadcast()
	w.mu.Unlock()
	releaseBuffers(release, all)
}

// Base returns the earliest stream offset still retained. A reader whose
// position is below Base has been pruned and should restart from the file.
func (w *Window) Base() int64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.base
}

// Head returns the write head: the total number of stream bytes appended so
// far (the offset just past the newest byte).
func (w *Window) Head() int64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.head
}

// Closed reports whether Close has been called. Readers use it (together with
// Wait returning) to translate a segment end into io.EOF.
func (w *Window) Closed() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.closed
}

// Pruned reports whether stream offset off is below Base (already evicted).
func (w *Window) Pruned(off int64) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return off < w.base
}

// CopyAt copies up to len(p) bytes starting at stream offset off into p while
// holding the window lock. It never exposes a reference to a window buffer.
// It returns (0, false) when no bytes are available at off (not yet appended,
// already pruned, after Close, or a gap).
func (w *Window) CopyAt(off int64, p []byte) (int, bool) {
	if len(p) == 0 {
		return 0, false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || off < w.base || off >= w.head {
		return 0, false
	}
	live := w.segments[w.front:]
	idx := sort.Search(len(live), func(i int) bool {
		return live[i].off+int64(len(live[i].data)) > off
	})
	if idx >= len(live) || live[idx].off > off {
		return 0, false
	}
	copied := 0
	cur := off
	for i := idx; i < len(live) && copied < len(p); i++ {
		seg := live[i]
		segEnd := seg.off + int64(len(seg.data))
		if seg.off > cur {
			break
		}
		if segEnd <= cur {
			continue
		}
		n := copy(p[copied:], seg.data[cur-seg.off:])
		copied += n
		cur += int64(n)
	}
	if copied == 0 {
		return 0, false
	}
	return copied, true
}

// Wait blocks until the next state change (an Append, an eviction, or Close).
// It returns immediately after Close.
func (w *Window) Wait() {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	g := w.gen
	w.waiters++
	for !w.closed && w.gen == g {
		w.cond.Wait()
	}
	w.waiters--
	w.mu.Unlock()
}

// StreamOnDisk maps an on-disk file size to the corresponding stream offset
// (the number of stream bytes that are on disk). Without a recorded insertion
// this is the identity. With an insertion at after of length n: size <= after
// maps to size; after < size <= after+n maps to after (the inserted bytes do
// not advance the stream); larger sizes subtract n.
func (w *Window) StreamOnDisk(fileSize int64) int64 {
	if fileSize <= 0 {
		return 0
	}
	w.mu.Lock()
	after, n, has := w.insertedAfter, w.insertedLen, w.hasInsert
	w.mu.Unlock()
	if !has {
		return fileSize
	}
	switch {
	case fileSize <= after:
		return fileSize
	case fileSize <= after+n:
		return after
	default:
		return fileSize - n
	}
}

// FileOffset maps a stream offset to the corresponding on-disk file offset.
// Stream offsets below the insertion point are unchanged; offsets at or after
// it are shifted by the inserted length.
func (w *Window) FileOffset(streamOff int64) int64 {
	if streamOff <= 0 {
		return streamOff
	}
	w.mu.Lock()
	after, n, has := w.insertedAfter, w.insertedLen, w.hasInsert
	w.mu.Unlock()
	if !has || streamOff < after {
		return streamOff
	}
	return streamOff + n
}

// compactLocked drops dead entries from the front of the segment slice. It is
// amortized O(1): copying happens only after at least half of the slice is dead.
func (w *Window) compactLocked() {
	if w.front == 0 {
		return
	}
	if w.front == len(w.segments) {
		w.segments = w.segments[:0]
		w.front = 0
		return
	}
	if w.front >= 64 && w.front*2 >= len(w.segments) {
		n := copy(w.segments, w.segments[w.front:])
		for i := n; i < len(w.segments); i++ {
			w.segments[i] = segment{}
		}
		w.segments = w.segments[:n]
		w.front = 0
	}
}

func releaseBuffers(release func([]byte), buffers [][]byte) {
	if release == nil {
		return
	}
	for _, b := range buffers {
		if b != nil {
			release(b)
		}
	}
}
