import { useEffect, useImperativeHandle, useRef, useState, type Ref } from "react"
import { useTranslation } from "react-i18next"
import {
  FastForwardIcon,
  RewindIcon,
  SpeakerHighIcon,
  SpeakerLowIcon,
  SpeakerSlashIcon,
} from "@phosphor-icons/react"
import type { PlaybackGestureHudState } from "@/hooks/use-playback-gestures"
import { formatPreviewDelay } from "@/lib/preview-dvr"

export type PlaybackGestureHudHandle = {
  show: (hud: PlaybackGestureHudState) => void
  /** Hide after `delayMs`; pass 0 to hide at once. */
  hide: (delayMs: number) => void
}

function pad2(value: number): string {
  return value.toString().padStart(2, "0")
}

function formatClock(sec: number): string {
  const total = Math.max(0, Math.floor(sec))
  const h = Math.floor(total / 3600)
  const m = Math.floor((total % 3600) / 60)
  const s = total % 60
  return h > 0 ? `${h}:${pad2(m)}:${pad2(s)}` : `${m}:${pad2(s)}`
}

/**
 * Centered read-out for an in-progress gesture. Owns its own state so the
 * pointer stream does not re-render the whole player on every move.
 */
export function PlaybackGestureHud({ ref }: { ref?: Ref<PlaybackGestureHudHandle> }) {
  const { t } = useTranslation()
  const [hud, setHud] = useState<PlaybackGestureHudState | null>(null)
  const timerRef = useRef(0)
  const keyRef = useRef("")

  useImperativeHandle(
    ref,
    () => ({
      show(next) {
        window.clearTimeout(timerRef.current)
        const key = JSON.stringify(next)
        if (key === keyRef.current) return
        keyRef.current = key
        setHud(next)
      },
      hide(delayMs) {
        window.clearTimeout(timerRef.current)
        if (delayMs <= 0) {
          keyRef.current = ""
          setHud(null)
          return
        }
        timerRef.current = window.setTimeout(() => {
          keyRef.current = ""
          setHud(null)
        }, delayMs)
      },
    }),
    []
  )

  useEffect(
    () => () => {
      window.clearTimeout(timerRef.current)
    },
    []
  )

  if (!hud) return null

  let icon = <SpeakerHighIcon className="size-5" weight="bold" />
  let primary = ""
  let secondary: string | null = null
  let bar: number | null = null

  if (hud.kind === "volume") {
    icon =
      hud.percent <= 0 ? (
        <SpeakerSlashIcon className="size-5" weight="bold" />
      ) : hud.percent < 50 ? (
        <SpeakerLowIcon className="size-5" weight="bold" />
      ) : (
        <SpeakerHighIcon className="size-5" weight="bold" />
      )
    primary = `${t("playbackPlayer.gestureVolume")} ${hud.percent}%`
    bar = hud.percent / 100
  } else {
    const delta = Math.round(hud.deltaSec)
    icon =
      delta < 0 ? (
        <RewindIcon className="size-5" weight="bold" />
      ) : (
        <FastForwardIcon className="size-5" weight="bold" />
      )
    primary = `${delta < 0 ? "-" : "+"}${Math.abs(delta)}s`
    secondary =
      hud.behindLiveSec != null
        ? hud.behindLiveSec < 0.5
          ? t("playbackPlayer.liveNow")
          : formatPreviewDelay(hud.behindLiveSec)
        : hud.durationSec != null
          ? `${formatClock(hud.targetSec)} / ${formatClock(hud.durationSec)}`
          : formatClock(hud.targetSec)
  }

  return (
    <div
      className="pointer-events-none absolute inset-0 z-30 flex items-center justify-center"
      aria-hidden
    >
      <div className="flex min-w-[9rem] max-w-[80%] flex-col items-center gap-1.5 rounded-lg bg-black/70 px-4 py-3 text-white shadow-lg backdrop-blur-sm">
        <div className="flex items-center gap-2">
          {icon}
          <span className="text-sm font-medium tabular-nums">{primary}</span>
        </div>
        {secondary ? (
          <span className="text-xs tabular-nums text-white/75">{secondary}</span>
        ) : null}
        {bar != null ? (
          <div className="h-1 w-28 overflow-hidden rounded-full bg-white/20">
            <div
              className="h-full rounded-full bg-white"
              style={{ width: `${Math.round(Math.min(1, Math.max(0, bar)) * 100)}%` }}
            />
          </div>
        ) : null}
      </div>
    </div>
  )
}
