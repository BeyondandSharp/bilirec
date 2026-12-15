import { apiClient } from "@/lib/api"

/**
 * Preview absolute-timeline contract (docs/PLAN-PREVIEW-SEEK.md §1.4).
 *
 * All positions are segment-absolute seconds `T`: the same clock the backend
 * uses for `startSec` / `edgeSec` / `originSec` and for event `ts` values.
 * The `<video>` element timeline is stream-relative: `T = streamStartSec + currentTime`.
 */

export type PreviewFormat = "flv" | "ts" | "fmp4"

export type PreviewInfo = {
  format: PreviewFormat
  audioOnly: boolean
  /** Earliest rewindable position T in the current segment. */
  startSec: number
  /** Live edge T of the current segment (as observed when /info answered). */
  edgeSec: number
  /** T corresponding to media timestamp 0. */
  originSec: number
  /** ISO timestamp of the current segment start. */
  segmentStart: string
  /** Resolved keyframe T for a `?from=` request (only present when `from` was sent). */
  resolvedStartSec?: number
}

/** Narrows a stream format string to a preview-supported format, or null. */
export function previewFormatOf(format: string | null | undefined): PreviewFormat | null {
  switch (format) {
    case "flv":
    case "ts":
    case "fmp4":
      return format
    default:
      return null
  }
}

function finiteNumber(value: unknown): number | null {
  return typeof value === "number" && Number.isFinite(value) ? value : null
}

/** Validates a `/preview/rooms/:roomID/info` JSON payload; returns null when malformed. */
export function parsePreviewInfo(raw: unknown): PreviewInfo | null {
  if (!raw || typeof raw !== "object") return null
  const o = raw as Record<string, unknown>
  const format = previewFormatOf(typeof o.format === "string" ? o.format : null)
  if (!format) return null
  const startSec = finiteNumber(o.startSec)
  const edgeSec = finiteNumber(o.edgeSec)
  const originSec = finiteNumber(o.originSec)
  if (startSec == null || edgeSec == null || originSec == null) return null
  const segmentStart = typeof o.segmentStart === "string" ? o.segmentStart : ""
  const resolvedStartSec = finiteNumber(o.resolvedStartSec)
  return {
    format,
    audioOnly: o.audioOnly === true,
    startSec,
    edgeSec,
    originSec,
    segmentStart,
    ...(resolvedStartSec != null ? { resolvedStartSec } : {}),
  }
}

export type PreviewInfoResult =
  | { kind: "ok"; info: PreviewInfo }
  /** 409: no previewable segment; 404: backend predates the preview routes. */
  | { kind: "unavailable"; status: number }
  | { kind: "error"; status: number }

/**
 * Fetches `/preview/rooms/:roomID/info` (optionally resolving `from`).
 * 409/404 are reported as `unavailable` so callers can end the preview session.
 */
export async function fetchPreviewInfo(
  roomId: number,
  fromSec?: number,
  signal?: AbortSignal
): Promise<PreviewInfoResult> {
  let res: Response
  try {
    res = await fetch(apiClient.previewInfoUrl(roomId, fromSec), {
      credentials: "include",
      cache: "no-store",
      signal,
    })
  } catch {
    return { kind: "error", status: 0 }
  }
  if (res.status === 409 || res.status === 404) {
    await res.body?.cancel().catch(() => undefined)
    return { kind: "unavailable", status: res.status }
  }
  if (!res.ok) {
    await res.body?.cancel().catch(() => undefined)
    return { kind: "error", status: res.status }
  }
  let payload: unknown
  try {
    payload = await res.json()
  } catch {
    return { kind: "error", status: res.status }
  }
  const info = parsePreviewInfo(payload)
  return info ? { kind: "ok", info } : { kind: "error", status: res.status }
}

/** Extracts a numeric `ts` from one SSE/JSONL line (null for meta or malformed lines). */
export function previewSseTs(raw: string): number | null {
  try {
    const obj = JSON.parse(raw) as { ts?: unknown }
    return typeof obj.ts === "number" && Number.isFinite(obj.ts) ? obj.ts : null
  } catch {
    return null
  }
}

/**
 * Upper bound for extrapolating an `/info` edge between polls. Keeps the slider / LIVE
 * state from jumping at each poll while bounding drift if polling stalls.
 */
export const PREVIEW_EDGE_MAX_EXTRAPOLATION_SEC = 2

/**
 * Current live edge estimate: the last `/info` edge plus wall-clock time elapsed
 * since it was fetched (bounded). The recording edge advances in real time.
 */
