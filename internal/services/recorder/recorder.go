package recorder

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/bilirec/bilirec/internal/modules/bilibili"
	"github.com/bilirec/bilirec/internal/modules/config"
	"github.com/bilirec/bilirec/internal/modules/metrics"
	"github.com/bilirec/bilirec/internal/processors"
	rs "github.com/bilirec/bilirec/internal/record_strategies"
	"github.com/bilirec/bilirec/internal/services/convert"
	"github.com/bilirec/bilirec/internal/services/cover"
	"github.com/bilirec/bilirec/internal/services/danmaku"
	"github.com/bilirec/bilirec/internal/services/downloader"
	"github.com/bilirec/bilirec/internal/services/naming"
	"github.com/bilirec/bilirec/internal/services/notify"
	"github.com/bilirec/bilirec/internal/services/preview"
	"github.com/bilirec/bilirec/internal/services/repair"
	"github.com/bilirec/bilirec/internal/services/settings"
	"github.com/bilirec/bilirec/internal/services/stream"
	"github.com/bilirec/bilirec/internal/services/subtitle"
	"github.com/bilirec/bilirec/internal/services/webhook"
	"github.com/bilirec/bilirec/pkg/ds"
	"github.com/bilirec/bilirec/pkg/logger"
	"github.com/bilirec/bilirec/pkg/pipeline"
	"github.com/bilirec/bilirec/pkg/tailwindow"
	"github.com/bilirec/bilirec/pkg/tx"
	"github.com/bilirec/bilirec/utils"
	"github.com/puzpuzpuz/xsync/v4"
	"go.uber.org/fx"
)

var log = logger.Named("recorder")

type RecordStatus string

const (
	Recording  RecordStatus = "recording"
	Recovering RecordStatus = "recovering"
	Idle       RecordStatus = "idle"
)

var (
	//idlePtr       = new(Idle)
	recordingPtr  = new(Recording)
	recoveringPtr = new(Recovering)
)

var (
	ErrMaxConcurrentRecordingsReached = errors.New("已达到最大并发录制数")
	ErrRecordingStarted               = errors.New("录制已开始")
	ErrRecordRecovering               = errors.New("录制正在恢复流")
	ErrRecordingPending               = errors.New("录制正在启动中")
	ErrStreamNotLive                  = errors.New("该房间当前未在直播")
	ErrEmptyStreamURLs                = errors.New("没有可用的流 URL")
	ErrStreamURLsUnreachable          = errors.New("所有流 URL 均不可达")
	ErrRoomBanned                     = errors.New("该房间已被封禁")
	ErrRoomEncrypted                  = errors.New("该房间已加密")
	ErrInsufficientDiskSpace          = errors.New("磁盘空间不足")
	ErrLiveAPI                        = errors.New("直播信息接口失败")
)

type Service struct {
	st           *stream.Service
	cv           *convert.Service
	nt           *notify.Service
	wh           *webhook.Service
	dm           *danmaku.Service
	cover        *cover.Service
	downloaders  *downloader.Registry
	repair       *repair.Service
	settings     *settings.Service
	subtitles    *subtitle.Service
	preview      *preview.Service
	bilic        *bilibili.Client
	m            *metrics.Exporter
	recording    *xsync.Map[int, *Info]
	writingFiles ds.Set[string]
	pipes        *xsync.Map[int, *pipeline.Pipe[[]byte]]

	cfg   *config.Config
	ctx   context.Context
	wg    sync.WaitGroup
	reser tx.Coordinator[int]

	// recoveryStart is a test seam for recover(); nil means internalStart.
	// Tests inject a fake to exercise the recovery state machine without
	// network or Bilibili API dependencies.
	recoveryStart func(internalStartParams) error
}

