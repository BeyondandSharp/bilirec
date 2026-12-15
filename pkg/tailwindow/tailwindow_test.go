package tailwindow

import (
	"bytes"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type mismatchError struct {
	off  int64
	got  byte
	want byte
}

func (e *mismatchError) Error() string {
	return fmt.Sprintf("offset %d: got %d want %d", e.off, e.got, e.want)
}

func newTestWindow(maxBytes int64) (*Window, *[]string) {
	var mu sync.Mutex
	var released []string
	w := New(maxBytes)
	w.SetRelease(func(b []byte) {
		mu.Lock()
		released = append(released, string(b))
		mu.Unlock()
	})
	return w, &released
}

func releasedStrings(r *[]string) []string {
	// Callers in these tests are single-goroutine except where noted; take a
	// copy to keep call sites simple.
	return append([]string(nil), (*r)...)
}

func TestAppendCopyAtAndClose(t *testing.T) {
	w, released := newTestWindow(0)
	if w.Base() != 0 || w.Head() != 0 {
		t.Fatalf("initial base/head = %d/%d, want 0/0", w.Base(), w.Head())
	}
	w.Append(0, []byte("hello"))
	w.Append(5, []byte("world"))
	if got := w.Base(); got != 0 {
		t.Fatalf("Base() = %d, want 0", got)
	}
	if got := w.Head(); got != 10 {
		t.Fatalf("Head() = %d, want 10", got)
	}

	buf := make([]byte, 16)
	n, ok := w.CopyAt(0, buf)
	if !ok || n != 10 || string(buf[:n]) != "helloworld" {
		t.Fatalf("CopyAt(0) = %d,%v %q, want 10,true helloworld", n, ok, buf[:n])
	}
	// Cross-segment copy starting in the middle of the first segment.
	buf = make([]byte, 4)
	n, ok = w.CopyAt(3, buf)
	if !ok || n != 4 || string(buf[:n]) != "lowo" {
		t.Fatalf("CopyAt(3) = %d,%v %q, want 4,true lowo", n, ok, buf[:n])
	}
	// Copying into the caller's buffer must not expose the window's buffer.
	buf[0] = 'X'
	full := make([]byte, 16)
	n, ok = w.CopyAt(3, full)
	if !ok || string(full[:n]) != "loworld" {
		t.Fatalf("window buffer mutated through copy: got %q", full[:n])
	}
	// No data at/after head, before base, or for empty destinations.
	if _, ok := w.CopyAt(10, buf); ok {
		t.Fatal("CopyAt at head should fail")
	}
	if _, ok := w.CopyAt(11, buf); ok {
		t.Fatal("CopyAt past head should fail")
	}
	if _, ok := w.CopyAt(-1, buf); ok {
		t.Fatal("CopyAt before base should fail")
	}
	if _, ok := w.CopyAt(0, nil); ok {
		t.Fatal("CopyAt with empty destination should fail")
	}

	if len(releasedStrings(released)) != 0 {
		t.Fatalf("released before close: %v", releasedStrings(released))
	}
	w.Close(nil)
	if !w.Closed() {
		t.Fatal("Closed() = false after Close")
	}
	if w.Base() != 10 || w.Head() != 10 {
		t.Fatalf("after close base/head = %d/%d, want 10/10", w.Base(), w.Head())
	}
	if _, ok := w.CopyAt(0, buf); ok {
		t.Fatal("CopyAt after close should fail")
	}
	if got := len(releasedStrings(released)); got != 2 {
		t.Fatalf("released count = %d, want 2", got)
	}
	// Close is idempotent and never double-releases.
	w.Close(nil)
	w.Close(func([]byte) { t.Fatal("second Close must not release anything") })
	if got := len(releasedStrings(released)); got != 2 {
		t.Fatalf("released count after repeated Close = %d, want 2", got)
	}
}

func TestEvictBefore(t *testing.T) {
	w, released := newTestWindow(0)
	w.Append(0, []byte("aaaa"))
	w.Append(4, []byte("bbbb"))
	w.Append(8, []byte("cccc"))

	w.EvictBefore(0)
	if w.Base() != 0 || len(releasedStrings(released)) != 0 {
		t.Fatalf("EvictBefore(0) evicted data: base=%d released=%v", w.Base(), releasedStrings(released))
	}
	w.EvictBefore(4) // first segment ends exactly at 4
	if w.Base() != 4 {
		t.Fatalf("Base() = %d, want 4", w.Base())
	}
	if got := releasedStrings(released); len(got) != 1 || got[0] != "aaaa" {
		t.Fatalf("released = %v, want [aaaa]", got)
	}
	if _, ok := w.CopyAt(0, make([]byte, 4)); ok {
		t.Fatal("CopyAt on evicted offset should fail")
	}
	buf := make([]byte, 4)
	if n, ok := w.CopyAt(4, buf); !ok || n != 4 || string(buf) != "bbbb" {
		t.Fatalf("CopyAt(4) = %d,%v %q", n, ok, buf)
	}
	// Straddling segments are kept.
	w.EvictBefore(6)
	if w.Base() != 4 || len(releasedStrings(released)) != 1 {
		t.Fatalf("EvictBefore(6): base=%d released=%v", w.Base(), releasedStrings(released))
	}
	w.EvictBefore(8)
	if w.Base() != 8 || len(releasedStrings(released)) != 2 {
		t.Fatalf("EvictBefore(8): base=%d released=%v", w.Base(), releasedStrings(released))
	}
	// onDisk past head evicts everything; base advances to the last segment end.
	w.EvictBefore(100)
	if w.Base() != 12 || w.Head() != 12 {
		t.Fatalf("EvictBefore(100): base/head = %d/%d, want 12/12", w.Base(), w.Head())
	}
	if got := releasedStrings(released); len(got) != 3 {
		t.Fatalf("released = %v, want 3 segments", got)
	}
	w.Close(nil)
	if got := len(releasedStrings(released)); got != 3 {
		t.Fatalf("Close released already-evicted buffers: %d", got)
	}
}

func TestMemoryCapEvictsOldest(t *testing.T) {
	w, released := newTestWindow(6)
	w.Append(0, []byte("aaaa")) // total 4
	w.Append(4, []byte("bbbb")) // total 8 > 6: evict "aaaa" -> total 4
	if w.Base() != 4 || w.Head() != 8 {
		t.Fatalf("base/head = %d/%d, want 4/8", w.Base(), w.Head())
	}
	if got := releasedStrings(released); len(got) != 1 || got[0] != "aaaa" {
		t.Fatalf("released = %v, want [aaaa]", got)
	}
	if _, ok := w.CopyAt(0, make([]byte, 4)); ok {
		t.Fatal("evicted offset still readable")
	}
	w.Append(8, []byte("ccc")) // total 7 > 6: evict "bbbb" -> total 3
	if w.Base() != 8 || w.Head() != 11 {
		t.Fatalf("base/head = %d/%d, want 8/11", w.Base(), w.Head())
	}
	if got := releasedStrings(released); len(got) != 2 || got[1] != "bbbb" {
		t.Fatalf("released = %v, want [aaaa bbbb]", got)
	}
	buf := make([]byte, 8)
	if n, ok := w.CopyAt(8, buf); !ok || n != 3 || string(buf[:n]) != "ccc" {
		t.Fatalf("CopyAt(8) = %d,%v %q", n, ok, buf[:n])
	}
	if !w.Pruned(4) || w.Pruned(8) {
		t.Fatalf("Pruned(4)=%v Pruned(8)=%v, want true/false", w.Pruned(4), w.Pruned(8))
	}
	w.Close(nil)
	if got := releasedStrings(released); len(got) != 3 {
		t.Fatalf("released after Close = %v, want 3", got)
	}

	// A single segment larger than the cap is evicted too: the cap is a hard
	// memory bound, and readers see it as pruned.
	w2, released2 := newTestWindow(2)
	w2.Append(0, []byte("big!"))
	if w2.Base() != 4 || w2.Head() != 4 {
		t.Fatalf("oversized single segment: base/head = %d/%d, want 4/4", w2.Base(), w2.Head())
	}
	if _, ok := w2.CopyAt(0, make([]byte, 4)); ok {
		t.Fatal("oversized segment should be pruned")
	}
	if got := releasedStrings(released2); len(got) != 1 {
		t.Fatalf("released = %v, want 1", got)
	}
	w2.Close(nil)
}

func TestAppendAfterCloseReleases(t *testing.T) {
	w, released := newTestWindow(0)
	w.Close(nil)
	w.Append(0, []byte("late"))
	if got := releasedStrings(released); len(got) != 1 || got[0] != "late" {
		t.Fatalf("append after close released = %v, want [late]", got)
	}
	if w.Head() != 0 {
		t.Fatalf("Head() = %d after append to closed window, want 0", w.Head())
	}
}

func waitForWaiters(t *testing.T, w *Window, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		w.mu.Lock()
		got := w.waiters
		w.mu.Unlock()
		if got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("waiters = %d, want %d", got, want)
		}
		time.Sleep(time.Millisecond)
	}
}

