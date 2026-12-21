import type { Locale } from '#shared/i18n';
import type { ThemeMode } from '#shared/theme/colorMode';
import {
  CaptchaCanceledError,
  CaptchaLoadError,
  createAbortError,
  isAbortLikeError,
  isCaptchaCanceledError,
  type CaptchaAdapter,
  type CaptchaConfigView,
  type CaptchaProof,
  type CaptchaProviderDescriptor,
  type CaptchaTheme,
} from './types';

export interface CaptchaChallengeHost {
  readonly adapters: ReadonlyMap<string, CaptchaAdapter>;
  readonly getContainer: () => HTMLElement | null;
  readonly getLocale: () => Locale;
  readonly getTheme: () => ThemeMode;
  readonly setInteractiveOpen: (open: boolean) => void;
  readonly setActiveDismissHandler: (handler: (() => void) | null) => void;
  readonly refreshSiteMeta: () => Promise<CaptchaConfigView | null>;
}

export interface CaptchaAcquireProofOptions {
  readonly action: string;
  readonly signal?: AbortSignal;
  readonly triedProviders: Set<string>;
}

export interface CaptchaRuntime {
  setHost(host: CaptchaChallengeHost | null): void;
  setSiteMetaCaptcha(config: CaptchaConfigView | null | undefined): void;
  hasAdapters(): boolean;
  getProtectedAction(procedure: string): string | null;
  getProviders(): readonly CaptchaProviderDescriptor[];
  hasUntriedMatchingProvider(triedProviders: ReadonlySet<string>): boolean;
  refreshConfig(signal?: AbortSignal): Promise<CaptchaConfigView | null>;
  acquireProof(options: CaptchaAcquireProofOptions): Promise<CaptchaProof>;
  resetForTests(): void;
}

function toCaptchaTheme(mode: ThemeMode): CaptchaTheme {
  if (mode === 'light') return 'light';
  if (mode === 'dark') return 'dark';
  return 'auto';
}

function toCaptchaLanguage(locale: Locale): string {
  switch (locale) {
    case 'zh-CN':
      return 'zh-cn';
    case 'ja-JP':
      return 'ja';
    default:
      return 'en';
  }
}

function raceWithAbort<T>(promise: Promise<T>, signal?: AbortSignal): Promise<T> {
  if (!signal) {
    return promise;
  }
  if (signal.aborted) {
    return Promise.reject(createAbortError());
  }
  return new Promise<T>((resolve, reject) => {
    const onAbort = () => {
      reject(createAbortError());
    };
    signal.addEventListener('abort', onAbort, { once: true });
    promise.then(
      (value) => {
        signal.removeEventListener('abort', onAbort);
        resolve(value);
      },
      (error: unknown) => {
        signal.removeEventListener('abort', onAbort);
        reject(error);
      },
    );
  });
}

interface QueuedChallenge {
  readonly action: string;
  readonly signal?: AbortSignal;
  readonly triedProviders: Set<string>;
  readonly resolve: (proof: CaptchaProof) => void;
  readonly reject: (error: unknown) => void;
  readonly detachQueuedAbort: () => void;
}

/**
 * Coordinates global captcha configuration, host modal lifecycle, provider failover,
 * and a FIFO serial mutex queue so concurrent protected RPCs never share single-use tokens
 * or contend over the mounted challenge container.
 */
