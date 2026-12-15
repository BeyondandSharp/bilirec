package preview

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
)

const (
	// DefaultSpoolChunkBytes is the default size of one history spool chunk file.
	DefaultSpoolChunkBytes = 64 << 20
	// DefaultSpoolMaxBytes is the default per-segment history spool byte cap.
	DefaultSpoolMaxBytes = 2 << 30
)

var (
	// ErrSpoolClosed is returned when writing to a closed spool.
	ErrSpoolClosed = errors.New("preview spool closed")
	// ErrSpoolPruned is returned when a reader asks for bytes that the spool has
	// already dropped (or that were never written).
	ErrSpoolPruned = errors.New("preview spool data pruned")
	// ErrReaderLagging is returned when a reader falls more than its configured
	// maximum number of bytes behind the write head.
	ErrReaderLagging = errors.New("preview spool reader lagging behind write head")
)

// DefaultSpoolRootDir returns the default parent directory for per-segment
// preview history spools. Callers should override it from configuration.
func DefaultSpoolRootDir() string {
	return filepath.Join(os.TempDir(), "bilirec-preview")
}

// CleanupSpoolRoot removes leftover per-segment spool directories ("seg-*"
// entries) under rootDir, e.g. after a previous process crash. Entries that do
// not match the spool segment prefix are left untouched. A missing rootDir is
// not an error. It is intended to be called once at startup before any spool is
// created.
func CleanupSpoolRoot(rootDir string) error {
	if rootDir == "" {
		return nil
	}
	entries, err := os.ReadDir(rootDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var firstErr error
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "seg-") {
			continue
		}
		if err := os.RemoveAll(filepath.Join(rootDir, entry.Name())); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// SpoolOptions configures a per-segment Spool. Zero values fall back to the
// defaults (64 MiB per chunk, 2 GiB total).
type SpoolOptions struct {
	// ChunkBytes is the maximum data size of one chunk file.
	ChunkBytes int
	// MaxBytes is the maximum retained size per segment. When a write pushes the
	// retained total above MaxBytes the oldest chunk files are deleted. The active
	// (newest) chunk is never deleted, so retained data can exceed MaxBytes by up
	// to one chunk.
	MaxBytes int64
}

type spoolChunk struct {
	start int64
	size  int64
	path  string
}

// Spool is the per-segment preview history store: tap bytes are appended
// write-through to chunk files, readers follow the tail from a global byte
// offset, and old chunks are dropped when the total exceeds the byte cap.
//
// Offsets are global logical offsets in the segment stream (0 = first byte
// written) and are never renumbered when old chunks are dropped.
type Spool struct {
	mu       sync.Mutex
	cond     *sync.Cond
	dir      string
	chunkCap int
	maxBytes int64

	chunks   []spoolChunk
	active   *os.File
	seq      int
	written  int64
	earliest int64
	closed   bool
}

// NewSpool creates a fresh per-segment spool directory under rootDir. The
// directory is removed by Close.
func NewSpool(rootDir string, opts SpoolOptions) (*Spool, error) {
	chunkBytes := opts.ChunkBytes
	if chunkBytes <= 0 {
		chunkBytes = DefaultSpoolChunkBytes
	}
	maxBytes := opts.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultSpoolMaxBytes
	}
	if err := os.MkdirAll(rootDir, 0o700); err != nil {
		return nil, fmt.Errorf("create preview history root: %w", err)
	}
	dir, err := os.MkdirTemp(rootDir, "seg-")
	if err != nil {
		return nil, fmt.Errorf("create preview history segment dir: %w", err)
	}
	s := &Spool{
		dir:      dir,
		chunkCap: chunkBytes,
		maxBytes: maxBytes,
	}
	s.cond = sync.NewCond(&s.mu)
	return s, nil
}

// Dir returns the per-segment directory backing the spool.
func (s *Spool) Dir() string {
	return s.dir
}

