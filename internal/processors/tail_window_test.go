package processors

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/bilirec/bilirec/internal/flvmeta"
	"github.com/bilirec/bilirec/pkg/flv"
	"github.com/bilirec/bilirec/pkg/logger"
	"github.com/bilirec/bilirec/pkg/pipeline"
	"github.com/bilirec/bilirec/pkg/rw"
	"github.com/bilirec/bilirec/pkg/tailwindow"
)

// countingPool is a SizedBytesPool that tracks every buffer handed out and
// verifies each one is returned exactly once. It never reuses buffers so a
// duplicate Put of the same backing array is detected.
type countingPool struct {
	mu         sync.Mutex
	active     map[*byte]bool
	gets       int
	puts       int
	duplicates int
}

func newCountingPool() *countingPool {
	return &countingPool{active: make(map[*byte]bool)}
}

func (p *countingPool) GetSized(size int) []byte {
	if size <= 0 {
		return []byte{}
	}
	b := make([]byte, size)
	key := &b[0]
	p.mu.Lock()
	p.active[key] = true
	p.gets++
	p.mu.Unlock()
	return b
}

func (p *countingPool) Put(b []byte) {
	if len(b) == 0 {
		return
	}
	key := &b[0]
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.active[key] {
		p.duplicates++
		return
	}
	delete(p.active, key)
	p.puts++
}

func (p *countingPool) counts() (gets, puts, duplicates, active int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.gets, p.puts, p.duplicates, len(p.active)
}

