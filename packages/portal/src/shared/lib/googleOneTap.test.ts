import { afterEach, describe, expect, it, vi, type Mock } from 'vitest';
import { GOOGLE_IDENTITY_SCRIPT_SRC, showGoogleOneTap } from './googleOneTap';

interface MockScriptElement {
  src: string;
  async: boolean;
  defer: boolean;
  removed: boolean;
  addEventListener(type: string, listener: () => void): void;
  removeEventListener(type: string, listener: () => void): void;
  dispatch(type: 'load' | 'error'): void;
  remove(): void;
}

interface MockGoogleInitConfig {
  readonly client_id: string;
  readonly callback: (response: { readonly credential?: string }) => void;
  readonly nonce?: string;
  readonly use_fedcm_for_prompt?: boolean;
  readonly itp_support?: boolean;
  readonly auto_select?: boolean;
  readonly cancel_on_tap_outside?: boolean;
  readonly context?: string;
}

interface MockGoogleIdApi {
  initialize: Mock<(config: MockGoogleInitConfig) => void>;
  prompt: Mock<() => void>;
  cancel: Mock<() => void>;
}

function flushMicrotasks(): Promise<void> {
  return new Promise((resolve) => {
    setTimeout(resolve, 0);
  });
}

function installDomHarness(options?: { preloadedApi?: MockGoogleIdApi }) {
  const scripts: MockScriptElement[] = [];
  const win: { google?: { accounts?: { id?: MockGoogleIdApi } } } = {};
  if (options?.preloadedApi) {
    win.google = { accounts: { id: options.preloadedApi } };
  }

  const head = {
    appendChild: vi.fn<(script: MockScriptElement) => MockScriptElement>((script) => {
      scripts.push(script);
      return script;
    }),
  };

  const doc = {
    head,
    createElement: vi.fn<(tag: string) => MockScriptElement>((tag) => {
      if (tag !== 'script') {
        throw new Error(`Unexpected element tag: ${tag}`);
      }
      const listeners = new Map<string, Set<() => void>>();
      const element: MockScriptElement = {
        src: '',
        async: false,
        defer: false,
        removed: false,
        addEventListener(type, listener) {
          const set = listeners.get(type) ?? new Set<() => void>();
          set.add(listener);
          listeners.set(type, set);
        },
        removeEventListener(type, listener) {
          listeners.get(type)?.delete(listener);
        },
        dispatch(type) {
          for (const listener of Array.from(listeners.get(type) ?? [])) {
            listener();
          }
        },
        remove() {
          element.removed = true;
        },
      };
      return element;
    }),
  };

  vi.stubGlobal('window', win);
  vi.stubGlobal('document', doc);

  return { win, doc, head, scripts };
}

function createMockGoogleApi(): MockGoogleIdApi {
  return {
    initialize: vi.fn<(config: MockGoogleInitConfig) => void>(),
    prompt: vi.fn<() => void>(),
    cancel: vi.fn<() => void>(),
  };
}