func NewService(
	lc fx.Lifecycle,
	st *stream.Service,
	cv *convert.Service,
	nt *notify.Service,
	dm *danmaku.Service,
	coverSvc *cover.Service,
	repairSvc *repair.Service,
	settingsSvc *settings.Service,
	subtitles *subtitle.Service,
	previewSvc *preview.Service,
	bilic *bilibili.Client,
	cfg *config.Config,
	m *metrics.Exporter,
	webhookSvc *webhook.Service,
) *Service {

	ctx, cancel := context.WithCancel(context.Background())

	downloaders := downloader.NewRegistry(downloader.Options{
		FFmpegBin:     cfg.FFmpegBin,
		StreamlinkBin: cfg.StreamlinkBin,
		StartTimeout:  time.Duration(cfg.ExternalStartTimeoutSecs) * time.Second,
	})

	r := &Service{
		st:           st,
		cv:           cv,
		nt:           nt,
		dm:           dm,
		cover:        coverSvc,
		subtitles:    subtitles,
		preview:      previewSvc,
		bilic:        bilic,
		downloaders:  downloaders,
		repair:       repairSvc,
		settings:     settingsSvc,
		m:            m,
		recording:    xsync.NewMap[int, *Info](),
		writingFiles: ds.NewSyncedSet[string](),
		pipes:        xsync.NewMap[int, *pipeline.Pipe[[]byte]](),
		cfg:          cfg,
		ctx:          ctx,
	}
	r.wh = webhookSvc

	r.reser = tx.NewPending(
		func(roomId int, pendingStart ds.Set[int]) error {
			if status := r.GetStatus(roomId); status == Recording {
				return ErrRecordingStarted
			}

			if (r.recording.Size() + pendingStart.Size()) > r.cfg.MaxConcurrentRecordings {
				if existing, ok := r.recording.Load(roomId); !ok { // if not recovering existing recording
					return ErrMaxConcurrentRecordingsReached
				} else if status := existing.status.Load(); status != recoveringPtr { // not recovering
					return ErrMaxConcurrentRecordingsReached
				}
			}

			return nil
		},
	)

	cv.SetActiveRecordingsGetter(r.ListRecordingSize)

	lc.Append(fx.StopHook(func() {
		cancel()
		r.wg.Wait()
		r.subtitles.WaitIdle()
	}))
	return r
}

func (r *Service) Start(roomId int, options ...RecordStartOption) error {
	switch r.GetStatus(roomId) {
	case Recording:
		return ErrRecordingStarted
	case Recovering:
		return ErrRecordRecovering
	}

	startOptions := newRecordStartOptions()
	for _, option := range options {
		if option != nil {
			option(&startOptions)
		}
	}

	ctx, cancel := context.WithCancel(r.ctx)
	adopted := false
	defer func() {
		if !adopted {
			cancel()
		}
	}()

	err := r.internalStart(internalStartParams{
		roomId: roomId,
		opts:   startOptions,
		ctx:    ctx,
		cancel: cancel,
		mode:   startModeUser,
	})
	if err == nil {
		adopted = true
	} else if reason, ok := startFailureReason(err); ok {
		r.m.RecordingStartFailed(roomId, reason)
	}
	return err
}

func (r *Service) Stop(roomId int) bool {

	info, hasRecording := r.recording.LoadAndDelete(roomId)
	pipe, hasPipe := r.pipes.LoadAndDelete(roomId)

	if hasRecording {
		info.cancel()
		r.m.RecordingStopped(roomId)
		r.emitSessionEnded(info)
		r.m.UnregisterRecorderRoom(roomId)
	} else {
		log.Warnf("未找到房间 %d 的录制任务", roomId)
	}

	if hasPipe && !hasRecording {
		log.Warnf("发现房间 %d 的孤立管道，正在关闭...", roomId)
		pipe.Close()
	}

	return hasRecording
}

func (r *Service) prepare(roomId int, ch <-chan []byte, strategy rs.RecordStrategy, ctx context.Context, info *Info, scheduleDurationCheck bool) error {
	r.wg.Go(func() {
		defer log.RecoverPanic(fmt.Sprintf("房间 %d 录制循环", roomId))
		defer r.recover(roomId)
		err := r.rotate(roomId, ch, strategy, info, ctx, scheduleDurationCheck)
		if err != nil {
			log.Errorf("轮转录制失败：%v", err)
		}
	})

	if scheduleDurationCheck {
		go r.checkRecordingDurationPeriodically(roomId, ctx, info.maxDuration)
	}
	return nil
}

// startTitlePoller starts the per-session title poller when SegmentByTitle is
// enabled (docs/FEATURES-V2.md §3.1). Only user-started sessions start it, so
// recovery never creates a second poller.
func (r *Service) startTitlePoller(roomId int, info *Info) {
	if info == nil || !info.effective.SegmentByTitle || r.bilic == nil {
		return
	}
	interval := time.Duration(r.cfg.TitlePollSecs) * time.Second
	if interval < 5*time.Second {
		interval = 5 * time.Second
	}
	r.wg.Go(func() {
		r.pollTitle(info.ctx, roomId, info, interval)
	})
}

