import { parseApiError } from '@memoh/api-sdk';

/**
 * Error codes for destructive account actions that cannot succeed on retry until the user changes
 * something else first (for example adding another sign-in method or transferring tenant ownership).
 */
const BLOCKING_PRECONDITION_CODES: ReadonlySet<string> = new Set([
  'iam.anti_lockout',
  'iam.sole_owner_must_transfer_or_delete_tenant',
]);

/** True when a confirmation dialog should close instead of inviting the user to retry the same action. */
export function isBlockingPreconditionError(error: unknown): boolean {
  return BLOCKING_PRECONDITION_CODES.has(parseApiError(error).code);
}
