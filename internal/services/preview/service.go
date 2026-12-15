package preview

import (
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bilirec/bilirec/internal/modules/config"
	"github.com/bilirec/bilirec/pkg/logger"
	"github.com/bilirec/bilirec/pkg/pipeline"
	"github.com/bilirec/bilirec/pkg/tailwindow"
)

var log = logger.Named("preview")

const (
	eventChanSize = 256

	// defaultHistoryQueueBytes bounds the in-memory backlog between the
	// recording pipeline and the per-segment keyframe indexer. When it overflows
	// the segment degrades to recording-only (preview history stops) so the
	// recording itself never blocks.
	defaultHistoryQueueBytes = 32 << 20
	// historyQueueCap is the maximum number of queued chunks (the byte budget is
	// the primary limit; this only protects against huge numbers of tiny chunks).
	historyQueueCap = 4096

	// defaultKeyframeWaitTimeout is how long OpenMedia waits for the first
	// keyframe of a just-started segment before returning 409.
	defaultKeyframeWaitTimeout = 10 * time.Second
	// keyframePollInterval is the polling interval used while waiting for a
	// keyframe to be indexed.
	keyframePollInterval = 10 * time.Millisecond
)

var (
	ErrNotRecording      = errors.New("该房间当前没有可预览的录制")
	ErrUnsupportedFormat = errors.New("该录制格式不支持预览")
	ErrKeyframeTimeout   = errors.New("等待预览关键帧超时")
)

type Service struct {
	mu    sync.Mutex
	rooms map[int]*roomState

	mediaMaxQueuedBytes int
	historyQueueBytes   int64
	keyframeWaitTimeout time.Duration
}

type roomState struct {
	path         string
	ext          string
	audioOnly    bool
	segmentStart time.Time

	hist     *segmentHistory
	degraded bool

	mediaN atomic.Int32
	media  map[uint64]*mediaSub

	eventSubs map[uint64]chan []byte
	nextSub   uint64
}

// segmentHistory owns the keyframe index, the bounded indexing queue and the
// file+tail history source for one recording segment.
type segmentHistory struct {
	roomID       int
	format       Format
	segmentStart time.Time

	source *historySource
	idx    *Index
	queue  *historyQueue

	degraded atomic.Bool
	stopped  atomic.Bool
	done     chan struct{}
}

func NewService(cfg *config.Config) *Service {
	return &Service{
		rooms:               make(map[int]*roomState),
		mediaMaxQueuedBytes: config.PreviewMediaMaxQueuedBytesFrom(cfg),
		historyQueueBytes:   defaultHistoryQueueBytes,
		keyframeWaitTimeout: defaultKeyframeWaitTimeout,
	}
}

func (s *Service) Tap(roomID int, path, ext string, audioOnly bool, tail *tailwindow.Window) *pipeline.ProcessorInfo[[]byte] {
	return pipeline.NewProcessorInfo(
		"preview-fanout",
		&fanoutProcessor{svc: s, roomID: roomID, path: path, ext: ext, audioOnly: audioOnly, tail: tail},
	)
}

// bind registers the room and creates the per-segment keyframe index. Preview
// history is read from the recording file plus the writer-owned tail window;
// no disk copy is created and no writer goroutine is started here.
func (s *Service) bind(roomID int, path, ext string, audioOnly bool, tail *tailwindow.Window) *segmentHistory {
	format := FormatFromExt(ext)
	seg := &segmentHistory{
		roomID:       roomID,
		format:       format,
		segmentStart: time.Now(),
		source:       newHistorySource(path, tail),
		idx:          NewIndex(format, IndexOptions{OriginSec: 0, AudioOnly: audioOnly}),
		queue:        newHistoryQueue(s.historyQueueBytes),
		done:         make(chan struct{}),
	}

	s.mu.Lock()
	r := s.rooms[roomID]
	if r == nil {
		r = &roomState{
			eventSubs: make(map[uint64]chan []byte),
			media:     make(map[uint64]*mediaSub),
		}
		s.rooms[roomID] = r
	}
	r.path = path
	r.ext = ext
	r.audioOnly = audioOnly
	r.segmentStart = seg.segmentStart
	r.hist = seg
	r.degraded = false
	s.mu.Unlock()

	return seg
}

// runHistoryIndexer is the single consumer of a segment's history queue. It
// feeds the keyframe index in stream order; originSec is measured once when
// the first media unit is observed.
func (s *Service) runHistoryIndexer(seg *segmentHistory) {
	defer close(seg.done)
	originSet := false
	for {
		p, ok := seg.queue.pop()
		if !ok {
			return
		}
		if seg.degraded.Load() || seg.stopped.Load() {
			return
		}
		idx := seg.idx
		if idx == nil {
			return
		}
		idx.Feed(p)
		if !originSet && idx.HasMedia() {
			// With originSec still 0, EdgeSec is the media time of the first
			// observed media unit; anchor T = originSec + mediaTs to wall clock.
			origin := time.Since(seg.segmentStart).Seconds() - idx.EdgeSec()
			if origin < 0 {
				// A burst containing future media time (notably an fMP4 fragment
				// whose edge includes sample durations) can over-correct; T must
				// stay non-negative.
				origin = 0
			}
			idx.SetOrigin(origin)
			originSet = true
		}
	}
}