// pollTitle refreshes the live room title and requests a title-based rotation
// when it changes. Errors are warned at most once per minute and recording
// continues.
func (r *Service) pollTitle(ctx context.Context, roomId int, info *Info, interval time.Duration) {
	l := log.With("room", roomId)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	var lastWarn time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			roomInfo, err := r.bilic.GetLiveRoomInfo(roomId)
			if err != nil {
				if time.Since(lastWarn) >= time.Minute {
					l.Warnf("轮询直播标题失败（将按 %v 间隔继续重试）：%v", interval, err)
					lastWarn = time.Now()
				}
				continue
			}
			if roomInfo == nil || roomInfo.Title == "" || roomInfo.Title == info.Title() {
				continue
			}
			info.SetTitle(roomInfo.Title)
			info.RequestRotation("title")
			l.Infof("直播标题变化，按配置请求切段：title=%q", roomInfo.Title)
		}
	}
}

const rotationSplitBufferLimit = 8 << 20

func (r *Service) rotate(roomId int, ch <-chan []byte, strategy rs.RecordStrategy, info *Info, ctx context.Context, userStart bool) error {
	l := log.With("room", roomId)
	defer strategy.Close()

	segment := 0
	state := &rs.RotationState{Data: map[string][]byte{}}
	hooks := r.pipelineHooks(roomId, info)
	var carry []byte
	var findBoundary func([]byte, bool) int
	if keyframeStrategy, ok := strategy.(rs.KeyframeRotationStrategy); ok {
		findBoundary = keyframeStrategy.FindRotationBoundary
	}

	for {
		segmentOpen := time.Now()
		if segment > 0 {
			// A live rotation starts a new recording at this moment; advance
			// the filename timestamp so each split file reflects its own start
			// time instead of reusing the session start timestamp.
			advanceRotationFileTime(info, segment, segmentOpen)
		}

		outputPath, err := r.rotateFilePath(info, segment, strategy.FileExtension())
		if err != nil {
			r.m.RecordingPipelineError(roomId, metrics.ReasonOpen)
			return fmt.Errorf("无法准备文件路径：%v", err)
		}
		info.SetOutputPath(outputPath)

		// 弹幕录制与视频管道完全解耦：仅在此非阻塞地启动/轮换，
		// 失败或缺失不影响录播。userStart 仅在使用者发起的首次分段为 true。
		// 视频分段未保留时 finalize 会 Discard 对应 sidecar。
		// Each segment gets its own tail window; preview reads bytes not yet
		// on disk from it, and the writer releases its buffers on eviction or
		// Close. Memory is bounded by PREVIEW_TAIL_MAX_BYTES.
		tail := tailwindow.New(config.PreviewTailMaxBytesFrom(r.cfg))
		hooks.Tail = tail
		pipe, err := strategy.BuildPipeline(ctx, outputPath, state, hooks)
		if err != nil {
			r.m.RecordingPipelineError(roomId, metrics.ReasonOpen)
			return fmt.Errorf("无法构建管道：%v", err)
		}
		pipe.AddProcessors(r.preview.Tap(roomId, outputPath, strategy.FileExtension(), info.isAudioOnly.Load(), tail))
		// 字幕在写盘和预览之后：解析失败或变慢不能挡住当前 chunk 的录像与预览。
		if info.startOptions.recordSubtitle && !info.isAudioOnly.Load() && info.liveSubtitleEnabled.Load() {
			pipe.AddProcessors(r.subtitles.NewPipelineProcessor(outputPath))
		}

		startCtx, startCancel := context.WithTimeout(ctx, 10*time.Second)
		if err := pipe.Open(startCtx); err != nil {
			startCancel()
			r.m.RecordingPipelineError(roomId, metrics.ReasonOpen)
			return fmt.Errorf("无法打开管道：%v", err)
		}
		startCancel()

		if !(segment == 0 && userStart) {
			r.m.RecordingRotation(roomId)
		}

		info.segmentOpenTime = segmentOpen
		info.resetSegmentRotation(segmentOpen)
		r.emitFileOpening(roomId, info, outputPath)

		// Stream cover: best-effort, once per session on the first segment
		// (docs/FEATURES-V2.md §3.4).
		if segment == 0 && info.effective.SaveStreamCover && r.cover != nil && info.room != nil {
			r.cover.SaveAsync(ctx, info.room.Cover, cover.PathFor(outputPath), l)
		}

		if info.startOptions.recordDanmaku {
			if segment == 0 && userStart {
				r.dm.StartSession(roomId, info.ctx, outputPath, danmakuRoomMeta(info), segmentOpen, danmaku.SessionOptions{
					Types:     info.effective.DanmakuTypes,
					Transport: info.effective.DanmakuTransport,
				})
			} else {
				r.dm.Rotate(roomId, outputPath, segmentOpen)
			}
		}

		r.writingFiles.Add(filepath.Base(info.OutputPath()))
		r.pipes.Store(roomId, pipe)

		carry, err = r.revCarry(roomId, ch, info, ctx, pipe, carry, findBoundary)
		if err != nil {
			handle := strategy.HandleErr(err)
			switch handle.Action {
			case rs.ErrActionRotate:
				if errors.Is(err, rs.ErrRotationRequested) {
					reason := info.takeRotationReason()
					if reason == "" {
						reason = "configured"
					}
					l.Infof("按配置切段：reason=%s（segment=%d）", reason, segment+1)
				} else {
					l.Infof("收到策略要求轮转文件的信号，开始分割录制文件: %v", err)
				}
				if handle.State == nil {
					state = &rs.RotationState{Data: map[string][]byte{}}
				} else {
					state = handle.State
				}
				segment++
				continue
			case rs.ErrActionAbort:
				reason := metrics.ReasonOther
				if errors.Is(err, processors.ErrNotFlvFile) {
					reason = metrics.ReasonNotFLV
				}
				r.m.RecordingPipelineError(roomId, reason)
				l.Infof("收到录制停止信号：%v", err)
				if handle.AbortDelay > 0 {
					timer := time.NewTimer(handle.AbortDelay)
					select {
					case <-timer.C:
					case <-ctx.Done():
						timer.Stop()
					}
				}
			default:
				r.m.RecordingPipelineError(roomId, metrics.ReasonOther)
				l.Errorf("写入文件失败：%v", err)
			}
		}
		break
	}
	return nil
}

