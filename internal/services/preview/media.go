package preview

import (
	"errors"
	"fmt"
	"io"
	"sync/atomic"
	"time"
)

// Media is an open preview media stream positioned at a keyframe.
type Media struct {
	MIME     string
	Body     io.ReadCloser
	StartSec float64
	EdgeSec  float64
	Format   string
}

type mediaSub struct {
	id   uint64
	body *mediaBody
}

// OpenMedia opens a preview media stream. from == nil starts at the live edge
// (the latest keyframe); otherwise it resolves to the latest keyframe at or
// before *from. If the segment has not indexed its first keyframe yet, OpenMedia
// waits up to keyframeWaitTimeout before failing with ErrKeyframeTimeout.
func (s *Service) OpenMedia(roomID int, from *float64) (Media, error) {
	s.mu.Lock()
	r := s.rooms[roomID]
	if r == nil || r.path == "" || r.degraded {
		s.mu.Unlock()
		return Media{}, ErrNotRecording
	}
	seg := r.hist
	if seg == nil || seg.spool == nil || seg.idx == nil || seg.degraded.Load() {
		s.mu.Unlock()
		return Media{}, ErrNotRecording
	}
	format := seg.format
	if format == FormatUnknown {
		s.mu.Unlock()
		return Media{}, ErrUnsupportedFormat
	}
	ext := r.ext
	idx := seg.idx
	spool := seg.spool
	s.mu.Unlock()

	kf, sr, err := s.waitAndOpenMedia(roomID, seg, idx, spool, from)
	if err != nil {
		return Media{}, err
	}
	body := &mediaBody{
		sr:      sr,
		rebaser: NewRebaser(format),
		prefix:  idx.Bootstrap(kf.Offset),
		roomID:  roomID,
	}
	id, ok := s.registerMedia(roomID, seg, body)
	if !ok {
		_ = sr.Close()
		return Media{}, ErrNotRecording
	}
	body.subID = id
	body.leave = func() { s.unregisterMedia(roomID, id) }
	return Media{
		MIME:     mediaMIME(ext),
		Body:     body,
		StartSec: kf.Sec,
		EdgeSec:  idx.EdgeSec(),
		Format:   formatName(format),
	}, nil
}

// waitAndOpenMedia resolves the start keyframe (waiting for one if needed) and
// opens the spool reader, retrying when the spool prunes the resolved keyframe
// between Resolve and OpenReader.
func (s *Service) waitAndOpenMedia(roomID int, seg *segmentHistory, idx *Index, spool *Spool, from *float64) (Keyframe, *SpoolReader, error) {
	timeout := s.keyframeWaitTimeout
	if timeout <= 0 {
		timeout = defaultKeyframeWaitTimeout
	}
	deadline := time.Now().Add(timeout)
	var lastErr error
	for attempt := 0; attempt < openMediaMaxRetries; attempt++ {
		var kf Keyframe
		for {
			if !s.segmentActive(roomID, seg) {
				return Keyframe{}, nil, ErrNotRecording
			}
			var ok bool
			if from == nil {
				kf, ok = idx.Resolve(idx.EdgeSec())
			} else {
				kf, ok = idx.Resolve(*from)
			}
			if ok {
				break
			}
			if time.Now().After(deadline) {
				return Keyframe{}, nil, ErrKeyframeTimeout
			}
			time.Sleep(keyframePollInterval)
		}
		sr, err := spool.OpenReader(kf.Offset, int64(s.mediaMaxQueuedBytes))
		if err == nil {
			return kf, sr, nil
		}
		lastErr = err
		switch {
		case errors.Is(err, ErrSpoolPruned):
			idx.Prune(spool.Earliest())
			continue
		case errors.Is(err, ErrSpoolClosed), errors.Is(err, io.EOF):
			return Keyframe{}, nil, ErrNotRecording
		default:
			return Keyframe{}, nil, err
		}
	}
	if lastErr != nil {
		return Keyframe{}, nil, fmt.Errorf("预览历史起点解析失败（重试 %d 次）：%w", openMediaMaxRetries, lastErr)
	}
	return Keyframe{}, nil, ErrNotRecording
}

func (s *Service) segmentActive(roomID int, seg *segmentHistory) bool {
	if seg == nil || seg.degraded.Load() {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.rooms[roomID]
	return r != nil && r.hist == seg && r.path != "" && !r.degraded
}

func (s *Service) registerMedia(roomID int, seg *segmentHistory, body *mediaBody) (uint64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.rooms[roomID]
	if r == nil || r.hist != seg || r.path == "" || r.degraded || seg.degraded.Load() {
		return 0, false
	}
	id := r.nextSub + 1
	r.nextSub = id
	r.media[id] = &mediaSub{id: id, body: body}
	r.mediaN.Add(1)
	return id, true
}

func (s *Service) unregisterMedia(roomID int, id uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.rooms[roomID]
	if r == nil {
		return
	}
	if _, ok := r.media[id]; !ok {
		return
	}
	delete(r.media, id)
	if n := r.mediaN.Load(); n > 0 {
		r.mediaN.Store(n - 1)
	}
	s.maybeDeleteLocked(roomID, r)
}

// mediaBody adapts a tailing SpoolReader into the HTTP response body: it emits
// the format bootstrap prefix first, then spool bytes starting at the resolved
// keyframe passed through a Rebaser so the first media unit has timestamp 0.
type mediaBody struct {
	sr      *SpoolReader
	rebaser Rebaser
	prefix  []byte
	out     []byte
	buf     []byte

	closed atomic.Bool
	leave  func()
	roomID int
	subID  uint64
}

func (r *mediaBody) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for {
		if r.closed.Load() {
			return 0, io.EOF
		}
		if len(r.prefix) > 0 {
			n := copy(p, r.prefix)
			r.prefix = r.prefix[n:]
			return n, nil
		}
		if len(r.out) > 0 {
			n := copy(p, r.out)
			r.out = r.out[n:]
			return n, nil
		}
		if r.buf == nil {
			r.buf = make([]byte, 32*1024)
		}
		n, err := r.sr.Read(r.buf)
		if n > 0 {
			r.out = r.rebaser.Feed(r.buf[:n])
		}
		if len(r.out) > 0 {
			continue
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				// Segment ended (spool closed) or connection closed.
				return 0, io.EOF
			}
			if errors.Is(err, ErrReaderLagging) || errors.Is(err, ErrSpoolPruned) {
				log.Warnf("房间 %d 预览媒体连接 %d 断开：读端落后于历史写头或历史已裁剪（%v）", r.roomID, r.subID, err)
				return 0, io.EOF
			}
			log.Warnf("房间 %d 预览媒体连接 %d 读取失败：%v", r.roomID, r.subID, err)
			return 0, err
		}
	}
}

func (r *mediaBody) Close() error {
	if !r.closed.CompareAndSwap(false, true) {
		return nil
	}
	if r.leave != nil {
		r.leave()
	}
	if r.sr != nil {
		return r.sr.Close()
	}
	return nil
}
