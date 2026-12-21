import {
  AUTH_METHOD_OAUTH_PREFIX,
  formatOAuthAuthMethod,
  normalizeAuthMethod,
  type CanonicalAuthMethod,
} from './capabilities';

export { formatOAuthAuthMethod, normalizeAuthMethod, type CanonicalAuthMethod };

/** Non-sensitive last-used authentication method persisted in window.localStorage. */
export const LAST_AUTH_METHOD_STORAGE_KEY = 'memoh:last-auth-method';

/** Short-lived OAuth provider marker persisted in window.sessionStorage across top-level redirects. */
export const PENDING_OAUTH_METHOD_STORAGE_KEY = 'memoh:pending-oauth-method';

function getStorage(kind: 'localStorage' | 'sessionStorage'): Storage | null {
  if (typeof window === 'undefined') {
    return null;
  }
  try {
    return window[kind] ?? null;
  } catch {
    return null;
  }
}

/**
 * Persists the most recently used authentication method in localStorage for login-page hints.
 * Silently ignores invalid inputs and storage errors in restricted browsing contexts.
 */
export function recordLastAuthMethod(method: string): void {
  const normalized = normalizeAuthMethod(method);
  if (!normalized) {
    return;
  }
  const storage = getStorage('localStorage');
  if (!storage) {
    return;
  }
  try {
    storage.setItem(LAST_AUTH_METHOD_STORAGE_KEY, normalized);
  } catch {
    // Ignore storage restrictions in private browsing modes.
  }
}

/**
 * Reads the persisted canonical last-used authentication method from localStorage.
 * Returns null when absent, invalid, or when storage access is unavailable.
 */
export function readLastAuthMethod(): CanonicalAuthMethod | null {
  const storage = getStorage('localStorage');
  if (!storage) {
    return null;
  }
  try {
    return normalizeAuthMethod(storage.getItem(LAST_AUTH_METHOD_STORAGE_KEY));
  } catch {
    return null;
  }
}

/**
 * Removes any persisted last-used authentication method from localStorage.
 */
export function clearLastAuthMethod(): void {
  const storage = getStorage('localStorage');
  if (!storage) {
    return;
  }
  try {
    storage.removeItem(LAST_AUTH_METHOD_STORAGE_KEY);
  } catch {
    // Ignore storage restrictions in private browsing modes.
  }
}

/**
 * Records an in-flight OAuth redirect provider in sessionStorage so the post-callback
 * landing flow can persist the canonical `oauth_<provider>` method after sign-in succeeds.
 */
export function setPendingOAuthMethod(provider: string): void {
  const normalized = formatOAuthAuthMethod(provider);
  const storage = getStorage('sessionStorage');
  if (!storage) {
    return;
  }
  try {
    if (normalized) {
      storage.setItem(PENDING_OAUTH_METHOD_STORAGE_KEY, normalized);
    } else {
      storage.removeItem(PENDING_OAUTH_METHOD_STORAGE_KEY);
    }
  } catch {
    // Ignore storage restrictions in private browsing modes.
  }
}

/**
 * Reads and clears the pending OAuth redirect marker from sessionStorage.
 * Returns the canonical `oauth_<provider>` method if valid, or null otherwise.
 */
export function consumePendingOAuthMethod(): CanonicalAuthMethod | null {
  const storage = getStorage('sessionStorage');
  if (!storage) {
    return null;
  }
  let raw: string | null = null;
  try {
    raw = storage.getItem(PENDING_OAUTH_METHOD_STORAGE_KEY);
  } catch {
    return null;
  }
  try {
    storage.removeItem(PENDING_OAUTH_METHOD_STORAGE_KEY);
  } catch {
    // Ignore storage restrictions in private browsing modes.
  }
  const normalized = normalizeAuthMethod(raw);
  if (!normalized || !normalized.startsWith(AUTH_METHOD_OAUTH_PREFIX)) {
    return null;
  }
  return normalized;
}

/**
 * Clears any pending OAuth redirect marker from sessionStorage without reading it.
 */
export function clearPendingOAuthMethod(): void {
  const storage = getStorage('sessionStorage');
  if (!storage) {
    return;
  }
  try {
    storage.removeItem(PENDING_OAUTH_METHOD_STORAGE_KEY);
  } catch {
    // Ignore storage restrictions in private browsing modes.
  }
}
