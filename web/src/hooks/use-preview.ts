import { useCallback, useEffect, useRef, useState, type RefObject } from "react"
import { apiClient } from "@/lib/api"
import { warnPreviewSessionEnd } from "@/lib/preview-debug"
import { attachFmp4Live } from "@/lib/fmp4-live"
import { installPreviewMseCapture } from "@/lib/preview-mse-capture"
import { markPreviewProgrammaticSeek } from "@/lib/preview-chase"
import {
  PREVIEW_CHASE_MIN_INTERVAL_MS,
  PREVIEW_CHASE_PIN_SEC,
  PREVIEW_CHASE_THRESHOLD_SEC,
  PREVIEW_EDGE_PAD_PAUSED_SEC,
  PREVIEW_EDGE_PAD_PLAYING_SEC,
  previewDvrWindow,
} from "@/lib/preview-dvr"
import {
  clampPreviewTarget,
  fetchPreviewInfo,
  planPreviewSeek,
  previewBufferedRanges,
  previewEstimatedEdgeSec,
  previewFormatOf,
  previewSseTs,
  type PreviewFormat,
  type PreviewInfo,
  type PreviewInfoResult,
} from "@/lib/preview-seek"

export { previewFormatOf, type PreviewFormat } from "@/lib/preview-seek"

function liveEngineConfig() {
  return {
    enableStashBuffer: false,
    lazyLoad: false,
    liveBufferLatencyChasing: false,
    liveSync: false,
    autoCleanupSourceBuffer: false,
  }
}

export type PreviewSource = {
  roomId: number
  format: PreviewFormat
  audioOnly?: boolean
}

export function previewSseType(raw: string): string | undefined {
  try {
    return (JSON.parse(raw) as { type?: string }).type ?? ""
  } catch {
    return undefined
  }
}

/** Context passed with each preview SSE line: the absolute T of the current media stream start. */
export type PreviewEventContext = {
  streamStartSec: number | null
}

/** Returned by {@link usePreview}; consumed by `usePreviewDvr` and player seek handlers. */
export type PreviewController = {
  info: PreviewInfo | null
  /** Wall-clock ms when `info` was last fetched (drives edge extrapolation). */
  infoUpdatedAtMs: number
  /** Absolute segment time T corresponding to `video.currentTime = 0`. */
  streamStartSec: number | null
  /** True while resolving `/info` or rebuilding the media engine. */
  loading: boolean
  /** Absolute T the pending reconnect is aiming for (shown while loading). */
  pendingTargetSec: number | null
  /** Seek to an absolute segment time; in-buffer seeks directly, out-of-buffer reconnects. */
  seekTo: (targetSec: number) => void
  /** Seek to a position on the current `<video>` timeline (media-chrome / MediaSession). */
  seekVideoTime: (videoSec: number) => void
  /** Jump to the live edge (or reconnect there when it is outside the buffer). */
  goLive: () => void
}

const PREVIEW_INFO_POLL_MS = 1000
const PREVIEW_INFO_UNAVAILABLE_RETRY_MS = 350
const PREVIEW_INFO_UNAVAILABLE_ATTEMPTS = 4
const PREVIEW_ATTACH_RETRY_MS = 400
const PREVIEW_READY_TIMEOUT_MS = 6000
const PREVIEW_READY_POLL_MS = 80
const PREVIEW_NEAR_LIVE_RECOVER_SEC = 1
const PREVIEW_MIN_PENDING_SEEK_SEC = 0.05
/** Poll interval for the live-buffer chase check (docs/PLAN-PLAYBACK-PROGRESS.md §2). */
const PREVIEW_CHASE_POLL_MS = 500

