import {
  useEffect,
  useRef,
  useState,
  type CSSProperties,
  type PointerEvent,
} from "react"
import { useTranslation } from "react-i18next"
import type { PreviewDvrState } from "@/hooks/use-preview-dvr"
import { formatPreviewBufferDepth, formatPreviewDelay } from "@/lib/preview-dvr"
import { cn } from "@/lib/utils"

/** Delay before a keyboard-driven range change is committed (avoids a seek per key repeat). */
const KEYBOARD_SEEK_DEBOUNCE_MS = 180

const SLIDER_KEYS = new Set([
  "ArrowLeft",
  "ArrowRight",
  "ArrowUp",
  "ArrowDown",
  "Home",
  "End",
  "PageUp",
  "PageDown",
])

/**
 * Absolute-timeline preview progress bar (startSec..edgeSec).
 *
 * Dragging only updates the local scrub value; the seek/reconnect is committed on
 * pointer release or after a short keyboard debounce so dragging does not rebuild
 * the media engine on every step.
 */
export function PreviewDvrRange({
  dvr,
  className,
}: {
  dvr: PreviewDvrState
  className?: string
}) {
  const { t } = useTranslation()
  const [scrub, setScrub] = useState<number | null>(null)
  const inputRef = useRef<HTMLInputElement>(null)
  const draggingRef = useRef(false)
  const commitTimerRef = useRef(0)

  const min = dvr.startSec
  const max = Math.max(dvr.startSec, dvr.edgeSec)
  const span = max - min
  const slider = Math.min(max, Math.max(min, scrub ?? dvr.positionSec))
  const pct = span > 0 ? ((slider - min) / span) * 100 : 100

  useEffect(
    () => () => {
      window.clearTimeout(commitTimerRef.current)
    },
    []
  )

  useEffect(() => {
    const input = inputRef.current
    if (!input) return
    // Native target-phase listener: React's delegated keydown handler runs after the
    // event has already bubbled to media-controller, so stopPropagation there is too late.
    const onKeyDown = (event: KeyboardEvent) => {
      if (SLIDER_KEYS.has(event.key)) event.stopPropagation()
    }
    input.addEventListener("keydown", onKeyDown)
    return () => input.removeEventListener("keydown", onKeyDown)
  }, [])

  const commit = (value: number) => {
    window.clearTimeout(commitTimerRef.current)
    commitTimerRef.current = 0
    if (!Number.isFinite(value)) return
    const clamped = Math.min(max, Math.max(min, value))
    setScrub(null)
    dvr.seek(clamped)
  }

  const scheduleCommit = (value: number) => {
    window.clearTimeout(commitTimerRef.current)
    commitTimerRef.current = window.setTimeout(() => {
      commitTimerRef.current = 0
      commit(value)
    }, KEYBOARD_SEEK_DEBOUNCE_MS)
  }

  const onPointerDown = (event: PointerEvent<HTMLInputElement>) => {
    window.clearTimeout(commitTimerRef.current)
    commitTimerRef.current = 0
    draggingRef.current = true
    setScrub(event.currentTarget.valueAsNumber)
  }

  const endScrub = (event: PointerEvent<HTMLInputElement>, shouldCommit: boolean) => {
    if (!draggingRef.current) {
      // Pointer-up without a preceding pointer-down on the input (e.g. synthetic click):
      // still commit the resulting value once.
      const value = event.currentTarget.valueAsNumber
      if (shouldCommit && Number.isFinite(value)) scheduleCommit(value)
      return
    }
    draggingRef.current = false
    const value = event.currentTarget.valueAsNumber
    if (shouldCommit) commit(value)
    else setScrub(null)
  }

  return (
    <input
      ref={inputRef}
      type="range"
      className={cn(
        "bilirec-preview-dvr w-full min-w-0",
        dvr.loading && "opacity-60",
        className
      )}
      min={min}
      max={max}
      step={0.1}
      value={slider}
      disabled={dvr.loading || !dvr.ready || span <= 0}
      aria-label={dvr.nearLive ? t("playbackPlayer.liveNow") : t("playbackPlayer.goLive")}
      style={{ "--dvr-pct": `${pct}%` } as CSSProperties}
      onPointerDown={onPointerDown}
      onPointerUp={(event) => endScrub(event, true)}
      onPointerCancel={(event) => endScrub(event, false)}
      onChange={(event) => {
        const value = event.currentTarget.valueAsNumber
        setScrub(value)
        if (!draggingRef.current) {
          scheduleCommit(value)
        }
      }}
    />
  )
}

export function PreviewLiveStatus({ dvr }: { dvr: PreviewDvrState }) {
  const { t } = useTranslation()
  if (dvr.loading) {
    return (
      <button
        type="button"
        className="max-w-[min(100%,14rem)] shrink-0 cursor-default rounded-md px-1.5 py-0.5 text-left text-[11px] tabular-nums leading-tight text-white/85 sm:max-w-none sm:text-xs"
        disabled
      >
        {t("playbackPlayer.previewLocating")}
      </button>
    )
  }
  const label = dvr.nearLive ? t("playbackPlayer.liveNow") : formatPreviewDelay(dvr.behind)

  const rewindBufferLabel = t("playbackPlayer.previewRewindBuffer", {
    time: formatPreviewBufferDepth(dvr.bufferDepthSec),
  })

  return (
    <button
      type="button"
      className={cn(
        "max-w-[min(100%,14rem)] shrink-0 rounded-md px-1.5 py-0.5 text-left text-[11px] tabular-nums leading-tight sm:max-w-none sm:text-xs",
        dvr.nearLive
          ? "cursor-default text-red-400"
          : "text-white/85 hover:bg-white/12 hover:text-white"
      )}
      disabled={dvr.nearLive}
      title={
        dvr.nearLive
          ? `${t("playbackPlayer.liveNow")} ${rewindBufferLabel}`
          : t("playbackPlayer.goLive")
      }
      onClick={() => dvr.goLive()}
    >
      {dvr.nearLive ? (
        <span className="inline-flex flex-wrap items-baseline gap-x-1">
          <span className="font-semibold">{t("playbackPlayer.liveNow")}</span>
          <span className="font-normal text-white/70">{rewindBufferLabel}</span>
        </span>
      ) : (
        `${label} · ${t("playbackPlayer.goLive")}`
      )}
    </button>
  )
}
