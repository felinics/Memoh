import {
  platformApiUrl,
  platformFetch,
  platformFetchUnscoped,
  platformJson,
  platformJsonOrNull,
  type PlatformJsonOptions,
} from './client'
import { getAuthRequestVersion, handleUnauthorized } from '../sync/auth-session'
import {
  isPlatformApiErrorReason,
  PlatformApiError,
  platformApiErrorFromResponse,
} from './errors'

export {
  isPlatformApiErrorReason,
  PlatformApiError,
  platformApiUrl,
  platformFetch,
  platformFetchUnscoped,
  platformJson,
  platformJsonOrNull,
  type PlatformJsonOptions,
}

export function clientPlatformError(
  status: number,
  reason: string,
  message?: string,
): PlatformApiError {
  return new PlatformApiError(status, message ?? reason, { reason })
}

export function safeHttpsUrl(raw: unknown): string | null {
  if (typeof raw !== 'string') return null
  const trimmed = raw.trim()
  if (!trimmed) return null
  try {
    const parsed = new URL(trimmed)
    if (parsed.protocol === 'https:') return parsed.toString()
    if (
      parsed.protocol === 'http:'
      && (parsed.hostname === 'localhost' || parsed.hostname === '127.0.0.1')
    ) {
      return parsed.toString()
    }
    return null
  } catch {
    return null
  }
}

export function buildOrderedUploadForm(
  fields: readonly (readonly [name: string, value: string])[],
  files: readonly File[],
  fileFieldName = 'files',
): FormData {
  if (fields.length === 0 || fields[0]?.[0] !== 'request_id') {
    throw new Error('Multipart upload requires request_id as the first field')
  }
  const form = new FormData()
  for (const [name, value] of fields) {
    if (name === fileFieldName) {
      throw new Error(`Text field cannot reuse file part name "${fileFieldName}"`)
    }
    form.append(name, value)
  }
  for (const file of files) {
    form.append(fileFieldName, file, file.name)
  }
  return form
}

export function assertOrderedUploadForm(form: FormData, fileFieldName = 'files'): void {
  const entries = Array.from(form.entries())
  if (entries.length === 0 || entries[0]?.[0] !== 'request_id' || typeof entries[0][1] !== 'string') {
    throw new Error('Multipart upload requires request_id as the first text field')
  }
  let seenFile = false
  for (const [name, value] of entries) {
    const isFile = typeof value !== 'string'
    if (isFile) {
      seenFile = true
      if (name !== fileFieldName) {
        throw new Error(`Multipart file part must be named "${fileFieldName}"`)
      }
    } else if (seenFile) {
      throw new Error('All multipart text fields must precede file parts')
    }
  }
}

export interface PlatformUploadOptions {
  teamId?: string
  signal?: AbortSignal
  fileFieldName?: string
  triggerUnauthorized?: boolean
  fallback?: string
}

export async function platformUpload<T>(
  path: string,
  form: FormData,
  options: PlatformUploadOptions = {},
): Promise<T> {
  assertOrderedUploadForm(form, options.fileFieldName ?? 'files')
  const version = getAuthRequestVersion()
  const response = await platformFetch(
    path,
    {
      method: 'POST',
      body: form,
      signal: options.signal,
    },
    options.teamId,
  )
  if (response.status === 401 && options.triggerUnauthorized !== false) {
    handleUnauthorized(version)
  }
  if (!response.ok) {
    throw await platformApiErrorFromResponse(
      response,
      options.fallback ?? `Control-plane upload failed (${response.status})`,
    )
  }
  if (response.status === 204) {
    return undefined as T
  }
  return (await response.json()) as T
}

export interface PlatformBlobOptions {
  teamId?: string
  signal?: AbortSignal
  triggerUnauthorized?: boolean
  fallback?: string
}

export async function platformBlob(
  path: string,
  options: PlatformBlobOptions = {},
): Promise<Blob> {
  const version = getAuthRequestVersion()
  const response = await platformFetch(
    path,
    {
      method: 'GET',
      signal: options.signal,
    },
    options.teamId,
  )
  if (response.status === 401 && options.triggerUnauthorized !== false) {
    handleUnauthorized(version)
  }
  if (!response.ok) {
    throw await platformApiErrorFromResponse(
      response,
      options.fallback ?? `Control-plane blob request failed (${response.status})`,
    )
  }
  return await response.blob()
}
