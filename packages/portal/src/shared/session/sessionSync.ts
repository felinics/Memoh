export const PORTAL_SESSION_CHANNEL = 'memoh.portal.session';
export const PORTAL_LOGOUT_STORAGE_KEY = 'memoh.portal.logout-at';
export const PORTAL_LOGIN_STORAGE_KEY = 'memoh.portal.login-at';

const SESSION_ENDED_EVENT_TYPE = 'session_ended';
const SESSION_STARTED_EVENT_TYPE = 'session_started';

export type PortalSessionEndedReason = 'logout' | 'unauthenticated' | 'account_deleted';

export interface PortalSessionEndedEvent {
  readonly reason: PortalSessionEndedReason;
  readonly at: number;
}

export interface PortalSessionStartedEvent {
  readonly userId?: string;
  readonly at: number;
}

interface SessionEndedWirePayload {
  readonly type: typeof SESSION_ENDED_EVENT_TYPE;
  readonly eventId?: string;
  readonly senderId?: string;
  readonly reason?: PortalSessionEndedReason;
  readonly at?: number;
}

interface SessionStartedWirePayload {
  readonly type: typeof SESSION_STARTED_EVENT_TYPE;
  readonly eventId?: string;
  readonly senderId?: string;
  readonly userId?: string;
  readonly at?: number;
}

type SessionWirePayload = SessionEndedWirePayload | SessionStartedWirePayload;

function createId(): string {
  if (typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function') {
    return crypto.randomUUID();
  }
  return `${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 10)}`;
}

const TAB_ID = createId();

function isValidReason(value: unknown): value is PortalSessionEndedReason {
  return value === 'logout' || value === 'unauthenticated' || value === 'account_deleted';
}

function parseSessionEndedPayload(raw: unknown): SessionEndedWirePayload | null {
  if (typeof raw === 'string') {
    const trimmed = raw.trim();
    if (!trimmed) {
      return null;
    }
    if (/^\d+$/.test(trimmed)) {
      const at = Number.parseInt(trimmed, 10);
      return Number.isFinite(at) ? { type: SESSION_ENDED_EVENT_TYPE, at, reason: 'logout' } : null;
    }
    try {
      return parseSessionEndedPayload(JSON.parse(trimmed) as unknown);
    } catch {
      return null;
    }
  }

  if (typeof raw !== 'object' || raw === null) {
    return null;
  }

  const type = Reflect.get(raw, 'type');
  if (type !== SESSION_ENDED_EVENT_TYPE) {
    return null;
  }

  const eventId = Reflect.get(raw, 'eventId');
  const senderId = Reflect.get(raw, 'senderId');
  const reason = Reflect.get(raw, 'reason');
  const at = Reflect.get(raw, 'at');

  return {
    type: SESSION_ENDED_EVENT_TYPE,
    eventId: typeof eventId === 'string' ? eventId : undefined,
    senderId: typeof senderId === 'string' ? senderId : undefined,
    reason: isValidReason(reason) ? reason : 'logout',
    at: typeof at === 'number' && Number.isFinite(at) ? at : Date.now(),
  };
}

function parseSessionStartedPayload(raw: unknown): SessionStartedWirePayload | null {
  if (typeof raw === 'string') {
    const trimmed = raw.trim();
    if (!trimmed) {
      return null;
    }
    if (/^\d+$/.test(trimmed)) {
      const at = Number.parseInt(trimmed, 10);
      return Number.isFinite(at) ? { type: SESSION_STARTED_EVENT_TYPE, at } : null;
    }
    try {
      return parseSessionStartedPayload(JSON.parse(trimmed) as unknown);
    } catch {
      return null;
    }
  }

  if (typeof raw !== 'object' || raw === null) {
    return null;
  }

  const type = Reflect.get(raw, 'type');
  if (type !== SESSION_STARTED_EVENT_TYPE) {
    return null;
  }

  const eventId = Reflect.get(raw, 'eventId');
  const senderId = Reflect.get(raw, 'senderId');
  const userId = Reflect.get(raw, 'userId');
  const at = Reflect.get(raw, 'at');
  const normalizedUserId = typeof userId === 'string' ? userId.trim() || undefined : undefined;

  return {
    type: SESSION_STARTED_EVENT_TYPE,
    eventId: typeof eventId === 'string' ? eventId : undefined,
    senderId: typeof senderId === 'string' ? senderId : undefined,
    ...(normalizedUserId ? { userId: normalizedUserId } : {}),
    at: typeof at === 'number' && Number.isFinite(at) ? at : Date.now(),
  };
}

function sendBroadcastMessage(channel: BroadcastChannel, payload: SessionWirePayload): void {
  const post: unknown = Reflect.get(channel, 'postMessage');
  if (typeof post === 'function') {
    Reflect.apply(post, channel, [payload]);
  }
}

