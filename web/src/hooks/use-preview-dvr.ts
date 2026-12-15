import { useCallback, useEffect, useRef, useState, type RefObject } from "react"
import type { PreviewController } from "@/hooks/use-preview"
import {
  PREVIEW_BUFFER_EDGE_LIVE_SEC,
  PREVIEW_LIVE_MAX_LATENCY_SEC,
  previewDvrWindow,
  previewLiveHysteresis,
  previewRewindDepthSec,
  resetPreviewPlaybackRate,
} from "@/lib/preview-dvr"
import { clampPreviewTarget, previewEstimatedEdgeSec } from "@/lib/preview-seek"

export type PreviewDvrState = {
  /** Playhead (or pending seek target) in absolute segment time T. */
  positionSec: number
  /** Earliest rewindable position T (from /info). */
  startSec: number
  /** Live edge T (extrapolated between /info polls). */
  edgeSec: number
  /** Seconds behind the live edge (0 while LIVE). */
  behind: number
  /** Decoded rewind span in the browser MSE buffer (whole seconds, capped by keepSeconds). */
  bufferDepthSec: number
  nearLive: boolean
  /** True while resolving /info or rebuilding the media engine after an out-of-buffer seek. */
  loading: boolean
  /** True once info + stream start are known and the engine is attached. */
  ready: boolean
  seek: (targetSec: number) => void
  /** Seek to a position on the current <video> timeline (media-chrome / MediaSession). */
  seekVideoTime: (videoSec: number) => void
  goLive: () => void
}

type PreviewDvrSnapshot = Omit<PreviewDvrState, "seek" | "seekVideoTime" | "goLive">

function initialSnap(): PreviewDvrSnapshot {
  return {
    positionSec: 0,
    startSec: 0,
    edgeSec: 0,
    behind: 0,
    bufferDepthSec: 0,
    nearLive: false,
    loading: false,
    ready: false,
  }
}

