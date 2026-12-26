import { useEffect, useRef, type RefObject } from "react"
import type { PreviewDvrState } from "@/hooks/use-preview-dvr"

/** What the gesture HUD shows while a swipe is in progress. */
export type PlaybackGestureHudState =
  | {
      kind: "seek"
      /** Signed offset from the position at gesture start, in seconds. */
      deltaSec: number
      /** Target after clamping (VOD: media time; preview: absolute segment time T). */
      targetSec: number
      /** Media duration for VOD; null for preview. */
      durationSec: number | null
      /** Seconds behind the live edge for preview; null for VOD. */
      behindLiveSec: number | null
    }
  | { kind: "volume"; percent: number }

/** Movement (CSS px) before a touch is locked to one axis. */
const SLOP_PX = 12
/** A full-width horizontal swipe moves at most / at least this many seconds. */
const SEEK_SPAN_MAX_SEC = 90
const SEEK_SPAN_MIN_SEC = 10
/** Vertical travel that maps to the full range, even on a short picture box. */
const VERTICAL_TRAVEL_MIN_PX = 160
/** Two touch taps inside this window and distance toggle play/pause. */
const DOUBLE_TAP_MS = 300
const DOUBLE_TAP_DISTANCE_PX = 60
/** A press held longer than this is a hold, not a tap. */
const TAP_MAX_MS = 500

type GestureMode = "seek" | "volume"

type ActiveGesture = {
  pointerId: number
  startX: number
  startY: number
  startTime: number
  rect: DOMRect
  mode: GestureMode | null
  seekStartSec: number
  seekMinSec: number
  seekMaxSec: number
  seekSpanSec: number
  seekTargetSec: number | null
  startValue: number
}

/** Touches that start on controls, sliders or the chat list are left to those elements. */
const IGNORE_SELECTOR =
  'button, input, a, [role="slider"], [role="menu"], [data-playback-gesture="ignore"], .bilirec-playback-controls-chrome'

function clamp(value: number, min: number, max: number): number {
  return Math.min(max, Math.max(min, value))
}

function seekSpanSec(windowSec: number): number {
  return clamp(windowSec * 0.5, SEEK_SPAN_MIN_SEC, SEEK_SPAN_MAX_SEC)
}

/** iOS Safari keeps `volume` at 1 and ignores assignments; probe before promising a volume swipe. */
function canSetVolume(video: HTMLVideoElement): boolean {
  const before = video.volume
  const probe = before > 0.5 ? 0.4 : 0.6
  video.volume = probe
  const supported = Math.abs(video.volume - probe) < 0.01
  video.volume = before
  return supported
}

/**
 * Gestures on the video picture:
 * - horizontal swipe → progress (preview: DVR timeline, playback: media time)
 * - vertical swipe on the right half → volume (the left half is left alone)
 * - double tap / mouse double-click → play/pause
 *
 * Seeking is committed on release so a drag does not rebuild the preview media
 * engine on every step. Mouse drags are ignored; the picture must have
 * `touch-action: none` so the browser does not cancel the pointer stream.
 */
