import { addIntegration, getClient, getReplay, replayIntegration } from "@sentry/browser";
import {
  resolveReplaySampleRate,
  scrubReplayRecordingEvent,
  type AttachReplayIntegrationOptions,
  type ErrorTrackingReplayModule,
  type ErrorTrackingReplayOptions,
  type ReplayRecordingEventLike,
} from "./error-tracking-core.js";
import { getClientPathRedactors } from "./error-tracking-redactors.js";

export type {
  AttachReplayIntegrationOptions,
  ErrorTrackingReplayModule,
  ErrorTrackingReplayOptions,
};

export const MEMOH_REPLAY_BLOCK_SELECTORS = Object.freeze([
  ".sentry-block",
  "[data-sentry-block]",
] as const);

export const MEMOH_REPLAY_UNMASK_SELECTORS = Object.freeze([
  ".sentry-unmask",
  "[data-sentry-unmask]",
] as const);

export const MEMOH_REPLAY_UNBLOCK_SELECTORS = Object.freeze([
  ".sentry-unblock",
  "[data-sentry-unblock]",
  "svg.lucide",
] as const);

const MEMOH_REPLAY_LOCKED_INPUT_MASK_SELECTORS = Object.freeze([
  "input",
  "textarea",
  "select",
  "option",
  "[contenteditable]",
] as const);

export const MEMOH_REPLAY_PRIVACY_DEFAULTS = Object.freeze({
  maskAllText: true,
  maskAllInputs: true,
  blockAllMedia: true,
  networkDetailAllowUrls: Object.freeze([] as readonly string[]),
  networkCaptureBodies: false,
  block: MEMOH_REPLAY_BLOCK_SELECTORS,
  unmask: MEMOH_REPLAY_UNMASK_SELECTORS,
  unblock: MEMOH_REPLAY_UNBLOCK_SELECTORS,
});

interface ReplayEventBufferLike {
  addEvent?: (event: ReplayRecordingEventLike) => unknown;
}

interface ReplayContainerLike {
  eventBuffer?: ReplayEventBufferLike | null;
}

const wrappedEventBuffers = /* @__PURE__ */ new WeakSet<object>();
let lastCreatedReplay: Record<string, unknown> | null = null;

export function createReplayIntegration(
  options?: ErrorTrackingReplayOptions,
): ReturnType<typeof replayIntegration> {
  const block = mergeUniqueSelectors(MEMOH_REPLAY_BLOCK_SELECTORS, options?.extraBlockSelectors);
  const unmask = mergeUniqueSelectors(MEMOH_REPLAY_UNMASK_SELECTORS, options?.extraUnmaskSelectors);
  const unblock = mergeUniqueSelectors(
    MEMOH_REPLAY_UNBLOCK_SELECTORS,
    options?.extraUnblockSelectors,
  );
  // Keep form controls permanently masked so an ancestor [data-sentry-unmask] cannot
  // unmask input, textarea, select, or option values via selector-distance precedence.
  const mask = mergeUniqueSelectors(MEMOH_REPLAY_LOCKED_INPUT_MASK_SELECTORS, options?.mask);
  const pathRedactors = options?.pathRedactors ? [...options.pathRedactors] : undefined;
  const integration = replayIntegration({
    ...(options?.ignore ? { ignore: [...options.ignore] } : {}),
    ...(options?.stickySession !== undefined ? { stickySession: options.stickySession } : {}),
    // Non-negotiable privacy defaults applied last so callers cannot weaken them at runtime.
    maskAllText: true,
    maskAllInputs: true,
    blockAllMedia: true,
    networkDetailAllowUrls: [],
    networkCaptureBodies: false,
    mask,
    block,
    unmask,
    unblock,
    beforeAddRecordingEvent(event) {
      return scrubReplayRecordingEvent(event, { pathRedactors });
    },
  });
  lastCreatedReplay = integration as unknown as Record<string, unknown>;
  return integration;
}