// Write appends p to the spool write-through. Data is split across chunk files
// at ChunkBytes boundaries; the oldest chunks are dropped once the retained
// total exceeds MaxBytes.
func (s *Spool) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// Wake tailing readers on every return path, including write errors.
	defer s.cond.Broadcast()
	if s.closed {
		return 0, ErrSpoolClosed
	}
	total := 0
	for len(p) > 0 {
		if len(s.chunks) == 0 || s.chunks[len(s.chunks)-1].size >= int64(s.chunkCap) {
			if err := s.openChunkLocked(); err != nil {
				return total, err
			}
		}
		last := &s.chunks[len(s.chunks)-1]
		space := int64(s.chunkCap) - last.size
		take := int64(len(p))
		if take > space {
			take = space
		}
		n, err := s.active.Write(p[:take])
		if n > 0 {
			last.size += int64(n)
			s.written += int64(n)
			total += n
			p = p[n:]
		}
		if err != nil {
			s.pruneLocked()
			return total, err
		}
		if n == 0 {
			s.pruneLocked()
			return total, io.ErrShortWrite
		}
		s.pruneLocked()
	}
	return total, nil
}

func (s *Spool) openChunkLocked() error {
	if s.active != nil {
		if err := s.active.Close(); err != nil {
			s.active = nil
			return err
		}
		s.active = nil
	}
	name := fmt.Sprintf("chunk-%06d.bin", s.seq)
	s.seq++
	path := filepath.Join(s.dir, name)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	s.active = f
	s.chunks = append(s.chunks, spoolChunk{start: s.written, path: path})
	return nil
}

// pruneLocked drops the oldest chunk while the retained size exceeds the cap.
// The active chunk is always retained.
func (s *Spool) pruneLocked() {
	for s.written-s.earliest > s.maxBytes && len(s.chunks) > 1 {
		old := s.chunks[0]
		_ = os.Remove(old.path)
		s.chunks = s.chunks[1:]
		s.earliest = old.start + old.size
	}
}

// Written returns the global offset just past the last written byte.
func (s *Spool) Written() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.written
}

// Earliest returns the global offset of the oldest byte still retained.
func (s *Spool) Earliest() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.earliest
}

// Retained returns the number of bytes still retained by the spool.
func (s *Spool) Retained() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.written - s.earliest
}

// Close marks the spool closed, wakes all blocked readers with io.EOF, closes
// the active chunk file, and removes the segment directory (including any
// leftover chunk files).
func (s *Spool) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	var closeErr error
	if s.active != nil {
		closeErr = s.active.Close()
		s.active = nil
	}
	s.cond.Broadcast()
	s.mu.Unlock()

	removeErr := os.RemoveAll(s.dir)
	if closeErr != nil {
		return closeErr
	}
	return removeErr
}

// OpenReader opens a tailing reader positioned at global offset. maxLagBytes
// disconnects the reader (Read returns ErrReaderLagging) when it falls more
// than maxLagBytes behind the write head; <= 0 disables the lag check.
//
// Opening at an offset older than the retained range returns ErrSpoolPruned;
// opening past the write head returns an error.
func (s *Spool) OpenReader(offset int64, maxLagBytes int64) (*SpoolReader, error) {
	if offset < 0 {
		return nil, fmt.Errorf("preview spool reader offset %d < 0", offset)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, ErrSpoolClosed
	}
	if offset < s.earliest {
		return nil, ErrSpoolPruned
	}
	if offset > s.written {
		return nil, fmt.Errorf("preview spool reader offset %d beyond write head %d", offset, s.written)
	}
	return &SpoolReader{
		sp:       s,
		pos:      offset,
		maxLag:   maxLagBytes,
		caughtUp: offset >= s.written,
	}, nil
}

// SpoolReader is a single-reader tailing view of a Spool. Read blocks until
// data is available, returning io.EOF once the spool is closed, or an error
// when the reader has been pruned or fell too far behind. The maxLag limit is
// only enforced after the reader has reached the write head at least once, so
// readers starting at historical keyframes can read their backlog.
type SpoolReader struct {
	sp     *Spool
	maxLag int64

	posMu sync.Mutex
	pos   int64
	// caughtUp becomes true once the reader has reached the write head at least
	// once. The lag limit only applies after that: a reader that starts at a
	// historical keyframe is legitimately far behind the write head.
	caughtUp bool
	closed   atomic.Bool

	fileMu  sync.Mutex
	curFile *os.File
	curNext int64 // start offset of the chunk held in curFile; -1 when none
}