/** Attaches the matching playback engine (dynamically imported); returns its cleanup. */
async function attachEngine(
  video: HTMLVideoElement,
  source: PreviewSource,
  streamStartSec: number,
  autoplay: boolean,
  onEngineGone: () => void
): Promise<() => void> {
  const url = apiClient.previewMediaUrl(source.roomId, streamStartSec)
  if (source.format === "fmp4") {
    return attachFmp4Live(video, url, onEngineGone, autoplay)
  }

  const engineConfig = liveEngineConfig()
  const hasVideo = !source.audioOnly
  let stopped = false

  const notifyGone = (reason: "flv_error" | "flv_loading_complete" | "mpegts_error" | "mpegts_loading_complete" | "video_ended", extra?: Record<string, unknown>) => {
    if (stopped) return
    warnPreviewSessionEnd(reason, video, extra)
    onEngineGone()
  }

  const restoreMseCapture = installPreviewMseCapture(video)

  if (source.format === "flv") {
    const { default: flvjs } = await import("flv.js")
    const player = flvjs.createPlayer(
      {
        type: "flv",
        url,
        isLive: true,
        hasAudio: true,
        hasVideo,
        cors: true,
        withCredentials: true,
      },
      engineConfig
    )
    player.on(
      flvjs.Events.ERROR,
      (errorType: string, errorDetail: string, errorInfo: unknown) => {
        notifyGone("flv_error", { errorType, errorDetail, errorInfo })
      }
    )
    player.on(flvjs.Events.LOADING_COMPLETE, () => {
      notifyGone("flv_loading_complete")
    })
    const onEnded = () => notifyGone("video_ended")
    video.addEventListener("ended", onEnded)
    player.attachMediaElement(video)
    player.load()
    if (autoplay) void player.play()
    return () => {
      stopped = true
      restoreMseCapture()
      video.removeEventListener("ended", onEnded)
      player.pause()
      player.unload()
      player.detachMediaElement()
      player.destroy()
    }
  }

  const mpegts = (await import("mpegts.js")).default
  const player = mpegts.createPlayer(
    {
      type: "mpegts",
      url,
      isLive: true,
      hasAudio: true,
      hasVideo,
      cors: true,
      withCredentials: true,
    },
    engineConfig
  )
  player.on(
    mpegts.Events.ERROR,
    (errorType: string, errorDetail: string, errorInfo: unknown) => {
      notifyGone("mpegts_error", { errorType, errorDetail, errorInfo })
    }
  )
  player.on(mpegts.Events.LOADING_COMPLETE, () => {
    notifyGone("mpegts_loading_complete")
  })
  const onEnded = () => notifyGone("video_ended")
  video.addEventListener("ended", onEnded)
  player.attachMediaElement(video)
  player.load()
  if (autoplay) void player.play()
  return () => {
    stopped = true
    restoreMseCapture()
    video.removeEventListener("ended", onEnded)
    player.pause()
    player.unload()
    player.detachMediaElement()
    player.destroy()
  }
}