afterEach(() => {
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

describe('googleOneTap', () => {
  it('lazily loads GIS, initializes with required FedCM flags, prompts, and delivers credential', async () => {
    const { win, scripts } = installDomHarness();
    const api = createMockGoogleApi();
    const onCredential = vi.fn<(credential: string) => void>();

    const cancel = showGoogleOneTap({
      clientId: '123456.apps.googleusercontent.com',
      nonce: 'nonce-abc',
      onCredential,
    });

    expect(scripts).toHaveLength(1);
    const script = scripts[0];
    expect(script?.src).toBe(GOOGLE_IDENTITY_SCRIPT_SRC);
    expect(script?.async).toBe(true);
    expect(script?.defer).toBe(true);
    expect(api.initialize).not.toHaveBeenCalled();

    win.google = { accounts: { id: api } };
    script?.dispatch('load');
    await flushMicrotasks();

    expect(api.initialize).toHaveBeenCalledOnce();
    const config = api.initialize.mock.calls[0]?.[0];
    expect(config).toBeDefined();
    expect(config).toMatchObject({
      client_id: '123456.apps.googleusercontent.com',
      nonce: 'nonce-abc',
      use_fedcm_for_prompt: true,
      itp_support: true,
      auto_select: false,
      cancel_on_tap_outside: false,
      context: 'signin',
    });
    expect(api.prompt).toHaveBeenCalledOnce();

    config?.callback({ credential: '   ' });
    expect(onCredential).not.toHaveBeenCalled();

    config?.callback({ credential: 'eyJhbGciOiJSUzI1NiJ9.payload.sig' });
    expect(onCredential).toHaveBeenCalledWith('eyJhbGciOiJSUzI1NiJ9.payload.sig');

    cancel();
    expect(api.cancel).toHaveBeenCalledOnce();

    // Repeated cancel calls are idempotent and late credentials are ignored.
    cancel();
    expect(api.cancel).toHaveBeenCalledOnce();
    config?.callback({ credential: 'late-token' });
    expect(onCredential).toHaveBeenCalledTimes(1);
  });

  it('prevents initialize and prompt when canceled before the GIS script finishes loading', async () => {
    const { win, scripts } = installDomHarness();
    const api = createMockGoogleApi();
    const onCredential = vi.fn<(credential: string) => void>();

    const cancel = showGoogleOneTap({
      clientId: 'client-1',
      nonce: 'nonce-1',
      onCredential,
    });

    cancel();
    expect(api.cancel).not.toHaveBeenCalled();

    win.google = { accounts: { id: api } };
    scripts[0]?.dispatch('load');
    await flushMicrotasks();

    expect(api.initialize).not.toHaveBeenCalled();
    expect(api.prompt).not.toHaveBeenCalled();
    expect(api.cancel).not.toHaveBeenCalled();
    expect(onCredential).not.toHaveBeenCalled();
  });

  it('resets cached script promise and removes failed script on load failure so retries succeed', async () => {
    const { win, scripts } = installDomHarness();
    const api = createMockGoogleApi();

    showGoogleOneTap({
      clientId: 'client-retry',
      onCredential: vi.fn<(credential: string) => void>(),
    });

    expect(scripts).toHaveLength(1);
    const failedScript = scripts[0];
    failedScript?.dispatch('error');
    await flushMicrotasks();

    expect(failedScript?.removed).toBe(true);
    expect(api.initialize).not.toHaveBeenCalled();

    // Retry appends a fresh script tag and succeeds once GIS loads.
    showGoogleOneTap({
      clientId: 'client-retry',
      onCredential: vi.fn<(credential: string) => void>(),
    });

    expect(scripts).toHaveLength(2);
    win.google = { accounts: { id: api } };
    scripts[1]?.dispatch('load');
    await flushMicrotasks();

    expect(api.initialize).toHaveBeenCalledOnce();
    expect(api.prompt).toHaveBeenCalledOnce();
    const config = api.initialize.mock.calls[0]?.[0];
    expect(config).toBeDefined();
    expect(config && 'nonce' in config).toBe(false);
  });

  it('fails silently and resets loader when script onload fires without exposing google.accounts.id', async () => {
    const { win, scripts } = installDomHarness();
    const api = createMockGoogleApi();

    showGoogleOneTap({
      clientId: 'client-blocked',
      onCredential: vi.fn<(credential: string) => void>(),
    });

    expect(scripts).toHaveLength(1);
    scripts[0]?.dispatch('load');
    await flushMicrotasks();

    expect(scripts[0]?.removed).toBe(true);

    // Subsequent retry succeeds once global becomes available.
    showGoogleOneTap({
      clientId: 'client-blocked',
      onCredential: vi.fn<(credential: string) => void>(),
    });
    expect(scripts).toHaveLength(2);
    win.google = { accounts: { id: api } };
    scripts[1]?.dispatch('load');
    await flushMicrotasks();

    expect(api.initialize).toHaveBeenCalledOnce();
    expect(api.prompt).toHaveBeenCalledOnce();
  });

  it('deduplicates concurrent script injections and reuses already-loaded GIS global', async () => {
    const { win, scripts } = installDomHarness();
    const api = createMockGoogleApi();

    const cancelFirst = showGoogleOneTap({
      clientId: 'client-a',
      onCredential: vi.fn<(credential: string) => void>(),
    });
    const cancelSecond = showGoogleOneTap({
      clientId: 'client-b',
      onCredential: vi.fn<(credential: string) => void>(),
    });

    expect(scripts).toHaveLength(1);
    cancelFirst();

    win.google = { accounts: { id: api } };
    scripts[0]?.dispatch('load');
    await flushMicrotasks();

    expect(api.initialize).toHaveBeenCalledOnce();
    expect(api.initialize.mock.calls[0]?.[0]?.client_id).toBe('client-b');
    cancelSecond();

    // Reuses window.google.accounts.id without injecting another script.
    showGoogleOneTap({
      clientId: 'client-c',
      onCredential: vi.fn<(credential: string) => void>(),
    });
    await flushMicrotasks();

    expect(scripts).toHaveLength(1);
    expect(api.initialize).toHaveBeenCalledTimes(2);
  });

  it('returns a safe no-op cancel function outside browser environments or with blank clientId', () => {
    const cancelSsr = showGoogleOneTap({
      clientId: 'client-ssr',
      onCredential: vi.fn<(credential: string) => void>(),
    });
    expect(() => cancelSsr()).not.toThrow();

    const { scripts } = installDomHarness();
    const cancelBlank = showGoogleOneTap({
      clientId: '   ',
      onCredential: vi.fn<(credential: string) => void>(),
    });
    expect(scripts).toHaveLength(0);
    expect(() => cancelBlank()).not.toThrow();
  });
});
