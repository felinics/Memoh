import { afterEach, describe, expect, it, vi } from 'vitest';
import {
  LAST_AUTH_METHOD_STORAGE_KEY,
  PENDING_OAUTH_METHOD_STORAGE_KEY,
  clearLastAuthMethod,
  clearPendingOAuthMethod,
  consumePendingOAuthMethod,
  formatOAuthAuthMethod,
  normalizeAuthMethod,
  readLastAuthMethod,
  recordLastAuthMethod,
  setPendingOAuthMethod,
} from './lastAuthMethod';

function createMemoryStorage(): Storage {
  const store = new Map<string, string>();
  return {
    get length() {
      return store.size;
    },
    clear() {
      store.clear();
    },
    getItem(key: string) {
      return store.get(key) ?? null;
    },
    key(index: number) {
      return Array.from(store.keys())[index] ?? null;
    },
    removeItem(key: string) {
      store.delete(key);
    },
    setItem(key: string, value: string) {
      store.set(key, value);
    },
  };
}

function stubBrowserStorage(options?: { localStorage?: Storage; sessionStorage?: Storage }) {
  const localStorage = options?.localStorage ?? createMemoryStorage();
  const sessionStorage = options?.sessionStorage ?? createMemoryStorage();
  vi.stubGlobal('window', { localStorage, sessionStorage });
  return { localStorage, sessionStorage };
}

