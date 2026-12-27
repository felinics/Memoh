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

interface SessionEnvelope {
  readonly eventId?: string;
  readonly senderId?: string;
  readonly at: number;
}

type SessionMessage =
  | { type: typeof SESSION_ENDED_EVENT_TYPE; reason: PortalSessionEndedReason }
  | { type: typeof SESSION_STARTED_EVENT_TYPE; userId?: string };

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

function sessionEnvelope(raw: unknown, type: SessionMessage['type'], source: 'live' | 'stored' = 'live') {
  while (typeof raw === 'string') {
    const trimmed = raw.trim();
    if (!trimmed) return null;
    if (/^\d+$/.test(trimmed)) {
      const at = Number.parseInt(trimmed, 10);
      return Number.isFinite(at) ? { body: {}, meta: { at } } : null;
    }
    try {
      raw = JSON.parse(trimmed) as unknown;
      if (source === 'stored' && typeof raw === 'string') return null;
    } catch {
      return null;
    }
  }
  if (typeof raw !== 'object' || !raw || Reflect.get(raw, 'type') !== type) return null;
  const eventId = Reflect.get(raw, 'eventId');
  const senderId = Reflect.get(raw, 'senderId');
  const at = Reflect.get(raw, 'at');
  const meta: SessionEnvelope = {
    eventId: typeof eventId === 'string' ? eventId : undefined,
    senderId: typeof senderId === 'string' ? senderId : undefined,
    at: typeof at === 'number' && Number.isFinite(at) ? at : Date.now(),
  };
  return { body: raw, meta };
}

export function parseSessionEndedPayload(raw: unknown, source: 'live' | 'stored' = 'live') {
  const type = SESSION_ENDED_EVENT_TYPE;
  const envelope = sessionEnvelope(raw, type, source);
  if (!envelope) return null;
  const reason = Reflect.get(envelope.body, 'reason');
  return { type, ...envelope.meta, reason: isValidReason(reason) ? reason : 'logout' } as const;
}

function parseSessionStartedPayload(raw: unknown) {
  const envelope = sessionEnvelope(raw, SESSION_STARTED_EVENT_TYPE);
  if (!envelope) return null;
  const id = Reflect.get(envelope.body, 'userId');
  return { ...envelope.meta, userId: typeof id === 'string' ? id.trim() : undefined };
}

function postCrossTabPayload(message: SessionMessage): void {
  if (typeof window === 'undefined') return;
  const storageKey = message.type === SESSION_ENDED_EVENT_TYPE ? PORTAL_LOGOUT_STORAGE_KEY : PORTAL_LOGIN_STORAGE_KEY;
  const payload = { ...message, eventId: createId(), senderId: TAB_ID, at: Date.now() };
  if (typeof BroadcastChannel !== 'undefined') {
    try {
      const channel = new BroadcastChannel(PORTAL_SESSION_CHANNEL);
      try {
        channel.postMessage(payload);
      } finally {
        channel.close();
      }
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

function subscribeCrossTabPayload<TPayload extends SessionEnvelope>(
  storageKey: string,
  parse: (raw: unknown) => TPayload | null,
  onPayload: (payload: TPayload) => void,
): () => void {
  if (typeof window === 'undefined') return () => {};

  // Keep only the last 32 event identities, regardless of delivery channel.
  const recent: string[] = [];
  function deliver(raw: unknown): void {
    const payload = parse(raw);
    if (!payload || payload.senderId === TAB_ID) return;
    if (payload.eventId) {
      if (recent.includes(payload.eventId)) return;
      recent.push(payload.eventId);
      if (recent.length > 32) recent.shift();
    }
    onPayload(payload);
  }

  let channel: BroadcastChannel | undefined;
  try {
    channel = new BroadcastChannel(PORTAL_SESSION_CHANNEL);
    channel.addEventListener('message', (event) => deliver(event.data));
  } catch {
    // The storage listener also works when BroadcastChannel is unavailable.
  }
  const onStorage = (event: StorageEvent): void => {
    if (event.key === storageKey && event.newValue) deliver(event.newValue);
  };
  window.addEventListener('storage', onStorage);
  return () => {
    window.removeEventListener('storage', onStorage);
    try {
      channel?.close();
    } catch {
      // Ignore channel close errors on teardown.
    }
  };
}

export function clearChatSessionStorage(): void {
  try {
    const storage = window.sessionStorage;
    const keys = Array.from({ length: storage.length }, (_, index) => storage.key(index));
    for (const key of keys) {
      if (key?.startsWith('memoh:chat:')) storage.removeItem(key);
    }
  } catch {
    // Restricted storage must not prevent session termination.
  }
}

/**
 * Clears tab-local chat state and broadcasts session termination to sibling browser tabs via BroadcastChannel
 * with a localStorage storage-event fallback for environments without BroadcastChannel.
 */
export function broadcastPortalSessionEnded(reason: PortalSessionEndedReason = 'logout'): void {
  clearChatSessionStorage();
  postCrossTabPayload({ type: SESSION_ENDED_EVENT_TYPE, reason });
}

/**
 * Subscribes to cross-tab session termination events emitted by sibling tabs.
 * Ignores events originating from the current tab and deduplicates dual-channel delivery.
 */
export function subscribePortalSessionEnded(listener: (event: PortalSessionEndedEvent) => void): () => void {
  return subscribeCrossTabPayload(PORTAL_LOGOUT_STORAGE_KEY, parseSessionEndedPayload, (payload) => {
    listener({ reason: payload.reason, at: payload.at });
  });
}

/**
 * Broadcasts a newly established authenticated session to sibling browser tabs via BroadcastChannel
 * with a localStorage storage-event fallback for environments without BroadcastChannel.
 */
export function broadcastPortalSessionStarted(userId?: string): void {
  const id = userId?.trim();
  postCrossTabPayload({ type: SESSION_STARTED_EVENT_TYPE, ...(id ? { userId: id } : {}) });
}

/**
 * Subscribes to cross-tab session start events emitted by sibling tabs.
 * Ignores events originating from the current tab and deduplicates dual-channel delivery.
 */
export function subscribePortalSessionStarted(listener: (event: PortalSessionStartedEvent) => void): () => void {
  return subscribeCrossTabPayload(PORTAL_LOGIN_STORAGE_KEY, parseSessionStartedPayload, (payload) => {
    listener({
      ...(payload.userId ? { userId: payload.userId } : {}),
      at: payload.at,
    });
  });
}