export function attachReplayIntegration(options?: AttachReplayIntegrationOptions): boolean {
  const client = getClient();
  if (!client || client.getOptions().enabled === false) {
    return false;
  }

  if (getReplay() || client.getIntegrationByName("Replay")) {
    return true;
  }

  const clientOptions = client.getOptions() as {
    replaysSessionSampleRate?: number;
    replaysOnErrorSampleRate?: number;
  };
  const sessionSampleRate = resolveReplaySampleRate(
    clientOptions.replaysSessionSampleRate,
    options?.replaySessionSampleRate,
  );
  const onErrorSampleRate = resolveReplaySampleRate(
    clientOptions.replaysOnErrorSampleRate,
    options?.replayOnErrorSampleRate,
  );
  if (sessionSampleRate <= 0 && onErrorSampleRate <= 0) {
    return false;
  }

  clientOptions.replaysSessionSampleRate = sessionSampleRate;
  clientOptions.replaysOnErrorSampleRate = onErrorSampleRate;

  const mergedPathRedactors = mergeUniqueRegExps(
    getClientPathRedactors(client),
    options?.pathRedactors,
  );

  try {
    // Clear any stale module-level initialization guard left by a closed client
    // or standalone createReplayIntegration() call when no Replay is currently attached.
    if (lastCreatedReplay) {
      lastCreatedReplay["_isInitialized"] = false;
    }
    const integration = createReplayIntegration({
      ...options,
      ...(mergedPathRedactors.length > 0 ? { pathRedactors: mergedPathRedactors } : {}),
    });

    // Guard non-custom Meta recording events (type === 4) whose `data.href` bypasses
    // `beforeAddRecordingEvent` by scrubbing at buffer ingestion on every replayStart.
    const scrubMetaOnReplayStart = (): void => {
      wrapReplayEventBufferMetaScrubber(integration, mergedPathRedactors);
    };
    const unsubscribeReplayStart = client.on("replayStart", scrubMetaOnReplayStart);
    client.on("close", () => {
      unsubscribeReplayStart();
    });

    addIntegration(integration);
    wrapReplayEventBufferMetaScrubber(integration, mergedPathRedactors);
    return Boolean(client.getIntegrationByName("Replay"));
  } catch {
    return false;
  }
}

function wrapReplayEventBufferMetaScrubber(
  integration: unknown,
  pathRedactors: readonly RegExp[],
): void {
  try {
    const container = (integration as Record<string, unknown>)?.["_replay"] as
      | ReplayContainerLike
      | undefined;
    const buffer = container?.eventBuffer;
    if (!buffer || typeof buffer.addEvent !== "function" || wrappedEventBuffers.has(buffer)) {
      return;
    }
    wrappedEventBuffers.add(buffer);
    const originalAddEvent = buffer.addEvent.bind(buffer);
    buffer.addEvent = (event: ReplayRecordingEventLike) => {
      if (event && typeof event === "object" && event.type === 4) {
        return originalAddEvent(
          scrubReplayRecordingEvent(event, {
            pathRedactors: pathRedactors.length > 0 ? pathRedactors : undefined,
          }),
        );
      }
      return originalAddEvent(event);
    };
  } catch {
    // Never break replay startup if internal buffer layout changes.
  }
}

function mergeUniqueSelectors(
  base: readonly string[],
  extra?: readonly string[],
): string[] {
  const out = [...base];
  if (!extra) {
    return out;
  }
  const seen = new Set(base);
  for (const raw of extra) {
    const trimmed = raw.trim();
    if (trimmed.length > 0 && !seen.has(trimmed)) {
      seen.add(trimmed);
      out.push(trimmed);
    }
  }
  return out;
}

function mergeUniqueRegExps(
  first?: readonly RegExp[],
  second?: readonly RegExp[],
): RegExp[] {
  const out: RegExp[] = [];
  const seen = new Set<string>();
  for (const list of [first, second]) {
    if (!list) {
      continue;
    }
    for (const pattern of list) {
      const key = `${pattern.source}/${pattern.flags}`;
      if (!seen.has(key)) {
        seen.add(key);
        out.push(pattern);
      }
    }
  }
  return out;
}
