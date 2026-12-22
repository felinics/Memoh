import type { CallOptions } from "@connectrpc/connect";

/**
 * Unidirectional opt-out HTTP header indicating that an RPC is an automated
 * background poll rather than direct user activity, so the server does not
 * extend sliding session expiry or update session last-seen timestamps.
 */
export const SESSION_ACTIVITY_HEADER = "X-Memoh-Session-Activity" as const;

/**
 * Header value for {@link SESSION_ACTIVITY_HEADER} marking automated passive polling.
 */
export const SESSION_ACTIVITY_PASSIVE = "passive" as const;

/**
 * Returns a fresh Headers instance with the passive session activity header set,
 * preserving any caller-supplied headers without mutating the input.
 */
export function passiveSessionActivityHeaders(baseHeaders?: HeadersInit): Headers {
  const headers = new Headers(baseHeaders);
  headers.set(SESSION_ACTIVITY_HEADER, SESSION_ACTIVITY_PASSIVE);
  return headers;
}

/**
 * Returns a new ConnectRPC CallOptions object with the passive session activity header
 * attached, preserving any caller options and headers without mutating the input.
 */
export function withPassiveSessionActivity(options?: CallOptions): CallOptions {
  if (!options) {
    return { headers: passiveSessionActivityHeaders() };
  }
  return {
    ...options,
    headers: passiveSessionActivityHeaders(options.headers),
  };
}

/**
 * Per-fetch state passed into {@link PassivePollTracker} to distinguish initial or
 * user-triggered fetches from automated background polling ticks.
 */
export interface PassivePollDecisionInput {
  /** Stable identifier for the current fetch target (such as a serialized query key). */
  readonly key: string;
  /** Whether automated background polling is active for this target. Defaults to `true`. */
  readonly pollingEnabled?: boolean;
  /** Whether at least one fetch for this target has previously succeeded. Defaults to `true`. */
  readonly hasPriorData?: boolean;
  /** Whether this fetch resulted from an explicit cache invalidation (excluding error retries). Defaults to `false`. */
  readonly invalidated?: boolean;
}

/**
 * Framework-agnostic state machine that tags only repeated automated polling ticks
 * with the passive session-activity header while leaving initial loads, target changes,
 * explicit invalidations, and manual refreshes interactive.
 */
export interface PassivePollTracker {
  /** Advances tracker state for the upcoming fetch and reports whether it is a passive poll. */
  consume(input: PassivePollDecisionInput): boolean;
  /** Returns merged passive headers when passive, or `baseHeaders` unchanged when interactive. */
  resolveHeaders(input: PassivePollDecisionInput, baseHeaders?: HeadersInit): HeadersInit | undefined;
  /** Returns CallOptions with the passive header merged when passive, or `options` unchanged when interactive. */
  resolveCallOptions(input: PassivePollDecisionInput, options?: CallOptions): CallOptions | undefined;
  /** Marks all fetches started while `fn` is running (supporting concurrent calls) as interactive. */
  runInteractive<T>(fn: () => Promise<T>): Promise<T>;
  /** Clears remembered target history so the next fetch is treated as an initial interactive load. */
  reset(): void;
}

/**
 * Creates an isolated {@link PassivePollTracker} instance for a dual-use polling query.
 */
export function createPassivePollTracker(): PassivePollTracker {
  let lastKey: string | null = null;
  let interactiveDepth = 0;

  const consume = (input: PassivePollDecisionInput): boolean => {
    const pollingEnabled = input.pollingEnabled ?? true;
    const hasPriorData = input.hasPriorData ?? true;
    const invalidated = input.invalidated ?? false;
    const isPassive =
      pollingEnabled &&
      interactiveDepth === 0 &&
      !invalidated &&
      lastKey === input.key &&
      hasPriorData;
    lastKey = input.key;
    return isPassive;
  };

  const resolveHeaders = (
    input: PassivePollDecisionInput,
    baseHeaders?: HeadersInit,
  ): HeadersInit | undefined => (consume(input) ? passiveSessionActivityHeaders(baseHeaders) : baseHeaders);

  const resolveCallOptions = (
    input: PassivePollDecisionInput,
    options?: CallOptions,
  ): CallOptions | undefined => (consume(input) ? withPassiveSessionActivity(options) : options);

  const runInteractive = async <T>(fn: () => Promise<T>): Promise<T> => {
    interactiveDepth += 1;
    try {
      return await fn();
    } finally {
      interactiveDepth = Math.max(0, interactiveDepth - 1);
    }
  };

  const reset = (): void => {
    lastKey = null;
  };

  return {
    consume,
    resolveHeaders,
    resolveCallOptions,
    runInteractive,
    reset,
  };
}
