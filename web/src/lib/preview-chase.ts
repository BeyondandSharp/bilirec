/**
 * Marks programmatic `<video>` seeks issued by preview live-buffer chasing and
 * initial attach alignment (docs/PLAN-PLAYBACK-PROGRESS.md §2).
 *
 * Those seeks must not be treated as user seeks by `DanmakuVideoPlayer`: the
 * on-screen danmaku and overlay cursor continue seamlessly. The marker carries
 * a timestamp so a later user seek (slider / media-chrome / keyboard /
 * MediaSession) is not misclassified; it expires after
 * `PREVIEW_PROGRAMMATIC_SEEK_TTL_MS`.
 */

export const PREVIEW_PROGRAMMATIC_SEEK_TTL_MS = 500

const programmaticSeekAtMs = new WeakMap<HTMLMediaElement, number>()

/** Marks a programmatic seek on `el`; valid for 500ms. */
export function markPreviewProgrammaticSeek(
  el: HTMLMediaElement,
  nowMs: number = Date.now()
): void {
  programmaticSeekAtMs.set(el, nowMs)
}

/**
 * True when `el`'s current seeking/seeked event belongs to a programmatic seek
 * marked within the last 500ms. Expired entries are dropped lazily.
 */
export function isPreviewProgrammaticSeek(
  el: HTMLMediaElement,
  nowMs: number = Date.now()
): boolean {
  const markedAt = programmaticSeekAtMs.get(el)
  if (markedAt == null) return false
  if (nowMs - markedAt > PREVIEW_PROGRAMMATIC_SEEK_TTL_MS) {
    programmaticSeekAtMs.delete(el)
    return false
  }
  return true
}

/**
 * Same check as {@link isPreviewProgrammaticSeek}, for the `seeked` handler: it
 * also clears the marker so a user seek issued right after the programmatic one
 * is classified as a user seek. A programmatic seek that never fires `seeked`
 * still expires after the TTL.
 */
export function consumePreviewProgrammaticSeek(
  el: HTMLMediaElement,
  nowMs: number = Date.now()
): boolean {
  const programmatic = isPreviewProgrammaticSeek(el, nowMs)
  programmaticSeekAtMs.delete(el)
  return programmatic
}
