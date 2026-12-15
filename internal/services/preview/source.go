package preview

import (
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bilirec/bilirec/pkg/tailwindow"
)

var (
	// ErrHistoryPruned reports that a requested stream offset is no longer
	// available from either the recording file or the tail window.
	ErrHistoryPruned = errors.New("预览历史数据已不可用")
	// ErrReaderLagging is returned when a reader has caught up with the write
	// head and then falls more than its configured maximum behind it.
	ErrReaderLagging = errors.New("预览历史读端落后于写入头")
)

const (
	// tailWaitFallback bounds how long a blocked reader sleeps on its wake
	// channel when no tail notification arrives. tailwindow.Wait has no timed
	// variant and the segment broadcaster can miss a notification between two
	// Wait calls, so this fallback guarantees readers re-check the window state.
	tailWaitFallback = 50 * time.Millisecond
	// prunedRetryInterval bounds the retry rate when bytes were evicted from
	// the tail window but the recording file has not reached them yet.
	prunedRetryInterval = 10 * time.Millisecond
)

// historySource is the segment-level read side: the recording file plus the
// writer-owned tail window. It broadcasts tail state changes to readers and can
// be ended on degrade/unbind without closing the tail window.
type historySource struct {
	path string
	tail *tailwindow.Window

	wakeMu sync.Mutex
	wake   chan struct{}
	ended  atomic.Bool
	// watchOnce starts the tail watcher lazily on the first reader, so a
	// segment with no preview viewers runs no extra goroutine.
	watchOnce sync.Once
	// sawFile records that the recording file was observed at least once for
	// this segment. If it later disappears, readers treat that as the segment
	// ending rather than waiting forever for a file that will not come back.
	sawFile atomic.Bool
}

func newHistorySource(path string, tail *tailwindow.Window) *historySource {
	return &historySource{path: path, tail: tail, wake: make(chan struct{})}
}

// watchTail converts tail window changes into a channel broadcast for readers.
// It exits when the tail closes or the segment source ends.
func (s *historySource) watchTail() {
	for {
		if s.ended.Load() || s.tail.Closed() {
			return
		}
		s.tail.Wait()
		s.broadcast()
		if s.ended.Load() || s.tail.Closed() {
			return
		}
	}
}

func (s *historySource) changeCh() <-chan struct{} {
	if s.tail != nil {
		s.watchOnce.Do(func() {
			go s.watchTail()
		})
	}
	s.wakeMu.Lock()
	defer s.wakeMu.Unlock()
	return s.wake
}

func (s *historySource) broadcast() {
	s.wakeMu.Lock()
	close(s.wake)
	s.wake = make(chan struct{})
	s.wakeMu.Unlock()
}

func (s *historySource) end() {
	if s.ended.CompareAndSwap(false, true) {
		s.broadcast()
	}
}

// historyReader is a single-reader view of a segment's recorded bytes. It
// reads bytes that are already in the recording file from the file, and bytes
// not yet on disk from the shared tail window, transparently mapping stream
// offsets to file offsets across an inserted FLV metadata tag.
type historyReader struct {
	src    *historySource
	maxLag int64

	pos       atomic.Int64
	caughtUp  atomic.Bool
	closed    atomic.Bool
	closeCh   chan struct{}
	closeOnce sync.Once

	// endedFile is set when the recording file was deleted or a file read
	// failed; the segment is treated as ended from then on.
	endedFile atomic.Bool

	fileMu sync.Mutex
	file   *os.File
}

func (s *Service) openHistory(seg *segmentHistory, offset, maxLag int64) (*historyReader, error) {
	if seg == nil || seg.source == nil {
		return nil, fmt.Errorf("预览历史来源不可用")
	}
	return newHistoryReader(seg.source, offset, maxLag)
}

