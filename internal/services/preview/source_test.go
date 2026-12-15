package preview

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bilirec/bilirec/internal/processors"
	"github.com/bilirec/bilirec/pkg/flv"
	"github.com/bilirec/bilirec/pkg/pipeline"
	"github.com/bilirec/bilirec/pkg/tailwindow"
)

func TestHistorySourceReadsTailBeforeFileExists(t *testing.T) {
	h := newTestService(t)
	path := filepath.Join(t.TempDir(), "not-yet.flv")
	tail := tailwindow.New(1 << 20)
	pipe := openWriterTapPipe(t, h, 30, path, ".flv", false, tail,
		// Defer file creation indefinitely so every byte is only in the tail.
		processors.WithSkipSmallFlushThreshold(1<<30),
		processors.WithBufferSize(1<<20),
	)
	seq := flvTestVideoSeq1
	key := flvKeyTag(60_000, 'K')
	stream := mustJoin(flv.NewFileHeaderBytes(), seq, key)
	mustProcess(t, pipe, stream)
	waitForIndexed(t, h, 30, int64(len(stream)))
	waitForKeyframe(t, h, 30)

	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("recording file must not exist yet, stat err=%v", err)
	}

	media, err := h.OpenMedia(30, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer media.Body.Close()
	want := mustJoin(
		flv.NewFileHeaderBytes(),
		flvRebasedTag(seq, 0),
		flvRebasedTag(key, 0),
	)
	got := readExact(t, media.Body, len(want))
	if !bytes.Equal(got, want) {
		t.Fatalf("tail-only preview mismatch: got %d want %d bytes", len(got), len(want))
	}
	mb := media.Body.(*mediaBody)
	if mb.sr.Position() != tail.Head() {
		t.Fatalf("reader position=%d want head %d", mb.sr.Position(), tail.Head())
	}
}

func TestHistorySourceTailCloseDrainsFileThenEOF(t *testing.T) {
	path := filepath.Join(t.TempDir(), "drain.flv")
	tail := tailwindow.New(tailwindow.DefaultMaxBytes)
	writer := processors.NewBufferedStreamWriter(path,
		processors.WithTail(tail),
		processors.WithBufferSize(1<<20),
		processors.WithSkipSmallFlushThreshold(0),
		processors.WithFlushPeriod(time.Hour),
		processors.WithSyncPeriod(0),
		processors.WithColdCacheReleasePeriod(0),
		processors.WithDropFilePageCache(false),
		processors.WithSequentialWrite(false),
	)
	pipe := pipeline.New(writer)
	if err := pipe.Open(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer pipe.Close()

	stream := bytes.Repeat([]byte("0123456789abcdef"), 1024) // 16 KiB
	feedInChunks(t, pipe, stream, 1024)
	if st, err := os.Stat(path); err != nil {
		t.Fatalf("stat recording file: %v", err)
	} else if st.Size() != 0 {
		t.Fatalf("file size=%d before flush, want 0 (all bytes in tail)", st.Size())
	}

	src := newHistorySource(path, tail)
	r, err := newHistoryReader(src, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	first := make([]byte, 100)
	if _, err := io.ReadFull(r, first); err != nil {
		t.Fatalf("read from tail: %v", err)
	}
	if !bytes.Equal(first, stream[:100]) {
		t.Fatal("tail prefix mismatch")
	}
	if r.Position() != 100 {
		t.Fatalf("position=%d want 100", r.Position())
	}

	// Closing the writer flushes the file and then closes the tail window.
	pipe.Close()
	rest, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("drain remaining file bytes: %v", err)
	}
	if !bytes.Equal(rest, stream[100:]) {
		t.Fatalf("remaining file bytes mismatch: got %d want %d", len(rest), len(stream)-100)
	}
	if r.Position() != int64(len(stream)) {
		t.Fatalf("final position=%d want %d", r.Position(), len(stream))
	}
	if _, err := r.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("read after file end err=%v want io.EOF", err)
	}
}