func (r *Service) rev(roomId int, ch <-chan []byte, info *Info, ctx context.Context, pipe *pipeline.Pipe[[]byte]) error {
	_, err := r.revCarry(roomId, ch, info, ctx, pipe, nil, nil)
	return err
}

// revCarry processes the stream until a rotation is requested. It returns the
// chunk that triggered rotation so rotate() can replay it into the new segment:
// BililiveRecorder splits before the current group, so the next chunk must not
// be dropped at the segment boundary.
func (r *Service) revCarry(roomId int, ch <-chan []byte, info *Info, ctx context.Context, pipe *pipeline.Pipe[[]byte], carry []byte, findBoundary func([]byte, bool) int) ([]byte, error) {
	log := log.With("room", roomId)
	// Each segment gets a fresh media-progress probe. biliup ac5a0da tracks
	// recorded_media per download attempt: only a segment that actually wrote
	// media is progress; FLV headers/metadata/sequence headers are not.
	info.resetSegmentMediaProbe()
	r.m.StreamConnectionActive(roomId, true)
	defer func() {
		// Stop() already calls RecordingStopped + UnregisterRecorderRoom; clearing
		// connection here would re-register the gauge at 0 after unregister.
		if _, stillRecording := r.recording.Load(roomId); stillRecording {
			r.m.StreamConnectionActive(roomId, false)
		}
		pipe.Close()
		// pipe.Close() synchronously runs the writer's final flush / deferred
		// file creation and emits OnBytesWritten, so evaluate the per-segment
		// written-byte counter only after it returns. Only a segment with real
		// written media resets the persistent reconnect window/attempts and
		// the retry backoff; an empty or header-only connection must not.
		if info.finishSegmentMediaProbe() {
			log.Debugf("当前分段已写入媒体数据，重置断流恢复窗口")
		}
		outputPath := info.OutputPath()
		go r.finalize(roomId, info, outputPath, info.isAudioOnly.Load())
	}()

	process := func(data []byte, release bool) error {
		info.bytesRead.Add(uint64(len(data)))
		r.m.AddStreamBytes(roomId, len(data))
		result, err := pipe.Process(ctx, data)
		if release && info.chunkPool != nil && cap(data) > 0 {
			info.chunkPool.Put(data[:cap(data)])
		}
		if err == nil {
			info.addSegmentBytes(len(data))
			info.checkSegmentTime()
		}
		if err != nil {
			// "abandoned" bytes = pipeline output size at the moment of error, not input size.
			// Observed values:
			//   0B    — split at chunk boundary, no carried bytes (most common, harmless)
			//   ~4.6KB — carried bytes from a rotation split; replayed into next segment, not lost
			// At 6 Mbps, 5000B ≈ 6 ms ≈ <0.25 frame at 60 fps — imperceptible in recordings.
			if len(result) > 0 {
				log.Warnf("已丢弃流数据分片：%dB", len(result))
			}
			return err
		}
		return nil
	}

	// Replay the chunk that caused the previous rotation into this new segment.
	if len(carry) > 0 {
		if err := process(carry, false); err != nil {
			return nil, err
		}
	}

	// While a configured rotation is pending, hold data until the next video
	// keyframe so the new file starts at a decodable frame. BililiveRecorder
	// splits between tag groups, and a data group starts with a keyframe.
	var splitBuf []byte
	for data := range ch {
		if info.RotationPending() {
			if findBoundary == nil {
				// TS/fMP4 rotation has no FLV keyframe boundary to wait for.
				return data, rs.ErrRotationRequested
			}
			splitBuf = append(splitBuf, data...)
			if info.chunkPool != nil && cap(data) > 0 {
				info.chunkPool.Put(data[:cap(data)])
			}
			boundary := findBoundary(splitBuf, info.isAudioOnly.Load())
			if boundary < 0 && len(splitBuf) >= rotationSplitBufferLimit {
				// Very long keyframe interval or audio-only stream: fall back to
				// the first valid tag boundary instead of buffering indefinitely.
				boundary = findBoundary(splitBuf, true)
			}
			if boundary < 0 {
				continue
			}
			prefix := splitBuf[:boundary]
			carryOut := append([]byte(nil), splitBuf[boundary:]...)
			if len(prefix) > 0 {
				if err := process(prefix, false); err != nil {
					return nil, err
				}
			}
			return carryOut, rs.ErrRotationRequested
		}
		if err := process(data, true); err != nil {
			return nil, err
		}
	}
	// Stream ended while waiting for a keyframe: flush the buffered tail into
	// the old segment (there is no next segment to carry it into).
	if len(splitBuf) > 0 {
		if err := process(splitBuf, false); err != nil {
			return nil, err
		}
	}
	return nil, nil
}

