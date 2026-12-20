package playback

import "github.com/bilirec/bilirec/internal/services/playprogress"

// ProgressResponse is the GET /playback/progress payload (docs/INTERFACES.md §8.6).
type ProgressResponse struct {
	Path        string  `json:"path"`
	PositionSec float64 `json:"positionSec"`
	DurationSec float64 `json:"durationSec"`
	UpdatedAtMs int64   `json:"updatedAtMs"`
}

// SaveProgressRequest is the PUT /playback/progress body (docs/INTERFACES.md §8.6).
type SaveProgressRequest struct {
	Path        string  `json:"path"`
	PositionSec float64 `json:"positionSec"`
	DurationSec float64 `json:"durationSec"`
}

// SaveProgressResponse is the PUT /playback/progress payload.
type SaveProgressResponse struct {
	Saved bool `json:"saved"`
}

func progressResponseFrom(p playprogress.Progress) ProgressResponse {
	return ProgressResponse{
		Path:        p.Path,
		PositionSec: p.PositionSec,
		DurationSec: p.DurationSec,
		UpdatedAtMs: p.UpdatedAtMs,
	}
}
