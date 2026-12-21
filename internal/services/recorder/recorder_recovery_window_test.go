package recorder

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/bilirec/bilirec/internal/modules/bilibili"
	"github.com/bilirec/bilirec/internal/modules/metrics"
	"github.com/bilirec/bilirec/pkg/backoff"
)

// trackingBackoff records Reset/Next calls so tests can assert that an empty
// recovery connection does not reset the retry backoff.
type trackingBackoff struct {
	resets int
	nexts  int
}

func (b *trackingBackoff) SleepNext()          {}
func (b *trackingBackoff) Next() time.Duration { b.nexts++; return 0 }
func (b *trackingBackoff) Reset()              { b.resets++ }

func newRecoveryWindowSession(t *testing.T, r *Service, roomID int, bo backoff.Backoff) (*Info, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	info := &Info{
		ctx:     ctx,
		cancel:  cancel,
		backoff: bo,
		room: &bilibili.LiveRoomInfoDetail{
			RoomID:     int64(roomID),
			Uname:      "recovery-window",
			Title:      "recovery-window",
			LiveStatus: 1,
		},
	}
	info.status.Store(recordingPtr)
	r.recording.Store(roomID, info)
	return info, cancel
}

// fakeRecoveryConnected mimics a successful recovery connection: internalStart
// commits the session back to recording before returning nil.
func fakeRecoveryConnected(calls *int) func(internalStartParams) error {
	return func(p internalStartParams) error {
		(*calls)++
		if p.session != nil {
			p.session.status.Store(recordingPtr)
		}
		return nil
	}
}

// TestRecoveryWindowStatePersistsUntilReset verifies the persistent window
// state: opening an existing window keeps its original start, attempts
// accumulate, and only resetRecoveryWindow clear both.
func TestRecoveryWindowStatePersistsUntilReset(t *testing.T) {
	info := &Info{}
	t0 := time.Unix(1000, 0)
	if got := info.beginRecoveryWindow(t0); !got.Equal(t0) {
		t.Fatalf("first window start = %v, want %v", got, t0)
	}
	if attempt := info.beginRecoveryAttempt(); attempt != 1 {
		t.Fatalf("first attempt = %d, want 1", attempt)
	}
	if attempt := info.beginRecoveryAttempt(); attempt != 2 {
		t.Fatalf("second attempt = %d, want 2", attempt)
	}

	t1 := time.Unix(2000, 0)
	if got := info.beginRecoveryWindow(t1); !got.Equal(t0) {
		t.Fatalf("existing window was replaced: got %v, want %v", got, t0)
	}
	if got := info.recoveryAttemptCount(); got != 2 {
		t.Fatalf("attempt count = %d, want 2", got)
	}

	info.resetRecoveryWindow()
	if !info.recoveryWindowStarted().IsZero() {
		t.Fatalf("window start was not cleared: %v", info.recoveryWindowStarted())
	}
	if got := info.recoveryAttemptCount(); got != 0 {
		t.Fatalf("attempts were not cleared: %d", got)
	}
	if got := info.beginRecoveryWindow(t1); !got.Equal(t1) {
		t.Fatalf("new window start = %v, want %v", got, t1)
	}
}

// TestFinishSegmentMediaProbe verifies hadMedia semantics: zero written bytes
// (including an empty/header-only connection that never crossed the writer
// threshold) leaves the window and backoff intact; bytes accepted by the
// writer via pipelineHooks.OnBytesWritten reset them.
func TestFinishSegmentMediaProbe(t *testing.T) {
	r := newTestRecorderService(t)
	bo := &trackingBackoff{}
	info, cancel := newRecoveryWindowSession(t, r, 7101, bo)
	defer cancel()

	info.beginRecoveryWindow(time.Now().Add(-time.Second))
	info.beginRecoveryAttempt()

	// Empty segment: pipe.Close emitted no OnBytesWritten.
	info.resetSegmentMediaProbe()
	if info.finishSegmentMediaProbe() {
		t.Fatal("empty segment must not count as media progress")
	}
	if info.recoveryWindowStarted().IsZero() || info.recoveryAttemptCount() != 1 {
		t.Fatal("empty segment must not reset the reconnect window/attempts")
	}
	if bo.resets != 0 {
		t.Fatalf("empty segment must not reset backoff, resets=%d", bo.resets)
	}

	// Media segment: pipeline hooks count bytes actually written by the writer.
	info.resetSegmentMediaProbe()
	r.pipelineHooks(7101, info).OnBytesWritten(4096)
	if !info.finishSegmentMediaProbe() {
		t.Fatal("segment with written bytes must count as media progress")
	}
	if !info.recoveryWindowStarted().IsZero() || info.recoveryAttemptCount() != 0 {
		t.Fatal("media progress must reset the reconnect window and attempts")
	}
	if bo.resets != 1 {
		t.Fatalf("media progress must reset backoff once, resets=%d", bo.resets)
	}

	// Non-positive OnBytesWritten calls are not media.
	info.resetSegmentMediaProbe()
	hooks := r.pipelineHooks(7101, info)
	hooks.OnBytesWritten(0)
	hooks.OnBytesWritten(-5)
	if info.finishSegmentMediaProbe() {
		t.Fatal("non-positive written bytes must not count as media progress")
	}
}