func (r *Service) checkRecordingDurationPeriodically(roomId int, ctx context.Context, maxDuration time.Duration) {
	log := log.With("room", roomId)

	// 0 means unlimited — skip the time-limit loop entirely
	if maxDuration == 0 {
		log.Info("录制时长：无限制")
		return
	}

	ticker := time.NewTicker(1 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			info, ok := r.recording.Load(roomId)
			if !ok {
				return
			}
			elapsed := time.Since(info.startTime)
			if elapsed >= maxDuration {
				log.Infof("已达到最大录制时长（%v），正在停止", elapsed.Round(time.Minute))
				r.stopAndPublish(roomId, info)
				return
			}

			if int(elapsed.Minutes())%30 == 0 {
				remaining := maxDuration - elapsed
				log.Infof("录制中：已用时 %v，剩余 %v，%d MB", elapsed.Round(time.Minute), remaining.Round(time.Minute), info.bytesRead.Load()/1024/1024)
			}

		case <-ctx.Done():
			return
		}
	}
}

// recoveryWindowExhausted reports whether the current persistent reconnect
// window has no time or attempt budget left for another attempt. The window
// starts on the first recovery attempt and is only reset after a segment with
// real media progress (biliup ac5a0da ReconnectWindow / recorded_media).
func (r *Service) recoveryWindowExhausted(elapsed time.Duration, attempts int) (string, bool) {
	if elapsed >= time.Duration(r.cfg.MaxRetrySeconds)*time.Second {
		return metrics.ReasonRetryTimeout, true
	}
	if attempts >= r.cfg.MaxRecoveryAttempts {
		return metrics.ReasonMaxAttempts, true
	}
	return "", false
}

// recoveryStopReason decides whether the recovery loop must give up.
// A room that is no longer live is final; other errors share the configured
// short recovery window AND the legacy max-attempts cap.
func (r *Service) recoveryStopReason(err error, attempt int, elapsed time.Duration) (string, bool) {
	if err == ErrStreamNotLive {
		return metrics.ReasonNotLive, true
	}
	return r.recoveryWindowExhausted(elapsed, attempt)
}

