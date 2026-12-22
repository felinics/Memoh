import { useEffect, useState } from 'react'
import { getAuthRequestVersion } from '../sync/auth-session'
import { usesTokenAuth } from '../account/token'
import { apiToken, dataPlaneTeamHeaders, getCurrentTeamId, handleWorkspaceUnauthorized, sdkApiUrl, type SdkUrlOptions } from './client'
import { apiErrorCorrelation, resolveApiErrorMessage } from './errors'

export interface UploadProgress {
  loaded: number
  total: number
  percent: number
}

export interface UploadWithProgressOptions extends SdkUrlOptions {
  formData: FormData
  teamId?: string
  onProgress?: (progress: UploadProgress) => void
  signal?: AbortSignal
  expectedStatus?: number
}

function parseXhrBody(text: string): unknown {
  if (!text) return undefined
  try {
    return JSON.parse(text)
  } catch {
    return text
  }
}

export function uploadWithProgress<T>(options: UploadWithProgressOptions): Promise<T> {
  return new Promise<T>((resolve, reject) => {
    const version = getAuthRequestVersion()
    const xhr = new XMLHttpRequest()
    const resolvedTeamId = (options.teamId ?? getCurrentTeamId()).trim()
    const query = resolvedTeamId && options.query?.team_id === undefined
      ? { ...options.query, team_id: resolvedTeamId }
      : options.query

    const url = sdkApiUrl({ url: options.url, path: options.path, query })
    xhr.open('POST', url)
    const bearer = usesTokenAuth()
    if (!bearer) {
      xhr.withCredentials = true
      for (const [name, value] of Object.entries(dataPlaneTeamHeaders(resolvedTeamId) ?? {})) {
        xhr.setRequestHeader(name, value)
      }
    }
    const token = apiToken(url)
    if (token) xhr.setRequestHeader('Authorization', `Bearer ${token}`)

    if (options.onProgress) {
      xhr.upload.onprogress = (event) => {
        const total = event.lengthComputable ? event.total : 0
        const percent = total > 0 ? Math.round((event.loaded / total) * 100) : 0
        options.onProgress?.({ loaded: event.loaded, total, percent })
      }
    }

    const onAbort = () => xhr.abort()
    const cleanup = () => {
      options.signal?.removeEventListener('abort', onAbort)
    }

    xhr.onload = () => {
      cleanup()
      if (xhr.status === 401 && (!bearer || (token && token === apiToken(url)))) void handleWorkspaceUnauthorized(version)
      const parsed = parseXhrBody(xhr.responseText)
      if (xhr.status >= 200 && xhr.status < 300 && (!options.expectedStatus || options.expectedStatus === xhr.status)) {
        resolve(parsed as T)
        return
      }
      const headers = new Headers({
        'X-Request-ID': xhr.getResponseHeader('X-Request-ID') ?? '',
        'X-Trace-ID': xhr.getResponseHeader('X-Trace-ID') ?? '',
      })
      reject(
        Object.assign(
          new Error(resolveApiErrorMessage(parsed, `Request failed with status ${xhr.status}`)),
          {
            ...apiErrorCorrelation({ body: parsed, headers }),
            cause: parsed,
            status: xhr.status,
          },
        ),
      )
    }

    xhr.onerror = () => {
      cleanup()
      reject(new Error('Network error'))
    }

    xhr.onabort = () => {
      cleanup()
      reject(new Error('Upload aborted'))
    }

    if (options.signal) {
      if (options.signal.aborted) {
        // Before send(), abort() need not dispatch an abort event.
        reject(new Error('Upload aborted'))
        return
      }
      options.signal.addEventListener('abort', onAbort, { once: true })
    }

    xhr.send(options.formData)
  })
}

// Public images can point outside the workspace. Never send account cookies,
// workspace headers or the URL of the current page along with these requests.
export async function fetchPublicImage(url: string, signal: AbortSignal): Promise<Blob> {
  const response = await fetch(url, { signal, credentials: 'omit', referrerPolicy: 'no-referrer' })
  if (!response.ok) throw new Error(`Image request failed with status ${response.status}`)
  return response.blob()
}

export function downloadBlob(blob: Blob, filename: string): void {
  const objectUrl = URL.createObjectURL(blob)
  try {
    const anchor = document.createElement('a')
    anchor.href = objectUrl
    anchor.download = filename
    anchor.rel = 'noopener'
    anchor.style.display = 'none'
    document.body.appendChild(anchor)
    anchor.click()
    anchor.remove()
  } finally {
    URL.revokeObjectURL(objectUrl)
  }
}

export function useObjectUrl(source: Blob | MediaSource | null | undefined): string | null {
  const [entry, setEntry] = useState<{
    readonly source: Blob | MediaSource
    readonly url: string
  } | null>(null)

  useEffect(() => {
    if (!source) return
    let active = true
    const nextUrl = URL.createObjectURL(source)
    queueMicrotask(() => {
      if (active) {
        setEntry({ source, url: nextUrl })
      }
    })
    return () => {
      active = false
      URL.revokeObjectURL(nextUrl)
      setEntry((prev) => (prev?.url === nextUrl ? null : prev))
    }
  }, [source])

  return source && entry?.source === source ? entry.url : null
}