// TestRecoverEmptyConnectionsAccumulateUntilGiveUp simulates a still-live room
// whose CDN returns a successful connection that produces no media on every
// segment. Every recover() call must keep the same window and keep counting
// attempts until MaxRecoveryAttempts is reached, then give up and clean up.
func TestRecoverEmptyConnectionsAccumulateUntilGiveUp(t *testing.T) {
	r := newTestRecorderService(t)
	r.cfg.MaxRetrySeconds = 60
	r.cfg.MaxRecoveryAttempts = 3

	bo := &trackingBackoff{}
	info, cancel := newRecoveryWindowSession(t, r, 7102, bo)
	defer cancel()

	calls := 0
	r.recoveryStart = fakeRecoveryConnected(&calls)

	// Three successful-but-empty connections, then a fourth recover() that
	// must give up before attempting a fourth connection.
	for i := 0; i < 4; i++ {
		r.recover(7102)
	}

	if calls != 3 {
		t.Fatalf("recovery attempts = %d, want 3", calls)
	}
	if got := info.recoveryAttemptCount(); got != 3 {
		t.Fatalf("persistent attempt count = %d, want 3", got)
	}
	if bo.resets != 0 {
		t.Fatalf("empty connections must not reset backoff, resets=%d", bo.resets)
	}
	if info.recoveryWindowStarted().IsZero() {
		t.Fatal("window should remain open until media progress or give-up")
	}
	if r.GetStatus(7102) != Idle {
		t.Fatalf("status after give-up = %v, want Idle", r.GetStatus(7102))
	}
	if _, ok := r.recording.Load(7102); ok {
		t.Fatal("session should be removed after give-up")
	}
}

// TestRecoverMediaProgressOpensNewWindow verifies the reset path: after a
// segment with real media progress, the next recovery gets a fresh window and
// a fresh attempt budget.
func TestRecoverMediaProgressOpensNewWindow(t *testing.T) {
	r := newTestRecorderService(t)
	r.cfg.MaxRetrySeconds = 60
	r.cfg.MaxRecoveryAttempts = 2

	bo := &trackingBackoff{}
	info, cancel := newRecoveryWindowSession(t, r, 7103, bo)
	defer cancel()

	calls := 0
	r.recoveryStart = fakeRecoveryConnected(&calls)

	// First empty-window connection: attempt 1.
	r.recover(7103)
	if calls != 1 || info.recoveryAttemptCount() != 1 {
		t.Fatalf("after first recover: calls=%d attempts=%d", calls, info.recoveryAttemptCount())
	}

	// Its segment ends with no media: the window stays open, attempt 2 is
	// still within budget.
	info.resetSegmentMediaProbe()
	if info.finishSegmentMediaProbe() {
		t.Fatal("empty segment must not reset the window")
	}
	r.recover(7103)
	if calls != 2 || info.recoveryAttemptCount() != 2 {
		t.Fatalf("after second recover: calls=%d attempts=%d", calls, info.recoveryAttemptCount())
	}

	// A segment with media progress resets window, attempts and backoff.
	info.resetSegmentMediaProbe()
	r.pipelineHooks(7103, info).OnBytesWritten(2048)
	if !info.finishSegmentMediaProbe() {
		t.Fatal("segment with written bytes must reset the window")
	}
	if !info.recoveryWindowStarted().IsZero() || info.recoveryAttemptCount() != 0 {
		t.Fatalf("window/attempts not reset: start=%v attempts=%d", info.recoveryWindowStarted(), info.recoveryAttemptCount())
	}
	if bo.resets != 1 {
		t.Fatalf("backoff resets = %d, want 1", bo.resets)
	}

	// Fresh window: two more attempts are allowed again.
	r.recover(7103)
	r.recover(7103)
	if calls != 4 {
		t.Fatalf("recovery attempts in fresh window: calls=%d, want 4", calls)
	}
	// Budget exhausted again: give up without a fifth attempt.
	r.recover(7103)
	if calls != 4 {
		t.Fatalf("extra attempt after fresh window budget: calls=%d, want 4", calls)
	}
	if r.GetStatus(7103) != Idle {
		t.Fatalf("status after give-up = %v, want Idle", r.GetStatus(7103))
	}
	if _, ok := r.recording.Load(7103); ok {
		t.Fatal("session should be removed after give-up")
	}
}