// logRecoveryStop logs why the recovery loop gives up for the given reason.
func (r *Service) logRecoveryStop(l logger.Logger, reason string) {
	switch reason {
	case metrics.ReasonNotLive:
		l.Infof("直播已下线，停止恢复")
	case metrics.ReasonRetryTimeout:
		l.Infof("断流恢复窗口已结束（%d 秒），停止恢复", r.cfg.MaxRetrySeconds)
	case metrics.ReasonMaxAttempts:
		l.Infof("已达到最大恢复次数（%d），不再恢复", r.cfg.MaxRecoveryAttempts)
	}
}

// outputDirAvailable reports whether the configured output directory exists and
// is a directory. An empty OutputDir is treated as available so legacy relative
// path behavior is unchanged. Mirrors biliup 8f07708 missing_output_dir: fail a
// session instead of reconnecting forever into a directory that cannot exist.
func (r *Service) outputDirAvailable() bool {
	if r.cfg == nil || r.cfg.OutputDir == "" {
		return true
	}
	st, err := os.Stat(r.cfg.OutputDir)
	return err == nil && st.IsDir()
}

// startRecoveryStream calls the recover() seam, defaulting to internalStart.
func (r *Service) startRecoveryStream(p internalStartParams) error {
	if r.recoveryStart != nil {
		return r.recoveryStart(p)
	}
	return r.internalStart(p)
}

// Note: Each recovery attempt creates a NEW file with a new fileTime stamp
// (second-granularity, strictly after the previous fileTime), and each live
// rotation also advances fileTime to the split time. Duration still uses
// startTime; -N suffixes remain for live segment disambiguation.
// Multiple files per session is expected.
func (r *Service) recover(roomId int) {
	l := log.With("room", roomId)
	info, ok := r.recording.Load(roomId)
	if !ok {
		l.Debugf("未找到录制任务，跳过恢复")
		return
	} else if status := info.status.Load(); status == recoveringPtr {
		l.Infof("当前正在恢复流，跳过本次恢复")
		return
	}

	// biliup 8f07708 missing_output_dir: stop instead of reconnecting forever
	// when the recording directory is missing or inaccessible.
	if !r.outputDirAvailable() {
		l.Errorf("录像目录不存在或不可访问，停止恢复：%s", r.cfg.OutputDir)
		r.giveUpRecover(roomId, info, metrics.ReasonOther)
		return
	}

	l.Infof("正在尝试恢复流录制...")

	info.status.Store(recoveringPtr)
	r.m.StreamConnectionActive(roomId, false)
	r.m.RecordingRecovering(roomId, true)

	// Persistent reconnect window shared by every recover() call of this
	// session (biliup ac5a0da ReconnectWindow / recorded_media). The window is
	// opened on the first recovery attempt and only reset when a segment wrote
	// real media bytes (revCarry defer). An empty connection (FLV header /
	// metadata only, or 0 bytes) must not open a new window, reset attempts or
	// reset backoff, otherwise a still-live room whose CDN returns 200 + FLV
	// header then EOF would reconnect forever.
	now := time.Now()
	windowStart := info.recoveryWindowStarted()
	if windowStart.IsZero() {
		// Fresh window: always allow at least one attempt, preserving the
		// legacy "zero MaxRetrySeconds still tries once" behavior.
		windowStart = info.beginRecoveryWindow(now)
	} else if reason, stop := r.recoveryWindowExhausted(now.Sub(windowStart), info.recoveryAttemptCount()); stop {
		// The previous recovery connection produced no media progress; do not
		// start another one once the window/attempt budget is spent.
		r.logRecoveryStop(l, reason)
		r.giveUpRecover(roomId, info, reason)
		return
	}

	for {
		if err := info.ctx.Err(); err != nil {
			l.Infof("录制任务已停止，终止恢复")
			return
		}

		// Count every actual recovery attempt in the persistent window.
		attempt := info.beginRecoveryAttempt()
		err := r.startRecoveryStream(internalStartParams{
			roomId:  roomId,
			opts:    info.startOptions,
			ctx:     info.ctx,
			mode:    startModeRecovery,
			session: info,
		})
		if err == nil {
			l.Info("直播流恢复成功")
			r.m.RecordingRecoverySucceeded(roomId)
			r.m.RecordingRecovering(roomId, false)
			// Do NOT reset the window, attempt count or backoff here: only a
			// segment with real media progress resets them (revCarry defer).
			// Resetting on connection success would let an empty connection
			// loop forever.
			return
		}

		switch err {
		case ErrMaxConcurrentRecordingsReached:
			l.Infof("因以下原因停止恢复：%v", err)
			r.giveUpRecover(roomId, info, metrics.ReasonConcurrent)
			return
		case ErrRoomEncrypted:
			l.Infof("直播间为付费直播，不再恢复")
			r.giveUpRecover(roomId, info, metrics.ReasonEncrypted)
			return
		case ErrRoomBanned:
			l.Infof("直播间已封禁，不再恢复")
			r.giveUpRecover(roomId, info, metrics.ReasonBanned)
			return
		default:

			// Should check if recording was manually stopped
			if _, ok := r.recording.Load(roomId); !ok || errors.Is(err, context.Canceled) {
				l.Infof("重试期间录制任务已移除，不再恢复")
				return
			}

			// ErrStreamNotLive 是正常下播後的重試，不算斷線恢復
			if err != ErrStreamNotLive {
				r.m.AddRecovery(roomId)
			}

			nextSleep := info.backoff.Next()

			// Only recover a disconnect while the room is still live. A normal
			// stream end (LiveStatus != 1) is final: no retry window/status.
			if reason, stop := r.recoveryStopReason(err, attempt, time.Since(windowStart)); stop {
				r.logRecoveryStop(l, reason)
				r.giveUpRecover(roomId, info, reason)
				return
			}

			l.Warnf("第 %d 次恢复失败：%v", attempt, err)
			l.Infof("将在 %d 秒后重试恢复流录制...", int(nextSleep.Seconds()))

			timer := time.NewTimer(nextSleep)
			select {
			case <-timer.C:
				continue
			case <-info.ctx.Done():
				l.Infof("录制任务已停止，终止恢复流程")
				timer.Stop()
				return
			case <-r.ctx.Done():
				l.Infof("服务正在停止，终止恢复流程")
				timer.Stop()
				return
			}

		}
	}
}