// degradeSegment stops history indexing for the segment and disconnects all
// preview media readers (ending the history source makes them observe io.EOF).
// Recording continues unaffected and the fanout processor stops enqueueing
// chunks.
func (s *Service) degradeSegment(seg *segmentHistory, reason string) {
	if seg == nil || !seg.degraded.CompareAndSwap(false, true) {
		return
	}
	log.Warnf("房间 %d 预览历史降级（%s）：停止该分段的索引并断开媒体连接，录制继续", seg.roomID, reason)

	s.mu.Lock()
	r := s.rooms[seg.roomID]
	if r != nil && r.hist == seg {
		r.degraded = true
		for id := range r.media {
			delete(r.media, id)
		}
		r.mediaN.Store(0)
	}
	s.mu.Unlock()

	seg.queue.close()
	if seg.source != nil {
		seg.source.end()
	}
}

// unbind tears down a segment: the history source is ended first (so media
// readers return io.EOF), then the indexer is stopped and the index released.
// The tail window itself belongs to the writer and is never closed here.
func (s *Service) unbind(roomID int, path string) {
	s.mu.Lock()
	r := s.rooms[roomID]
	if r == nil || r.path != path {
		s.mu.Unlock()
		return
	}
	s.broadcastLocked(r, []byte(`{"type":"segment"}`))
	mediaCount := len(r.media)
	if mediaCount > 0 {
		log.Infof("房间 %d 录制分段结束，关闭 %d 路预览媒体连接（segment）", roomID, mediaCount)
	}
	for id := range r.media {
		delete(r.media, id)
	}
	r.mediaN.Store(0)
	r.path = ""
	r.degraded = false
	seg := r.hist
	r.hist = nil
	if len(r.eventSubs) == 0 {
		delete(s.rooms, roomID)
	}
	s.mu.Unlock()

	if seg == nil {
		return
	}
	// 1) End every media reader without touching the writer's tail window.
	if seg.source != nil {
		seg.source.end()
	}
	// 2) Stop the indexer goroutine.
	seg.stopped.Store(true)
	seg.queue.close()
	<-seg.done
	// 3) Release the keyframe index (no indexer or room owner remains).
	s.mu.Lock()
	seg.idx = nil
	s.mu.Unlock()
}

func (s *Service) maybeDeleteLocked(roomID int, r *roomState) {
	if r.path == "" && len(r.eventSubs) == 0 && r.mediaN.Load() == 0 {
		delete(s.rooms, roomID)
	}
}

func joinClock(r *roomState) float64 {
	if r == nil || r.path == "" || r.segmentStart.IsZero() {
		return 0
	}
	secs := time.Since(r.segmentStart).Seconds()
	if secs < 0 {
		return 0
	}
	return secs
}

// pushResult is the outcome of enqueueing one tap chunk for keyframe indexing.
type pushResult int

const (
	pushOK pushResult = iota
	pushFull
	pushClosed
)

// historyQueue is a bounded chunk queue measured in bytes. Its capacity is
// also capped by historyQueueCap to bound slice overhead.
type historyQueue struct {
	mu       sync.Mutex
	ch       chan []byte
	queued   int64
	maxBytes int64
	closed   bool
}

func newHistoryQueue(maxBytes int64) *historyQueue {
	if maxBytes <= 0 {
		maxBytes = defaultHistoryQueueBytes
	}
	return &historyQueue{
		ch:       make(chan []byte, historyQueueCap),
		maxBytes: maxBytes,
	}
}

func (q *historyQueue) push(p []byte) pushResult {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return pushClosed
	}
	if q.queued+int64(len(p)) > q.maxBytes {
		return pushFull
	}
	select {
	case q.ch <- p:
		q.queued += int64(len(p))
		return pushOK
	default:
		return pushFull
	}
}

func (q *historyQueue) pop() ([]byte, bool) {
	p, ok := <-q.ch
	if !ok {
		return nil, false
	}
	q.mu.Lock()
	q.queued -= int64(len(p))
	if q.queued < 0 {
		q.queued = 0
	}
	q.mu.Unlock()
	return p, true
}

func (q *historyQueue) close() {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return
	}
	q.closed = true
	close(q.ch)
}

func mediaMIME(ext string) string {
	switch strings.ToLower(ext) {
	case ".flv":
		return "video/x-flv"
	case ".ts":
		return "video/mp2t"
	case ".fmp4":
		return "video/mp4"
	default:
		return "application/octet-stream"
	}
}