export function usePlaybackGestures({
  stageRef,
  videoRef,
  dvrRef,
  onHud,
  onHudHide,
  onVolumeUnsupported,
}: {
  stageRef: RefObject<HTMLElement | null>
  videoRef: RefObject<HTMLVideoElement | null>
  /** Latest preview DVR state; pass null for recorded playback. */
  dvrRef: RefObject<PreviewDvrState | null> | null
  onHud: (hud: PlaybackGestureHudState) => void
  onHudHide: (delayMs: number) => void
  /** Called when the platform refuses volume changes (iOS Safari: system volume only). */
  onVolumeUnsupported?: () => void
}) {
  const onHudRef = useRef(onHud)
  onHudRef.current = onHud
  const onHudHideRef = useRef(onHudHide)
  onHudHideRef.current = onHudHide
  const onVolumeUnsupportedRef = useRef(onVolumeUnsupported)
  onVolumeUnsupportedRef.current = onVolumeUnsupported

  useEffect(() => {
    const stage = stageRef.current
    if (!stage) return

    let active: ActiveGesture | null = null
    let lastTap: { time: number; x: number; y: number } | null = null
    let lastPointerDownType = ""

    const togglePlayPause = () => {
      const video = videoRef.current
      if (!video) return
      if (video.paused) {
        void video.play().catch(() => {})
      } else {
        video.pause()
      }
    }

    const isOnPicture = (target: EventTarget | null, x: number, y: number): boolean => {
      if (target instanceof Element && target.closest(IGNORE_SELECTOR)) return false
      const video = videoRef.current
      if (!video) return false
      const rect = video.getBoundingClientRect()
      if (rect.width <= 0 || rect.height <= 0) return false
      return x >= rect.left && x <= rect.right && y >= rect.top && y <= rect.bottom
    }

    const registerTap = (event: PointerEvent) => {
      const prev = lastTap
      if (
        prev &&
        event.timeStamp - prev.time <= DOUBLE_TAP_MS &&
        Math.hypot(event.clientX - prev.x, event.clientY - prev.y) <= DOUBLE_TAP_DISTANCE_PX
      ) {
        lastTap = null
        togglePlayPause()
        return
      }
      lastTap = { time: event.timeStamp, x: event.clientX, y: event.clientY }
    }

    // Touch double-tap is detected from tap pairs above; only real mouse
    // double-clicks use the native event (touch-synthesized dblclick must not
    // toggle a second time).
    const onDblClick = (event: MouseEvent) => {
      if (lastPointerDownType !== "mouse") return
      if (!isOnPicture(event.target, event.clientX, event.clientY)) return
      togglePlayPause()
    }

    const resolveSeek = (): Pick<
      ActiveGesture,
      "seekStartSec" | "seekMinSec" | "seekMaxSec" | "seekSpanSec"
    > | null => {
      const video = videoRef.current
      if (!video) return null
      const dvr = dvrRef?.current
      if (dvrRef) {
        if (!dvr || dvr.loading || !dvr.ready) return null
        const max = Math.max(dvr.startSec, dvr.edgeSec)
        if (max - dvr.startSec < 1) return null
        return {
          seekStartSec: dvr.positionSec,
          seekMinSec: dvr.startSec,
          seekMaxSec: max,
          seekSpanSec: seekSpanSec(max - dvr.startSec),
        }
      }
      const duration = video.duration
      if (!Number.isFinite(duration) || duration <= 0) return null
      return {
        seekStartSec: video.currentTime,
        seekMinSec: 0,
        seekMaxSec: duration,
        seekSpanSec: seekSpanSec(duration),
      }
    }

    const lock = (gesture: ActiveGesture, dx: number, dy: number): boolean => {
      const video = videoRef.current
      if (!video) return false
      if (Math.abs(dx) >= Math.abs(dy)) {
        const seek = resolveSeek()
        if (!seek) return false
        gesture.mode = "seek"
        Object.assign(gesture, seek)
        return true
      }
      const leftHalf = gesture.startX < gesture.rect.left + gesture.rect.width / 2
      if (leftHalf) return false
      if (!canSetVolume(video)) {
        onVolumeUnsupportedRef.current?.()
        return false
      }
      gesture.mode = "volume"
      gesture.startValue = video.muted ? 0 : video.volume
      return true
    }

    const apply = (gesture: ActiveGesture, dx: number, dy: number) => {
      const video = videoRef.current
      if (!video) return
      if (gesture.mode === "seek") {
        const raw = gesture.seekStartSec + (dx / gesture.rect.width) * gesture.seekSpanSec
        const target = clamp(raw, gesture.seekMinSec, gesture.seekMaxSec)
        gesture.seekTargetSec = target
        onHudRef.current({
          kind: "seek",
          deltaSec: target - gesture.seekStartSec,
          targetSec: target,
          durationSec: dvrRef ? null : gesture.seekMaxSec,
          behindLiveSec: dvrRef ? Math.max(0, gesture.seekMaxSec - target) : null,
        })
        return
      }
      const travel = Math.max(VERTICAL_TRAVEL_MIN_PX, gesture.rect.height)
      const value = clamp(gesture.startValue - dy / travel, 0, 1)
      video.volume = value
      if (value > 0 && video.muted) video.muted = false
      onHudRef.current({ kind: "volume", percent: Math.round(value * 100) })
    }

    const onPointerDown = (event: PointerEvent) => {
      lastPointerDownType = event.pointerType
      if (active) {
        // Second finger: a pinch is not a swipe.
        active = null
        onHudHideRef.current(0)
        return
      }
      if (event.pointerType === "mouse" || !event.isPrimary) return
      if (!isOnPicture(event.target, event.clientX, event.clientY)) return
      const video = videoRef.current
      if (!video) return
      active = {
        pointerId: event.pointerId,
        startX: event.clientX,
        startY: event.clientY,
        startTime: event.timeStamp,
        rect: video.getBoundingClientRect(),
        mode: null,
        seekStartSec: 0,
        seekMinSec: 0,
        seekMaxSec: 0,
        seekSpanSec: 0,
        seekTargetSec: null,
        startValue: 0,
      }
    }

    const onPointerMove = (event: PointerEvent) => {
      const gesture = active
      if (!gesture || gesture.pointerId !== event.pointerId) return
      const dx = event.clientX - gesture.startX
      const dy = event.clientY - gesture.startY
      if (gesture.mode == null) {
        if (Math.max(Math.abs(dx), Math.abs(dy)) < SLOP_PX) return
        if (!lock(gesture, dx, dy)) {
          active = null
          return
        }
        // A swipe between two taps breaks the double-tap pair.
        lastTap = null
      }
      apply(gesture, dx, dy)
    }

    const onPointerUp = (event: PointerEvent) => {
      const gesture = active
      if (!gesture || gesture.pointerId !== event.pointerId) return
      active = null
      if (gesture.mode == null) {
        if (event.timeStamp - gesture.startTime <= TAP_MAX_MS) registerTap(event)
        return
      }
      // A swipe is not a tap: keep the portrait tap layer from toggling the chrome.
      event.stopPropagation()
      const video = videoRef.current
      if (gesture.mode === "seek" && gesture.seekTargetSec != null) {
        const dvr = dvrRef?.current
        if (dvrRef) {
          dvr?.seek(gesture.seekTargetSec)
        } else if (video) {
          const duration = video.duration
          const max = Number.isFinite(duration) && duration > 0 ? duration : gesture.seekTargetSec
          video.currentTime = clamp(gesture.seekTargetSec, 0, max)
        }
      }
      onHudHideRef.current(700)
    }

    const onPointerCancel = (event: PointerEvent) => {
      if (!active || active.pointerId !== event.pointerId) return
      active = null
      onHudHideRef.current(0)
    }

    stage.addEventListener("pointerdown", onPointerDown, true)
    stage.addEventListener("pointermove", onPointerMove, true)
    stage.addEventListener("pointerup", onPointerUp, true)
    stage.addEventListener("pointercancel", onPointerCancel, true)
    stage.addEventListener("dblclick", onDblClick, true)
    return () => {
      stage.removeEventListener("pointerdown", onPointerDown, true)
      stage.removeEventListener("pointermove", onPointerMove, true)
      stage.removeEventListener("pointerup", onPointerUp, true)
      stage.removeEventListener("pointercancel", onPointerCancel, true)
      stage.removeEventListener("dblclick", onDblClick, true)
    }
  }, [stageRef, videoRef, dvrRef])
}