export function usePreview(
  videoRef: RefObject<HTMLVideoElement | null>,
  source: PreviewSource | null,
  onEvent: (raw: string, ctx: PreviewEventContext) => void,
  onPreviewEnded?: () => void,
  onStreamReset?: () => void
): PreviewController {
  const onEventRef = useRef(onEvent)
  onEventRef.current = onEvent
  const onPreviewEndedRef = useRef(onPreviewEnded)
  onPreviewEndedRef.current = onPreviewEnded
  const onStreamResetRef = useRef(onStreamReset)
  onStreamResetRef.current = onStreamReset

  const [info, setInfo] = useState<PreviewInfo | null>(null)
  const [infoUpdatedAtMs, setInfoUpdatedAtMs] = useState(0)
  const [streamStartSec, setStreamStartSec] = useState<number | null>(null)
  const [loading, setLoading] = useState(() => source != null)
  const [pendingTargetSec, setPendingTargetSec] = useState<number | null>(null)
  const actionsRef = useRef<Pick<
    PreviewController,
    "seekTo" | "seekVideoTime" | "goLive"
  > | null>(null)

  const roomId = source?.roomId
  const format = source?.format
  const audioOnly = !!source?.audioOnly

  useEffect(() => {
    if (roomId == null || !format) {
      actionsRef.current = null
      setInfo(null)
      setInfoUpdatedAtMs(0)
      setStreamStartSec(null)
      setLoading(false)
      setPendingTargetSec(null)
      return
    }
    if (!videoRef.current) return

    const rid: number = roomId
    const src: PreviewSource = { roomId, format, audioOnly }
    const getVideo = () => videoRef.current

    let disposed = false
    let sessionEnded = false
    let opToken = 0
    let engineCleanup: (() => void) | undefined
    let eventSource: EventSource | undefined
    let readyCleanup: (() => void) | undefined
    let pollTimer = 0
    let retryTimer = 0
    let streamStart: number | null = null
    let currentInfo: PreviewInfo | null = null
    let infoUpdatedAt = 0
    let loadingLocal = false
    let desiredPlaying = true
    // Live-buffer chase state: disabled while the user is reviewing (a seek more
    // than PREVIEW_CHASE_PIN_SEC behind the estimated live edge), restored by
    // goLive / live reconnect / a seek near the edge.
    let chaseEnabled = true
    let lastChaseAtMs = 0
    let chaseTimer = 0

    const aborted = (token: number) => disposed || sessionEnded || token !== opToken

    /**
     * Programmatic seek that must not reset danmaku / overlay cursors. Marks the
     * element first so the resulting `seeking`/`seeked` events see the marker.
     */
    const programmaticSeek = (
      el: HTMLVideoElement,
      targetSec: number,
      epsSec = 0.01
    ) => {
      if (Math.abs(el.currentTime - targetSec) <= epsSec) return
      markPreviewProgrammaticSeek(el)
      el.currentTime = targetSec
    }

    const clearPollTimer = () => {
      if (pollTimer) {
        window.clearTimeout(pollTimer)
        pollTimer = 0
      }
    }
    const clearRetryTimer = () => {
      if (retryTimer) {
        window.clearTimeout(retryTimer)
        retryTimer = 0
      }
    }
    const clearChaseTimer = () => {
      if (chaseTimer) {
        window.clearInterval(chaseTimer)
        chaseTimer = 0
      }
    }
    /**
     * Pull the playhead to the browser buffer edge when it drifts more than
     * PREVIEW_CHASE_THRESHOLD_SEC behind while playing. Skipped while loading,
     * seeking, paused, or reviewing; at most once per
     * PREVIEW_CHASE_MIN_INTERVAL_MS. Works the same for flv / ts / fmp4 since it
     * only reads the <video> element's buffered range (mpegts.js
     * liveBufferLatencyChasing stays off).
     */
    const chaseLiveBuffer = () => {
      if (disposed || sessionEnded || loadingLocal || !chaseEnabled) return
      const el = getVideo()
      if (!el || el.paused || el.seeking) return
      if (el.readyState < HTMLMediaElement.HAVE_FUTURE_DATA) return
      const win = previewDvrWindow(el)
      if (!win) return
      if (win.end - el.currentTime <= PREVIEW_CHASE_THRESHOLD_SEC) return
      const now = Date.now()
      if (now - lastChaseAtMs < PREVIEW_CHASE_MIN_INTERVAL_MS) return
      lastChaseAtMs = now
      programmaticSeek(
        el,
        Math.max(win.start, win.end - PREVIEW_EDGE_PAD_PLAYING_SEC),
        0.001
      )
    }
    const clearReady = () => {
      readyCleanup?.()
      readyCleanup = undefined
    }
    const setLoadingState = (next: boolean) => {
      loadingLocal = next
      setLoading(next)
    }
    const resetVideoElement = () => {
      const el = getVideo()
      if (!el) return
      try {
        el.pause()
      } catch {
        /* not attached yet */
      }
      el.removeAttribute("src")
      el.load()
    }
    const closeStream = () => {
      clearReady()
      engineCleanup?.()
      engineCleanup = undefined
      eventSource?.close()
      eventSource = undefined
    }

    function endSession(status?: number) {
      if (sessionEnded || disposed) return
      sessionEnded = true
      opToken += 1
      clearPollTimer()
      clearRetryTimer()
      clearChaseTimer()
      closeStream()
      setLoadingState(false)
      setPendingTargetSec(null)
      if (status === 404) warnPreviewSessionEnd("session_404", getVideo())
      else if (status === 409) warnPreviewSessionEnd("session_409", getVideo())
      onPreviewEndedRef.current?.()
    }

    async function fetchInfoWithRetry(
      fromSec: number | undefined,
      token: number,
      attempts: number
    ): Promise<PreviewInfoResult> {
      let result: PreviewInfoResult = { kind: "error", status: 0 }
      for (let i = 0; i < Math.max(1, attempts); i++) {
        if (aborted(token)) return result
        result = await fetchPreviewInfo(rid, fromSec)
        if (aborted(token)) return result
        if (result.kind !== "unavailable") return result
        if (i < attempts - 1) {
          await new Promise<void>((resolve) =>
            window.setTimeout(resolve, PREVIEW_INFO_UNAVAILABLE_RETRY_MS)
          )
          if (aborted(token)) return result
        }
      }
      return result
    }

    function scheduleRetry(fn: () => void, delay: number) {
      if (disposed || sessionEnded) return
      clearRetryTimer()
      retryTimer = window.setTimeout(() => {
        retryTimer = 0
        if (disposed || sessionEnded) return
        fn()
      }, delay)
    }

    function schedulePoll(token: number) {
      clearPollTimer()
      pollTimer = window.setTimeout(() => {
        pollTimer = 0
        void pollInfo(token)
      }, PREVIEW_INFO_POLL_MS)
    }

    async function pollInfo(token: number) {
      if (aborted(token)) return
      const result = await fetchInfoWithRetry(
        undefined,
        token,
        PREVIEW_INFO_UNAVAILABLE_ATTEMPTS
      )
      if (aborted(token)) return
      if (result.kind === "ok") {
        const next = result.info
        if (
          currentInfo &&
          next.segmentStart &&
          currentInfo.segmentStart &&
          next.segmentStart !== currentInfo.segmentStart
        ) {
          // Segment rotated without (or before) the SSE segment event.
          handleSegmentRotation()
          return
        }
        currentInfo = next
        infoUpdatedAt = Date.now()
        setInfo(next)
        setInfoUpdatedAtMs(infoUpdatedAt)
        schedulePoll(token)
        return
      }
      if (result.kind === "unavailable") {
        endSession(result.status)
        return
      }
      // Transient poll failure: keep the last known info and try again next tick.
      schedulePoll(token)
    }

    function handleSegmentRotation() {
      if (disposed || sessionEnded) return
      const el = getVideo()
      const intendedPlaying = el ? !el.paused : true
      warnPreviewSessionEnd("sse_segment", el)
      onStreamResetRef.current?.()
      startLiveConnect({ intendedPlaying, resetTimeline: true })
    }

    function completeAttach(
      token: number,
      el: HTMLVideoElement,
      seekRel: number | null,
      intendedPlaying: boolean,
      liveTarget: boolean
    ) {
      clearReady()
      setPendingTargetSec(null)
      if (seekRel != null && el.readyState >= HTMLMediaElement.HAVE_METADATA) {
        const ranges = previewBufferedRanges(el.buffered)
        const containing = ranges.find(
          (r) =>
            seekRel >= r.startSec - 0.05 && seekRel <= r.endSec + 0.05
        )
        if (containing) {
          const pad =
            el.paused && !intendedPlaying
              ? PREVIEW_EDGE_PAD_PAUSED_SEC
              : PREVIEW_EDGE_PAD_PLAYING_SEC
          const desired =
            liveTarget
              ? Math.max(containing.startSec, containing.endSec - pad)
              : Math.min(
                  Math.max(seekRel, containing.startSec),
                  Math.max(containing.startSec, containing.endSec - pad)
                )
          if (Math.abs(el.currentTime - desired) > 0.01) {
            programmaticSeek(el, desired)
          }
        } else if (ranges.length > 0) {
          const last = ranges[ranges.length - 1]
          const pad =
            el.paused && !intendedPlaying
              ? PREVIEW_EDGE_PAD_PAUSED_SEC
              : PREVIEW_EDGE_PAD_PLAYING_SEC
          const desired = Math.max(last.startSec, last.endSec - pad)
          if (Math.abs(el.currentTime - desired) > 0.01) {
            programmaticSeek(el, desired)
          }
        }
      }
      setLoadingState(false)
      if (intendedPlaying && el.paused) {
        void el.play().catch(() => {})
      }
      schedulePoll(token)
    }

    function attachMedia(args: {
      startSec: number
      targetSec: number
      token: number
      intendedPlaying: boolean
      liveTarget?: boolean
    }) {
      const { startSec, token } = args
      if (aborted(token)) return
      const el = getVideo()
      if (!el) return
      const targetSec = Math.max(args.startSec, args.targetSec)
      const liveTarget = !!args.liveTarget
      desiredPlaying = args.intendedPlaying

      closeStream()
      setLoadingState(true)
      const pendingRel = targetSec - startSec
      const hasPending = pendingRel > PREVIEW_MIN_PENDING_SEEK_SEC
      setPendingTargetSec(hasPending ? targetSec : null)
      resetVideoElement()

      streamStart = startSec
      setStreamStartSec(startSec)
      onStreamResetRef.current?.()

      const eventsUrl = apiClient.previewEventsUrl(rid, startSec)
      const es = new EventSource(eventsUrl, { withCredentials: true })
      eventSource = es
      es.onmessage = (msg) => {
        if (aborted(token)) return
        const raw = msg.data as string
        if (previewSseType(raw) === "segment") {
          handleSegmentRotation()
          return
        }
        const start = streamStart
        if (start != null) {
          const ts = previewSseTs(raw)
          // Events before the media stream start have no corresponding frame.
          if (ts != null && ts < start) return
        }
        onEventRef.current(raw, { streamStartSec: start })
      }
      es.onerror = () => {
        if (aborted(token)) return
        // Stop the browser's automatic EventSource reconnect: it would replay from
        // this connection's original `from` (duplicating events) instead of the
        // current playhead. Rebuild the stream instead so state/cursors reset.
        es.close()
        if (eventSource === es) eventSource = undefined
        void (async () => {
          const result = await fetchInfoWithRetry(
            undefined,
            token,
            PREVIEW_INFO_UNAVAILABLE_ATTEMPTS
          )
          if (aborted(token)) return
          if (result.kind === "unavailable") {
            endSession(result.status)
            return
          }
          scheduleRecover()
        })()
      }

      const autoplay = !hasPending && args.intendedPlaying
      void attachEngine(
        el,
        src,
        startSec,
        autoplay,
        () => {
          if (aborted(token)) return
          scheduleRecover()
        }
      )
        .then((cleanup) => {
          if (aborted(token)) {
            cleanup()
            return
          }
          engineCleanup = cleanup
        })
        .catch(() => {
          if (aborted(token)) return
          scheduleRecover()
        })

      // Wait for the engine to become ready; apply the pending absolute target when
      // it has been buffered (mirrors the requested T while playing from a keyframe).
      const startedAt = performance.now()
      const tick = () => {
        if (aborted(token)) {
          clearReady()
          return
        }
        const current = getVideo()
        if (!current) return
        const timedOut = performance.now() - startedAt > PREVIEW_READY_TIMEOUT_MS
        if (hasPending) {
          if (current.readyState >= HTMLMediaElement.HAVE_METADATA) {
            const ranges = previewBufferedRanges(current.buffered)
            const containing = ranges.find(
              (r) =>
                pendingRel >= r.startSec - 0.05 && pendingRel <= r.endSec + 0.05
            )
            if (containing) {
              completeAttach(token, current, pendingRel, args.intendedPlaying, liveTarget)
              return
            }
          }
          if (timedOut) {
            completeAttach(token, current, pendingRel, args.intendedPlaying, liveTarget)
          }
          return
        }
        if (
          current.readyState >= HTMLMediaElement.HAVE_CURRENT_DATA ||
          timedOut
        ) {
          completeAttach(token, current, null, args.intendedPlaying, liveTarget)
        }
      }
      const timer = window.setInterval(tick, PREVIEW_READY_POLL_MS)
      readyCleanup = () => window.clearInterval(timer)
      tick()
    }

    function startTargetConnect(
      targetSec: number,
      opts: {
        intendedPlaying: boolean
        liveTarget?: boolean
      }
    ) {
      if (disposed || sessionEnded) return
      const token = ++opToken
      clearPollTimer()
      clearRetryTimer()
      closeStream()
      setLoadingState(true)
      setPendingTargetSec(targetSec)
      resetVideoElement()
      void (async () => {
        const result = await fetchInfoWithRetry(
          targetSec,
          token,
          PREVIEW_INFO_UNAVAILABLE_ATTEMPTS
        )
        if (aborted(token)) return
        if (result.kind === "unavailable") {
          endSession(result.status)
          return
        }
        if (result.kind === "error") {
          scheduleRetry(() => startTargetConnect(targetSec, opts), PREVIEW_ATTACH_RETRY_MS)
          return
        }
        const next = result.info
        const edge = Math.max(next.startSec, next.edgeSec)
        const effectiveTarget = clampPreviewTarget(targetSec, next.startSec, edge)
        const resolved = clampPreviewTarget(
          next.resolvedStartSec ?? effectiveTarget,
          next.startSec,
          edge
        )
        currentInfo = next
        infoUpdatedAt = Date.now()
        setInfo(next)
        setInfoUpdatedAtMs(infoUpdatedAt)
        attachMedia({
          startSec: resolved,
          targetSec: effectiveTarget,
          token,
          intendedPlaying: opts.intendedPlaying,
          liveTarget: opts.liveTarget,
        })
      })()
    }

    function startLiveConnect(opts: {
      intendedPlaying: boolean
      resetTimeline: boolean
    }) {
      if (disposed || sessionEnded) return
      // A live connection always resumes chasing.
      chaseEnabled = true
      const token = ++opToken
      clearPollTimer()
      clearRetryTimer()
      closeStream()
      setLoadingState(true)
      setPendingTargetSec(null)
      resetVideoElement()
      if (opts.resetTimeline) {
        streamStart = null
        currentInfo = null
        infoUpdatedAt = 0
        setStreamStartSec(null)
        setInfo(null)
        setInfoUpdatedAtMs(0)
      }
      void (async () => {
        const infoResult = await fetchInfoWithRetry(
          undefined,
          token,
          PREVIEW_INFO_UNAVAILABLE_ATTEMPTS
        )
        if (aborted(token)) return
        if (infoResult.kind === "unavailable") {
          endSession(infoResult.status)
          return
        }
        if (infoResult.kind === "error") {
          scheduleRetry(() => startLiveConnect(opts), PREVIEW_ATTACH_RETRY_MS)
          return
        }
        const first = infoResult.info
        currentInfo = first
        infoUpdatedAt = Date.now()
        setInfo(first)
        setInfoUpdatedAtMs(infoUpdatedAt)
        const target = first.edgeSec
        const fromResult = await fetchInfoWithRetry(
          target,
          token,
          PREVIEW_INFO_UNAVAILABLE_ATTEMPTS
        )
        if (aborted(token)) return
        if (fromResult.kind === "unavailable") {
          endSession(fromResult.status)
          return
        }
        if (fromResult.kind === "error") {
          scheduleRetry(() => startLiveConnect(opts), PREVIEW_ATTACH_RETRY_MS)
          return
        }
        const next = fromResult.info
        const edge = Math.max(next.startSec, next.edgeSec)
        const effectiveTarget = clampPreviewTarget(target, next.startSec, edge)
        const resolved = clampPreviewTarget(
          next.resolvedStartSec ?? effectiveTarget,
          next.startSec,
          edge
        )
        currentInfo = next
        infoUpdatedAt = Date.now()
        setInfo(next)
        setInfoUpdatedAtMs(infoUpdatedAt)
        attachMedia({
          startSec: resolved,
          targetSec: effectiveTarget,
          token,
          intendedPlaying: opts.intendedPlaying,
          liveTarget: true,
        })
      })()
    }

    function scheduleRecover() {
      scheduleRetry(() => {
        if (disposed || sessionEnded) return
        recover()
      }, PREVIEW_ATTACH_RETRY_MS)
    }

    function recover() {
      if (disposed || sessionEnded) return
      const el = getVideo()
      const intendedPlaying = loadingLocal
        ? desiredPlaying
        : el
          ? !el.paused
          : desiredPlaying
      const info = currentInfo
      const playhead = streamStart != null && el ? streamStart + el.currentTime : null
      if (info && playhead != null) {
        const edge = previewEstimatedEdgeSec(info, infoUpdatedAt, Date.now())
        if (edge - playhead > PREVIEW_NEAR_LIVE_RECOVER_SEC) {
          startTargetConnect(clampPreviewTarget(playhead, info.startSec, edge), {
            intendedPlaying,
          })
          return
        }
      }
      startLiveConnect({ intendedPlaying, resetTimeline: false })
    }

    function seekToInternal(targetSec: number) {
      if (disposed || sessionEnded) return
      if (!Number.isFinite(targetSec)) return
      if (loadingLocal) return
      const info = currentInfo
      const start = streamStart
      const el = getVideo()
      if (!info || start == null || !el) return
      const edge = previewEstimatedEdgeSec(info, infoUpdatedAt, Date.now())
      const target = clampPreviewTarget(targetSec, info.startSec, edge)
      // A user seek further than PREVIEW_CHASE_PIN_SEC behind the estimated live
      // edge is "review": suspend chasing until goLive / seek back near the edge.
      chaseEnabled = edge - target <= PREVIEW_CHASE_PIN_SEC
      const plan = planPreviewSeek({
        targetSec: target,
        streamStartSec: start,
        buffered: previewBufferedRanges(el.buffered),
        edgeSec: edge,
        edgePadSec: el.paused
          ? PREVIEW_EDGE_PAD_PAUSED_SEC
          : PREVIEW_EDGE_PAD_PLAYING_SEC,
      })
      if (plan.kind === "seek") {
        if (Math.abs(el.currentTime - plan.currentTime) > 0.01) {
          el.currentTime = plan.currentTime
        }
        return
      }
      if (plan.kind === "reconnect") {
        startTargetConnect(target, {
          intendedPlaying: !el.paused,
        })
      }
    }

    function seekVideoTimeInternal(videoSec: number) {
      if (loadingLocal) return
      if (streamStart == null) return
      seekToInternal(streamStart + videoSec)
    }

    function goLiveInternal() {
      if (disposed || sessionEnded || loadingLocal) return
      chaseEnabled = true
      const info = currentInfo
      const el = getVideo()
      if (!info || !el) return
      const edge = previewEstimatedEdgeSec(info, infoUpdatedAt, Date.now())
      const target = clampPreviewTarget(edge, info.startSec, edge)
      const start = streamStart
      if (start == null) {
        startTargetConnect(target, {
          intendedPlaying: true,
          liveTarget: true,
        })
        return
      }
      const plan = planPreviewSeek({
        targetSec: target,
        streamStartSec: start,
        buffered: previewBufferedRanges(el.buffered),
        edgeSec: edge,
        edgePadSec: PREVIEW_EDGE_PAD_PLAYING_SEC,
      })
      if (plan.kind === "seek") {
        if (Math.abs(el.currentTime - plan.currentTime) > 0.01) {
          el.currentTime = plan.currentTime
        }
        if (el.paused) void el.play().catch(() => {})
        return
      }
      startTargetConnect(target, {
        intendedPlaying: true,
        liveTarget: true,
      })
    }

    actionsRef.current = {
      seekTo: seekToInternal,
      seekVideoTime: seekVideoTimeInternal,
      goLive: goLiveInternal,
    }

    startLiveConnect({ intendedPlaying: true, resetTimeline: true })
    chaseTimer = window.setInterval(chaseLiveBuffer, PREVIEW_CHASE_POLL_MS)

    return () => {
      disposed = true
      opToken += 1
      clearPollTimer()
      clearRetryTimer()
      clearChaseTimer()
      closeStream()
      actionsRef.current = null
    }
  }, [roomId, format, audioOnly, videoRef])

  const seekTo = useCallback((targetSec: number) => {
    actionsRef.current?.seekTo(targetSec)
  }, [])
  const seekVideoTime = useCallback((videoSec: number) => {
    actionsRef.current?.seekVideoTime(videoSec)
  }, [])
  const goLive = useCallback(() => {
    actionsRef.current?.goLive()
  }, [])

  return {
    info,
    infoUpdatedAtMs,
    streamStartSec,
    loading,
    pendingTargetSec,
    seekTo,
    seekVideoTime,
    goLive,
  }
}
