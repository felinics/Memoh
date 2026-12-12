import { create } from 'zustand';

const STORAGE_KEY = 'memoh:active-team-id';

function readStoredTeamId(): string | null {
  if (typeof window === 'undefined') return null;
  try {
    const raw = window.localStorage.getItem(STORAGE_KEY)?.trim();
    return raw ? raw : null;
  } catch {
    return null;
  }
}

function writeStoredTeamId(teamId: string | null): void {
  if (typeof window === 'undefined') return;
  try {
    if (teamId) {
      window.localStorage.setItem(STORAGE_KEY, teamId);
    } else {
      window.localStorage.removeItem(STORAGE_KEY);
    }
  } catch {
    // Ignore storage restrictions in private browsing mode.
  }
}

export interface TeamStoreState {
  readonly activeTeamId: string | null;
  readonly setActiveTeamId: (next: string | null) => void;
}

export const useTeamStore = create<TeamStoreState>((set, get) => ({
  activeTeamId: readStoredTeamId(),
  setActiveTeamId(next) {
    const normalized = next?.trim() || null;
    if (get().activeTeamId === normalized) return;
    writeStoredTeamId(normalized);
    set({ activeTeamId: normalized });
  },
}));

export function getActiveTeamId(): string | null {
  return useTeamStore.getState().activeTeamId;
}

export function setActiveTeamId(next: string | null): void {
  useTeamStore.getState().setActiveTeamId(next);
}

export function useActiveTeamId(): string | null {
  return useTeamStore((state) => state.activeTeamId);
}