export function usePreviewDvr(
  videoRef: RefObject<HTMLVideoElement | null>,
  enabled: boolean,
  keepSeconds: number,
  session: PreviewController
): PreviewDvrState {
  const [snap, setSnap] = useState<PreviewDvrSnapshot>(initialSnap)
  const snapRef = useRef(snap)
  snapRef.current = snap
  const liveRef = useRef(true)
  const sessionRef = useRef(session)
  sessionRef.current = session
  const keepSecondsRef = useRef(keepSeconds)
  keepSecondsRef.current = keepSeconds

  const applySnap = useCallback((next: PreviewDvrSnapshot) => {
    const prev = snapRef.current
    const eps = 0.02
    if (
      prev.nearLive === next.nearLive &&
      prev.loading === next.loading &&
      prev.ready === next.ready &&
      prev.bufferDepthSec === next.bufferDepthSec &&
      Math.abs(prev.positionSec - next.positionSec) < eps &&
      Math.abs(prev.edgeSec - next.edgeSec) < eps &&
      Math.abs(prev.startSec - next.startSec) < 0.01 &&
      Math.abs(prev.behind - next.behind) < eps
    ) {
      return
    }
    setSnap(next)
  }, [])

  const sync = useCallback(() => {
    const el = videoRef.current
    if (!el) return
    const s = sessionRef.current
    if (!enabled) {
      applySnap(initialSnap())
      return
    }
    const info = s.info
    const startSec = info ? info.startSec : 0
    const edgeSec = info
      ? Math.max(
          info.startSec,
          previewEstimatedEdgeSec(info, s.infoUpdatedAtMs, Date.now())
        )
      : startSec
    const streamStart = s.streamStartSec
    const prev = snapRef.current

    if (s.loading) {
      const fallback =
        streamStart != null ? streamStart + el.currentTime : prev.positionSec
      const target = s.pendingTargetSec ?? fallback
      const positionSec = info
        ? clampPreviewTarget(target, startSec, edgeSec)
        : Math.max(0, target)
      applySnap({
        positionSec,
        startSec,
        edgeSec,
        behind: Math.max(0, edgeSec - positionSec),
        bufferDepthSec: prev.bufferDepthSec,
        nearLive: false,
        loading: true,
        ready: false,
      })
      return
    }

    if (!info || streamStart == null) {
      applySnap({
        positionSec: prev.positionSec,
        startSec,
        edgeSec,
        behind: 0,
        bufferDepthSec: 0,
        nearLive: false,
        loading: s.loading,
        ready: false,
      })
      return
    }

    const playhead = streamStart + el.currentTime
    const clamped = clampPreviewTarget(playhead, startSec, edgeSec)
    const w = previewDvrWindow(el)
    const depth = previewRewindDepthSec(w, keepSecondsRef.current)

    let nearLive: boolean
    let positionSec: number
    if (el.paused) {
      // Never show LIVE while paused — edge seeks stay scrubbable.
      nearLive = false
      positionSec = clamped
    } else {
      const behindRaw = Math.max(0, edgeSec - playhead)
      // LIVE when close to the server edge (hysteresis), OR when the playhead is at
      // the browser buffer's end while the server edge is still within the latency cap
      // (real server→browser latency can exceed the hysteresis thresholds).
      const nearBufferedEdge =
        w != null &&
        Math.max(0, w.end - el.currentTime) <= PREVIEW_BUFFER_EDGE_LIVE_SEC &&
        behindRaw <= PREVIEW_LIVE_MAX_LATENCY_SEC
      nearLive =
        previewLiveHysteresis(behindRaw, liveRef.current) || nearBufferedEdge
      if (nearLive) {
        resetPreviewPlaybackRate(el)
      }
      liveRef.current = nearLive
      positionSec = nearLive ? edgeSec : clamped
    }
    const behind = nearLive ? 0 : Math.max(0, edgeSec - positionSec)
    applySnap({
      positionSec,
      startSec,
      edgeSec,
      behind,
      bufferDepthSec: Math.floor(depth),
      nearLive,
      loading: false,
      ready: true,
    })
  }, [applySnap, enabled, videoRef])

  const syncRef = useRef(sync)
  syncRef.current = sync

  useEffect(() => {
    liveRef.current = true
    syncRef.current()
  }, [enabled])

  useEffect(() => {
    if (!enabled) {
      syncRef.current()
      return
    }
    const el = videoRef.current
    if (!el) return
    const onSync = () => syncRef.current()
    el.addEventListener("timeupdate", onSync)
    el.addEventListener("seeked", onSync)
    el.addEventListener("pause", onSync)
    el.addEventListener("play", onSync)
    el.addEventListener("progress", onSync)
    el.addEventListener("loadedmetadata", onSync)
    el.addEventListener("canplay", onSync)
    // While paused timeupdate stops; keep the live edge / loading state fresh.
    const timer = window.setInterval(onSync, 500)
    syncRef.current()
    return () => {
      el.removeEventListener("timeupdate", onSync)
      el.removeEventListener("seeked", onSync)
      el.removeEventListener("pause", onSync)
      el.removeEventListener("play", onSync)
      el.removeEventListener("progress", onSync)
      el.removeEventListener("loadedmetadata", onSync)
      el.removeEventListener("canplay", onSync)
      window.clearInterval(timer)
    }
  }, [enabled, videoRef])

  useEffect(() => {
    if (!enabled) return
    syncRef.current()
  }, [
    enabled,
    session.info,
    session.infoUpdatedAtMs,
    session.streamStartSec,
    session.loading,
    session.pendingTargetSec,
  ])

  const seek = useCallback(
    (targetSec: number) => {
      const s = sessionRef.current
      if (!Number.isFinite(targetSec) || s.loading) return
      liveRef.current = false
      const info = s.info
      if (info && s.streamStartSec != null) {
        const startSec = info.startSec
        const edgeSec = Math.max(
          info.startSec,
          previewEstimatedEdgeSec(info, s.infoUpdatedAtMs, Date.now())
        )
        const clamped = clampPreviewTarget(targetSec, startSec, edgeSec)
        const prev = snapRef.current
        applySnap({
          positionSec: clamped,
          startSec,
          edgeSec,
          behind: Math.max(0, edgeSec - clamped),
          bufferDepthSec: prev.bufferDepthSec,
          nearLive: false,
          loading: prev.loading,
          ready: prev.ready,
        })
      }
      s.seekTo(targetSec)
    },
    [applySnap]
  )

  const seekVideoTime = useCallback(
    (videoSec: number) => {
      const s = sessionRef.current
      if (s.streamStartSec == null) return
      seek(s.streamStartSec + videoSec)
    },
    [seek]
  )

  const goLive = useCallback(() => {
    const s = sessionRef.current
    if (s.loading) return
    liveRef.current = true
    const el = videoRef.current
    if (el) resetPreviewPlaybackRate(el)
    s.goLive()
  }, [])

  return { ...snap, seek, seekVideoTime, goLive }
}
