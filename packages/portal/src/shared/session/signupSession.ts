/**
 * Ephemeral in-memory return path handoff for the pre-signup confirmation step (/signup/complete).
 * Never persists sensitive credentials or storage state; the signup ticket itself lives exclusively
 * in an HttpOnly cookie managed by the server.
 */
let pendingSignupReturnTo: string | null = null;

export function setPendingSignupReturnTo(returnTo: string | null): void {
  pendingSignupReturnTo = returnTo;
}

export function getPendingSignupReturnTo(): string | null {
  return pendingSignupReturnTo;
}

export function clearPendingSignupReturnTo(): void {
  pendingSignupReturnTo = null;
}
