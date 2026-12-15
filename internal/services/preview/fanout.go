package preview

import (
	"context"
	"sync/atomic"

	"github.com/bilirec/bilirec/pkg/logger"
)

// fanoutProcessor is the pipeline processor that feeds recording bytes to the
// preview history spool. It never blocks or fails the recording pipeline: chunks
// are copied into a bounded queue for the async spool writer, and a full queue
// degrades the segment to recording-only.
type fanoutProcessor struct {
	svc       *Service
	roomID    int
	path      string
	ext       string
	audioOnly bool
	seg       atomic.Pointer[segmentHistory]
}

func (t *fanoutProcessor) Open(_ context.Context, _ logger.Logger) error {
	t.seg.Store(t.svc.bind(t.roomID, t.path, t.ext, t.audioOnly))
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
	// the chunk before handing it to the async history writer.
	cp := append([]byte(nil), data...)
	switch seg.queue.push(cp) {
	case pushOK:
	case pushFull:
		t.svc.degradeSegment(seg, "预览历史写入队列超过内存上限")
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