func (r *Service) finalize(roomId int, info *Info, outputPath string, audioOnly bool) {
	if info == nil {
		log.Warnf("跳过房间 %d 的收尾：录制信息为空", roomId)
		return
	}
	if outputPath == "" {
		log.Warnf("跳过房间 %d 的收尾：输出路径为空", roomId)
		return
	}

	if info.startOptions.recordSubtitle {
		r.subtitles.Wait(outputPath)
	}
	defer r.writingFiles.Remove(filepath.Base(outputPath))

	fileInfo, err := os.Stat(outputPath)
	if err != nil && os.IsNotExist(err) {
		log.Debugf("文件因为过小被而没有写入，跳过收尾：%s", outputPath)
		if info.startOptions.recordDanmaku {
			r.dm.Discard(roomId, outputPath)
		}
		if info.startOptions.recordSubtitle {
			_ = utils.RemoveIfExists(utils.SidecarPathForVideo(outputPath, ".vtt"))
		}
		r.m.RecordingSegmentDiscarded(roomId, metrics.ReasonSkippedSmall)
		return
	} else if err != nil {
		log.Errorf("获取房间 %d 录制文件状态失败：%v", roomId, err)
		r.m.RecordingSegmentDiscarded(roomId, metrics.ReasonStatError)
		return
	}

	// Minimum file size filter (docs/FEATURES-V2.md §3.1): remove too-small
	// segments before conversion/webhooks.
	if minMB := info.effective.MinFileSizeMB; minMB > 0 {
		if fileInfo.Size() < int64(minMB)*1024*1024 {
			log.Infof("录制文件小于 MIN_FILE_SIZE_MB（%d MB），已删除：%s", minMB, outputPath)
			if info.startOptions.recordDanmaku {
				r.dm.Discard(roomId, outputPath)
			}
			if info.startOptions.recordSubtitle {
				_ = utils.RemoveIfExists(utils.SidecarPathForVideo(outputPath, ".vtt"))
			}
			if removeErr := os.Remove(outputPath); removeErr != nil {
				log.Warnf("删除过小录制文件失败：%v", removeErr)
			}
			r.m.RecordingSegmentDiscarded(roomId, metrics.ReasonSkippedSmall)
			return
		}
	}

	if !r.cfg.ConvertToMp4 {
		log.Debug("不需要转换，跳过收尾")
		r.emitFileClosed(roomId, info, outputPath)
		return
	}

	// 跳过已经转换为 mp4 的文件
	if filepath.Ext(outputPath) == ".mp4" {
		log.Debugf("已经转换为 mp4，跳过收尾: %s", outputPath)
		r.emitFileClosed(roomId, info, outputPath)
		return
	}

	if r.ctx.Err() != nil {
		log.Infof("服务正在停止，跳过房间 %d 的入队转码", roomId)
		return
	}

	// process finalization via convert service
	r.registerConvertSegmentMeta(outputPath, info)
	if queue, err := r.cv.Enqueue(outputPath, utils.Ternary(audioOnly, "m4a", "mp4"), r.cfg.DeleteSourceAfterConvert); err != nil {
		log.Errorf("为房间 %d 入队转码失败：%v", roomId, err)
		log.Warnf("你可能需要为房间 %d 手动转码", roomId)
	} else {
		log.Infof("已为房间 %d 入队转码任务：%s", roomId, queue.TaskID)
		log.Infof("输出路径将是：%s", queue.OutputPath)
	}
}

