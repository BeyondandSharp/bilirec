package preview

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bilirec/bilirec/internal/modules/config"
	"github.com/bilirec/bilirec/pkg/logger"
	"github.com/bilirec/bilirec/pkg/pipeline"
)

var log = logger.Named("preview")

const (
	eventChanSize = 256

	// defaultHistoryQueueBytes bounds the in-memory backlog between the
	// recording pipeline and the per-segment spool writer. When it overflows the
	// segment degrades to recording-only (preview history stops) so the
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
	// openMediaMaxRetries bounds Resolve -> Spool.OpenReader retries when the
	// spool prunes the resolved keyframe in between.
	openMediaMaxRetries = 5
)

var (
	ErrNotRecording      = errors.New("该房间当前没有可预览的录制")
	ErrUnsupportedFormat = errors.New("该录制格式不支持预览")
	ErrKeyframeTimeout   = errors.New("等待预览关键帧超时")
)

// cleanedHistoryRoots records spool roots already cleaned once per process so
// startup cleanup runs once per directory instead of on every NewService call.
var cleanedHistoryRoots sync.Map

type Service struct {
	mu    sync.Mutex
	rooms map[int]*roomState

	mediaMaxQueuedBytes int
	historyDir          string
	historyChunkBytes   int
	historyMaxBytes     int64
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

// segmentHistory owns the spool, keyframe index and async writer for one
// recording segment.
type segmentHistory struct {
	roomID       int
	format       Format
	segmentStart time.Time

	spool *Spool
	idx   *Index
	queue *spoolWriteQueue

	degraded atomic.Bool
	done     chan struct{}
}

func NewService(cfg *config.Config) *Service {
	s := &Service{
		rooms:               make(map[int]*roomState),
		mediaMaxQueuedBytes: config.PreviewMediaMaxQueuedBytesFrom(cfg),
		historyDir:          config.PreviewHistoryDirFrom(cfg),
		historyChunkBytes:   config.PreviewHistoryChunkBytesFrom(cfg),
		historyMaxBytes:     config.PreviewHistoryMaxBytesFrom(cfg),
		historyQueueBytes:   defaultHistoryQueueBytes,
		keyframeWaitTimeout: defaultKeyframeWaitTimeout,
	}
	s.cleanupHistoryRootOnce()
	return s
}

func (s *Service) cleanupHistoryRootOnce() {
	if s.historyDir == "" {
		return
	}
	if _, loaded := cleanedHistoryRoots.LoadOrStore(s.historyDir, struct{}{}); loaded {
		return
	}
	if err := CleanupSpoolRoot(s.historyDir); err != nil {
		log.Warnf("清理预览历史目录 %s 失败：%v", s.historyDir, err)
	}
}

func (s *Service) Tap(roomID int, path, ext string, audioOnly bool) *pipeline.ProcessorInfo[[]byte] {
	return pipeline.NewProcessorInfo(
		"preview-fanout",
		&fanoutProcessor{svc: s, roomID: roomID, path: path, ext: ext, audioOnly: audioOnly},
	)
}

// bind creates the per-segment history spool and index and registers the room.
// It never fails the recording pipeline: spool creation errors simply leave the
// segment without previewable history.
func (s *Service) bind(roomID int, path, ext string, audioOnly bool) *segmentHistory {
	format := FormatFromExt(ext)
	seg := &segmentHistory{
		roomID:       roomID,
		format:       format,
		segmentStart: time.Now(),
		queue:        newSpoolWriteQueue(s.historyQueueBytes),
		done:         make(chan struct{}),
	}
	spool, err := NewSpool(s.historyDir, SpoolOptions{
		ChunkBytes: s.historyChunkBytes,
		MaxBytes:   s.historyMaxBytes,
	})
	if err != nil {
		log.Warnf("房间 %d 预览历史 spool 初始化失败（该分段不提供历史回看）：%v", roomID, err)
		seg.degraded.Store(true)
		seg.queue.close()
		close(seg.done)
	} else {
		seg.spool = spool
		seg.idx = NewIndex(format, IndexOptions{OriginSec: 0, AudioOnly: audioOnly})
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
	r.degraded = seg.degraded.Load()
	s.mu.Unlock()

	if seg.idx != nil {
		go s.runHistoryWriter(seg)
	}
	return seg
}

// runHistoryWriter is the single writer of a segment's spool and keyframe index.
// It runs independently of the number of preview viewers; originSec is measured
// once when the first media unit is observed.
func (s *Service) runHistoryWriter(seg *segmentHistory) {
	defer close(seg.done)
	originSet := false
	for {
		p, ok := seg.queue.pop()
		if !ok {
			return
		}
		if seg.degraded.Load() {
			return
		}
		if seg.spool == nil {
			return
		}
		if _, err := seg.spool.Write(p); err != nil {
			if errors.Is(err, ErrSpoolClosed) {
				return
			}
			s.degradeSegment(seg, fmt.Sprintf("写入预览历史 spool 失败：%v", err))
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
		// Drop keyframes whose chunks the spool has already removed so
		// startSec/Resolve move to the oldest retained keyframe.
		idx.Prune(seg.spool.Earliest())
	}
}

// degradeSegment stops history writing and indexing for the segment and
// disconnects all preview media readers (closing the spool makes them observe
// io.EOF). Recording continues unaffected and the fanout processor stops
// enqueueing chunks.
func (s *Service) degradeSegment(seg *segmentHistory, reason string) {
	if seg == nil || !seg.degraded.CompareAndSwap(false, true) {
		return
	}
	log.Warnf("房间 %d 预览历史降级（%s）：停止该分段的历史写入与索引并断开媒体连接，录制继续", seg.roomID, reason)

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
	// Close the spool asynchronously so the recording pipeline (tap) is never
	// blocked by disk cleanup. Closing makes every media reader observe io.EOF.
	if seg.spool != nil {
		spool := seg.spool
		go func() {
			if err := spool.Close(); err != nil {
				log.Warnf("房间 %d 预览历史 spool 关闭失败：%v", seg.roomID, err)
			}
		}()
	}
}

// unbind tears down a segment: media readers are ended first (spool.Close makes
// them return io.EOF), then the writer goroutine is stopped and the index is
// released.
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
	// 1) End every media reader: Read returns io.EOF once the spool is closed.
	if seg.spool != nil {
		if err := seg.spool.Close(); err != nil {
			log.Warnf("房间 %d 预览历史 spool 关闭失败：%v", roomID, err)
		}
	}
	// 2) Stop the writer goroutine (queue close + closed spool wake it).
	seg.queue.close()
	<-seg.done
	// 3) Release the keyframe index (no writer or room owner remains).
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

// pushResult is the outcome of enqueueing one tap chunk for history writing.
type pushResult int

const (
	pushOK pushResult = iota
	pushFull
	pushClosed
)

// spoolWriteQueue is a bounded chunk queue measured in bytes. Its capacity is
// also capped by historyQueueCap to bound slice overhead.
type spoolWriteQueue struct {
	mu       sync.Mutex
	ch       chan []byte
	queued   int64
	maxBytes int64
	closed   bool
}

func newSpoolWriteQueue(maxBytes int64) *spoolWriteQueue {
	if maxBytes <= 0 {
		maxBytes = defaultHistoryQueueBytes
	}
	return &spoolWriteQueue{
		ch:       make(chan []byte, historyQueueCap),
		maxBytes: maxBytes,
	}
}

func (q *spoolWriteQueue) push(p []byte) pushResult {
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

func (q *spoolWriteQueue) pop() ([]byte, bool) {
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

func (q *spoolWriteQueue) close() {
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