func waitDone(t *testing.T, done <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("%s did not return", what)
	}
}

func TestWaitWakesOnAppendEvictAndClose(t *testing.T) {
	w := New(0)

	// Append wakes Wait.
	done := make(chan struct{})
	go func() {
		w.Wait()
		close(done)
	}()
	waitForWaiters(t, w, 1)
	w.Append(0, []byte("data"))
	waitDone(t, done, "Wait after Append")

	// Eviction wakes Wait.
	done = make(chan struct{})
	go func() {
		w.Wait()
		close(done)
	}()
	waitForWaiters(t, w, 1)
	w.EvictBefore(4)
	waitDone(t, done, "Wait after EvictBefore")

	// Close wakes all waiters, and Wait returns immediately afterwards.
	const n = 3
	doneChs := make([]chan struct{}, n)
	for i := range doneChs {
		doneChs[i] = make(chan struct{})
		go func(ch chan struct{}) {
			w.Wait()
			close(ch)
		}(doneChs[i])
	}
	waitForWaiters(t, w, n)
	w.Close(nil)
	for i, ch := range doneChs {
		waitDone(t, ch, "Wait after Close")
		_ = i
	}
	before := time.Now()
	w.Wait()
	if time.Since(before) > 100*time.Millisecond {
		t.Fatal("Wait after Close did not return immediately")
	}
}

