import type { User } from '@memoh/api-sdk';
import { accountClient } from '#shared/api/clients';
import { isUnauthenticatedError } from '#shared/api/errors';
import {
  clearPreLoginLocaleOverride,
  consumePreLoginLocaleOverride,
  getActiveLocale,
  normalizeLocaleTag,
  readPreLoginLocaleOverride,
  setPortalLocale,
  type Locale,
} from '#shared/i18n';
import type { PortalSessionEndedReason } from '#shared/session/sessionSync';

interface SessionLocaleGuard {
  readonly userId: string;
  readonly locale: Locale;
}

let sessionLocaleGuard: SessionLocaleGuard | null = null;
let lastSyncedUserId: string | null = null;
let localeSessionVersion = 0;
let localeWriteChain: Promise<void> = Promise.resolve();
let latestLocaleWriteSeq = 0;
let inFlightLocaleWrites = 0;
let lastConfirmedLocale: Locale | null = null;

export function clearSessionLocaleGuard(): void {
  sessionLocaleGuard = null;
}

export function hasSessionLocaleGuardForUser(userId: string | null | undefined): boolean {
  return Boolean(userId && sessionLocaleGuard && sessionLocaleGuard.userId === userId);
}

export function resetLoginLocaleState(reason?: PortalSessionEndedReason): void {
  localeSessionVersion += 1;
  latestLocaleWriteSeq += 1;
  inFlightLocaleWrites = 0;
  lastConfirmedLocale = null;
  sessionLocaleGuard = null;
  lastSyncedUserId = null;
  if (reason === 'logout' || reason === 'unauthenticated' || reason === 'account_deleted') {
    clearPreLoginLocaleOverride();
  }
}

export interface PersistSignedInLocaleOptions {
  readonly next: Locale;
  readonly previous: Locale;
  readonly userId?: string;
  /** Custom profile updater (e.g. a TanStack mutation so 401 flows through MutationCache). */
  readonly updateProfile?: (locale: Locale) => Promise<User | undefined>;
  readonly onSaved?: (user: User) => void;
  readonly onRollback?: (error: unknown, rollbackLocale: Locale) => void;
}

/**
 * Applies a signed-in user's explicit language selection immediately and persists it to the
 * account profile in order. Serializes rapid switches, updates the caller's profile cache even
 * if the settings view closes mid-flight, ignores stale results after logout, and rolls back
 * to the last confirmed locale on failure.
 */
export function persistSignedInLocale(options: PersistSignedInLocaleOptions): Promise<User | null> {
  clearPreLoginLocaleOverride();
  clearSessionLocaleGuard();
  if (getActiveLocale() !== options.next) {
    void setPortalLocale(options.next).catch(() => undefined);
  }

  const version = localeSessionVersion;
  if (inFlightLocaleWrites === 0) {
    lastConfirmedLocale = options.previous;
  }
  inFlightLocaleWrites += 1;
  latestLocaleWriteSeq += 1;
  const seq = latestLocaleWriteSeq;

  let result: User | null = null;
  const run = async (): Promise<void> => {
    if (version !== localeSessionVersion) {
      return;
    }
    try {
      const updated = options.updateProfile
        ? await options.updateProfile(options.next)
        : (await accountClient.updateMyProfile({ locale: options.next })).user;
      if (version !== localeSessionVersion) {
        return;
      }
      if (options.userId && updated && updated.id && updated.id !== options.userId) {
        return;
      }
      const savedLocale = normalizeLocaleTag(updated?.locale) ?? options.next;
      lastConfirmedLocale = savedLocale;
      if (updated) {
        lastSyncedUserId = updated.id || lastSyncedUserId;
        options.onSaved?.(updated);
        result = updated;
      }
      if (seq === latestLocaleWriteSeq && getActiveLocale() !== savedLocale) {
        await setPortalLocale(savedLocale);
      }
    } catch (error) {
      if (version !== localeSessionVersion || seq !== latestLocaleWriteSeq) {
        return;
      }
      if (isUnauthenticatedError(error)) {
        return;
      }
      const rollback = lastConfirmedLocale ?? options.previous;
      if (getActiveLocale() !== rollback) {
        await setPortalLocale(rollback);
      }
      options.onRollback?.(error, rollback);
    } finally {
      if (version === localeSessionVersion) {
        inFlightLocaleWrites = Math.max(0, inFlightLocaleWrites - 1);
      }
    }
  };

  const task = localeWriteChain.then(run, run);
  localeWriteChain = task;
  return task.then(() => result);
}

export interface ReconcileSignInLocaleOptions {
  /** Override used by tests or callers that provide a custom UpdateMyProfile handler. */
  readonly updateProfile?: (locale: Locale) => Promise<User | undefined>;
  /**
   * When true, reconciles the account's server locale on first load for this user even when no
   * pre-login override was set. Defaults to true.
   */
  readonly syncServerLocale?: boolean;
}

/**
 * Reconciles an explicit pre-login locale choice with the signed-in account profile.
 * - If the user explicitly picked a locale before signing in, persists it via UpdateMyProfile
 *   while pinning a per-tab guard so overlapping or stale GetMe responses never snap the UI back.
 * - If persistence fails transiently, retains the per-tab guard until the server matches or the
 *   user changes language / logs out.
 * - Otherwise applies the account's saved server locale once per signed-in user session.
 */
export async function reconcileSignInLocale(
  user: Pick<User, 'id' | 'locale'>,
  options?: ReconcileSignInLocaleOptions,
): Promise<User | null> {
  const userId = user.id.trim();
  const serverLocale = normalizeLocaleTag(user.locale);
  const override = consumePreLoginLocaleOverride();

  if (override) {
    if (getActiveLocale() !== override) {
      await setPortalLocale(override);
    }
    if (!userId) {
      return null;
    }
    lastSyncedUserId = userId;
    if (serverLocale === override) {
      sessionLocaleGuard = null;
      return null;
    }
    const version = localeSessionVersion;
    const guard: SessionLocaleGuard = { userId, locale: override };
    sessionLocaleGuard = guard;
    try {
      const updated = options?.updateProfile
        ? await options.updateProfile(override)
        : (await accountClient.updateMyProfile({ locale: override })).user;
      if (version !== localeSessionVersion) {
        return null;
      }
      if (sessionLocaleGuard === guard) {
        sessionLocaleGuard = null;
      }
      if (!updated || updated.id !== userId) {
        return null;
      }
      return updated;
    } catch (error) {
      if (version !== localeSessionVersion) {
        return null;
      }
      // Keep the user's explicit pre-login choice pinned in this tab so a follow-up GetMe
      // refresh does not snap the interface back to the stale server locale.
      sessionLocaleGuard = guard;
      throw error;
    }
  }

  if (sessionLocaleGuard && userId && sessionLocaleGuard.userId === userId) {
    lastSyncedUserId = userId;
    if (serverLocale === sessionLocaleGuard.locale) {
      sessionLocaleGuard = null;
      return null;
    }
    if (getActiveLocale() !== sessionLocaleGuard.locale) {
      await setPortalLocale(sessionLocaleGuard.locale);
    }
    return null;
  }

  if (!userId) {
    return null;
  }

  if (options?.syncServerLocale !== false && lastSyncedUserId !== userId) {
    lastSyncedUserId = userId;
    if (serverLocale && getActiveLocale() !== serverLocale) {
      await setPortalLocale(serverLocale);
    }
  }

  return null;
}

export function hasPendingPreLoginLocaleOverride(): boolean {
  return readPreLoginLocaleOverride() !== null;
}
