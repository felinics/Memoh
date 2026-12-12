export const PORTAL_SESSION_CHANNEL = 'memoh.portal.session';
export const PORTAL_LOGOUT_STORAGE_KEY = 'memoh.portal.logout-at';

const SESSION_ENDED_EVENT_TYPE = 'session_ended';

export type PortalSessionEndedReason = 'logout' | 'unauthenticated' | 'account_deleted';

export interface PortalSessionEndedEvent {
  readonly reason: PortalSessionEndedReason;
  readonly at: number;
}

interface SessionEndedWirePayload {
  readonly type: typeof SESSION_ENDED_EVENT_TYPE;
  readonly eventId?: string;
  readonly senderId?: string;
  readonly reason?: PortalSessionEndedReason;
  readonly at?: number;
}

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

function parseWirePayload(raw: unknown): SessionEndedWirePayload | null {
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
      return parseWirePayload(JSON.parse(trimmed) as unknown);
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

function sendBroadcastMessage(channel: BroadcastChannel, payload: SessionEndedWirePayload): void {
  const post: unknown = Reflect.get(channel, 'postMessage');
  if (typeof post === 'function') {
    Reflect.apply(post, channel, [payload]);
  }
}

/**
 * Broadcasts session termination to sibling browser tabs via BroadcastChannel
 * with a localStorage storage-event fallback for environments without BroadcastChannel.
 */
export function broadcastPortalSessionEnded(reason: PortalSessionEndedReason = 'logout'): void {
  if (typeof window === 'undefined') {
    return;
  }

  const at = Date.now();
  const payload: SessionEndedWirePayload = {
    type: SESSION_ENDED_EVENT_TYPE,
    eventId: createId(),
    senderId: TAB_ID,
    reason,
    at,
  };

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
    window.localStorage.setItem(PORTAL_LOGOUT_STORAGE_KEY, JSON.stringify(payload));
  } catch {
    // Ignore storage restrictions in private browsing modes.
  }
}

/**
 * Subscribes to cross-tab session termination events emitted by sibling tabs.
 * Ignores events originating from the current tab and deduplicates dual-channel delivery.
 */
export function subscribePortalSessionEnded(listener: (event: PortalSessionEndedEvent) => void): () => void {
  if (typeof window === 'undefined') {
    return () => {};
  }

  const handledEventIds = new Set<string>();

  function deliver(raw: unknown): void {
    const payload = parseWirePayload(raw);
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
    listener({
      reason: payload.reason ?? 'logout',
      at: payload.at ?? Date.now(),
    });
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
    if (event.key !== PORTAL_LOGOUT_STORAGE_KEY || !event.newValue) {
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
