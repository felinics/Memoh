export interface PendingMfaChallenge {
  readonly ticket: string;
  readonly methods: readonly string[];
  readonly returnTo: string;
}

let pendingChallenge: PendingMfaChallenge | null = null;

export function setPendingMfaChallenge(challenge: PendingMfaChallenge | null): void {
  pendingChallenge = challenge;
}

export function getPendingMfaChallenge(): PendingMfaChallenge | null {
  return pendingChallenge;
}

export function clearPendingMfaChallenge(): void {
  pendingChallenge = null;
}
