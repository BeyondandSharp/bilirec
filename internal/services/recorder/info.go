package recorder

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bilirec/bilirec/internal/modules/bilibili"
	"github.com/bilirec/bilirec/internal/services/settings"
	"github.com/bilirec/bilirec/pkg/backoff"
	"github.com/bilirec/bilirec/pkg/ds"
	"github.com/bilirec/bilirec/pkg/pool"
)

type Info struct {
	status             atomic.Pointer[RecordStatus]
	bytesRead          atomic.Uint64
	bytesWritten       atomic.Uint64
	actualQn           atomic.Int32
	actualStreamFormat ds.Atomic[string]
	// Session pipeline source, exposed through the recording status API:
	// downloader actually used (native|ffmpeg|streamlink), original Bilibili
	// source format (flv|ts|fmp4) and repair state at session start (off|on).
	// Live repair state (degraded) is tracked by repair.Service.
	sessionDownloader ds.Atomic[string]
	sessionSource     ds.Atomic[string]
	sessionRepair     ds.Atomic[string]
	// title is the live room title; it may be updated by the title poller
	// (docs/FEATURES-V2.md §3.1) and is used by naming/webhooks/stop messages.
	title       ds.Atomic[string]
	isAudioOnly atomic.Bool
	// liveSubtitleEnabled mirrors the room's AI-subtitle availability observed
	// when the stream URLs were fetched (upstream v0.4.0).
	liveSubtitleEnabled atomic.Bool
	startTime           time.Time // duration / stats (ElapsedSeconds, max recording)

	// Connected stream server info captured when the session starts; written
	// into FLV onMetaData (Title/Artist/Comment/BililiveRecorder fields).
	streamHost     string
	streamHostFull string
	fileTime       time.Time // rotateFilePath filename timestamp
	outputPath     ds.Atomic[string]
	maxDuration    time.Duration // internal runtime semantics: 0 = unlimited

	// effective is the immutable settings snapshot resolved at session start
	// (docs/FEATURES-V2.md §1.2). Recovery keeps the original snapshot.
	effective settings.Effective

	// Per-segment rotation state (docs/FEATURES-V2.md §3.1). segmentBytes and
	// segmentStart are only touched from the recording goroutine; the rotation
	// request may also be set by the title poller goroutine.
	segmentBytes      atomic.Int64
	segmentStart      time.Time
	rotationRequested atomic.Bool
	rotationReasonMu  sync.Mutex
	rotationReason    string

	// Persistent reconnect window shared by every recover() call of this
	// session (biliup ac5a0da ReconnectWindow / recorded_media semantics). The
	// window starts on the first recovery attempt and is only cleared when a
	// finished segment actually wrote media bytes; a connection that produced
	// only an FLV header/metadata or 0 bytes must not extend it. Stored as
	// atomics because stats/tests may read the state while the recording
	// goroutine updates it.
	recoveryWindowStart atomic.Int64 // unix nanoseconds; 0 = no active window
	recoveryAttempts    atomic.Uint64

	// segmentWrittenBytes counts bytes the current segment's writer actually
	// accepted through pipelineHooks.OnBytesWritten (it is not a count of FLV
	// header bytes received from the network). It is cleared at the start of
	// each revCarry and read after pipe.Close(), which synchronously flushes /
	// creates the file and emits OnBytesWritten, to decide hadMedia.
	segmentWrittenBytes atomic.Uint64

	ctx          context.Context
	cancel       context.CancelFunc
	startOptions RecordStartOptions
	room         *bilibili.LiveRoomInfoDetail
	// backoff is advanced by recover() failures. It is only reset when a
	// segment with real media ends (resetRecoveryWindow), never merely because
	// a recovery connection was established.
	backoff   backoff.Backoff
	chunkPool *pool.BucketedBytesPool

	sessionID       string
	segmentOpenTime time.Time
}

func (r *Info) SetStream(qn int, audioOnly bool, streamFormat string) {
	r.actualQn.Store(int32(qn))
	r.isAudioOnly.Store(audioOnly)
	if streamFormat != "" {
		r.actualStreamFormat.Store(streamFormat)
	}
}

// SetSessionSource records which pipeline fetched this session's stream:
// downloader is the kind actually used (after any native fallback),
// sourceFormat is the original Bilibili format (flv|ts|fmp4) and repair is
// the repair state at start (off|on). Values are stored atomically because
// GetStats may read them concurrently on recovery.
func (r *Info) SetSessionSource(downloader, sourceFormat, repair string) {
	if downloader != "" {
		r.sessionDownloader.Store(downloader)
	}
	if sourceFormat != "" {
		r.sessionSource.Store(sourceFormat)
	}
	r.sessionRepair.Store(repair)
}

// GetSessionDownloader returns the downloader actually used by this session.
func (r *Info) GetSessionDownloader() string {
	return r.sessionDownloader.LoadOr("")
}

// GetSessionSourceFormat returns the original Bilibili source format.
func (r *Info) GetSessionSourceFormat() string {
	return r.sessionSource.LoadOr("")
}

// GetSessionRepair returns the repair state recorded at session start
// (off|on). The live state (including degraded) comes from repair.Service.
func (r *Info) GetSessionRepair() string {
	return r.sessionRepair.LoadOr("off")
}

// SetTitle updates the live room title (thread-safe).
func (r *Info) SetTitle(title string) {
	r.title.Store(title)
}

