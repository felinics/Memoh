import { parseSafeHttpUrl } from '@memohai/core/host'
import { useEffect, useState } from 'react'
import { fetchPublicImage } from '@/data'
import { previewImage } from '@/shared/settings/image-preview'

export function imageUrl(text: string) {
  if (!text) return ''
  try {
    return parseSafeHttpUrl(text)
  } catch {
    return ''
  }
}

async function loadPreview(url: string, signal: AbortSignal) {
  return previewImage(await fetchPublicImage(url, signal), true)
}

// Only the signed-in avatar is warmed. Arbitrary URLs typed in the editor
// stay on its debounced, cancellable path and never enter the cache.
let account: { url: string; pending: Promise<string>; image?: string } | undefined

export function warmAccountAvatar(input: string) {
  const url = imageUrl(input.trim())
  if (!url) return
  const controller = new AbortController()
  const pending = loadPreview(url, controller.signal)
  account = { url, pending }
  void pending.then(image => {
    if (account?.pending === pending) account.image = image
  }, () => {
    if (account?.pending === pending) account = undefined
  })
  return () => {
    controller.abort()
    if (account?.pending === pending) account = undefined
  }
}

export function useAvatarPreview(input: string, editing = false) {
  const url = imageUrl(input.trim())
  const [preview, setPreview] = useState<{ url: string; image?: string } | undefined>(() =>
    !editing && account?.url === url && account.image ? { url, image: account.image } : undefined,
  )
  useEffect(() => {
    if (!url) return
    const controller = new AbortController()
    // Keep URL fetching in the WebView, subject to browser origin policy.
    // An image that disallows cross-origin previews can still be a valid URL.
    async function load() {
      const { signal } = controller
      try {
        const image = await (!editing && account?.url === url ? account.pending : loadPreview(url, signal))
        if (!signal.aborted) setPreview({ url, image })
      } catch {
        if (!signal.aborted) setPreview({ url })
      }
    }
    const timer = window.setTimeout(() => void load(), editing ? 350 : 0)
    return () => {
      window.clearTimeout(timer)
      controller.abort()
    }
  }, [url, editing])
  const current = preview?.url === url ? preview : null
  return {
    invalid: Boolean(input.trim() && !url),
    image: current?.image,
    failed: Boolean(current && !current.image),
  }
}
