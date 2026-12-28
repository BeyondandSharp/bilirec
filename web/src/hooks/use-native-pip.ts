import { useCallback, useEffect, useRef, useState, type RefObject } from "react"

type WebkitVideo = HTMLVideoElement & {
  webkitSetPresentationMode?: (mode: "inline" | "picture-in-picture" | "fullscreen") => void
  webkitPresentationMode?: string
}

/** Metadata wait before the first PiP attempt (mobile Safari rejects before the first frame). */
const METADATA_WAIT_MS = 1500

function hasStandardApi(video: HTMLVideoElement): boolean {
  return (
    document.pictureInPictureEnabled !== false &&
    typeof video.requestPictureInPicture === "function" &&
    typeof document.exitPictureInPicture === "function"
  )
}

function hasWebkitApi(video: HTMLVideoElement): boolean {
  return typeof (video as WebkitVideo).webkitSetPresentationMode === "function"
}

function waitForMetadata(video: HTMLVideoElement): Promise<void> {
  if (video.readyState >= HTMLMediaElement.HAVE_METADATA && video.videoWidth > 0) {
    return Promise.resolve()
  }
  return new Promise((resolve) => {
    let timer = 0
    const done = () => {
      window.clearTimeout(timer)
      video.removeEventListener("loadedmetadata", done)
      video.removeEventListener("error", done)
      resolve()
    }
    timer = window.setTimeout(done, METADATA_WAIT_MS)
    video.addEventListener("loadedmetadata", done, { once: true })
    video.addEventListener("error", done, { once: true })
  })
}

/**
 * Native `<video>` Picture-in-Picture (Chrome Android, Safari, Firefox) for
 * environments without Document PiP. The floating window only shows the
 * picture, not the danmaku/controls chrome. State always comes from the
 * browser events, never from a local guess.
 */
export function useNativePip({
  videoRef,
  enabled,
  onError,
}: {
  videoRef: RefObject<HTMLVideoElement | null>
  enabled: boolean
  onError?: () => void
}) {
  const [supported, setSupported] = useState(false)
  const [active, setActive] = useState(false)
  const onErrorRef = useRef(onError)
  onErrorRef.current = onError

  useEffect(() => {
    const video = videoRef.current
    if (!video) return
    setSupported(enabled && (hasStandardApi(video) || hasWebkitApi(video)))
  }, [enabled, videoRef])

  useEffect(() => {
    const video = videoRef.current
    if (!video) return
    const sync = () => {
      const standard = document.pictureInPictureElement === video
      const webkit = (video as WebkitVideo).webkitPresentationMode === "picture-in-picture"
      setActive(standard || webkit)
    }
    video.addEventListener("enterpictureinpicture", sync)
    video.addEventListener("leavepictureinpicture", sync)
    video.addEventListener("webkitpresentationmodechanged", sync)
    sync()
    return () => {
      video.removeEventListener("enterpictureinpicture", sync)
      video.removeEventListener("leavepictureinpicture", sync)
      video.removeEventListener("webkitpresentationmodechanged", sync)
    }
  }, [videoRef])

  const toggle = useCallback(async () => {
    const video = videoRef.current
    if (!video) return
    const webkitVideo = video as WebkitVideo
    try {
      if (document.pictureInPictureElement === video) {
        await document.exitPictureInPicture()
        return
      }
      if (webkitVideo.webkitPresentationMode === "picture-in-picture") {
        webkitVideo.webkitSetPresentationMode?.("inline")
        return
      }
      await waitForMetadata(video)
      if (hasStandardApi(video)) {
        try {
          await video.requestPictureInPicture()
          return
        } catch (err) {
          // Safari can expose the standard API yet reject it (e.g. standalone
          // home-screen app); try WebKit's presentation mode before giving up.
          if (!hasWebkitApi(video)) throw err
        }
      }
      if (hasWebkitApi(video)) {
        webkitVideo.webkitSetPresentationMode?.("picture-in-picture")
        return
      }
      throw new Error("Picture-in-picture is not supported")
    } catch (err) {
      console.warn("Native picture-in-picture failed:", err)
      onErrorRef.current?.()
    }
  }, [videoRef])

  return { supported, active, toggle }
}