export function createCaptchaRuntime(): CaptchaRuntime {
  let host: CaptchaChallengeHost | null = null;
  let providers: readonly CaptchaProviderDescriptor[] = [];
  let protectedProcedures = new Map<string, string>();
  let inFlightRefresh: Promise<CaptchaConfigView | null> | null = null;
  let running = false;
  let activeHostAbort: (() => void) | null = null;
  const queue: QueuedChallenge[] = [];

  function applyConfig(config: CaptchaConfigView | null | undefined): void {
    if (!config) {
      providers = [];
      protectedProcedures = new Map();
      return;
    }
    providers = [...config.providers];
    const nextProcedures = new Map<string, string>();
    for (const [procedure, action] of Object.entries(config.protectedProcedures ?? {})) {
      const trimmedProcedure = procedure.trim();
      const trimmedAction = action.trim();
      if (trimmedProcedure && trimmedAction) {
        nextProcedures.set(trimmedProcedure, trimmedAction);
      }
    }
    protectedProcedures = nextProcedures;
  }

  type ProviderAttemptOutcome =
    | { readonly ok: true; readonly proof: CaptchaProof }
    | { readonly ok: false; readonly terminal: boolean; readonly error: unknown };

  async function runSingleProviderAttempt(
    activeHost: CaptchaChallengeHost,
    adapter: CaptchaAdapter,
    descriptor: CaptchaProviderDescriptor,
    task: QueuedChallenge,
  ): Promise<ProviderAttemptOutcome> {
    const challengeController = new AbortController();
    let canceledByUser = false;

    const forwardAbort = () => {
      challengeController.abort();
    };
    task.signal?.addEventListener('abort', forwardAbort, { once: true });

    const onUserDismiss = () => {
      canceledByUser = true;
      activeHost.setInteractiveOpen(false);
      challengeController.abort();
    };
    activeHost.setActiveDismissHandler(onUserDismiss);
    activeHostAbort = () => {
      activeHost.setInteractiveOpen(false);
      challengeController.abort();
    };

    try {
      const proof = await adapter.execute({
        siteKey: descriptor.siteKey,
        action: task.action,
        scriptOrigin: descriptor.scriptOrigin,
        container: activeHost.getContainer(),
        theme: toCaptchaTheme(activeHost.getTheme()),
        language: toCaptchaLanguage(activeHost.getLocale()),
        signal: challengeController.signal,
        onInteractiveStart() {
          if (!challengeController.signal.aborted) {
            activeHost.setInteractiveOpen(true);
          }
        },
        onInteractiveEnd() {
          activeHost.setInteractiveOpen(false);
        },
      });
      if (canceledByUser) {
        return { ok: false, terminal: true, error: new CaptchaCanceledError() };
      }
      if (task.signal?.aborted || challengeController.signal.aborted) {
        return { ok: false, terminal: true, error: createAbortError() };
      }
      return { ok: true, proof };
    } catch (error) {
      if (canceledByUser || isCaptchaCanceledError(error)) {
        return { ok: false, terminal: true, error: new CaptchaCanceledError() };
      }
      if (task.signal?.aborted || isAbortLikeError(error)) {
        return { ok: false, terminal: true, error: createAbortError() };
      }
      return { ok: false, terminal: false, error };
    } finally {
      activeHostAbort = null;
      activeHost.setActiveDismissHandler(null);
      activeHost.setInteractiveOpen(false);
      task.signal?.removeEventListener('abort', forwardAbort);
      try {
        adapter.reset?.();
      } catch {
        // Ignore third-party widget reset errors during cleanup.
      }
    }
  }

  async function executeSerialized(task: QueuedChallenge): Promise<CaptchaProof> {
    if (task.signal?.aborted) {
      throw createAbortError();
    }

    const activeHost = host;
    if (!activeHost || activeHost.adapters.size === 0) {
      throw new CaptchaLoadError('none', 'No captcha adapters are registered');
    }

    const candidates = providers;
    if (candidates.length === 0) {
      throw new CaptchaLoadError('none', 'No captcha providers are configured');
    }

    const attemptAt = async (idx: number, lastError: unknown): Promise<CaptchaProof> => {
      if (idx >= candidates.length) {
        throw lastError ?? new CaptchaLoadError('unknown', 'No captcha provider could complete verification');
      }
      if (task.signal?.aborted) {
        throw createAbortError();
      }
      const descriptor = candidates[idx];
      if (!descriptor || task.triedProviders.has(descriptor.provider)) {
        return attemptAt(idx + 1, lastError);
      }

      task.triedProviders.add(descriptor.provider);
      const adapter = activeHost.adapters.get(descriptor.provider);
      if (!adapter) {
        return attemptAt(
          idx + 1,
          new CaptchaLoadError(descriptor.provider, `Unsupported captcha provider: ${descriptor.provider}`),
        );
      }

      const outcome = await runSingleProviderAttempt(activeHost, adapter, descriptor, task);
      if (outcome.ok) {
        return outcome.proof;
      }
      if (outcome.terminal) {
        throw outcome.error;
      }
      return attemptAt(idx + 1, outcome.error);
    };

    return attemptAt(0, null);
  }

  function drainQueue(): void {
    if (running) {
      return;
    }
    const nextTask = queue.shift();
    if (!nextTask) {
      return;
    }
    nextTask.detachQueuedAbort();
    if (nextTask.signal?.aborted) {
      nextTask.reject(createAbortError());
      drainQueue();
      return;
    }
    running = true;
    void executeSerialized(nextTask).then(
      (proof) => {
        running = false;
        nextTask.resolve(proof);
        drainQueue();
      },
      (error: unknown) => {
        running = false;
        nextTask.reject(error);
        drainQueue();
      },
    );
  }

  return {
    setHost(nextHost) {
      if (nextHost === null && host !== null) {
        activeHostAbort?.();
        while (queue.length > 0) {
          const pending = queue.shift();
          pending?.detachQueuedAbort();
          pending?.reject(createAbortError());
        }
      }
      host = nextHost;
    },

    setSiteMetaCaptcha(config) {
      applyConfig(config);
    },

    hasAdapters() {
      return host !== null && host.adapters.size > 0;
    },

    getProtectedAction(procedure) {
      return protectedProcedures.get(procedure) ?? null;
    },

    getProviders() {
      return providers;
    },

    hasUntriedMatchingProvider(triedProviders) {
      if (!host || host.adapters.size === 0) {
        return false;
      }
      return providers.some((entry) => !triedProviders.has(entry.provider) && host!.adapters.has(entry.provider));
    },

    refreshConfig(signal) {
      if (!host) {
        return Promise.resolve(null);
      }
      if (!inFlightRefresh) {
        const activeHost = host;
        inFlightRefresh = activeHost
          .refreshSiteMeta()
          .then((config) => {
            applyConfig(config);
            return config;
          })
          .finally(() => {
            inFlightRefresh = null;
          });
      }
      return raceWithAbort(inFlightRefresh, signal);
    },

    acquireProof({ action, signal, triedProviders }) {
      if (signal?.aborted) {
        return Promise.reject(createAbortError());
      }
      return new Promise<CaptchaProof>((resolve, reject) => {
        let detached = false;
        const onQueuedAbort = () => {
          const idx = queue.indexOf(task);
          if (idx !== -1) {
            queue.splice(idx, 1);
          }
          detachQueuedAbort();
          reject(createAbortError());
        };
        const detachQueuedAbort = () => {
          if (detached) return;
          detached = true;
          signal?.removeEventListener('abort', onQueuedAbort);
        };
        const task: QueuedChallenge = {
          action,
          signal,
          triedProviders,
          resolve,
          reject,
          detachQueuedAbort,
        };
        signal?.addEventListener('abort', onQueuedAbort, { once: true });
        queue.push(task);
        drainQueue();
      });
    },

    resetForTests() {
      activeHostAbort?.();
      activeHostAbort = null;
      host = null;
      providers = [];
      protectedProcedures = new Map();
      inFlightRefresh = null;
      running = false;
      while (queue.length > 0) {
        const pending = queue.shift();
        pending?.detachQueuedAbort();
        pending?.reject(createAbortError());
      }
    },
  };
}

export const portalCaptchaRuntime = createCaptchaRuntime();
