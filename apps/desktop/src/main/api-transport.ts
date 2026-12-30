import { session } from 'electron'

export type DesktopAPIRequestInit = RequestInit & { duplex?: 'half' }

// This is a main-process API transport, never a renderer-exposed arbitrary URL
// fetch. The app protocol proxy owns baseUrl.
// Revalidate the target here so credentials and the synthesized Origin cannot
// escape the configured deployment (including deployments below a path prefix).
export function isDesktopAPITarget(baseUrl: string, target: string): boolean {
  try {
    const base = new URL(baseUrl)
    const url = new URL(target)
    if (!['http:', 'https:'].includes(base.protocol) || base.username || base.password || base.search || base.hash) return false
    if (url.username || url.password || url.hash || url.origin !== base.origin) return false
    const prefix = `${base.pathname.replace(/\/$/, '')}/api/`
    return url.pathname.startsWith(prefix)
  } catch {
    return false
  }
}

export async function fetchDesktopAPI(baseUrl: string, target: string, init: DesktopAPIRequestInit = {}): Promise<Response> {
  if (!isDesktopAPITarget(baseUrl, target)) throw new Error('desktop API target outside configured deployment')

  const headers = new Headers(init.headers)
  // The Electron session owns Cookie and Set-Cookie. Do not let a renderer
  // override its jar or carry custom-protocol origin metadata to the server.
  for (const name of [...headers.keys()]) {
    if (['host', 'cookie', 'cookie2', 'origin', 'referer'].includes(name) || name.startsWith('sec-fetch-')) headers.delete(name)
  }
  headers.set('Origin', new URL(baseUrl).origin)
  headers.set('Sec-Fetch-Site', 'same-origin')
  headers.set('Sec-Fetch-Mode', 'cors')
  headers.set('Sec-Fetch-Dest', 'empty')

  return session.defaultSession.fetch(target, {
    ...init,
    headers,
    credentials: 'omit',
    redirect: 'error',
  })
}