// Title returns the current live room title, falling back to the title seen at
// session start.
func (r *Info) Title() string {
	if title, ok := r.title.Load(); ok {
		return title
	}
	if r.room != nil {
		return r.room.Title
	}
	return ""
}

// RequestRotation marks the current segment for rotation with a reason
// (size|time|title). The first request in a segment wins.
func (r *Info) RequestRotation(reason string) {
	r.rotationReasonMu.Lock()
	if r.rotationReason == "" {
		r.rotationReason = reason
	}
	r.rotationReasonMu.Unlock()
	r.rotationRequested.Store(true)
}

// RotationPending reports whether a rotation was requested for the current
// segment.
func (r *Info) RotationPending() bool {
	return r.rotationRequested.Load()
}

// takeRotationReason returns and clears the current rotation reason.
func (r *Info) takeRotationReason() string {
	r.rotationRequested.Store(false)
	r.rotationReasonMu.Lock()
	defer r.rotationReasonMu.Unlock()
	reason := r.rotationReason
	r.rotationReason = ""
	return reason
}

// resetSegmentRotation clears per-segment counters after a rotation.
func (r *Info) resetSegmentRotation(start time.Time) {
	r.segmentBytes.Store(0)
	r.segmentStart = start
	r.rotationRequested.Store(false)
	r.rotationReasonMu.Lock()
	r.rotationReason = ""
	r.rotationReasonMu.Unlock()
}

// recoveryWindowStarted returns the start of the persistent reconnect window,
// or the zero time when no window is active (fresh session or a segment with
// real media progress reset it).
func (r *Info) recoveryWindowStarted() time.Time {
	ns := r.recoveryWindowStart.Load()
	if ns == 0 {
		return time.Time{}
	}
	return time.Unix(0, ns)
}

// beginRecoveryWindow opens the persistent reconnect window at now when none
// is active and returns its start. An existing window is kept so attempts
// accumulate across recover() calls until real media progress resets it
// (biliup ReconnectWindow::started is only reset via ReconnectWindow::default).
func (r *Info) beginRecoveryWindow(now time.Time) time.Time {
	ns := now.UnixNano()
	if r.recoveryWindowStart.CompareAndSwap(0, ns) {
		return now
	}
	return r.recoveryWindowStarted()
}

// recoveryAttemptCount returns the number of recovery attempts already made
// in the current persistent window.
func (r *Info) recoveryAttemptCount() int {
	return int(r.recoveryAttempts.Load())
}

// beginRecoveryAttempt records one actual recovery attempt in the current
// window and returns the cumulative attempt number within that window.
func (r *Info) beginRecoveryAttempt() int {
	return int(r.recoveryAttempts.Add(1))
}

// resetRecoveryWindow clears the reconnect window, its cumulative attempt
// count and the retry backoff. It is only called when a finished segment
// actually wrote media bytes (biliup ac5a0da: recorded_media == Some(true)),
// never on a bare connection or a header-only/empty segment.
func (r *Info) resetRecoveryWindow() {
	r.recoveryWindowStart.Store(0)
	r.recoveryAttempts.Store(0)
	if r.backoff != nil {
		r.backoff.Reset()
	}
}

// resetSegmentMediaProbe clears the per-segment written-byte counter at the
// start of a segment.
func (r *Info) resetSegmentMediaProbe() {
	r.segmentWrittenBytes.Store(0)
}

// addSegmentWrittenBytes records bytes actually written by the current
// segment's writer (from pipelineHooks.OnBytesWritten).
func (r *Info) addSegmentWrittenBytes(n int) {
	if n > 0 {
		r.segmentWrittenBytes.Add(uint64(n))
	}
}

// finishSegmentMediaProbe evaluates the segment after pipe.Close() has
// synchronously flushed/created the file and emitted OnBytesWritten. A segment
// with any real written bytes counts as media progress and resets the
// reconnect window; an empty connection (0 bytes, or only an FLV header /
// metadata that never crossed the writer threshold) does not.
func (r *Info) finishSegmentMediaProbe() bool {
	if r.segmentWrittenBytes.Load() == 0 {
		return false
	}
	r.resetRecoveryWindow()
	return true
}

// addSegmentBytes records bytes written into the current segment and requests a
// rotation when the configured size threshold is reached.
func (r *Info) addSegmentBytes(n int) {
	r.segmentBytes.Add(int64(n))
	if r.effective.SegmentMode != "size" || r.effective.SegmentSizeMB <= 0 {
		return
	}
	if r.segmentBytes.Load() >= int64(r.effective.SegmentSizeMB)*1024*1024 {
		r.RequestRotation("size")
	}
}

// checkSegmentTime requests a rotation when the configured segment duration has
// elapsed.
func (r *Info) checkSegmentTime() {
	if r.effective.SegmentMode != "time" || r.effective.SegmentMinutes <= 0 {
		return
	}
	if r.segmentStart.IsZero() {
		return
	}
	if time.Since(r.segmentStart) >= time.Duration(r.effective.SegmentMinutes)*time.Minute {
		r.RequestRotation("time")
	}
}

func (r *Info) SetOutputPath(path string) {
	r.outputPath.Store(path)
}

func (r *Info) OutputPath() string {
	v, ok := r.outputPath.Load()
	if !ok {
		return ""
	}
	return v
}
