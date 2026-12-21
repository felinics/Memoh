export const PENDING_CONDITIONAL_PASSKEY_UPGRADE_STORAGE_KEY = 'memoh:pending-conditional-passkey-upgrade';

const PENDING_UPGRADE_TTL_MS = 2 * 60 * 1000;

interface PendingUpgradePayload {
  readonly userId: string;
  readonly at: number;
}

function readPendingPayload(): PendingUpgradePayload | null {
  if (typeof window === 'undefined') {
    return null;
  }
  try {
    const raw = window.sessionStorage.getItem(PENDING_CONDITIONAL_PASSKEY_UPGRADE_STORAGE_KEY);
    if (!raw) {
      return null;
    }
    const parsed: unknown = JSON.parse(raw);
    if (!parsed || typeof parsed !== 'object') {
      window.sessionStorage.removeItem(PENDING_CONDITIONAL_PASSKEY_UPGRADE_STORAGE_KEY);
      return null;
    }
    const userIdVal: unknown = Reflect.get(parsed, 'userId');
    const atVal: unknown = Reflect.get(parsed, 'at');
    const normalizedUserId = typeof userIdVal === 'string' ? userIdVal.trim() : '';
    if (!normalizedUserId || typeof atVal !== 'number' || !Number.isFinite(atVal)) {
      window.sessionStorage.removeItem(PENDING_CONDITIONAL_PASSKEY_UPGRADE_STORAGE_KEY);
      return null;
    }
    if (Date.now() - atVal > PENDING_UPGRADE_TTL_MS) {
      window.sessionStorage.removeItem(PENDING_CONDITIONAL_PASSKEY_UPGRADE_STORAGE_KEY);
      return null;
    }
    return { userId: normalizedUserId, at: atVal };
  } catch {
    return null;
  }
}

/**
 * Records a short-lived, per-tab, user-bound marker after password login so AppShellFrame can trigger
 * WebAuthn Conditional Creation inside the mounted authenticated shell and display initial
 * recovery codes if the account's first strong factor is enrolled.
 * Fails closed as a no-op when userId is empty.
 */
export function markPendingConditionalPasskeyUpgrade(userId?: string): void {
  if (typeof window === 'undefined') {
    return;
  }
  const normalizedUserId = userId?.trim() ?? '';
  if (!normalizedUserId) {
    return;
  }
  try {
    const payload: PendingUpgradePayload = {
      userId: normalizedUserId,
      at: Date.now(),
    };
    window.sessionStorage.setItem(PENDING_CONDITIONAL_PASSKEY_UPGRADE_STORAGE_KEY, JSON.stringify(payload));
  } catch {
    // Ignore storage restrictions in private browsing modes.
  }
}

/**
 * Reports whether an unexpired post-password-login Conditional Creation handoff is pending.
 * When userId is provided, it must be non-empty and match the recorded userId; otherwise any stale
 * or mismatched marker is cleared and false is returned.
 */
export function hasPendingConditionalPasskeyUpgrade(userId?: string): boolean {
  const payload = readPendingPayload();
  if (!payload) {
    return false;
  }
  if (userId !== undefined) {
    const normalizedUserId = userId.trim();
    if (!normalizedUserId || payload.userId !== normalizedUserId) {
      clearPendingConditionalPasskeyUpgrade();
      return false;
    }
  }
  return true;
}

/** Clears any pending post-password-login Conditional Creation marker. */
export function clearPendingConditionalPasskeyUpgrade(): void {
  if (typeof window === 'undefined') {
    return;
  }
  try {
    window.sessionStorage.removeItem(PENDING_CONDITIONAL_PASSKEY_UPGRADE_STORAGE_KEY);
  } catch {
    // Ignore storage restrictions in private browsing modes.
  }
}