func (r *Service) stopAndPublish(roomId int, info *Info) {
	r.Stop(roomId)
	r.nt.PublishLiveState(roomId, info.room.Uname, info.Title(), notify.LiveStateRecordStopped)
}

func (r *Service) giveUpRecover(roomId int, info *Info, reason string) {
	r.m.RecordingGaveUp(roomId, reason)
	r.stopAndPublish(roomId, info)
}

// advanceRotationFileTime moves the filename timestamp forward for a live
// rotation. Segment 0 is the first file of a session/recovery and keeps the
// existing fileTime; later segments use the rotation instant.
func advanceRotationFileTime(info *Info, segment int, now time.Time) {
	if info == nil || segment <= 0 {
		return
	}
	info.fileTime = nextFileTime(info.fileTime, now)
}

// fileTime is used for the filename timestamp; startTime is for duration accounting.
func (r *Service) rotateFilePath(info *Info, segment int, ext string) (string, error) {
	// A non-empty filename template is a PATH template relative to OUTPUT_DIR:
	// "/" creates subdirectories and there is no implicit <uname>-<roomid>/.
	// Parent dirs, collision handling and root containment live in naming.
	// The empty default keeps the legacy v0.2.0 naming so defaults stay
	// identical (docs/FEATURES-V2.md §3.2 + §8 defaults check).
	if template := strings.TrimSpace(info.effective.FilenameTemplate); template != "" {
		return naming.ResolvePathInRoot(r.cfg.OutputDir, template, ext, naming.Vars{
			RoomID:  int(info.room.RoomID),
			ShortID: int(info.room.ShortID),
			Uname:   info.room.Uname,
			Title:   info.Title(),
			Time:    info.fileTime,
			Segment: segment,
		})
	}

	dirPath := fmt.Sprintf("%s/%s-%d", r.cfg.OutputDir, info.room.Uname, info.room.RoomID)
	if err := os.MkdirAll(dirPath, 0755); err != nil {
		return "", err
	}
	safeTitle := utils.TruncateString(utils.SanitizeFilename(info.Title()), 20)
	stamp := info.fileTime.Format("20060102_150405")
	return naming.UniquePath(dirPath, fmt.Sprintf("%s-%s", safeTitle, stamp), ext, segment)
}

func danmakuRoomMeta(info *Info) danmaku.RoomMeta {
	if info == nil || info.room == nil {
		return danmaku.RoomMeta{}
	}
	return danmaku.RoomMeta{
		RoomID:  info.room.RoomID,
		ShortID: info.room.ShortID,
		Uname:   info.room.Uname,
		Title:   info.Title(),
	}
}

func startFailureReason(err error) (string, bool) {
	if err == nil ||
		errors.Is(err, ErrRecordingStarted) ||
		errors.Is(err, ErrRecordRecovering) ||
		errors.Is(err, ErrRecordingPending) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, tx.ErrTxnClosed) {
		return "", false
	}
	switch {
	case errors.Is(err, ErrStreamNotLive):
		return metrics.ReasonNotLive, true
	case errors.Is(err, ErrEmptyStreamURLs):
		return metrics.ReasonEmptyURLs, true
	case errors.Is(err, ErrStreamURLsUnreachable):
		return metrics.ReasonUnreachable, true
	case errors.Is(err, ErrInsufficientDiskSpace):
		return metrics.ReasonDisk, true
	case errors.Is(err, ErrMaxConcurrentRecordingsReached):
		return metrics.ReasonConcurrent, true
	case errors.Is(err, ErrRoomBanned):
		return metrics.ReasonBanned, true
	case errors.Is(err, ErrRoomEncrypted):
		return metrics.ReasonEncrypted, true
	case errors.Is(err, ErrLiveAPI):
		return metrics.ReasonAPI, true
	default:
		return metrics.ReasonOther, true
	}
}
