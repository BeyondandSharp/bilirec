/**
 * Hysteresis for the LIVE badge / slider pin (absolute-timeline preview).
 * `behind` is measured against the server live edge: edgeSec - (streamStartSec + currentTime).
 * - LEAVE: while already LIVE, stay on the LIVE badge only within this delay; ~1s lag shows `-0:01`.
 * - ENTER: after the user seeks away, only snap back to LIVE when this close to the live edge
 *   (keeps -0:01 ~ -0:02 scrub positions stable instead of treating them as LIVE).
 */
export const PREVIEW_LIVE_ENTER_SEC = 0.4
export const PREVIEW_LIVE_LEAVE_SEC = 0.9

/**
 * Distance from the browser's buffered end (`previewDvrWindow(el).end`) within which
 * the playhead still counts as LIVE. This is the fallback for the server-edge check:
 * the playhead cannot get closer to the server edge than the real server→browser
 * network/decode latency, so a large but stable latency must not permanently hide LIVE.
 */
export const PREVIEW_BUFFER_EDGE_LIVE_SEC = 0.4

/**
 * Upper bound on the latency tolerated by the buffer-edge LIVE fallback. If the
 * playhead falls further than this behind the server edge, the stream is genuinely
 * behind live (not just network latency) and the buffer-edge check does not apply.
 */
export const PREVIEW_LIVE_MAX_LATENCY_SEC = 5

/** Keep the playhead off the live buffer edge while paused (avoids endless waiting/spinner). */
export const PREVIEW_EDGE_PAD_PLAYING_SEC = 0.08
export const PREVIEW_EDGE_PAD_PAUSED_SEC = 0.45

/** At the live edge, pull fast-forward back to 1x; slower-than-real-time speeds are kept. */
export function resetPreviewPlaybackRate(el: HTMLMediaElement): void {
  if (el.playbackRate > 1) {
    el.playbackRate = 1
  }
}

/** Live-edge DVR window (last MSE range): rewind start → current buffer end. */
export function previewDvrWindow(el: HTMLMediaElement): { start: number; end: number } | null {
  const b = el.buffered
  if (b.length === 0) return null
  const i = b.length - 1
  return { start: b.start(i), end: b.end(i) }
}

/** Decoded rewind depth in the browser MSE buffer (instant rewind, capped by keepSeconds). */
export function previewRewindDepthSec(
  window: { start: number; end: number } | null,
  keepSec: number
): number {
  if (!window) return 0
  return Math.min(keepSec, Math.max(0, window.end - window.start))
}

export function previewLiveHysteresis(behind: number, wasLive: boolean): boolean {
  return behind <= (wasLive ? PREVIEW_LIVE_LEAVE_SEC : PREVIEW_LIVE_ENTER_SEC)
}

function formatPreviewClock(sec: number): string {
  const s = Math.max(0, Math.floor(sec))
  const h = Math.floor(s / 3600)
  const m = Math.floor((s % 3600) / 60)
  const r = s % 60
  if (h > 0) {
    return `${h.toString().padStart(2, "0")}:${m.toString().padStart(2, "0")}:${r.toString().padStart(2, "0")}`
  }
  return `${m.toString().padStart(2, "0")}:${r.toString().padStart(2, "0")}`
}

export function formatPreviewDelay(behindSec: number): string {
  return `-${formatPreviewClock(behindSec)}`
}

/** Elapsed rewindable buffer length (0 → configured max), same style as delay. */
export function formatPreviewBufferDepth(depthSec: number): string {
  return formatPreviewDelay(depthSec)
}
