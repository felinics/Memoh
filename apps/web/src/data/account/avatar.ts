import { getMessages } from '@/infra/i18n'
import { UserFacingError } from '../transport/errors'

export async function readAvatar(url: string, signal?: AbortSignal) {
  const source = URL.parse(url)
  if (!source || !['https:', 'http:'].includes(source.protocol)) throw new UserFacingError(getMessages().settings_avatarInvalidUrl())
  const response = await fetch(source, { credentials: 'omit', referrerPolicy: 'no-referrer', signal })
  const contentType = response.headers.get('content-type')?.split(';')[0]?.trim().toLowerCase()
  if (!response.ok || !contentType?.startsWith('image/')) throw new UserFacingError(getMessages().settings_avatarPreviewFailed())
  return { imageData: new Uint8Array(await response.arrayBuffer()), contentType }
}
