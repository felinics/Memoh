import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  PORTAL_LOGIN_STORAGE_KEY,
  PORTAL_LOGOUT_STORAGE_KEY,
  PORTAL_SESSION_CHANNEL,
  broadcastPortalSessionEnded,
  broadcastPortalSessionStarted,
  subscribePortalSessionEnded,
  subscribePortalSessionStarted,
  type PortalSessionEndedEvent,
  type PortalSessionStartedEvent,
} from './sessionSync';

describe('Portal cross-tab sessionSync', () => {
  beforeEach(() => {
    window.localStorage.clear();
  });

  afterEach(() => {
    window.localStorage.clear();
  });

  it('writes logout marker to localStorage and ignores self-originated broadcasts in the same tab', () => {
    const listener = vi.fn<(event: PortalSessionEndedEvent) => void>();
    const unsubscribe = subscribePortalSessionEnded(listener);

    broadcastPortalSessionEnded('logout');

    const stored = window.localStorage.getItem(PORTAL_LOGOUT_STORAGE_KEY);
    expect(stored).toBeTruthy();
    expect(stored).toContain('"reason":"logout"');
    expect(listener).not.toHaveBeenCalled();

    unsubscribe();
  });

  it('delivers sibling-tab StorageEvent notifications and deduplicates dual-channel events by eventId', () => {
    const listener = vi.fn<(event: PortalSessionEndedEvent) => void>();
    const unsubscribe = subscribePortalSessionEnded(listener);

    const sharedPayload = {
      type: 'session_ended',
      eventId: 'evt_dedup_1',
      senderId: 'remote-tab-1',
      reason: 'unauthenticated',
      at: 1_760_000_000_000,
    };

    window.dispatchEvent(
      new StorageEvent('storage', {
        key: PORTAL_LOGOUT_STORAGE_KEY,
        newValue: JSON.stringify(sharedPayload),
      }),
    );

    // A duplicate delivery with the same eventId (for example from BroadcastChannel) is ignored.
    window.dispatchEvent(
      new StorageEvent('storage', {
        key: PORTAL_LOGOUT_STORAGE_KEY,
        newValue: JSON.stringify(sharedPayload),
      }),
    );

    expect(listener).toHaveBeenCalledTimes(1);
    expect(listener).toHaveBeenCalledWith({
      reason: 'unauthenticated',
      at: 1_760_000_000_000,
    });

    // Unrelated storage keys are ignored.
    window.dispatchEvent(
      new StorageEvent('storage', {
        key: 'unrelated-key',
        newValue: '12345',
      }),
    );
    expect(listener).toHaveBeenCalledTimes(1);

    // Plain numeric fallback timestamp values also trigger delivery.
    window.dispatchEvent(
      new StorageEvent('storage', {
        key: PORTAL_LOGOUT_STORAGE_KEY,
        newValue: '1760000001000',
      }),
    );
    expect(listener).toHaveBeenCalledTimes(2);
    expect(listener).toHaveBeenLastCalledWith({
      reason: 'logout',
      at: 1_760_000_001_000,
    });

    unsubscribe();

    // No notifications after unsubscribe.
    window.dispatchEvent(
      new StorageEvent('storage', {
        key: PORTAL_LOGOUT_STORAGE_KEY,
        newValue: '1760000002000',
      }),
    );
    expect(listener).toHaveBeenCalledTimes(2);
  });

  it('receives BroadcastChannel messages posted by another tab when BroadcastChannel is available', async () => {
    if (typeof BroadcastChannel === 'undefined') {
      return;
    }
    const listener = vi.fn<(event: PortalSessionEndedEvent) => void>();
    const unsubscribe = subscribePortalSessionEnded(listener);

    const peer = new BroadcastChannel(PORTAL_SESSION_CHANNEL);
    const post: unknown = Reflect.get(peer, 'postMessage');
    if (typeof post === 'function') {
      Reflect.apply(post, peer, [
        {
          type: 'session_ended',
          eventId: 'evt_bc_1',
          senderId: 'remote-tab-2',
          reason: 'account_deleted',
          at: 1_760_000_003_000,
        },
      ]);
    }
    peer.close();

    await vi.waitFor(() => {
      expect(listener).toHaveBeenCalledWith({
        reason: 'account_deleted',
        at: 1_760_000_003_000,
      });
    });

    unsubscribe();
  });

  it('writes login marker to localStorage and ignores self-originated session-started broadcasts', () => {
    const startedListener = vi.fn<(event: PortalSessionStartedEvent) => void>();
    const endedListener = vi.fn<(event: PortalSessionEndedEvent) => void>();
    const unsubscribeStarted = subscribePortalSessionStarted(startedListener);
    const unsubscribeEnded = subscribePortalSessionEnded(endedListener);

    broadcastPortalSessionStarted('  usr_123  ');

    const stored = window.localStorage.getItem(PORTAL_LOGIN_STORAGE_KEY);
    expect(stored).toBeTruthy();
    expect(stored).toContain('"type":"session_started"');
    expect(stored).toContain('"userId":"usr_123"');
    expect(startedListener).not.toHaveBeenCalled();
    expect(endedListener).not.toHaveBeenCalled();

    unsubscribeStarted();
    unsubscribeEnded();
  });

  it('delivers sibling-tab session-started StorageEvents, deduplicates by eventId, and isolates ended events', () => {
    const startedListener = vi.fn<(event: PortalSessionStartedEvent) => void>();
    const endedListener = vi.fn<(event: PortalSessionEndedEvent) => void>();
    const unsubscribeStarted = subscribePortalSessionStarted(startedListener);
    const unsubscribeEnded = subscribePortalSessionEnded(endedListener);

    const startedPayload = {
      type: 'session_started',
      eventId: 'evt_login_dedup_1',
      senderId: 'remote-tab-login-1',
      userId: 'usr_456',
      at: 1_760_000_010_000,
    };

    window.dispatchEvent(
      new StorageEvent('storage', {
        key: PORTAL_LOGIN_STORAGE_KEY,
        newValue: JSON.stringify(startedPayload),
      }),
    );
    window.dispatchEvent(
      new StorageEvent('storage', {
        key: PORTAL_LOGIN_STORAGE_KEY,
        newValue: JSON.stringify(startedPayload),
      }),
    );

    expect(startedListener).toHaveBeenCalledTimes(1);
    expect(startedListener).toHaveBeenCalledWith({
      userId: 'usr_456',
      at: 1_760_000_010_000,
    });
    expect(endedListener).not.toHaveBeenCalled();

    // Numeric timestamp fallback works without userId.
    window.dispatchEvent(
      new StorageEvent('storage', {
        key: PORTAL_LOGIN_STORAGE_KEY,
        newValue: '1760000011000',
      }),
    );
    expect(startedListener).toHaveBeenCalledTimes(2);
    expect(startedListener).toHaveBeenLastCalledWith({
      at: 1_760_000_011_000,
    });

    // Session-ended storage event does not wake session-started subscribers.
    window.dispatchEvent(
      new StorageEvent('storage', {
        key: PORTAL_LOGOUT_STORAGE_KEY,
        newValue: '1760000012000',
      }),
    );
    expect(startedListener).toHaveBeenCalledTimes(2);
    expect(endedListener).toHaveBeenCalledTimes(1);

    unsubscribeStarted();
    unsubscribeEnded();

    window.dispatchEvent(
      new StorageEvent('storage', {
        key: PORTAL_LOGIN_STORAGE_KEY,
        newValue: '1760000013000',
      }),
    );
    expect(startedListener).toHaveBeenCalledTimes(2);
  });

  it('receives BroadcastChannel session-started messages without triggering session-ended listeners', async () => {
    if (typeof BroadcastChannel === 'undefined') {
      return;
    }
    const startedListener = vi.fn<(event: PortalSessionStartedEvent) => void>();
    const endedListener = vi.fn<(event: PortalSessionEndedEvent) => void>();
    const unsubscribeStarted = subscribePortalSessionStarted(startedListener);
    const unsubscribeEnded = subscribePortalSessionEnded(endedListener);

    const peer = new BroadcastChannel(PORTAL_SESSION_CHANNEL);
    const post: unknown = Reflect.get(peer, 'postMessage');
    if (typeof post === 'function') {
      Reflect.apply(post, peer, [
        {
          type: 'session_started',
          eventId: 'evt_bc_login_1',
          senderId: 'remote-tab-login-2',
          userId: 'usr_789',
          at: 1_760_000_014_000,
        },
      ]);
    }
    peer.close();

    await vi.waitFor(() => {
      expect(startedListener).toHaveBeenCalledWith({
        userId: 'usr_789',
        at: 1_760_000_014_000,
      });
    });
    expect(endedListener).not.toHaveBeenCalled();

    unsubscribeStarted();
    unsubscribeEnded();
  });
});