func (p *countingPool) assertBalanced(t *testing.T) {
	t.Helper()
	gets, puts, duplicates, active := p.counts()
	if duplicates != 0 {
		t.Fatalf("pool received %d duplicate/unknown Put calls", duplicates)
	}
	if active != 0 {
		t.Fatalf("pool has %d buffers still outstanding (gets=%d puts=%d)", active, gets, puts)
	}
	if gets != puts {
		t.Fatalf("pool Get/Put mismatch: gets=%d puts=%d", gets, puts)
	}
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func tailTestChunk(i, size int) []byte {
	b := make([]byte, size)
	for j := range b {
		b[j] = byte((i*31 + j) % 251)
	}
	return b
}

// TestTailWindow_WriterRecordsEveryChunk verifies that every chunk enqueued by
// Process is appended to the tail window with contiguous stream offsets and
// that Close returns every pooled buffer exactly once.
func TestTailWindow_WriterRecordsEveryChunk(t *testing.T) {
	cp := newCountingPool()
	tail := tailwindow.New(0)
	path := filepath.Join(t.TempDir(), "out.flv")
	proc := NewBufferedStreamWriter(path,
		WithBytesPool(cp),
		WithTail(tail),
		WithSkipSmallFlushThreshold(0),
		WithBufferSize(64*1024),
		WithFlushPeriod(time.Hour),
		WithSyncPeriod(0),
		WithChanBufferSize(16),
	)
	pipe := pipeline.New(proc)
	ctx := context.Background()
	if err := pipe.Open(ctx); err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer pipe.Close()

	const chunks = 32
	var expected []byte
	buf := make([]byte, 64*1024)
	for i := 0; i < chunks; i++ {
		chunk := tailTestChunk(i, 7+i*3)
		expected = append(expected, chunk...)
		if _, err := pipe.Process(ctx, chunk); err != nil {
			t.Fatalf("Process chunk %d: %v", i, err)
		}
		if got := tail.Head(); got != int64(len(expected)) {
			t.Fatalf("after chunk %d: tail.Head() = %d, want %d", i, got, len(expected))
		}
		// Buffer stays in memory until Close (file buffer is larger than the
		// whole test stream), so the full stream must be readable.
		n, ok := tail.CopyAt(0, buf)
		if !ok || n != len(expected) || !bytes.Equal(buf[:n], expected) {
			t.Fatalf("after chunk %d: tail copy mismatch (n=%d ok=%v)", i, n, ok)
		}
	}
	if tail.Base() != 0 {
		t.Fatalf("tail.Base() = %d, want 0 before any flush", tail.Base())
	}
	if gets, _, duplicates, _ := cp.counts(); gets != chunks || duplicates != 0 {
		t.Fatalf("before Close: gets=%d (want %d) duplicates=%d", gets, chunks, duplicates)
	}

	pipe.Close()
	if !tail.Closed() {
		t.Fatal("tail window not closed by writer Close")
	}
	if tail.Base() != int64(len(expected)) || tail.Head() != int64(len(expected)) {
		t.Fatalf("after Close: base/head = %d/%d, want %d", tail.Base(), tail.Head(), len(expected))
	}
	cp.assertBalanced(t)

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if !bytes.Equal(data, expected) {
		t.Fatalf("recorded file differs from stream: got %d bytes want %d", len(data), len(expected))
	}
}

// TestTailWindow_EvictsOnDiskWhileRecording drives the writer so that chunks
// hit the disk directly, then asserts Process evicts them from the tail window
// and returns their buffers while recording continues unchanged.
func TestTailWindow_EvictsOnDiskWhileRecording(t *testing.T) {
	cp := newCountingPool()
	tail := tailwindow.New(0)
	path := filepath.Join(t.TempDir(), "out.flv")
	w := &BufferedStreamWriterProcessor{
		path:                       path,
		bufferSize:                 16, // chunk > buffer -> direct write to file
		chanBufferSize:             8,
		skipSmallFlushThreshold:    0,
		skipSmallFlushThresholdSet: true,
		syncPeriod:                 0,
		flushPeriod:                time.Hour,
		bytesPool:                  cp,
		tail:                       tail,
		locker:                     &noOpLocker{},
	}
	tail.SetRelease(w.onTailRelease)
	ctx := context.Background()
	if err := w.Open(ctx, logger.Nop()); err != nil {
		t.Fatalf("Open: %v", err)
	}

	const (
		chunks    = 10
		chunkSize = 128
	)
	var expected []byte
	for i := 0; i < chunks; i++ {
		chunk := tailTestChunk(i, chunkSize)
		expected = append(expected, chunk...)
		if _, err := w.Process(ctx, logger.Nop(), chunk); err != nil {
			t.Fatalf("Process chunk %d: %v", i, err)
		}
		wantSize := int64((i + 1) * chunkSize)
		// onDiskBytes is published only by syncBufferedBytes after the write,
		// so waiting on it guarantees the next Process can evict this chunk.
		waitUntil(t, "chunk on disk", func() bool { return w.onDiskBytes.Load() >= wantSize })
	}

	sentinel := bytes.Repeat([]byte{0xEE}, chunkSize)
	if _, err := w.Process(ctx, logger.Nop(), sentinel); err != nil {
		t.Fatalf("Process sentinel: %v", err)
	}
	expected = append(expected, sentinel...)
	if got := tail.Base(); got != int64(chunks*chunkSize) {
		t.Fatalf("tail.Base() = %d, want %d after on-disk eviction", got, chunks*chunkSize)
	}
	if got := tail.Head(); got != int64(len(expected)) {
		t.Fatalf("tail.Head() = %d, want %d", got, len(expected))
	}
	gets, puts, duplicates, active := cp.counts()
	if duplicates != 0 {
		t.Fatalf("duplicate Put calls: %d", duplicates)
	}
	// The writer goroutine may still be marking the last evicted chunk done
	// when Process returns; wait for its deferred release to complete.
	waitUntil(t, "evicted buffers released", func() bool {
		_, puts, _, _ := cp.counts()
		return puts == chunks
	})
	gets, puts, _, active = cp.counts()
	if puts != chunks {
		t.Fatalf("pool puts after eviction = %d, want %d (gets=%d active=%d)", puts, chunks, gets, active)
	}
	if active != 1 {
		t.Fatalf("active buffers after eviction = %d, want 1 (sentinel)", active)
	}
	buf := make([]byte, chunkSize)
	if n, ok := tail.CopyAt(tail.Base(), buf); !ok || n != chunkSize || !bytes.Equal(buf, sentinel) {
		t.Fatalf("tail does not retain sentinel at base: n=%d ok=%v", n, ok)
	}

	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	cp.assertBalanced(t)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if !bytes.Equal(data, expected) {
		t.Fatalf("recorded file differs from stream: got %d bytes want %d", len(data), len(expected))
	}
}

// TestTailWindow_EnqueueFailureKeepsWriterOwnership exercises Process's enqueue
// failure branch: the failed chunk is never appended to the tail and is
// returned to the pool by Process exactly once.
func TestTailWindow_EnqueueFailureKeepsWriterOwnership(t *testing.T) {
	cp := newCountingPool()
	tail := tailwindow.New(0)
	w := &BufferedStreamWriterProcessor{
		bytesPool: cp,
		tail:      tail,
		dataCh:    make(chan []byte, 1),
	}
	tail.SetRelease(w.onTailRelease)

	blocker := cp.GetSized(4)
	copy(blocker, []byte("blk!"))
	w.dataCh <- blocker

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := w.Process(ctx, logger.Nop(), []byte("hello")); !errors.Is(err, context.Canceled) {
		t.Fatalf("Process error = %v, want context.Canceled", err)
	}
	if got := tail.Head(); got != 0 {
		t.Fatalf("failed enqueue was appended to tail: head=%d", got)
	}
	if _, ok := tail.CopyAt(0, make([]byte, 8)); ok {
		t.Fatal("failed enqueue is readable from tail")
	}
	if gets, puts, duplicates, active := cp.counts(); gets != 2 || puts != 1 || duplicates != 0 || active != 1 {
		t.Fatalf("after failed enqueue: gets=%d puts=%d duplicates=%d active=%d, want 2/1/0/1", gets, puts, duplicates, active)
	}
	cp.Put(blocker)
	cp.assertBalanced(t)
	w.closeTail()
}

// TestTailWindow_FatalWritePathReleasesBuffers checks a real write failure with
// the writer goroutine: chunks stay readable in the tail until Close, and Close
// returns their buffers exactly once.
func TestTailWindow_FatalWritePathReleasesBuffers(t *testing.T) {
	cp := newCountingPool()
	tail := tailwindow.New(0)
	path := filepath.Join(t.TempDir(), "out.flv")
	w := &BufferedStreamWriterProcessor{
		path:                       path,
		bufferSize:                 8,
		chanBufferSize:             4,
		skipSmallFlushThreshold:    0,
		skipSmallFlushThresholdSet: true,
		syncPeriod:                 0,
		flushPeriod:                time.Hour,
		bytesPool:                  cp,
		tail:                       tail,
		locker:                     &noOpLocker{},
	}
	tail.SetRelease(w.onTailRelease)
	ctx := context.Background()
	if err := w.Open(ctx, logger.Nop()); err != nil {
		t.Fatalf("Open: %v", err)
	}
	// Inject a writer whose underlying sink fails on the first write.
	w.writer = rw.NewFlushLockedBufferedWriter(&stubFailWriter{err: errors.New("disk full")}, 8, &noOpLocker{})

	chunk := tailTestChunk(1, 32)
	if _, err := w.Process(ctx, logger.Nop(), chunk); err != nil {
		t.Fatalf("Process: %v", err)
	}
	waitUntil(t, "fatal write error", func() bool { return w.fatalErr() != nil })
	if got := tail.Head(); got != int64(len(chunk)) {
		t.Fatalf("tail.Head() = %d, want %d despite write failure", got, len(chunk))
	}
	if gets, puts, _, _ := cp.counts(); gets != 1 || puts != 0 {
		t.Fatalf("before Close: gets=%d puts=%d, want 1/0 (tail still owns buffer)", gets, puts)
	}
	// A subsequent Process must fail before allocating a new buffer.
	if _, err := w.Process(ctx, logger.Nop(), []byte("more")); err == nil {
		t.Fatal("Process after fatal error returned nil error")
	}
	if gets, _, _, _ := cp.counts(); gets != 1 {
		t.Fatalf("Process after fatal allocated a buffer: gets=%d", gets)
	}
	// Buffer is still readable from the tail until Close.
	buf := make([]byte, len(chunk))
	if n, ok := tail.CopyAt(0, buf); !ok || n != len(chunk) || !bytes.Equal(buf, chunk) {
		t.Fatalf("tail lost fatal chunk before Close: n=%d ok=%v", n, ok)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !tail.Closed() {
		t.Fatal("tail not closed on fatal path")
	}
	cp.assertBalanced(t)
}

// TestTailWindow_FatalBranchesDoNotReleaseBuffersEarly exercises the writer's
// fatal/drain/pending drop branches directly: none may return a buffer that the
// tail still owns; Close then releases each exactly once.
func TestTailWindow_FatalBranchesDoNotReleaseBuffersEarly(t *testing.T) {
	cp := newCountingPool()
	tail := tailwindow.New(0)
	w := &BufferedStreamWriterProcessor{
		bytesPool: cp,
		tail:      tail,
		dataCh:    make(chan []byte, 4),
		logger:    logger.Nop(),
	}
	tail.SetRelease(w.onTailRelease)

	appendChunk := func(off int64, size int) []byte {
		b := cp.GetSized(size)
		copy(b, tailTestChunk(int(off), size))
		w.trackChunk(b)
		tail.Append(off, b)
		return b
	}
	a := appendChunk(0, 4)
	w.setFatal(errors.New("boom"))
	// handleDataChunk fatal branch.
	w.handleDataChunk(a)
	// drainAfterPanic branch.
	b := appendChunk(4, 4)
	w.dataCh <- b
	w.drainAfterPanic()
	if len(w.dataCh) != 0 {
		t.Fatal("drainAfterPanic did not drain the channel")
	}
	// releasePendingChunks branch.
	c := appendChunk(8, 4)
	w.pendingChunks = [][]byte{c}
	w.pendingBytes = len(c)
	w.releasePendingChunks()
	if len(w.pendingChunks) != 0 || w.pendingBytes != 0 {
		t.Fatal("releasePendingChunks did not clear pending state")
	}
	// writePendingChunksToWriter fatal branch.
	d := appendChunk(12, 4)
	w.pendingChunks = [][]byte{d}
	w.pendingBytes = len(d)
	w.writePendingChunksToWriter()
	if len(w.pendingChunks) != 0 || w.pendingBytes != 0 {
		t.Fatal("writePendingChunksToWriter did not clear pending state")
	}

	if gets, puts, duplicates, active := cp.counts(); gets != 4 || puts != 0 || duplicates != 0 || active != 4 {
		t.Fatalf("fatal branches returned buffers early: gets=%d puts=%d duplicates=%d active=%d", gets, puts, duplicates, active)
	}
	if got := tail.Head(); got != 16 {
		t.Fatalf("tail.Head() = %d, want 16", got)
	}
	// Every buffer must still be intact in the tail until closeTail.
	buf := make([]byte, 16)
	if n, ok := tail.CopyAt(0, buf); !ok || n != 16 {
		t.Fatalf("tail data missing before close: n=%d ok=%v", n, ok)
	}
	w.closeTail()
	if !tail.Closed() {
		t.Fatal("closeTail did not close tail")
	}
	cp.assertBalanced(t)
}

// TestTailWindow_SmallSegmentDiscardReleasesBuffers covers the Close path where
// a small segment is discarded before the file is created: pending chunks are
// released exactly once through the tail window.
func TestTailWindow_SmallSegmentDiscardReleasesBuffers(t *testing.T) {
	cp := newCountingPool()
	tail := tailwindow.New(0)
	path := filepath.Join(t.TempDir(), "small.flv")
	w := &BufferedStreamWriterProcessor{
		path:                       path,
		bufferSize:                 1024,
		chanBufferSize:             4,
		skipSmallFlushThreshold:    1 << 20,
		skipSmallFlushThresholdSet: true,
		syncPeriod:                 0,
		flushPeriod:                time.Hour,
		bytesPool:                  cp,
		tail:                       tail,
		locker:                     &noOpLocker{},
	}
	tail.SetRelease(w.onTailRelease)
	ctx := context.Background()
	if err := w.Open(ctx, logger.Nop()); err != nil {
		t.Fatalf("Open: %v", err)
	}
	for i := 0; i < 3; i++ {
		if _, err := w.Process(ctx, logger.Nop(), tailTestChunk(i, 10)); err != nil {
			t.Fatalf("Process %d: %v", i, err)
		}
	}
	if got := tail.Head(); got != 30 {
		t.Fatalf("tail.Head() = %d, want 30", got)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("small segment unexpectedly created file: %v", err)
	}
	if !tail.Closed() {
		t.Fatal("tail not closed on small segment discard")
	}
	cp.assertBalanced(t)
}

// metadataWriteProbe records the tail mapping observed at the moment the
// onMetaData tag write reaches the underlying writer.
type metadataWriteProbe struct {
	tail          *tailwindow.Window
	sawTag        bool
	tagFileOffset int64
	tagLen        int
}

func (p *metadataWriteProbe) Write(b []byte) (int, error) {
	if !p.sawTag && len(b) >= 11 && b[0] == 18 {
		p.sawTag = true
		p.tagFileOffset = p.tail.FileOffset(13)
		p.tagLen = len(b)
	}
	return len(b), nil
}

// TestTailWindow_FLVMetadataMappingPublishedBeforeTagWrite verifies that
// initialize publishes SetInserted(13, tagLen) before the tag is written, and
// that the build-failed path does not publish an insertion.
func TestTailWindow_FLVMetadataMappingPublishedBeforeTagWrite(t *testing.T) {
	setup := func(preBuf []byte) (*flvMetadataState, *BufferedStreamWriterProcessor, *metadataWriteProbe, *tailwindow.Window, *countingPool) {
		cp := newCountingPool()
		tail := tailwindow.New(0)
		builder := flvmeta.NewBuilder()
		state := newFlvMetadataState(builder, time.Hour)
		probe := &metadataWriteProbe{tail: tail}
		w := &BufferedStreamWriterProcessor{
			bytesPool: cp,
			tail:      tail,
			logger:    logger.Nop(),
			locker:    &noOpLocker{},
		}
		// Buffer size 1 makes every Write go straight to the probe, so the
		// probe sees the tag at the exact point writePiece(tag) runs.
		w.writer = rw.NewFlushLockedBufferedWriter(probe, 1, &noOpLocker{})
		state.preBuf = preBuf
		return state, w, probe, tail, cp
	}

	valid := append([]byte(nil), flv.NewFileHeaderBytes()...)
	valid = append(valid, flvTestVideoSeq()...)
	valid = append(valid, flvTestAudioSeq()...)
	valid = append(valid, flvTestVideoKey(0)...)
	state, w, probe, tail, cp := setup(valid)
	state.initialize(w)
	if state.buildFailed || !state.initialized {
		t.Fatalf("initialize failed: buildFailed=%v initialized=%v", state.buildFailed, state.initialized)
	}
	if !probe.sawTag {
		t.Fatal("probe never observed the onMetaData tag write")
	}
	if probe.tagLen != state.tagLen {
		t.Fatalf("probe tag length = %d, state tagLen = %d", probe.tagLen, state.tagLen)
	}
	if want := int64(13 + state.tagLen); probe.tagFileOffset != want {
		t.Fatalf("tail.FileOffset(13) during tag write = %d, want %d (SetInserted must precede tag write)", probe.tagFileOffset, want)
	}
	if got := tail.FileOffset(13); got != int64(13+state.tagLen) {
		t.Fatalf("tail.FileOffset(13) after initialize = %d, want %d", got, 13+state.tagLen)
	}
	if got := tail.StreamOnDisk(int64(13 + state.tagLen)); got != 13 {
		t.Fatalf("tail.StreamOnDisk(13+tagLen) = %d, want 13", got)
	}
	if _, puts, _, _ := cp.counts(); puts != 0 {
		t.Fatalf("initialize unexpectedly returned pooled buffers: puts=%d", puts)
	}

	// Build-failed path: unrecognizable header must not publish an insertion.
	invalid := []byte("this is not an flv file header")
	state2, w2, _, tail2, _ := setup(invalid)
	state2.initialize(w2)
	if !state2.buildFailed {
		t.Fatal("invalid FLV header should set buildFailed")
	}
	if got := tail2.FileOffset(13); got != 13 {
		t.Fatalf("buildFailed path published insertion: FileOffset(13)=%d, want 13", got)
	}
	if got := tail2.StreamOnDisk(14); got != 14 {
		t.Fatalf("buildFailed path changed StreamOnDisk(14)=%d, want 14", got)
	}
}

// TestTailWindow_FLVMetadataEndToEnd runs the metadata pipeline with a tail
// window: the tail holds the original stream (no inserted tag), the file has
// the tag inserted after the 13-byte header, and mapping tracks that layout.
func TestTailWindow_FLVMetadataEndToEnd(t *testing.T) {
	cp := newCountingPool()
	tail := tailwindow.New(0)
	path := filepath.Join(t.TempDir(), "meta.flv")
	builder := flvmeta.NewBuilder()
	proc := NewBufferedStreamWriter(path,
		WithBytesPool(cp),
		WithTail(tail),
		WithSkipSmallFlushThreshold(0),
		WithBufferSize(64*1024),
		WithFlvMetadata(builder),
		WithFlvMetadataPatchInterval(time.Hour),
		WithFlushPeriod(time.Hour),
		WithSyncPeriod(0),
		WithChanBufferSize(8),
	)
	pipe := pipeline.New(
		NewFlvMetadataExtractor(builder),
		NewFlvHeaderWriter(nil, nil),
		proc,
	)
	ctx := context.Background()
	if err := pipe.Open(ctx); err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer pipe.Close()

	chunk1 := append(flvTestSourceScript(t), flvTestVideoSeq()...)
	chunk1 = append(chunk1, flvTestAudioSeq()...)
	chunk2 := append(flvTestVideoKey(0), flvTestAudio(0)...)
	chunk2 = append(chunk2, flvTestVideoP(40)...)

	expected := append([]byte(nil), flv.NewFileHeaderBytes()...)
	expected = append(expected, flvTestVideoSeq()...)
	expected = append(expected, flvTestAudioSeq()...)
	expected = append(expected, chunk2...)

	if _, err := pipe.Process(ctx, chunk1); err != nil {
		t.Fatalf("Process chunk1: %v", err)
	}
	if _, err := pipe.Process(ctx, chunk2); err != nil {
		t.Fatalf("Process chunk2: %v", err)
	}
	if got := tail.Head(); got != int64(len(expected)) {
		t.Fatalf("tail.Head() = %d, want %d", got, len(expected))
	}
	buf := make([]byte, len(expected)+16)
	n, ok := tail.CopyAt(0, buf)
	if !ok || n != len(expected) || !bytes.Equal(buf[:n], expected) {
		t.Fatalf("tail stream differs from input stream (n=%d ok=%v)", n, ok)
	}

	// The writer goroutine initializes metadata asynchronously; wait until the
	// insertion mapping is published.
	waitUntil(t, "FLV metadata insertion published", func() bool {
		return tail.FileOffset(13) > 13
	})
	tagLen := tail.FileOffset(13) - 13
	if got := tail.StreamOnDisk(13 + tagLen); got != 13 {
		t.Fatalf("StreamOnDisk(13+tagLen) = %d, want 13", got)
	}
	if got := tail.StreamOnDisk(13 + tagLen + 1); got != 14 {
		t.Fatalf("StreamOnDisk(13+tagLen+1) = %d, want 14", got)
	}

	pipe.Close()
	cp.assertBalanced(t)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if int64(len(data)) != int64(len(expected))+tagLen {
		t.Fatalf("file size = %d, want stream %d + tag %d", len(data), len(expected), tagLen)
	}
	if !bytes.Equal(data[:13], expected[:13]) {
		t.Fatal("file header differs from stream header")
	}
	if data[13] != 18 {
		t.Fatalf("file byte at 13 = %d, want script tag type 18", data[13])
	}
	tagSize := int(data[14])<<16 | int(data[15])<<8 | int(data[16])
	if int64(11+tagSize+4) != tagLen {
		t.Fatalf("inserted tag length = %d, tail mapping says %d", 11+tagSize+4, tagLen)
	}
	if !bytes.Equal(data[13+tagLen:], expected[13:]) {
		t.Fatal("file bytes after inserted tag differ from stream bytes after header")
	}
}

// TestTailWindow_SmallCapDoesNotReleaseQueuedBuffers proves that a memory-cap
// eviction cannot return a buffer the writer has not consumed yet: the queued
// buffers stay intact until the writer marks them done, then pool accounting
// balances when the tail closes.
func TestTailWindow_SmallCapDoesNotReleaseQueuedBuffers(t *testing.T) {
	cp := newCountingPool()
	tail := tailwindow.New(16) // holds at most two 10-byte chunks
	w := &BufferedStreamWriterProcessor{
		bytesPool: cp,
		tail:      tail,
		dataCh:    make(chan []byte, 8),
	}
	tail.SetRelease(w.onTailRelease)

	const chunks = 5
	const size = 10
	inputs := make([][]byte, chunks)
	for i := 0; i < chunks; i++ {
		inputs[i] = tailTestChunk(i, size)
		if _, err := w.Process(context.Background(), logger.Nop(), inputs[i]); err != nil {
			t.Fatalf("Process %d: %v", i, err)
		}
	}
	// The cap evicted the oldest chunks from the preview window, but the writer
	// has not consumed the queued buffers yet, so none may be returned to the
	// pool and overwritten.
	if gets, puts, duplicates, active := cp.counts(); gets != chunks || puts != 0 || duplicates != 0 || active != chunks {
		t.Fatalf("cap eviction released queued buffers: gets=%d puts=%d duplicates=%d active=%d", gets, puts, duplicates, active)
	}
	if tail.Base() == 0 {
		t.Fatal("expected memory cap to advance tail.Base()")
	}
	// Drain the queue in writer order: buffers must still hold their bytes.
	for i := 0; i < chunks; i++ {
		var got []byte
		select {
		case got = <-w.dataCh:
		default:
			t.Fatalf("dataCh missing chunk %d", i)
		}
		if !bytes.Equal(got, inputs[i]) {
			t.Fatalf("queued chunk %d corrupted: got %x want %x", i, got, inputs[i])
		}
		w.handleDataChunk(got) // writer with nil output releases done chunks safely
	}
	tail.Close(w.onTailRelease)
	w.releaseAllTracked()
	cp.assertBalanced(t)
}

// TestTailWindow_NoTailBehaviorUnchanged confirms that without a tail window
// the writer still owns and returns every buffer exactly once.
func TestTailWindow_NoTailBehaviorUnchanged(t *testing.T) {
	cp := newCountingPool()
	path := filepath.Join(t.TempDir(), "plain.flv")
	proc := NewBufferedStreamWriter(path,
		WithBytesPool(cp),
		WithSkipSmallFlushThreshold(0),
		WithBufferSize(64*1024),
		WithFlushPeriod(time.Hour),
		WithSyncPeriod(0),
	)
	pipe := pipeline.New(proc)
	ctx := context.Background()
	if err := pipe.Open(ctx); err != nil {
		t.Fatalf("Open: %v", err)
	}
	var expected []byte
	for i := 0; i < 8; i++ {
		chunk := tailTestChunk(i, 20)
		expected = append(expected, chunk...)
		if _, err := pipe.Process(ctx, chunk); err != nil {
			t.Fatalf("Process %d: %v", i, err)
		}
	}
	pipe.Close()
	cp.assertBalanced(t)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if !bytes.Equal(data, expected) {
		t.Fatalf("recorded file differs from stream")
	}
}
