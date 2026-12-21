/** Official Google Identity Services script URL for One Tap / FedCM prompts. */
export const GOOGLE_IDENTITY_SCRIPT_SRC = 'https://accounts.google.com/gsi/client';

export interface GoogleOneTapOptions {
  readonly clientId: string;
  readonly nonce?: string;
  readonly onCredential: (credential: string) => void;
}

interface GoogleCredentialResponse {
  readonly credential?: string;
  readonly select_by?: string;
}

interface GoogleIdConfiguration {
  readonly client_id: string;
  readonly callback: (response: GoogleCredentialResponse) => void;
  readonly nonce?: string;
  readonly auto_select?: boolean;
  readonly cancel_on_tap_outside?: boolean;
  readonly context?: 'signin' | 'signup' | 'use';
  readonly itp_support?: boolean;
  readonly use_fedcm_for_prompt?: boolean;
}

interface GoogleAccountsId {
  initialize(config: GoogleIdConfiguration): void;
  prompt(momentListener?: (notification: unknown) => void): void;
  cancel(): void;
}

let inFlightScriptLoad: Promise<GoogleAccountsId> | null = null;

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null;
}

function isGoogleAccountsId(value: unknown): value is GoogleAccountsId {
  return (
    isRecord(value) &&
    typeof Reflect.get(value, 'initialize') === 'function' &&
    typeof Reflect.get(value, 'prompt') === 'function' &&
    typeof Reflect.get(value, 'cancel') === 'function'
  );
}

function getGoogleAccountsId(): GoogleAccountsId | null {
  if (typeof window === 'undefined') {
    return null;
  }
  const googleVal: unknown = Reflect.get(window, 'google');
  if (!isRecord(googleVal)) {
    return null;
  }
  const accountsVal: unknown = Reflect.get(googleVal, 'accounts');
  if (!isRecord(accountsVal)) {
    return null;
  }
  const idVal: unknown = Reflect.get(accountsVal, 'id');
  return isGoogleAccountsId(idVal) ? idVal : null;
}

function removeScriptElement(script: HTMLScriptElement): void {
  try {
    if (typeof script.remove === 'function') {
      script.remove();
    } else if (script.parentNode) {
      script.parentNode.removeChild(script);
    }
  } catch {
    // Ignore DOM teardown errors in synthetic or locked environments.
  }
}

function clearInFlightScriptLoad(promise: Promise<GoogleAccountsId>): void {
  if (inFlightScriptLoad === promise) {
    inFlightScriptLoad = null;
  }
}

function loadGoogleIdentityScript(): Promise<GoogleAccountsId> {
  if (typeof window === 'undefined' || typeof document === 'undefined') {
    return Promise.reject(new Error('Google Identity Services requires a browser environment'));
  }

  const existingApi = getGoogleAccountsId();
  if (existingApi) {
    return Promise.resolve(existingApi);
  }

  if (inFlightScriptLoad) {
    return inFlightScriptLoad;
  }

  const loadPromise = new Promise<GoogleAccountsId>((resolve, reject) => {
    const parent = document.head ?? document.documentElement;
    if (!parent) {
      reject(new Error('Document has no mount target for Google Identity Services script'));
      return;
    }

    const script = document.createElement('script');
    script.src = GOOGLE_IDENTITY_SCRIPT_SRC;
    script.async = true;
    script.defer = true;

    const cleanupListeners = (): void => {
      script.removeEventListener('load', onLoad);
      script.removeEventListener('error', onError);
    };

    const onLoad = (): void => {
      cleanupListeners();
      clearInFlightScriptLoad(loadPromise);
      const loadedApi = getGoogleAccountsId();
      if (loadedApi) {
        resolve(loadedApi);
        return;
      }
      removeScriptElement(script);
      reject(new Error('Google Identity Services loaded without exposing google.accounts.id'));
    };

    const onError = (): void => {
      cleanupListeners();
      clearInFlightScriptLoad(loadPromise);
      removeScriptElement(script);
      reject(new Error('Failed to load Google Identity Services script'));
    };

    script.addEventListener('load', onLoad, { once: true });
    script.addEventListener('error', onError, { once: true });

    try {
      parent.appendChild(script);
    } catch (error: unknown) {
      cleanupListeners();
      clearInFlightScriptLoad(loadPromise);
      reject(error instanceof Error ? error : new Error('Failed to append Google Identity Services script'));
    }
  }).finally(() => {
    clearInFlightScriptLoad(loadPromise);
  });

  inFlightScriptLoad = loadPromise;
  return loadPromise;
}

/**
 * Lazily loads the Google Identity Services script and triggers a FedCM-enabled One Tap sign-in prompt.
 * Fails silently when the script is blocked or offline, resets the cached loader on failure so later
 * attempts can retry, and returns a cancel function that aborts initialization or dismisses the prompt.
 */
export function showGoogleOneTap(options: GoogleOneTapOptions): () => void {
  const clientId = options.clientId.trim();
  const nonce = options.nonce?.trim();

  if (!clientId || typeof window === 'undefined' || typeof document === 'undefined') {
    return () => {};
  }

  let canceled = false;
  let prompted = false;

  void loadGoogleIdentityScript().then(
    (idApi) => {
      if (canceled) {
        return;
      }
      try {
        idApi.initialize({
          client_id: clientId,
          ...(nonce ? { nonce } : {}),
          callback: (response) => {
            if (canceled) {
              return;
            }
            const credential = typeof response?.credential === 'string' ? response.credential.trim() : '';
            if (credential) {
              options.onCredential(credential);
            }
          },
          use_fedcm_for_prompt: true,
          itp_support: true,
          auto_select: false,
          cancel_on_tap_outside: false,
          context: 'signin',
        });
        if (canceled) {
          return;
        }
        prompted = true;
        idApi.prompt();
      } catch {
        // Ignore third-party One Tap initialization or prompt errors silently.
      }
    },
    () => {
      // Fail silently when the GIS script is blocked, offline, or unavailable.
    },
  );

  return () => {
    if (canceled) {
      return;
    }
    canceled = true;
    if (!prompted) {
      return;
    }
    const idApi = getGoogleAccountsId();
    if (!idApi) {
      return;
    }
    try {
      idApi.cancel();
    } catch {
      // Ignore GIS cancellation errors during teardown.
    }
  };
}