// TestRecoverWindowExpiredGivesUpBeforeAttempt verifies that an existing
// un-reset window whose time budget elapsed blocks the next attempt and gives
// up immediately.
func TestRecoverWindowExpiredGivesUpBeforeAttempt(t *testing.T) {
	r := newTestRecorderService(t)
	r.cfg.MaxRetrySeconds = 30
	r.cfg.MaxRecoveryAttempts = 10

	bo := &trackingBackoff{}
	info, cancel := newRecoveryWindowSession(t, r, 7104, bo)
	defer cancel()

	calls := 0
	r.recoveryStart = fakeRecoveryConnected(&calls)

	// Simulate an earlier empty recovery connection that left the window open.
	info.beginRecoveryWindow(time.Now().Add(-2 * time.Minute))
	info.beginRecoveryAttempt()

	r.recover(7104)

	if calls != 0 {
		t.Fatalf("attempts = %d, want 0 after expired window", calls)
	}
	if bo.resets != 0 {
		t.Fatalf("backoff resets = %d, want 0", bo.resets)
	}
	if r.GetStatus(7104) != Idle {
		t.Fatalf("status after give-up = %v, want Idle", r.GetStatus(7104))
	}
	if _, ok := r.recording.Load(7104); ok {
		t.Fatal("session should be removed after give-up")
	}
}

// TestRecoveryWindowExhausted covers the pure stop decision used before
// starting an attempt: window timeout takes precedence over max attempts, and
// a zero window still reports timeout (matching recoveryStopReason).
func TestRecoveryWindowExhausted(t *testing.T) {
	r := newTestRecorderService(t)
	r.cfg.MaxRetrySeconds = 30
	r.cfg.MaxRecoveryAttempts = 3

	cases := []struct {
		name     string
		elapsed  time.Duration
		attempts int
		want     string
		stop     bool
	}{
		{name: "fresh window still allowed", elapsed: 10 * time.Second, attempts: 1},
		{name: "window timeout", elapsed: 30 * time.Second, attempts: 1, want: metrics.ReasonRetryTimeout, stop: true},
		{name: "max attempts", elapsed: 10 * time.Second, attempts: 3, want: metrics.ReasonMaxAttempts, stop: true},
		{name: "timeout wins over max attempts", elapsed: 30 * time.Second, attempts: 3, want: metrics.ReasonRetryTimeout, stop: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reason, stop := r.recoveryWindowExhausted(tc.elapsed, tc.attempts)
			if reason != tc.want || stop != tc.stop {
				t.Fatalf("recoveryWindowExhausted() = %q, %v; want %q, %v", reason, stop, tc.want, tc.stop)
			}
		})
	}

	zero := newTestRecorderService(t)
	zero.cfg.MaxRetrySeconds = 0
	zero.cfg.MaxRecoveryAttempts = 15
	if reason, stop := zero.recoveryWindowExhausted(0, 1); !stop || reason != metrics.ReasonRetryTimeout {
		t.Fatalf("zero window should report timeout, got %q, %v", reason, stop)
	}
}

// TestRecoverZeroWindowStillAllowsFirstAttempt verifies the legacy behavior
// is preserved: a fresh window (no window start yet) always allows one attempt
// even when MaxRetrySeconds is zero; the next recover() then sees the
// persistent, already-expired window and gives up.
func TestRecoverZeroWindowStillAllowsFirstAttempt(t *testing.T) {
	r := newTestRecorderService(t)
	r.cfg.MaxRetrySeconds = 0
	r.cfg.MaxRecoveryAttempts = 15

	bo := &trackingBackoff{}
	info, cancel := newRecoveryWindowSession(t, r, 7105, bo)
	defer cancel()

	calls := 0
	r.recoveryStart = fakeRecoveryConnected(&calls)

	r.recover(7105)
	if calls != 1 {
		t.Fatalf("first recover attempts = %d, want 1", calls)
	}
	if info.recoveryWindowStarted().IsZero() {
		t.Fatal("first recover should open the persistent window")
	}

	// The empty connection produced no media, so the expired window blocks the
	// next attempt instead of reconnecting forever.
	r.recover(7105)
	if calls != 1 {
		t.Fatalf("second recover attempts = %d, want 1", calls)
	}
	if r.GetStatus(7105) != Idle {
		t.Fatalf("status = %v, want Idle", r.GetStatus(7105))
	}
	if _, ok := r.recording.Load(7105); ok {
		t.Fatal("session should be removed after give-up")
	}
}

// TestRecoverStopsWhenOutputDirMissing verifies the optional missing output
// directory guard: recover gives up before calling internalStart when the
// recording directory does not exist.
func TestRecoverStopsWhenOutputDirMissing(t *testing.T) {
	r := newTestRecorderService(t)
	r.cfg.OutputDir = filepath.Join(t.TempDir(), "missing-output-dir")
	r.cfg.MaxRetrySeconds = 30
	r.cfg.MaxRecoveryAttempts = 3

	bo := &trackingBackoff{}
	_, cancel := newRecoveryWindowSession(t, r, 7106, bo)
	defer cancel()

	calls := 0
	r.recoveryStart = fakeRecoveryConnected(&calls)

	r.recover(7106)

	if calls != 0 {
		t.Fatalf("attempts = %d, want 0 when output dir is missing", calls)
	}
	if r.GetStatus(7106) != Idle {
		t.Fatalf("status = %v, want Idle", r.GetStatus(7106))
	}
	if _, ok := r.recording.Load(7106); ok {
		t.Fatal("session should be removed after give-up")
	}
}