function postCrossTabPayload(storageKey: string, payload: SessionWirePayload): void {
  if (typeof window === 'undefined') {
    return;
  }

  if (typeof BroadcastChannel !== 'undefined') {
    try {
      const channel = new BroadcastChannel(PORTAL_SESSION_CHANNEL);
      sendBroadcastMessage(channel, payload);
      channel.close();
    } catch {
      // Fall through to localStorage fallback.
    }
  }

  try {
    window.localStorage.setItem(storageKey, JSON.stringify(payload));
  } catch {
    // Ignore storage restrictions in private browsing modes.
  }
}

function subscribeCrossTabPayload<TPayload extends SessionWirePayload>(
  storageKey: string,
  parse: (raw: unknown) => TPayload | null,
  onPayload: (payload: TPayload) => void,
): () => void {
  if (typeof window === 'undefined') {
    return () => {};
  }

  const handledEventIds = new Set<string>();

  function deliver(raw: unknown): void {
    const payload = parse(raw);
    if (!payload) {
      return;
    }
    if (payload.senderId && payload.senderId === TAB_ID) {
      return;
    }
    if (payload.eventId) {
      if (handledEventIds.has(payload.eventId)) {
        return;
      }
      handledEventIds.add(payload.eventId);
      if (handledEventIds.size > 32) {
        const oldest = handledEventIds.values().next().value;
        if (oldest !== undefined) {
          handledEventIds.delete(oldest);
        }
      }
    }
    onPayload(payload);
  }

  let channel: BroadcastChannel | null = null;
  if (typeof BroadcastChannel !== 'undefined') {
    try {
      channel = new BroadcastChannel(PORTAL_SESSION_CHANNEL);
      channel.addEventListener('message', (event: MessageEvent) => {
        deliver(event.data);
      });
    } catch {
      channel = null;
    }
  }

  const onStorage = (event: StorageEvent): void => {
    if (event.key !== storageKey || !event.newValue) {
      return;
    }
    deliver(event.newValue);
  };

  window.addEventListener('storage', onStorage);

  return () => {
    window.removeEventListener('storage', onStorage);
    if (channel) {
      try {
        channel.close();
      } catch {
        // Ignore channel close errors on teardown.
      }
      channel = null;
    }
  };
}

/**
 * Broadcasts session termination to sibling browser tabs via BroadcastChannel
 * with a localStorage storage-event fallback for environments without BroadcastChannel.
 */
export function broadcastPortalSessionEnded(reason: PortalSessionEndedReason = 'logout'): void {
  const payload: SessionEndedWirePayload = {
    type: SESSION_ENDED_EVENT_TYPE,
    eventId: createId(),
    senderId: TAB_ID,
    reason,
    at: Date.now(),
  };
  postCrossTabPayload(PORTAL_LOGOUT_STORAGE_KEY, payload);
}

/**
 * Subscribes to cross-tab session termination events emitted by sibling tabs.
 * Ignores events originating from the current tab and deduplicates dual-channel delivery.
 */
export function subscribePortalSessionEnded(listener: (event: PortalSessionEndedEvent) => void): () => void {
  return subscribeCrossTabPayload(PORTAL_LOGOUT_STORAGE_KEY, parseSessionEndedPayload, (payload) => {
    listener({
      reason: payload.reason ?? 'logout',
      at: payload.at ?? Date.now(),
    });
  });
}

/**
 * Broadcasts a newly established authenticated session to sibling browser tabs via BroadcastChannel
 * with a localStorage storage-event fallback for environments without BroadcastChannel.
 */
export function broadcastPortalSessionStarted(userId?: string): void {
  const normalizedUserId = userId?.trim() || undefined;
  const payload: SessionStartedWirePayload = {
    type: SESSION_STARTED_EVENT_TYPE,
    eventId: createId(),
    senderId: TAB_ID,
    ...(normalizedUserId ? { userId: normalizedUserId } : {}),
    at: Date.now(),
  };
  postCrossTabPayload(PORTAL_LOGIN_STORAGE_KEY, payload);
}

/**
 * Subscribes to cross-tab session start events emitted by sibling tabs.
 * Ignores events originating from the current tab and deduplicates dual-channel delivery.
 */
export function subscribePortalSessionStarted(listener: (event: PortalSessionStartedEvent) => void): () => void {
  return subscribeCrossTabPayload(PORTAL_LOGIN_STORAGE_KEY, parseSessionStartedPayload, (payload) => {
    listener({
      ...(payload.userId ? { userId: payload.userId } : {}),
      at: payload.at ?? Date.now(),
    });
  });
}