func TestWaitDoesNotReturnOnUnrelatedState(t *testing.T) {
	// Wait only returns on a state change; Appending before Wait starts must
	// not make a subsequent Wait return spuriously on its own.
	w := New(0)
	w.Append(0, []byte("early"))
	done := make(chan struct{})
	go func() {
		w.Wait()
		close(done)
	}()
	waitForWaiters(t, w, 1)
	select {
	case <-done:
		t.Fatal("Wait returned without a state change")
	case <-time.After(20 * time.Millisecond):
	}
	w.Close(nil)
	waitDone(t, done, "Wait after Close")
}

func TestOffsetMappingWithoutInsertion(t *testing.T) {
	w := New(0)
	for _, v := range []int64{0, 1, 13, 1000} {
		if got := w.FileOffset(v); got != v {
			t.Fatalf("FileOffset(%d) = %d, want identity", v, got)
		}
		if got := w.StreamOnDisk(v); got != v {
			t.Fatalf("StreamOnDisk(%d) = %d, want identity", v, got)
		}
	}
	if got := w.StreamOnDisk(-5); got != 0 {
		t.Fatalf("StreamOnDisk(-5) = %d, want 0", got)
	}
}

func TestOffsetMappingInsertionBoundaries(t *testing.T) {
	const (
		after = int64(13)
		tag   = int64(100)
	)
	w := New(0)
	w.SetInserted(after, tag)

	// Stream offset -> file offset: below the insertion point is identity, at
	// or above it is shifted by the inserted length.
	for _, tc := range []struct{ stream, file int64 }{
		{0, 0},
		{12, 12},
		{13, 13 + tag},
		{14, 14 + tag},
		{200, 200 + tag},
	} {
		if got := w.FileOffset(tc.stream); got != tc.file {
			t.Fatalf("FileOffset(%d) = %d, want %d", tc.stream, got, tc.file)
		}
	}

	// File size -> on-disk stream offset: the four boundaries around the
	// insertion point.
	for _, tc := range []struct{ size, stream int64 }{
		{0, 0},
		{5, 5},
		{13, 13},           // exactly at the insertion point
		{13 + 1, 13},       // one byte into the inserted tag
		{13 + tag, 13},     // exactly at the end of the inserted tag
		{13 + tag + 1, 14}, // first stream byte after the tag
		{200 + tag, 200},
	} {
		if got := w.StreamOnDisk(tc.size); got != tc.stream {
			t.Fatalf("StreamOnDisk(%d) = %d, want %d", tc.size, got, tc.stream)
		}
	}
	if got := w.StreamOnDisk(-1); got != 0 {
		t.Fatalf("StreamOnDisk(-1) = %d, want 0", got)
	}

	// Disabling the insertion restores the identity mapping.
	w.SetInserted(after, 0)
	if got := w.FileOffset(13); got != 13 {
		t.Fatalf("FileOffset(13) after disable = %d, want 13", got)
	}
	if got := w.StreamOnDisk(14); got != 14 {
		t.Fatalf("StreamOnDisk(14) after disable = %d, want 14", got)
	}
}