// Read implements io.Reader. It returns as soon as at least one byte is
// available, blocking while positioned exactly at the write head.
func (r *SpoolReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for {
		if r.closed.Load() {
			return 0, io.EOF
		}
		r.sp.mu.Lock()
		r.posMu.Lock()
		pos := r.pos
		written := r.sp.written
		if r.sp.closed {
			r.posMu.Unlock()
			r.sp.mu.Unlock()
			return 0, io.EOF
		}
		if pos < r.sp.earliest {
			r.posMu.Unlock()
			r.sp.mu.Unlock()
			return 0, ErrSpoolPruned
		}
		if r.caughtUp && r.maxLag > 0 && written-pos > r.maxLag {
			r.posMu.Unlock()
			r.sp.mu.Unlock()
			return 0, ErrReaderLagging
		}
		if pos >= written {
			r.caughtUp = true
			r.posMu.Unlock()
			r.sp.cond.Wait()
			r.sp.mu.Unlock()
			continue
		}
		idx := sort.Search(len(r.sp.chunks), func(i int) bool {
			return r.sp.chunks[i].start+r.sp.chunks[i].size > pos
		})
		if idx >= len(r.sp.chunks) {
			r.posMu.Unlock()
			r.sp.mu.Unlock()
			continue
		}
		c := r.sp.chunks[idx]
		r.posMu.Unlock()
		r.sp.mu.Unlock()

		off := pos - c.start
		avail := c.start + c.size - pos
		n := len(p)
		if int64(n) > avail {
			n = int(avail)
		}
		if n <= 0 {
			continue
		}
		f, err := r.chunkFile(c)
		if err != nil {
			if r.closed.Load() || errors.Is(err, io.EOF) {
				return 0, io.EOF
			}
			return 0, err
		}
		r.fileMu.Lock()
		nread, readErr := f.ReadAt(p[:n], off)
		r.fileMu.Unlock()
		if nread > 0 {
			r.posMu.Lock()
			r.pos += int64(nread)
			if r.pos >= written {
				// Reached the write head (as observed when this read started).
				r.caughtUp = true
			}
			r.posMu.Unlock()
			return nread, nil
		}
		if readErr != nil {
			if r.closed.Load() {
				return 0, io.EOF
			}
			if errors.Is(readErr, io.EOF) {
				// The file shrank or was removed underneath us; treat as pruned.
				return 0, ErrSpoolPruned
			}
			return 0, readErr
		}
	}
}

func (r *SpoolReader) chunkFile(c spoolChunk) (*os.File, error) {
	r.fileMu.Lock()
	defer r.fileMu.Unlock()
	// Re-check under fileMu so a concurrent Close cannot race with opening and
	// caching a new descriptor after the reader was closed.
	if r.closed.Load() {
		return nil, io.EOF
	}
	if r.curFile != nil && r.curNext == c.start {
		return r.curFile, nil
	}
	if r.curFile != nil {
		_ = r.curFile.Close()
		r.curFile = nil
		r.curNext = -1
	}
	f, err := os.Open(c.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrSpoolPruned
		}
		return nil, err
	}
	r.curFile = f
	r.curNext = c.start
	return f, nil
}

// Position returns the global offset of the next byte this reader will return.
func (r *SpoolReader) Position() int64 {
	r.posMu.Lock()
	defer r.posMu.Unlock()
	return r.pos
}

// Lag returns how many bytes the reader is behind the current write head.
func (r *SpoolReader) Lag() int64 {
	r.sp.mu.Lock()
	defer r.sp.mu.Unlock()
	r.posMu.Lock()
	defer r.posMu.Unlock()
	return r.sp.written - r.pos
}

// Close unblocks Read (returning io.EOF) and releases the cached chunk file.
// It is safe to call concurrently with Read and more than once: the cached
// descriptor is always closed under fileMu, and no new descriptor can be opened
// after Close has set the closed flag.
func (r *SpoolReader) Close() error {
	r.closed.Store(true)
	r.sp.mu.Lock()
	r.sp.cond.Broadcast()
	r.sp.mu.Unlock()

	r.fileMu.Lock()
	defer r.fileMu.Unlock()
	var err error
	if r.curFile != nil {
		if closeErr := r.curFile.Close(); closeErr != nil && !errors.Is(closeErr, os.ErrClosed) {
			err = closeErr
		}
		r.curFile = nil
		r.curNext = -1
	}
	return err
}