func newHistoryReader(src *historySource, offset, maxLag int64) (*historyReader, error) {
	if offset < 0 {
		return nil, fmt.Errorf("preview history reader offset %d < 0", offset)
	}
	if src.tail != nil {
		head := src.tail.Head()
		if offset > head {
			return nil, fmt.Errorf("preview history reader offset %d beyond write head %d", offset, head)
		}
	}
	r := &historyReader{
		src:     src,
		maxLag:  maxLag,
		closeCh: make(chan struct{}),
	}
	r.pos.Store(offset)
	if src.tail != nil && offset >= src.tail.Head() {
		// Opening exactly at the write head counts as caught up, matching the
		// previous reader semantics (the lag limit then applies immediately).
		r.caughtUp.Store(true)
	}
	return r, nil
}

// Read implements io.Reader. It returns as soon as at least one byte is
// available, blocking while positioned at the write head and the recording file
// has not caught up. It returns io.EOF when the segment ends, and
// ErrReaderLagging when a caught-up reader falls too far behind the write head.
func (r *historyReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if r.closed.Load() || r.src.ended.Load() || r.endedFile.Load() {
		return 0, io.EOF
	}
	for {
		if r.closed.Load() || r.src.ended.Load() || r.endedFile.Load() {
			return 0, io.EOF
		}

		tail := r.src.tail
		pos := r.pos.Load()
		var head int64
		var wake <-chan struct{}
		if tail != nil {
			// Capture the wake channel before checking state: any change after
			// this point closes it, so we cannot miss a wakeup between the
			// CopyAt check and the wait.
			wake = r.src.changeCh()
			head = tail.Head()
			if pos >= head {
				r.caughtUp.Store(true)
			}
			if r.caughtUp.Load() && r.maxLag > 0 && head-pos > r.maxLag {
				return 0, ErrReaderLagging
			}
		}

		// D is the number of stream bytes that are safely in the recording
		// file. A missing file is treated as size 0 (not created yet).
		size, statErr := fileSize(r.src.path)
		var D int64
		if statErr != nil {
			if os.IsNotExist(statErr) {
				if r.src.sawFile.Load() {
					r.failFile(fmt.Sprintf("录制文件已不存在（可能被移动或删除）：%s", r.src.path))
					return 0, io.EOF
				}
			} else {
				r.failFile(fmt.Sprintf("获取录制文件信息失败：%v（%s）", statErr, r.src.path))
				return 0, io.EOF
			}
		} else {
			r.src.sawFile.Store(true)
			if tail != nil {
				D = tail.StreamOnDisk(size)
			} else {
				D = size
			}
		}

		if pos < D {
			end := D
			if tail != nil {
				// Never read across an inserted metadata tag: stream offsets
				// below the insertion point map 1:1 to file offsets, stream
				// offsets at/after it are shifted by the inserted length.
				if after, ok := insertionPoint(tail, pos, D); ok && after > pos && after < end {
					end = after
				}
			}
			want := int64(len(p))
			if end-pos < want {
				want = end - pos
			}
			if want > 0 {
				off := pos
				if tail != nil {
					off = tail.FileOffset(pos)
				}
				n, err := r.pread(p[:want], off)
				if n > 0 {
					newPos := pos + int64(n)
					r.pos.Store(newPos)
					if tail != nil && newPos >= head {
						r.caughtUp.Store(true)
					}
					if err != nil {
						r.failFile(fmt.Sprintf("读取录制文件提前结束：%v（%s）", err, r.src.path))
					}
					return n, nil
				}
				if err != nil {
					if r.closed.Load() || r.src.ended.Load() {
						return 0, io.EOF
					}
					r.failFile(fmt.Sprintf("读取录制文件失败：%v（%s）", err, r.src.path))
					return 0, io.EOF
				}
				continue
			}
		}

		if tail == nil {
			// No writer wired: degrade to a read-only file that ends at its
			// current size.
			return 0, io.EOF
		}

		if n, ok := tail.CopyAt(pos, p); ok && n > 0 {
			newPos := pos + int64(n)
			r.pos.Store(newPos)
			if newPos >= head {
				r.caughtUp.Store(true)
			}
			return n, nil
		}

		if tail.Closed() {
			// The writer flushes and syncs before closing the tail, so the file
			// should now contain everything. Re-stat before declaring EOF.
			size, statErr := fileSize(r.src.path)
			if statErr != nil {
				if os.IsNotExist(statErr) {
					if r.src.sawFile.Load() {
						r.failFile(fmt.Sprintf("录制文件已不存在（可能被移动或删除）：%s", r.src.path))
						return 0, io.EOF
					}
				} else {
					r.failFile(fmt.Sprintf("获取录制文件信息失败：%v（%s）", statErr, r.src.path))
					return 0, io.EOF
				}
				size = 0
			} else {
				r.src.sawFile.Store(true)
			}
			if pos < tail.StreamOnDisk(size) {
				continue
			}
			return 0, io.EOF
		}

		if tail.Pruned(pos) {
			// The bytes were evicted from the tail before reaching the file
			// (for example the writer buffer or a tiny memory cap). The file
			// will catch up as the writer flushes; poll gently instead of
			// spinning.
			if !r.wait(wake, prunedRetryInterval) {
				return 0, io.EOF
			}
			continue
		}

		if !r.wait(wake, tailWaitFallback) {
			return 0, io.EOF
		}
	}
}

