import { apiClient } from "@/lib/api"

/**
 * VOD playback progress memory (docs/PLAN-PLAYBACK-PROGRESS.md §1.1/§1.2).
 *
 * The server stores one record per normalized relative recording path and is
 * authoritative for the "finished" rule and capacity; these helpers mirror the
 * frozen HTTP contract and never surface request failures to the user.
 */

export type PlaybackProgressRecord = {
  path: string
  positionSec: number
  durationSec: number
  updatedAtMs: number
}

/** Positions below this are treated as "from the beginning" and clear any saved record. */
export const PLAYBACK_PROGRESS_MIN_RESUME_SEC = 5

/** While playing, save at most once per this interval (throttled by timeupdate). */
export const PLAYBACK_PROGRESS_SAVE_INTERVAL_MS = 5000

function finiteNonNegative(value: unknown): number | null {
  return typeof value === "number" && Number.isFinite(value) && value >= 0
    ? value
    : null
}

function parsePlaybackProgress(raw: unknown): PlaybackProgressRecord | null {
  if (!raw || typeof raw !== "object") return null
  const o = raw as Record<string, unknown>
  const positionSec = finiteNonNegative(o.positionSec)
  const durationSec = finiteNonNegative(o.durationSec)
  if (positionSec == null || durationSec == null) return null
  return {
    path: typeof o.path === "string" ? o.path : "",
    positionSec,
    durationSec,
    updatedAtMs:
      typeof o.updatedAtMs === "number" && Number.isFinite(o.updatedAtMs)
        ? o.updatedAtMs
        : 0,
  }
}

/** Same threshold as the server: the last max(1, min(10, duration * 0.02)) seconds. */
export function isPlaybackProgressFinished(
  positionSec: number,
  durationSec: number
): boolean {
  if (!Number.isFinite(positionSec)) return false
  if (!Number.isFinite(durationSec) || durationSec <= 0) return false
  const margin = Math.max(1, Math.min(10, durationSec * 0.02))
  return positionSec >= durationSec - margin
}

/**
 * A saved position is worth resuming when it is at least 5 seconds in and not
 * already inside the "finished" window (the backend drops such records).
 */
export function isResumablePlaybackPosition(
  positionSec: number,
  durationSec: number
): boolean {
  if (!Number.isFinite(positionSec) || positionSec < PLAYBACK_PROGRESS_MIN_RESUME_SEC) {
    return false
  }
  return !isPlaybackProgressFinished(positionSec, durationSec)
}

/** Formats a resume position as `hh:mm:ss` (when >= 1h) or `mm:ss`. */
export function formatPlaybackClock(seconds: number): string {
  const total = Math.max(0, Math.floor(Number.isFinite(seconds) ? seconds : 0))
  const h = Math.floor(total / 3600)
  const m = Math.floor((total % 3600) / 60)
  const s = total % 60
  const mm = m.toString().padStart(2, "0")
  const ss = s.toString().padStart(2, "0")
  return h > 0 ? `${h.toString().padStart(2, "0")}:${mm}:${ss}` : `${mm}:${ss}`
}

/**
 * GET `/playback/progress?path=` — returns null for 404 (no record) and for any
 * failure, so callers can treat "no record" and "memory unavailable" alike.
 */
export async function fetchPlaybackProgress(
  path: string
): Promise<PlaybackProgressRecord | null> {
  if (!path) return null
  let res: Response
  try {
    res = await fetch(apiClient.playbackProgressUrl(path), {
      method: "GET",
      credentials: "include",
      cache: "no-store",
    })
  } catch {
    return null
  }
  if (!res.ok) {
    await res.body?.cancel().catch(() => undefined)
    return null
  }
  try {
    return parsePlaybackProgress(await res.json())
  } catch {
    return null
  }
}

/**
 * PUT `/playback/progress` — best effort. `keepalive` keeps the request alive
 * across component unmount / page teardown.
 */
export async function savePlaybackProgress(
  target: { path: string; positionSec: number; durationSec: number },
  options?: { keepalive?: boolean }
): Promise<void> {
  const { path, positionSec, durationSec } = target
  if (!path || !Number.isFinite(positionSec) || positionSec < 0) return
  try {
    const res = await fetch(apiClient.playbackProgressUrl(), {
      method: "PUT",
      credentials: "include",
      keepalive: options?.keepalive === true,
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({
        path,
        positionSec,
        durationSec:
          Number.isFinite(durationSec) && durationSec > 0 ? durationSec : 0,
      }),
    })
    await res.body?.cancel().catch(() => undefined)
  } catch {
    // Progress memory is best-effort; ignore network / auth failures.
  }
}

/** DELETE `/playback/progress?path=` — best effort; 204 is the expected reply. */
export async function deletePlaybackProgress(
  path: string,
  options?: { keepalive?: boolean }
): Promise<void> {
  if (!path) return
  try {
    const res = await fetch(apiClient.playbackProgressUrl(path), {
      method: "DELETE",
      credentials: "include",
      keepalive: options?.keepalive === true,
    })
    await res.body?.cancel().catch(() => undefined)
  } catch {
    // Progress memory is best-effort; ignore network / auth failures.
  }
}
