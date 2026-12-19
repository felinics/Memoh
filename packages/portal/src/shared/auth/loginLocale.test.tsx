import { create } from '@bufbuild/protobuf';
import { UserSchema } from '@memoh/api-sdk';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  clearPreLoginLocaleOverride,
  getActiveLocale,
  markPreLoginLocaleOverride,
  readPreLoginLocaleOverride,
  setActiveLocale,
} from '#shared/i18n';
import {
  clearSessionLocaleGuard,
  hasSessionLocaleGuardForUser,
  reconcileSignInLocale,
  resetLoginLocaleState,
} from './loginLocale';

const mocks = vi.hoisted(() => ({
  updateMyProfile: vi.fn<(req: { readonly locale?: string }) => Promise<{ readonly user?: unknown }>>(),
}));

vi.mock('#shared/api/clients', () => ({
  accountClient: {
    updateMyProfile: mocks.updateMyProfile,
  },
}));

describe('pre-login locale persistence and per-tab guard', () => {
  beforeEach(() => {
    window.localStorage.clear();
    window.sessionStorage.clear();
    resetLoginLocaleState('logout');
    setActiveLocale('en-US');
    vi.clearAllMocks();
  });

  afterEach(() => {
    resetLoginLocaleState('logout');
    clearPreLoginLocaleOverride();
    clearSessionLocaleGuard();
  });

  it('persists an explicit pre-login locale choice via UpdateMyProfile on sign-in and clears the guard on success', async () => {
    markPreLoginLocaleOverride('ja-JP');
    setActiveLocale('ja-JP');
    const updatedUser = create(UserSchema, { id: 'usr_1', email: 'a@example.com', locale: 'ja-JP' });
    mocks.updateMyProfile.mockResolvedValueOnce({ user: updatedUser });

    const result = await reconcileSignInLocale({ id: 'usr_1', locale: 'en-US' });

    expect(mocks.updateMyProfile).toHaveBeenCalledWith({ locale: 'ja-JP' });
    expect(result).toBe(updatedUser);
    expect(getActiveLocale()).toBe('ja-JP');
    expect(readPreLoginLocaleOverride()).toBeNull();
    expect(hasSessionLocaleGuardForUser('usr_1')).toBe(false);
  });

  it('keeps the per-tab guard on sync failure so stale GetMe responses do not snap the language back', async () => {
    markPreLoginLocaleOverride('zh-CN');
    setActiveLocale('zh-CN');
    mocks.updateMyProfile.mockRejectedValueOnce(new Error('transient error'));

    await expect(reconcileSignInLocale({ id: 'usr_1', locale: 'en-US' })).rejects.toThrow('transient error');
    expect(hasSessionLocaleGuardForUser('usr_1')).toBe(true);
    expect(getActiveLocale()).toBe('zh-CN');

    // Follow-up GetMe still returning stale 'en-US' must not revert the tab's language.
    await reconcileSignInLocale({ id: 'usr_1', locale: 'en-US' });
    expect(getActiveLocale()).toBe('zh-CN');
    expect(hasSessionLocaleGuardForUser('usr_1')).toBe(true);

    // Once the server reflects 'zh-CN', the per-tab guard clears cleanly.
    await reconcileSignInLocale({ id: 'usr_1', locale: 'zh-CN' });
    expect(getActiveLocale()).toBe('zh-CN');
    expect(hasSessionLocaleGuardForUser('usr_1')).toBe(false);
  });

  it('applies the account server locale once per signed-in user when no pre-login override exists', async () => {
    await reconcileSignInLocale({ id: 'usr_2', locale: 'zh-CN' });
    expect(mocks.updateMyProfile).not.toHaveBeenCalled();
    expect(getActiveLocale()).toBe('zh-CN');

    // Explicit post-login local change is not reverted by a subsequent GetMe for the same user.
    setActiveLocale('en-US');
    await reconcileSignInLocale({ id: 'usr_2', locale: 'zh-CN' });
    expect(getActiveLocale()).toBe('en-US');

    // Signing out resets session tracking so the next user picks up their saved server locale.
    resetLoginLocaleState('logout');
    await reconcileSignInLocale({ id: 'usr_3', locale: 'ja-JP' });
    expect(getActiveLocale()).toBe('ja-JP');
  });
});