afterEach(() => {
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

describe('lastAuthMethod helpers', () => {
  it('normalizes canonical authentication methods and rejects invalid values', () => {
    expect(normalizeAuthMethod('password')).toBe('password');
    expect(normalizeAuthMethod('  EMAIL_OTP  ')).toBe('email_otp');
    expect(normalizeAuthMethod('Passkey')).toBe('passkey');
    expect(normalizeAuthMethod('oauth_Google')).toBe('oauth_google');
    expect(normalizeAuthMethod('oauth_oidc-corp.v2')).toBe('oauth_oidc-corp.v2');

    expect(normalizeAuthMethod('')).toBeNull();
    expect(normalizeAuthMethod(undefined)).toBeNull();
    expect(normalizeAuthMethod('oauth_')).toBeNull();
    expect(normalizeAuthMethod('oauth_bad space')).toBeNull();
    expect(normalizeAuthMethod('magic_link')).toBeNull();

    expect(formatOAuthAuthMethod('github')).toBe('oauth_github');
    expect(formatOAuthAuthMethod('  oauth_GitLab  ')).toBe('oauth_gitlab');
    expect(formatOAuthAuthMethod('   ')).toBeNull();
    expect(formatOAuthAuthMethod('../evil')).toBeNull();
  });

  it('persists, reads, and clears the last-used authentication method in localStorage', () => {
    const { localStorage } = stubBrowserStorage();

    expect(readLastAuthMethod()).toBeNull();

    recordLastAuthMethod('passkey');
    expect(localStorage.getItem(LAST_AUTH_METHOD_STORAGE_KEY)).toBe('passkey');
    expect(readLastAuthMethod()).toBe('passkey');

    recordLastAuthMethod('  OAUTH_Google ');
    expect(localStorage.getItem(LAST_AUTH_METHOD_STORAGE_KEY)).toBe('oauth_google');
    expect(readLastAuthMethod()).toBe('oauth_google');

    // Invalid writes do not overwrite a valid persisted value.
    recordLastAuthMethod('not_a_real_method');
    expect(readLastAuthMethod()).toBe('oauth_google');

    clearLastAuthMethod();
    expect(localStorage.getItem(LAST_AUTH_METHOD_STORAGE_KEY)).toBeNull();
    expect(readLastAuthMethod()).toBeNull();
  });

  it('ignores corrupted localStorage entries on read', () => {
    const { localStorage } = stubBrowserStorage();
    localStorage.setItem(LAST_AUTH_METHOD_STORAGE_KEY, 'unknown_method');
    expect(readLastAuthMethod()).toBeNull();
  });

  it('tracks, consumes, and clears pending OAuth redirect markers in sessionStorage', () => {
    const { localStorage, sessionStorage } = stubBrowserStorage();

    setPendingOAuthMethod('google');
    expect(sessionStorage.getItem(PENDING_OAUTH_METHOD_STORAGE_KEY)).toBe('oauth_google');
    expect(localStorage.getItem(LAST_AUTH_METHOD_STORAGE_KEY)).toBeNull();

    expect(consumePendingOAuthMethod()).toBe('oauth_google');
    expect(sessionStorage.getItem(PENDING_OAUTH_METHOD_STORAGE_KEY)).toBeNull();
    expect(consumePendingOAuthMethod()).toBeNull();

    setPendingOAuthMethod('oauth_GitHub');
    expect(sessionStorage.getItem(PENDING_OAUTH_METHOD_STORAGE_KEY)).toBe('oauth_github');

    clearPendingOAuthMethod();
    expect(sessionStorage.getItem(PENDING_OAUTH_METHOD_STORAGE_KEY)).toBeNull();
  });

  it('clears invalid or non-oauth pending markers safely', () => {
    const { sessionStorage } = stubBrowserStorage();

    setPendingOAuthMethod('google');
    setPendingOAuthMethod('   ');
    expect(sessionStorage.getItem(PENDING_OAUTH_METHOD_STORAGE_KEY)).toBeNull();

    sessionStorage.setItem(PENDING_OAUTH_METHOD_STORAGE_KEY, 'password');
    expect(consumePendingOAuthMethod()).toBeNull();
    expect(sessionStorage.getItem(PENDING_OAUTH_METHOD_STORAGE_KEY)).toBeNull();
  });

  it('handles missing browser globals safely in non-browser environments', () => {
    expect(readLastAuthMethod()).toBeNull();
    expect(consumePendingOAuthMethod()).toBeNull();
    expect(() => {
      recordLastAuthMethod('email_otp');
      clearLastAuthMethod();
      setPendingOAuthMethod('google');
      clearPendingOAuthMethod();
    }).not.toThrow();
  });

  it('fails silently when storage getters or methods throw in private browsing modes', () => {
    const throwingStorage: Storage = {
      length: 0,
      clear() {
        throw new DOMException('Denied', 'SecurityError');
      },
      getItem() {
        throw new DOMException('Denied', 'SecurityError');
      },
      key() {
        throw new DOMException('Denied', 'SecurityError');
      },
      removeItem() {
        throw new DOMException('Denied', 'SecurityError');
      },
      setItem() {
        throw new DOMException('Quota exceeded', 'QuotaExceededError');
      },
    };
    stubBrowserStorage({ localStorage: throwingStorage, sessionStorage: throwingStorage });

    expect(readLastAuthMethod()).toBeNull();
    expect(consumePendingOAuthMethod()).toBeNull();
    expect(() => {
      recordLastAuthMethod('password');
      clearLastAuthMethod();
      setPendingOAuthMethod('google');
      clearPendingOAuthMethod();
    }).not.toThrow();

    // Also test throwing getters on window itself (e.g. sandboxed iframe / restricted Safari).
    const restrictedWindow = {};
    Object.defineProperty(restrictedWindow, 'localStorage', {
      get() {
        throw new DOMException('Access denied', 'SecurityError');
      },
    });
    Object.defineProperty(restrictedWindow, 'sessionStorage', {
      get() {
        throw new DOMException('Access denied', 'SecurityError');
      },
    });
    vi.stubGlobal('window', restrictedWindow);

    expect(readLastAuthMethod()).toBeNull();
    expect(consumePendingOAuthMethod()).toBeNull();
    expect(() => {
      recordLastAuthMethod('passkey');
      clearLastAuthMethod();
      setPendingOAuthMethod('github');
      clearPendingOAuthMethod();
    }).not.toThrow();
  });
});
