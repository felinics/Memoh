const DEFAULT_STORAGE_KEY = "memoh:chunk-preload-reload-at";
const DEFAULT_COOLDOWN_MS = 15_000;

const CHUNK_LOAD_MESSAGE_PATTERNS: readonly RegExp[] = [
  /Failed to fetch dynamically imported module/i,
  /Importing a module script failed/i,
  /error loading dynamically imported module/i,
  /Unable to preload CSS/i,
  /Loading chunk [\w-]+ failed/i,
];

export interface ChunkReloadStorage {
  getItem(key: string): string | null;
  setItem(key: string, value: string): void;
}

export interface ChunkReloadTarget {
  addEventListener(type: string, listener: (event: unknown) => void): void;
  removeEventListener(type: string, listener: (event: unknown) => void): void;
}

export interface InstallChunkReloadOptions {
  readonly target?: ChunkReloadTarget;
  readonly storage?: ChunkReloadStorage | null;
  readonly storageKey?: string;
  readonly cooldownMs?: number;
  readonly now?: () => number;
  readonly reload?: () => void;
}

/**
 * Reports whether an error originated from a stale dynamic ES/CSS chunk after a new deployment.
 */
export function isChunkLoadError(err: unknown): boolean {
  if (!err) {
    return false;
  }
  if (err instanceof Error) {
    if (err.name === "ChunkLoadError") {
      return true;
    }
    if (CHUNK_LOAD_MESSAGE_PATTERNS.some((pattern) => pattern.test(err.message))) {
      return true;
    }
    if ("cause" in err && err.cause !== undefined && err.cause !== err) {
      return isChunkLoadError(err.cause);
    }
    return false;
  }
  if (typeof err === "string") {
    return CHUNK_LOAD_MESSAGE_PATTERNS.some((pattern) => pattern.test(err));
  }
  return false;
}

function defaultStorage(): ChunkReloadStorage | null {
  if (typeof window === "undefined") {
    return null;
  }
  try {
    return window.sessionStorage;
  } catch {
    return null;
  }
}

function defaultTarget(): ChunkReloadTarget | undefined {
  if (typeof window === "undefined") {
    return undefined;
  }
  return window;
}

function defaultReload(): void {
  if (typeof window !== "undefined") {
    window.location.reload();
  }
}

function readLastReloadAt(storage: ChunkReloadStorage | null, key: string): number {
  if (!storage) {
    return 0;
  }
  try {
    const raw = storage.getItem(key);
    if (!raw) {
      return 0;
    }
    const parsed = Number.parseInt(raw, 10);
    return Number.isFinite(parsed) ? parsed : 0;
  } catch {
    return 0;
  }
}

/**
 * Persists the reload guard timestamp and reports whether the next document will observe it.
 * Private browsing modes and full quotas can make `setItem` throw or silently drop the value;
 * reloading in that state would loop forever because the cooldown is never seen again.
 */
function persistReloadGuard(storage: ChunkReloadStorage | null, key: string, ts: number): boolean {
  if (!storage) {
    return false;
  }
  const stamp = String(ts);
  try {
    storage.setItem(key, stamp);
    return storage.getItem(key) === stamp;
  } catch {
    return false;
  }
}

/**
 * Listens for Vite's `vite:preloadError` event and triggers a single guarded page reload
 * when stale hashed chunks fail to load after a new release.
 */
export function installChunkReloadHandler(options?: InstallChunkReloadOptions): () => void {
  const target = options?.target ?? defaultTarget();
  if (!target) {
    return () => {};
  }

  const storage = options?.storage === undefined ? defaultStorage() : options.storage;
  const storageKey = options?.storageKey ?? DEFAULT_STORAGE_KEY;
  const cooldownMs = options?.cooldownMs ?? DEFAULT_COOLDOWN_MS;
  const now = options?.now ?? Date.now;
  const reload = options?.reload ?? defaultReload;

  const onPreloadError = (event: unknown): void => {
    const current = now();
    const last = readLastReloadAt(storage, storageKey);
    if (last > 0 && current - last < cooldownMs) {
      return;
    }
    // Without a durable guard, leave the event untouched so the route error boundary can
    // show its update prompt instead of reloading in a loop.
    if (!persistReloadGuard(storage, storageKey, current)) {
      return;
    }
    if (typeof event === "object" && event !== null && "preventDefault" in event) {
      const prevent = (event as { preventDefault?: unknown }).preventDefault;
      if (typeof prevent === "function") {
        prevent.call(event);
      }
    }
    reload();
  };

  target.addEventListener("vite:preloadError", onPreloadError);
  return () => {
    target.removeEventListener("vite:preloadError", onPreloadError);
  };
}