func TestCopyAtDoesNotRetainReleasedBuffers(t *testing.T) {
	w := New(0)
	own := []byte("payload")
	w.Append(0, own)
	out := make([]byte, len(own))
	if n, ok := w.CopyAt(0, out); !ok || n != len(own) || !bytes.Equal(out, own) {
		t.Fatalf("CopyAt = %d,%v %q", n, ok, out)
	}
	// Simulate the pool reusing the released buffer after eviction.
	w.EvictBefore(int64(len(own)))
	own[0] = 'X'
	if string(out) != "payload" {
		t.Fatalf("copied bytes aliased the evicted buffer: %q", out)
	}
}

func TestConcurrentReadWriteRace(t *testing.T) {
	const (
		chunkSize   = int32(32)
		chunkCount  = 4000
		maxBytes    = int64(1 << 10)
		writerDelay = 0 // no artificial delay; eviction is driven by onDisk
	)
	w := New(maxBytes)
	var released atomic.Int64
	w.SetRelease(func(b []byte) {
		released.Add(1)
	})

	// Writer: append chunks with a simulated on-disk front that trails by 3
	// chunks, plus the memory cap. Close at the end so readers see EOF.
	total := int64(chunkCount) * int64(chunkSize)
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		for i := int32(0); i < chunkCount; i++ {
			off := int64(i) * int64(chunkSize)
			data := make([]byte, chunkSize)
			fill := byte(i % 251)
			for j := range data {
				data[j] = fill
			}
			w.Append(off, data)
			onDisk := off + int64(chunkSize) - 3*int64(chunkSize)
			if onDisk > 0 {
				w.EvictBefore(onDisk)
			}
			if writerDelay > 0 {
				time.Sleep(writerDelay)
			}
		}
		w.Close(nil)
	}()

	expectedByte := func(off int64) byte {
		return byte((off / int64(chunkSize)) % 251)
	}

	// Run several readers concurrently with the writer. A watchdog prevents a
	// lost wakeup from hanging the suite.
	errCh := make(chan error, 3)
	var readerWG sync.WaitGroup
	for i := 0; i < 3; i++ {
		readerWG.Add(1)
		go func() {
			defer readerWG.Done()
			pos := int64(0)
			buf := make([]byte, 24)
			for {
				if w.Closed() && pos >= w.Head() {
					errCh <- nil
					return
				}
				if pos < w.Base() {
					pos = w.Base()
				}
				if pos >= w.Head() {
					if w.Closed() {
						errCh <- nil
						return
					}
					w.Wait()
					continue
				}
				n, ok := w.CopyAt(pos, buf)
				if !ok {
					if w.Closed() && pos >= w.Head() {
						errCh <- nil
						return
					}
					if pos < w.Base() {
						pos = w.Base()
						continue
					}
					w.Wait()
					continue
				}
				for j := 0; j < n; j++ {
					off := pos + int64(j)
					if buf[j] != expectedByte(off) {
						errCh <- &mismatchError{off: off, got: buf[j], want: expectedByte(off)}
						return
					}
				}
				pos += int64(n)
			}
		}()
	}

	done := make(chan struct{})
	go func() {
		readerWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("concurrent readers did not finish")
	}
	<-writerDone
	for i := 0; i < 3; i++ {
		if err := <-errCh; err != nil {
			t.Fatalf("reader error: %v", err)
		}
	}
	if got := released.Load(); got != int64(chunkCount) {
		t.Fatalf("released buffers = %d, want %d", got, chunkCount)
	}
	if w.Base() != total {
		t.Fatalf("final base = %d, want %d", w.Base(), total)
	}
}
