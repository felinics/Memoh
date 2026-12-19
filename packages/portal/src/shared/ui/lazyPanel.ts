import {
  createElement,
  lazy,
  type Component,
  type ComponentType,
  type LazyExoticComponent,
  type ReactNode,
} from 'react';

const DEFAULT_RETRY_DELAY_MS = 150;

function delay(ms: number): Promise<void> {
  return new Promise((resolve) => {
    globalThis.setTimeout(resolve, ms);
  });
}

type LazyComponentTarget = ((props: never) => ReactNode) | (new (props: never) => Component<never, unknown>);

type LazyComponentProps<T extends LazyComponentTarget> = T extends (props: infer P) => ReactNode
  ? P
  : T extends new (props: infer P) => Component<never, unknown>
    ? P
    : Record<string, never>;

type RuntimeComponent = ComponentType<Record<string, unknown>>;
type RuntimeModule = { readonly default: RuntimeComponent };

export interface LazyPanelOptions {
  /** Delay before the single automatic in-place retry on transient chunk failure. Defaults to 150ms. */
  readonly retryDelayMs?: number;
}

export interface LazyPanelComponent<T extends LazyComponentTarget> {
  (props: LazyComponentProps<T>): ReactNode;
  /** Preloads the backing dynamic module without mounting the component. Safe to call repeatedly. */
  readonly preload: () => Promise<void>;
  /** Clears a terminal render-time failure so the next mount starts a fresh dynamic import. */
  readonly reset: () => void;
}

const failedPanelsByError = new Map<unknown, Set<() => void>>();

function registerFailedPanel(error: unknown, reset: () => void): void {
  let listeners = failedPanelsByError.get(error);
  if (!listeners) {
    listeners = new Set();
    failedPanelsByError.set(error, listeners);
  }
  listeners.add(reset);
}

function unregisterFailedPanel(error: unknown, reset: () => void): void {
  const listeners = failedPanelsByError.get(error);
  if (!listeners) {
    return;
  }
  listeners.delete(reset);
  if (listeners.size === 0) {
    failedPanelsByError.delete(error);
  }
}

/**
 * Resets lazy panels whose terminal failure has been committed to an ErrorBoundary:
 * - When `error` is supplied, resets only the panels that threw that exact error reference;
 * - When omitted, resets every currently failed lazy panel.
 * Called from ErrorBoundary commit/reset hooks so React 19 concurrent `shouldYield()` pauses can
 * never clear failed state prematurely before the boundary catches the error.
 */
export function resetFailedLazyPanels(error?: unknown): void {
  if (error !== undefined) {
    const listeners = failedPanelsByError.get(error);
    if (!listeners) {
      return;
    }
    failedPanelsByError.delete(error);
    for (const reset of listeners) {
      reset();
    }
    return;
  }

  const allResets: Array<() => void> = [];
  for (const listeners of failedPanelsByError.values()) {
    for (const reset of listeners) {
      allResets.push(reset);
    }
  }
  failedPanelsByError.clear();
  for (const reset of allResets) {
    reset();
  }
}

/**
 * Wraps a dynamic component import with deduplicated `.preload()` support and 1-shot in-place
 * retry on transient module-load failure. Speculative preload failures without a mounted Suspense
 * consumer reset immediately; render-time terminal failures remain rejected until the enclosing
 * ErrorBoundary commits and calls `resetFailedLazyPanels(error)` (or the component's `.reset()`).
 */
export function lazyPanel<T extends LazyComponentTarget>(
  loader: () => Promise<{ readonly default: T }>,
  options?: LazyPanelOptions,
): LazyPanelComponent<T> {
  type PendingState = {
    readonly status: 'pending';
    promise: Promise<RuntimeModule>;
    readonly innerLazy: LazyExoticComponent<RuntimeComponent>;
    observedByRender: boolean;
  };
  type FailedState = {
    readonly status: 'failed';
    readonly error: unknown;
  };
  type LoadState =
    | { readonly status: 'idle' }
    | PendingState
    | { readonly status: 'loaded'; readonly module: RuntimeModule }
    | FailedState;

  const retryDelayMs = options?.retryDelayMs ?? DEFAULT_RETRY_DELAY_MS;
  const emptyModule: RuntimeModule = { default: () => null };
  let state: LoadState = { status: 'idle' };

  function clearFailedState(): void {
    if (state.status !== 'failed') {
      return;
    }
    const { error } = state;
    state = { status: 'idle' };
    unregisterFailedPanel(error, clearFailedState);
  }

  async function loadWithRetry(): Promise<RuntimeModule> {
    try {
      return (await loader()) as unknown as RuntimeModule;
    } catch {
      if (retryDelayMs > 0) {
        await delay(retryDelayMs);
      }
      return (await loader()) as unknown as RuntimeModule;
    }
  }

  function ensureLoading(): PendingState {
    if (state.status === 'pending') {
      return state;
    }

    const pending: PendingState = {
      status: 'pending',
      promise: Promise.resolve(emptyModule),
      innerLazy: lazy(() => pending.promise),
      observedByRender: false,
    };
    state = pending;

    pending.promise = (async (): Promise<RuntimeModule> => {
      try {
        const mod = await loadWithRetry();
        state = { status: 'loaded', module: mod };
        return mod;
      } catch (retryError: unknown) {
        if (state !== pending) {
          return emptyModule;
        }
        if (pending.observedByRender) {
          const failed: FailedState = {
            status: 'failed',
            error: retryError,
          };
          state = failed;
          registerFailedPanel(retryError, clearFailedState);
          return {
            default: () => {
              throw failed.error;
            },
          };
        }
        // Speculative preload with no mounted Suspense consumer: reset immediately so a later
        // preload() or mount starts a fresh import.
        state = { status: 'idle' };
        return emptyModule;
      }
    })();

    return pending;
  }

  function LazyPanelWrapper(props: LazyComponentProps<T>): ReactNode {
    const runtimeProps = props as Record<string, unknown>;
    if (state.status === 'loaded') {
      return createElement(state.module.default, runtimeProps);
    }
    if (state.status === 'failed') {
      throw state.error;
    }

    const pending = ensureLoading();
    pending.observedByRender = true;
    return createElement(pending.innerLazy, runtimeProps);
  }

  LazyPanelWrapper.preload = (): Promise<void> => {
    if (state.status === 'loaded') {
      return Promise.resolve();
    }
    if (state.status === 'failed') {
      clearFailedState();
    }
    return ensureLoading().promise.then(() => undefined);
  };

  LazyPanelWrapper.reset = clearFailedState;

  return LazyPanelWrapper;
}