func TestHistoryReaderFlvMetadataInsertionMapping(t *testing.T) {
	stream := make([]byte, 13+64)
	for i := range stream {
		stream[i] = byte(i * 7)
	}
	copy(stream[:3], "FLV")
	tag := []byte{0x12, 0, 0, 0, 0, 0, 0, 0} // 8 inserted bytes
	const tagLen = int64(8)

	writeFile := func(name string, data []byte) string {
		p := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	fullFile := mustJoin(stream[:13], tag, stream[13:])

	t.Run("crossing insertion point", func(t *testing.T) {
		path := writeFile("meta.flv", fullFile)
		tail := tailwindow.New(0)
		defer tail.Close(nil)
		tail.SetInserted(13, tagLen)
		tail.Append(0, append([]byte(nil), stream...))
		src := newHistorySource(path, tail)
		r, err := newHistoryReader(src, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		var got []byte
		buf := make([]byte, 3)
		for len(got) < len(stream) {
			n, err := r.Read(buf)
			if n > 0 {
				got = append(got, buf[:n]...)
			}
			if err != nil {
				t.Fatalf("read at %d: %v", len(got), err)
			}
		}
		if !bytes.Equal(got, stream) {
			t.Fatal("stream bytes changed across inserted metadata tag")
		}
	})

	t.Run("partial header and tag on disk", func(t *testing.T) {
		path := writeFile("partial.flv", mustJoin(stream[:13], tag[:4]))
		tail := tailwindow.New(0)
		defer tail.Close(nil)
		tail.SetInserted(13, tagLen)
		tail.Append(0, append([]byte(nil), stream...))
		src := newHistorySource(path, tail)
		r, err := newHistoryReader(src, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		got := make([]byte, len(stream))
		if _, err := io.ReadFull(r, got); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, stream) {
			t.Fatal("partial file + tail read mismatch")
		}
	})

	t.Run("open after insertion point", func(t *testing.T) {
		path := writeFile("after.flv", fullFile)
		tail := tailwindow.New(0)
		defer tail.Close(nil)
		tail.SetInserted(13, tagLen)
		tail.Append(0, append([]byte(nil), stream...))
		src := newHistorySource(path, tail)
		r, err := newHistoryReader(src, 20, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		got := make([]byte, len(stream)-20)
		if _, err := io.ReadFull(r, got); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, stream[20:]) {
			t.Fatal("read after insertion point mismatch")
		}
	})
}

func TestHistoryReaderFileDeletedEndsSegment(t *testing.T) {
	path := filepath.Join(t.TempDir(), "deleted.flv")
	stream := []byte("0123456789abcdefghij")
	if err := os.WriteFile(path, stream[:10], 0o600); err != nil {
		t.Fatal(err)
	}
	tail := tailwindow.New(0)
	defer tail.Close(nil)
	tail.Append(0, append([]byte(nil), stream...))
	src := newHistorySource(path, tail)
	r, err := newHistoryReader(src, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	first := make([]byte, 10)
	if _, err := io.ReadFull(r, first); err != nil {
		t.Fatalf("read file prefix: %v", err)
	}
	if string(first) != string(stream[:10]) {
		t.Fatalf("file prefix=%q", first)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	// The file was moved/deleted: the segment is treated as ended even though
	// the tail window still holds later bytes.
	if _, err := r.Read(make([]byte, 4)); !errors.Is(err, io.EOF) {
		t.Fatalf("read after file deletion err=%v want io.EOF", err)
	}
}

func TestHistoryReaderWaitsForDiskWhenTailPruned(t *testing.T) {
	path := filepath.Join(t.TempDir(), "late.flv")
	tail := tailwindow.New(4)
	defer tail.Close(nil)
	stream := []byte("abcdefgh")
	tail.Append(0, append([]byte(nil), stream[:4]...))
	tail.Append(4, append([]byte(nil), stream[4:]...))
	if tail.Base() != 4 {
		t.Fatalf("base=%d want 4 (oldest bytes pruned)", tail.Base())
	}
	src := newHistorySource(path, tail)
	r, err := newHistoryReader(src, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	type result struct {
		data []byte
		err  error
	}
	done := make(chan result, 1)
	go func() {
		buf := make([]byte, len(stream))
		_, err := io.ReadFull(r, buf)
		done <- result{data: buf, err: err}
	}()
	// Give the reader time to observe that the tail was pruned and the file is
	// not there yet, then let the writer's file appear.
	time.Sleep(30 * time.Millisecond)
	select {
	case res := <-done:
		t.Fatalf("reader returned before file existed: data=%q err=%v", res.data, res.err)
	default:
	}
	if err := os.WriteFile(path, stream, 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case res := <-done:
		if res.err != nil {
			t.Fatalf("read after file appeared: %v", res.err)
		}
		if !bytes.Equal(res.data, stream) {
			t.Fatalf("got %q want %q", res.data, stream)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("reader did not resume once the recording file caught up")
	}
}

func TestHistoryReaderLaggingOnlyAfterCaughtUp(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lag.flv")   // never created
	stream := bytes.Repeat([]byte("abcdefgh"), 128) // 1024 bytes
	tail := tailwindow.New(0)
	defer tail.Close(nil)
	tail.Append(0, append([]byte(nil), stream...))
	src := newHistorySource(path, tail)

	r, err := newHistoryReader(src, 0, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	// A reader starting at a historical keyframe may read its backlog even
	// though it is far behind the write head.
	buf := make([]byte, 64)
	for read := 0; read < len(stream); {
		n, err := r.Read(buf)
		if err != nil {
			t.Fatalf("historical read at %d: %v", read, err)
		}
		if !bytes.Equal(buf[:n], stream[read:read+n]) {
			t.Fatalf("historical bytes mismatch at %d", read)
		}
		read += n
	}
	if r.Position() != int64(len(stream)) {
		t.Fatalf("position=%d want %d", r.Position(), len(stream))
	}
	// Now caught up: advancing the write head beyond the lag limit disconnects.
	tail.Append(int64(len(stream)), bytes.Repeat([]byte("x"), 10))
	if _, err := r.Read(make([]byte, 2)); !errors.Is(err, ErrReaderLagging) {
		t.Fatalf("err=%v want ErrReaderLagging after catch-up", err)
	}

	// Opening exactly at the write head also counts as caught up.
	head := tail.Head()
	r2, err := newHistoryReader(src, head, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Close()
	tail.Append(head, bytes.Repeat([]byte("y"), 10))
	if _, err := r2.Read(make([]byte, 2)); !errors.Is(err, ErrReaderLagging) {
		t.Fatalf("err=%v want ErrReaderLagging for reader opened at head", err)
	}
}

func TestHistoryReaderFileOnlyFallback(t *testing.T) {
	path := filepath.Join(t.TempDir(), "readonly.flv")
	stream := []byte("0123456789abcdefghij")
	if err := os.WriteFile(path, stream, 0o600); err != nil {
		t.Fatal(err)
	}
	src := newHistorySource(path, nil)
	r, err := newHistoryReader(src, 5, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	got, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, stream[5:]) {
		t.Fatalf("got %q want %q", got, stream[5:])
	}
	if r.Lag() != 0 {
		t.Fatalf("Lag()=%d want 0 without a tail window", r.Lag())
	}
	if _, err := r.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("read after end err=%v want io.EOF", err)
	}
}

func TestOpenMediaWithoutWriterFallsBackToReadOnlyFile(t *testing.T) {
	h := newTestService(t)
	path := filepath.Join(t.TempDir(), "static.flv")
	seq := flvTestVideoSeq1
	key := flvKeyTag(0, 'K')
	stream := mustJoin(flv.NewFileHeaderBytes(), seq, key)
	if err := os.WriteFile(path, stream, 0o600); err != nil {
		t.Fatal(err)
	}
	pipe := pipeline.New(h.Tap(40, path, ".flv", false, nil))
	if err := pipe.Open(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer pipe.Close()
	mustProcess(t, pipe, stream)
	waitForIndexed(t, h, 40, int64(len(stream)))
	waitForKeyframe(t, h, 40)

	media, err := h.OpenMedia(40, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer media.Body.Close()
	want := mustJoin(
		flv.NewFileHeaderBytes(),
		flvRebasedTag(seq, 0),
		flvRebasedTag(key, 0),
	)
	got := readExact(t, media.Body, len(want))
	if !bytes.Equal(got, want) {
		t.Fatalf("read-only fallback preview mismatch: got %d want %d", len(got), len(want))
	}
}

func TestUnbindEndsReadersWithoutClosingWriterTail(t *testing.T) {
	h := newTestService(t)
	path := filepath.Join(t.TempDir(), "unbind.flv")
	tail := tailwindow.New(tailwindow.DefaultMaxBytes)
	pipe := openWriterTapPipe(t, h, 41, path, ".flv", false, tail)
	seq := flvTestVideoSeq1
	key := flvKeyTag(0, 'K')
	stream := mustJoin(flv.NewFileHeaderBytes(), seq, key)
	mustProcess(t, pipe, stream)
	waitForIndexed(t, h, 41, int64(len(stream)))
	waitForKeyframe(t, h, 41)

	media, err := h.OpenMedia(41, nil)
	if err != nil {
		t.Fatal(err)
	}
	boot := mustJoin(flv.NewFileHeaderBytes(), flvRebasedTag(seq, 0))
	readExact(t, media.Body, len(boot)+len(key))

	// Ending the segment from the preview side must end readers promptly but
	// must leave the tail window (owned by the writer) open.
	h.unbind(41, path)
	if tail.Closed() {
		t.Fatal("preview unbind must not close the writer's tail window")
	}
	got, err := readExactEOF(t, media.Body)
	if err != nil {
		t.Fatalf("media after unbind: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("media after unbind returned %d trailing bytes, want 0", len(got))
	}
	media.Body.Close()
	if _, err := h.Info(41, nil); !errors.Is(err, ErrNotRecording) {
		t.Fatalf("Info after unbind err=%v want ErrNotRecording", err)
	}
}
