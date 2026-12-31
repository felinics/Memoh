const GIS_SCRIPT_SRC = 'https://accounts.google.com/gsi/client'

interface CredentialResponse {
  credential?: string
}

interface GoogleAccountsId {
  initialize: (config: {
    client_id: string
    callback: (response: CredentialResponse) => void
    nonce?: string
    auto_select?: boolean
    cancel_on_tap_outside?: boolean
    context?: 'signin' | 'signup' | 'use'
    itp_support?: boolean
    use_fedcm_for_prompt?: boolean
  }) => void
  prompt: () => void
  cancel: () => void
}

declare global {
  interface Window {
    google?: { accounts?: { id?: GoogleAccountsId } }
  }
}

let scriptPromise: Promise<GoogleAccountsId> | null = null

function loadGis(): Promise<GoogleAccountsId> {
  if (typeof window === 'undefined' || typeof document === 'undefined') {
    return Promise.reject(new Error('Google Identity Services requires a browser environment'))
  }
  const ready = window.google?.accounts?.id
  if (ready) return Promise.resolve(ready)
  if (scriptPromise) return scriptPromise

  scriptPromise = new Promise<GoogleAccountsId>((resolve, reject) => {
    const script = document.createElement('script')
    script.src = GIS_SCRIPT_SRC
    script.async = true
    script.defer = true
    script.onload = () => {
      const id = window.google?.accounts?.id
      if (id) {
        resolve(id)
      } else {
        script.remove()
        reject(new Error('Google Identity Services did not initialize'))
      }
    }
    script.onerror = () => {
      script.remove()
      reject(new Error('Failed to load Google Identity Services'))
    }
    document.head.appendChild(script)
  }).catch((error: unknown) => {
    // Allow retries on subsequent visits if loading failed due to transient network issues.
    scriptPromise = null
    throw error
  })

  return scriptPromise
}

export interface GoogleOneTapOptions {
  readonly clientId: string
  readonly nonce: string
  readonly onCredential: (credential: string) => void
}

/**
 * Display the Google One Tap prompt and return a cleanup callback that cancels it.
 * Script load failures fail silently so the standard OAuth button remains usable.
 */
export function showGoogleOneTap(options: GoogleOneTapOptions): () => void {
  if (typeof window === 'undefined' || typeof document === 'undefined') {
    return () => {}
  }

  let cancelled = false
  let gis: GoogleAccountsId | null = null

  void loadGis()
    .then((id) => {
      if (cancelled) return
      gis = id
      id.initialize({
        client_id: options.clientId,
        nonce: options.nonce,
        callback: (response) => {
          if (!cancelled && response.credential) {
            options.onCredential(response.credential)
          }
        },
        auto_select: false,
        cancel_on_tap_outside: false,
        context: 'signin',
        itp_support: true,
        use_fedcm_for_prompt: true,
      })
      id.prompt()
    })
    .catch(() => {})

  return () => {
    cancelled = true
    gis?.cancel()
  }
}
