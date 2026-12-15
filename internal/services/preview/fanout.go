package preview

import (
	"context"
	"sync/atomic"

	"github.com/bilirec/bilirec/pkg/logger"
	"github.com/bilirec/bilirec/pkg/tailwindow"
)

// fanoutProcessor is the pipeline processor that feeds recording bytes to the
// preview keyframe index. It never blocks or fails the recording pipeline:
// chunks are copied into a bounded queue consumed by the async indexer, and a
// full queue degrades the segment to recording-only.
type fanoutProcessor struct {
	svc       *Service
	roomID    int
	path      string
	ext       string
	audioOnly bool
	tail      *tailwindow.Window
	seg       atomic.Pointer[segmentHistory]
}

func (t *fanoutProcessor) Open(_ context.Context, _ logger.Logger) error {
	seg := t.svc.bind(t.roomID, t.path, t.ext, t.audioOnly, t.tail)
	t.seg.Store(seg)
	if seg != nil && seg.idx != nil {
		go t.svc.runHistoryIndexer(seg)
	}
	return nil
}

func (t *fanoutProcessor) Process(_ context.Context, _ logger.Logger, data []byte) ([]byte, error) {
	seg := t.seg.Load()
	if len(data) == 0 || seg == nil {
		return data, nil
	}
	if seg.degraded.Load() {
		return data, nil
	}
	// The pipeline reuses data's backing buffer after Process returns, so copy
	// the chunk before handing it to the async indexer.
	cp := append([]byte(nil), data...)
	switch seg.queue.push(cp) {
	case pushOK:
	case pushFull:
		t.svc.degradeSegment(seg, "预览索引入队队列超过内存上限")
	case pushClosed:
		// Segment is ending or already ended; drop the chunk.
	}
	return data, nil
}

func (t *fanoutProcessor) Close() error {
	if t.seg.Swap(nil) != nil {
		t.svc.unbind(t.roomID, t.path)
	}
	return nil
}