export function previewEstimatedEdgeSec(
  info: PreviewInfo,
  infoUpdatedAtMs: number,
  nowMs: number
): number {
  if (!Number.isFinite(infoUpdatedAtMs) || infoUpdatedAtMs <= 0) {
    return Math.max(info.startSec, info.edgeSec)
  }
  const elapsedSec = Math.max(0, (nowMs - infoUpdatedAtMs) / 1000)
  const extra = Math.min(PREVIEW_EDGE_MAX_EXTRAPOLATION_SEC, elapsedSec)
  return Math.max(info.startSec, info.edgeSec + extra)
}

/** Clamps an absolute target T into [startSec, edgeSec]. */
export function clampPreviewTarget(targetSec: number, startSec: number, edgeSec: number): number {
  const lo = Number.isFinite(startSec) ? startSec : 0
  const hi = Math.max(lo, Number.isFinite(edgeSec) ? edgeSec : lo)
  if (!Number.isFinite(targetSec)) return lo
  return Math.min(hi, Math.max(lo, targetSec))
}

export type PreviewTimeRange = { startSec: number; endSec: number }

type TimeRangesLike = {
  readonly length: number
  start(index: number): number
  end(index: number): number
}

/** Snapshots buffered ranges in stream-relative seconds (video timeline). */
export function previewBufferedRanges(ranges: TimeRangesLike): PreviewTimeRange[] {
  const out: PreviewTimeRange[] = []
  for (let i = 0; i < ranges.length; i++) {
    try {
      const startSec = ranges.start(i)
      const endSec = ranges.end(i)
      if (Number.isFinite(startSec) && Number.isFinite(endSec) && endSec >= startSec) {
        out.push({ startSec, endSec })
      }
    } catch {
      // A range may disappear between calls while the SourceBuffer trims.
    }
  }
  return out
}

/** How close to the live edge a target must be to seek to the buffered edge instead of reconnecting. */
export const PREVIEW_BUFFER_EDGE_SLACK_SEC = 1.5

/** Tolerance used to treat a target as lying inside a buffered range. */
export const PREVIEW_BUFFER_SEEK_EPS_SEC = 0.05

export type PreviewSeekPlan =
  /** Nothing to do (invalid input or session not attached yet). */
  | { kind: "none" }
  /** Target lies inside the current MSE buffer: seek the <video> directly. */
  | { kind: "seek"; currentTime: number; targetSec: number }
  /** Target lies outside the current MSE buffer: reattach /media and /events from T. */
  | { kind: "reconnect"; targetSec: number }

/**
 * Decides whether an absolute target T can be reached inside the currently buffered
 * MSE window (`currentTime = T - streamStartSec`) or requires a server reattach.
 *
 * `buffered` ranges are stream-relative (video timeline). `edgeSec` is the estimated
 * live edge in absolute time; targets within `liveEdgeSlackSec` of the live edge may
 * be clamped to the buffered edge instead of forcing a reconnect (poll/network lag).
 */
export function planPreviewSeek(params: {
  targetSec: number
  streamStartSec: number | null
  buffered: readonly PreviewTimeRange[]
  edgeSec: number
  edgePadSec: number
  liveEdgeSlackSec?: number
  epsSec?: number
}): PreviewSeekPlan {
  const {
    targetSec,
    streamStartSec,
    buffered,
    edgeSec,
    edgePadSec,
    liveEdgeSlackSec = PREVIEW_BUFFER_EDGE_SLACK_SEC,
    epsSec = PREVIEW_BUFFER_SEEK_EPS_SEC,
  } = params
  if (!Number.isFinite(targetSec)) return { kind: "none" }
  if (streamStartSec == null || !Number.isFinite(streamStartSec)) {
    return { kind: "reconnect", targetSec }
  }
  const rel = targetSec - streamStartSec
  const pad = Math.max(0, edgePadSec)

  let containing: PreviewTimeRange | null = null
  for (const range of buffered) {
    if (rel >= range.startSec - epsSec && rel <= range.endSec + epsSec) {
      containing = range
      break
    }
  }
  if (containing) {
    const desired = Math.min(
      Math.max(rel, containing.startSec),
      Math.max(containing.startSec, containing.endSec - pad)
    )
    return { kind: "seek", currentTime: desired, targetSec }
  }

  // Target sits at the live edge but the browser buffer ends slightly earlier.
  if (buffered.length > 0 && targetSec >= edgeSec - liveEdgeSlackSec) {
    const last = buffered[buffered.length - 1]
    if (last.endSec >= rel - liveEdgeSlackSec) {
      const desired = Math.max(last.startSec, last.endSec - pad)
      return { kind: "seek", currentTime: desired, targetSec }
    }
  }

  return { kind: "reconnect", targetSec }
}
