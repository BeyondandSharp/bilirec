package preview

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

func newTestSpool(t *testing.T, chunkBytes int, maxBytes int64) *Spool {
	t.Helper()
	s, err := NewSpool(t.TempDir(), SpoolOptions{ChunkBytes: chunkBytes, MaxBytes: maxBytes})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func spoolChunkInfo(t *testing.T, s *Spool) []int64 {
	t.Helper()
	entries, err := os.ReadDir(s.Dir())
	if err != nil {
		t.Fatal(err)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	sizes := make([]int64, 0, len(entries))
	for _, e := range entries {
		st, err := e.Info()
		if err != nil {
			t.Fatal(err)
		}
		sizes = append(sizes, st.Size())
	}
	return sizes
}

func TestSpoolSplitsWritesAcrossChunksAndReadsBack(t *testing.T) {
	s := newTestSpool(t, 8, 1<<20)
	payload := []byte("0123456789abcdefghij")
	if n, err := s.Write(payload); err != nil || n != len(payload) {
		t.Fatalf("Write n=%d err=%v", n, err)
	}
	if s.Written() != int64(len(payload)) || s.Earliest() != 0 || s.Retained() != int64(len(payload)) {
		t.Fatalf("written=%d earliest=%d retained=%d", s.Written(), s.Earliest(), s.Retained())
	}
	sizes := spoolChunkInfo(t, s)
	want := []int64{8, 8, 4}
	if len(sizes) != len(want) {
		t.Fatalf("chunk sizes=%v want %v", sizes, want)
	}
	for i := range want {
		if sizes[i] != want[i] {
			t.Fatalf("chunk sizes=%v want %v", sizes, want)
		}
	}

	r, err := s.OpenReader(0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(r, got); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("read %q want %q", got, payload)
	}

	done := make(chan error, 1)
	go func() {
		var b [1]byte
		_, err := r.Read(b[:])
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("tail read returned before close: %v", err)
	case <-time.After(30 * time.Millisecond):
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, io.EOF) {
			t.Fatalf("tail read after close err=%v want io.EOF", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("blocked tail read was not released by Close")
	}
}

func TestSpoolPrunesOldestChunksWhenOverMaxBytes(t *testing.T) {
	s := newTestSpool(t, 4, 8)
	s.Write([]byte("abcd"))
	if s.Earliest() != 0 || s.Retained() != 4 {
		t.Fatalf("after 4: earliest=%d retained=%d", s.Earliest(), s.Retained())
	}
	s.Write([]byte("efgh"))
	if s.Earliest() != 0 || s.Retained() != 8 {
		t.Fatalf("after 8: earliest=%d retained=%d", s.Earliest(), s.Retained())
	}
	s.Write([]byte("ijkl"))
	if s.Earliest() != 4 || s.Retained() != 8 {
		t.Fatalf("after 12: earliest=%d retained=%d want earliest=4 retained=8", s.Earliest(), s.Retained())
	}
	s.Write([]byte("mnop"))
	if s.Earliest() != 8 || s.Retained() != 8 {
		t.Fatalf("after 16: earliest=%d retained=%d want earliest=8 retained=8", s.Earliest(), s.Retained())
	}
	if sizes := spoolChunkInfo(t, s); len(sizes) != 2 {
		t.Fatalf("chunk sizes=%v want 2 chunks", sizes)
	}
	r, err := s.OpenReader(8, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	got := make([]byte, 8)
	if _, err := io.ReadFull(r, got); err != nil {
		t.Fatal(err)
	}
	if string(got) != "ijklmnop" {
		t.Fatalf("got %q want %q", got, "ijklmnop")
	}
}

func TestSpoolReaderAtPrunedOffsetDisconnects(t *testing.T) {
	s := newTestSpool(t, 4, 8)
	s.Write([]byte("abcd"))
	r, err := s.OpenReader(0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	s.Write([]byte("efghijkl")) // prunes chunk starting at 0
	if _, err := r.Read(make([]byte, 4)); !errors.Is(err, ErrSpoolPruned) {
		t.Fatalf("err=%v want ErrSpoolPruned", err)
	}
	if _, err := s.OpenReader(0, 0); !errors.Is(err, ErrSpoolPruned) {
		t.Fatalf("OpenReader(old offset) err=%v want ErrSpoolPruned", err)
	}
	if _, err := s.OpenReader(s.Written()+1, 0); err == nil {
		t.Fatal("OpenReader past write head should fail")
	}
}

func TestSpoolReaderLaggingOnlyAfterCaughtUp(t *testing.T) {
	s := newTestSpool(t, 64, 1<<20)
	if _, err := s.Write([]byte("abcdefgh")); err != nil {
		t.Fatal(err)
	}
	// Opening at offset 0 is 8 bytes behind the write head, which is above the
	// 4-byte lag limit, but the reader has not reached the write head yet so it
	// must still be able to read its historical backlog.
	r, err := s.OpenReader(0, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	buf := make([]byte, 4)
	if _, err := io.ReadFull(r, buf); err != nil {
		t.Fatalf("historical read before catch-up: %v", err)
	}
	if string(buf) != "abcd" {
		t.Fatalf("got %q want abcd", buf)
	}
	// Still behind the head: another read is allowed even though > 4 bytes
	// remain unread (the limit is not active until catch-up).
	if _, err := io.ReadFull(r, buf); err != nil {
		t.Fatalf("historical read before catch-up (2): %v", err)
	}
	if string(buf) != "efgh" {
		t.Fatalf("got %q want efgh", buf)
	}
	if r.Position() != 8 {
		t.Fatalf("position=%d want 8", r.Position())
	}
	// The reader has now reached the write head; advancing the writer past the
	// lag limit must disconnect it.
	if _, err := s.Write([]byte("ijklm")); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Read(make([]byte, 2)); !errors.Is(err, ErrReaderLagging) {
		t.Fatalf("err=%v want ErrReaderLagging after catch-up", err)
	}
	// A reader exactly at the limit after catch-up is still served.
	r2, err := s.OpenReader(8, 5)
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Close()
	got := make([]byte, 5)
	if _, err := io.ReadFull(r2, got); err != nil {
		t.Fatalf("reader at lag limit: %v", err)
	}
	if string(got) != "ijklm" {
		t.Fatalf("got %q want ijklm", got)
	}
}

func TestSpoolReaderAtHeadIsCaughtUpImmediately(t *testing.T) {
	s := newTestSpool(t, 64, 1<<20)
	if _, err := s.Write([]byte("abcd")); err != nil {
		t.Fatal(err)
	}
	// Opening exactly at the write head counts as caught up: writing more than
	// the lag limit before reading disconnects immediately.
	r, err := s.OpenReader(4, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := s.Write([]byte("efghi")); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Read(make([]byte, 2)); !errors.Is(err, ErrReaderLagging) {
		t.Fatalf("err=%v want ErrReaderLagging", err)
	}
}

func TestSpoolCloseRemovesSegmentDirAndCleanupRoot(t *testing.T) {
	root := t.TempDir()
	s, err := NewSpool(root, SpoolOptions{ChunkBytes: 4, MaxBytes: 64})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Write([]byte("abcd")); err != nil {
		t.Fatal(err)
	}
	dir := s.Dir()
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("segment dir missing: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("segment dir still exists after Close: stat err=%v", err)
	}
	// Second Close is a no-op.
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	// Simulate leftovers from a previous process.
	oldDir := filepath.Join(root, "seg-old")
	if err := os.MkdirAll(oldDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(oldDir, "chunk-000000.bin"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "stray"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	otherDir := filepath.Join(root, "other-dir")
	if err := os.MkdirAll(otherDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(otherDir, "keep.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := CleanupSpoolRoot(root); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(oldDir); !os.IsNotExist(err) {
		t.Fatalf("seg- leftover was not removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "stray")); err != nil {
		t.Fatalf("non-seg file must be preserved: %v", err)
	}
	if _, err := os.Stat(filepath.Join(otherDir, "keep.txt")); err != nil {
		t.Fatalf("non-seg directory must be preserved: %v", err)
	}
	if err := CleanupSpoolRoot(filepath.Join(root, "does-not-exist")); err != nil {
		t.Fatalf("cleanup missing root: %v", err)
	}
	// A second cleanup still only removes seg-* entries.
	if err := CleanupSpoolRoot(root); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("cleanup left %d entries (want stray + other-dir)", len(entries))
	}
}

func TestSpoolKeepsActiveChunkEvenWhenOverMax(t *testing.T) {
	s := newTestSpool(t, 8, 4)
	if _, err := s.Write([]byte("abcdefgh")); err != nil {
		t.Fatal(err)
	}
	if s.Earliest() != 0 || s.Retained() != 8 {
		t.Fatalf("single active chunk must be retained: earliest=%d retained=%d", s.Earliest(), s.Retained())
	}
	if _, err := s.Write([]byte("ij")); err != nil {
		t.Fatal(err)
	}
	if s.Earliest() != 8 || s.Retained() != 2 {
		t.Fatalf("after rotate: earliest=%d retained=%d want 8/2", s.Earliest(), s.Retained())
	}
	r, err := s.OpenReader(8, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	got := make([]byte, 2)
	if _, err := io.ReadFull(r, got); err != nil {
		t.Fatal(err)
	}
	if string(got) != "ij" {
		t.Fatalf("got %q want %q", got, "ij")
	}
}

func TestSpoolTailingReaderFollowsWriter(t *testing.T) {
	s := newTestSpool(t, 8, 1<<20)
	r, err := s.OpenReader(0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	data := bytes.Repeat([]byte("0123456789abcdef"), 256)

	type result struct {
		data []byte
		err  error
	}
	done := make(chan result, 1)
	go func() {
		got, err := io.ReadAll(r)
		done <- result{data: got, err: err}
	}()

	// Write in awkward small pieces to exercise chunk rotation and tail waits.
	for off := 0; off < len(data); {
		n := 1 + off%7
		if off+n > len(data) {
			n = len(data) - off
		}
		if _, err := s.Write(data[off : off+n]); err != nil {
			t.Fatal(err)
		}
		off += n
		if off%97 == 0 {
			time.Sleep(time.Millisecond)
		}
	}
	deadline := time.Now().Add(3 * time.Second)
	for r.Position() < int64(len(data)) && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if r.Position() != int64(len(data)) {
		t.Fatalf("reader did not reach write head: pos=%d want %d", r.Position(), len(data))
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case res := <-done:
		if res.err != nil {
			t.Fatalf("ReadAll err=%v", res.err)
		}
		if !bytes.Equal(res.data, data) {
			t.Fatalf("got %d bytes, want %d", len(res.data), len(data))
		}
	case <-time.After(3 * time.Second):
		t.Fatal("ReadAll did not return after Close")
	}
}

func TestSpoolDefaultsAndRootDir(t *testing.T) {
	s, err := NewSpool(t.TempDir(), SpoolOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if s.chunkCap != DefaultSpoolChunkBytes || s.maxBytes != DefaultSpoolMaxBytes {
		t.Fatalf("defaults chunk=%d max=%d", s.chunkCap, s.maxBytes)
	}
	if !strings.HasSuffix(DefaultSpoolRootDir(), "bilirec-preview") {
		t.Fatalf("DefaultSpoolRootDir=%q", DefaultSpoolRootDir())
	}
}

func TestSpoolReaderCloseReleasesCachedFDAndRejectsReopen(t *testing.T) {
	s := newTestSpool(t, 8, 1<<20)
	if _, err := s.Write([]byte("0123456789abcdef")); err != nil {
		t.Fatal(err)
	}
	r, err := s.OpenReader(0, 0)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	if _, err := io.ReadFull(r, buf); err != nil {
		t.Fatal(err)
	}
	r.fileMu.Lock()
	hadFile := r.curFile != nil
	r.fileMu.Unlock()
	if !hadFile {
		t.Fatal("expected a cached chunk file after reading")
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	r.fileMu.Lock()
	if r.curFile != nil {
		r.fileMu.Unlock()
		t.Fatal("Close must release the cached chunk file")
	}
	r.fileMu.Unlock()
	// Reading after Close must return io.EOF and must not open/cache a new FD.
	if _, err := r.Read(buf); !errors.Is(err, io.EOF) {
		t.Fatalf("Read after Close err=%v want io.EOF", err)
	}
	r.fileMu.Lock()
	if r.curFile != nil {
		r.fileMu.Unlock()
		t.Fatal("Read after Close opened a new chunk file")
	}
	r.fileMu.Unlock()
	// Second Close is safe.
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestSpoolReaderConcurrentReadCloseRace(t *testing.T) {
	root := t.TempDir()
	s, err := NewSpool(root, SpoolOptions{ChunkBytes: 16, MaxBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Write(bytes.Repeat([]byte("0123456789abcdef"), 64)); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 40; i++ {
		r, err := s.OpenReader(0, 0)
		if err != nil {
			t.Fatal(err)
		}
		start := make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			buf := make([]byte, 32)
			for j := 0; j < 200; j++ {
				if _, err := r.Read(buf); err != nil {
					return
				}
			}
		}()
		go func() {
			defer wg.Done()
			<-start
			_ = r.Close()
			_ = r.Close()
		}()
		close(start)
	}
	// One reader at the tail blocked in Read while Close happens concurrently.
	tail, err := s.OpenReader(s.Written(), 0)
	if err != nil {
		t.Fatal(err)
	}
	wg.Add(2)
	start := make(chan struct{})
	var readErr error
	go func() {
		defer wg.Done()
		<-start
		_, readErr = tail.Read(make([]byte, 4))
	}()
	go func() {
		defer wg.Done()
		<-start
		_ = tail.Close()
	}()
	close(start)
	wg.Wait()
	if !errors.Is(readErr, io.EOF) {
		t.Fatalf("blocked tail read after concurrent Close err=%v want io.EOF", readErr)
	}
}
