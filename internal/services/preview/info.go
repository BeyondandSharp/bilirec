package preview

import "time"

// Info is the JSON payload of GET /preview/rooms/:roomID/info (docs/INTERFACES.md §8.1).
type Info struct {
	Format           string   `json:"format"`
	AudioOnly        bool     `json:"audioOnly"`
	StartSec         float64  `json:"startSec"`
	EdgeSec          float64  `json:"edgeSec"`
	OriginSec        float64  `json:"originSec"`
	SegmentStart     string   `json:"segmentStart"`
	ResolvedStartSec *float64 `json:"resolvedStartSec,omitempty"`
}

func formatName(f Format) string {
	switch f {
	case FormatFLV:
		return "flv"
	case FormatTS:
		return "ts"
	case FormatFMP4:
		return "fmp4"
	default:
		return ""
	}
}

// Info reports the current segment timeline. resolvedStartSec is present only
// when from != nil and at least one keyframe has been indexed.
func (s *Service) Info(roomID int, from *float64) (Info, error) {
	s.mu.Lock()
	r := s.rooms[roomID]
	if r == nil || r.path == "" || r.degraded {
		s.mu.Unlock()
		return Info{}, ErrNotRecording
	}
	seg := r.hist
	if seg == nil || seg.source == nil || seg.idx == nil || seg.degraded.Load() {
		s.mu.Unlock()
		return Info{}, ErrNotRecording
	}
	if seg.format == FormatUnknown {
		s.mu.Unlock()
		return Info{}, ErrUnsupportedFormat
	}
	format := seg.format
	audioOnly := r.audioOnly
	segmentStart := r.segmentStart
	idx := seg.idx
	s.mu.Unlock()

	origin := idx.OriginSec()
	start, ok := idx.StartSec()
	if !ok {
		start = origin
	}
	out := Info{
		Format:       formatName(format),
		AudioOnly:    audioOnly,
		StartSec:     start,
		EdgeSec:      idx.EdgeSec(),
		OriginSec:    origin,
		SegmentStart: segmentStart.UTC().Format(time.RFC3339),
	}
	if from != nil {
		if kf, ok := idx.Resolve(*from); ok {
			resolved := kf.Sec
			out.ResolvedStartSec = &resolved
		}
	}
	return out, nil
}