func fileSize(path string) (int64, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	return fi.Size(), nil
}

// insertionPoint reports the stream offset inside (pos, D) at which the file
// gains inserted bytes (the FLV onMetaData tag), if any. The tail window
// exposes only the mapping functions, so the jump is located by binary search
// over the monotonic shift FileOffset(x) - x.
func insertionPoint(tail *tailwindow.Window, pos, D int64) (int64, bool) {
	if tail == nil || pos < 0 || D <= pos {
		return 0, false
	}
	delta := func(x int64) int64 { return tail.FileOffset(x) - x }
	dp := delta(pos)
	if delta(D) <= dp {
		return 0, false
	}
	lo, hi := pos+1, D
	for lo < hi {
		mid := lo + (hi-lo)/2
		if delta(mid) > dp {
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	return lo, true
}

func (r *historyReader) pread(p []byte, off int64) (int, error) {
	r.fileMu.Lock()
	defer r.fileMu.Unlock()
	if r.closed.Load() || r.src.ended.Load() {
		return 0, io.EOF
	}
	if r.file == nil {
		f, err := os.Open(r.src.path)
		if err != nil {
			return 0, err
		}
		r.file = f
	}
	return r.file.ReadAt(p, off)
}

// wait blocks until the tail changes, the reader/source closes, or fallback
// elapses. It returns false when the reader should end with io.EOF.
func (r *historyReader) wait(wake <-chan struct{}, fallback time.Duration) bool {
	if r.closed.Load() || r.src.ended.Load() || r.endedFile.Load() {
		return false
	}
	timer := time.NewTimer(fallback)
	defer timer.Stop()
	select {
	case <-r.closeCh:
		return false
	case <-wake:
		return true
	case <-timer.C:
		return true
	}
}

func (r *historyReader) failFile(msg string) {
	if r.endedFile.CompareAndSwap(false, true) {
		log.Warnf("预览历史读端结束：%s", msg)
	}
}

// Position returns the stream offset of the next byte this reader will return.
func (r *historyReader) Position() int64 {
	return r.pos.Load()
}

// Lag returns how many bytes the reader is behind the current write head.
func (r *historyReader) Lag() int64 {
	if r.src.tail == nil {
		return 0
	}
	return r.src.tail.Head() - r.pos.Load()
}

// Close unblocks Read (returning io.EOF) and releases the file descriptor. It
// is safe to call concurrently with Read and more than once.
func (r *historyReader) Close() error {
	r.closeOnce.Do(func() {
		r.closed.Store(true)
		close(r.closeCh)
	})
	r.fileMu.Lock()
	defer r.fileMu.Unlock()
	var err error
	if r.file != nil {
		if closeErr := r.file.Close(); closeErr != nil && !errors.Is(closeErr, os.ErrClosed) {
			err = closeErr
		}
		r.file = nil
	}
	return err
}
