import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  PORTAL_LOGOUT_STORAGE_KEY,
  PORTAL_SESSION_CHANNEL,
  broadcastPortalSessionEnded,
  subscribePortalSessionEnded,
  type PortalSessionEndedEvent,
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
});
