import { useSyncExternalStore } from 'react';

const STORAGE_KEY = 'memoh:active-team-id';
const listeners = new Set<() => void>();

function readStoredTeamId(): string | null {
  if (typeof window === 'undefined') return null;
  try {
    const raw = window.localStorage.getItem(STORAGE_KEY)?.trim();
    return raw ? raw : null;
  } catch {
    return null;
  }
}

let activeTeamId: string | null = readStoredTeamId();

export function getActiveTeamId(): string | null {
  return activeTeamId;
}

export function setActiveTeamId(next: string | null): void {
  const normalized = next?.trim() || null;
  if (activeTeamId === normalized) return;
  activeTeamId = normalized;
  try {
    if (normalized) {
      window.localStorage.setItem(STORAGE_KEY, normalized);
    } else {
      window.localStorage.removeItem(STORAGE_KEY);
    }
  } catch {
    // Ignore storage restrictions in private browsing mode.
  }
  for (const listener of listeners) {
    listener();
  }
}

function subscribe(callback: () => void): () => void {
  listeners.add(callback);
  return () => {
    listeners.delete(callback);
  };
}

export function useActiveTeamId(): string | null {
  return useSyncExternalStore(subscribe, getActiveTeamId, () => null);
}
