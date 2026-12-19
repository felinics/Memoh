import type { TeamMembership } from '@memoh/api-sdk';
import { create } from 'zustand';

/** Per-tab active team context stored in window.sessionStorage (isolated across browser tabs). */
export const TAB_TEAM_STORAGE_KEY = 'memoh:tab-team-id';
/** Same-browser last-visited team stored in window.localStorage (scoped by userId, preserved across normal logout). */
export const LAST_TEAM_STORAGE_KEY = 'memoh:last-team';
/** URL query parameter recognized as an explicit one-shot deep-link team override. */
export const TEAM_ID_QUERY_PARAM = 'team_id';

export interface ScopedTeamRecord {
  readonly userId: string | null;
  readonly teamId: string;
}

export interface SetActiveTeamOptions {
  /** Binds the active team to a specific authenticated user ID; omit to preserve existing owner binding. */
  readonly userId?: string | null;
  /** Also persists { userId, teamId } to window.localStorage when userId is known. */
  readonly persistPreference?: boolean;
}

export interface ResolveTargetTeamInput {
  readonly userId: string | null | undefined;
  readonly teams: readonly TeamMembership[];
  readonly multiTenant: boolean;
  readonly currentActiveTeamId: string | null;
  readonly currentOwnerUserId: string | null;
  readonly explicitTeamId?: string | null;
  readonly localLastTeamId?: string | null;
}

export interface ResolveTargetTeamResult {
  readonly teamId: string | null;
  readonly explicitTeamDenied: boolean;
}

function normalizeId(raw: string | null | undefined): string | null {
  const trimmed = raw?.trim();
  return trimmed ? trimmed : null;
}

function isPlainRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

function readScopedRecord(storage: Storage | undefined, key: string): ScopedTeamRecord | null {
  if (!storage) return null;
  try {
    const raw = storage.getItem(key);
    if (!raw) return null;
    const parsed: unknown = JSON.parse(raw);
    if (!isPlainRecord(parsed)) return null;
    const teamId = typeof parsed.teamId === 'string' ? normalizeId(parsed.teamId) : null;
    if (!teamId) return null;
    const userId = typeof parsed.userId === 'string' ? normalizeId(parsed.userId) : null;
    return { userId, teamId };
  } catch {
    return null;
  }
}

function writeScopedRecord(storage: Storage | undefined, key: string, record: ScopedTeamRecord | null): void {
  if (!storage) return;
  try {
    if (record?.teamId) {
      storage.setItem(
        key,
        JSON.stringify({
          userId: normalizeId(record.userId),
          teamId: record.teamId,
        }),
      );
    } else {
      storage.removeItem(key);
    }
  } catch {
    // Ignore storage restrictions in private browsing mode.
  }
}

export function readTabTeamRecord(): ScopedTeamRecord | null {
  if (typeof window === 'undefined') return null;
  return readScopedRecord(window.sessionStorage, TAB_TEAM_STORAGE_KEY);
}

export function writeTabTeamRecord(record: ScopedTeamRecord | null): void {
  if (typeof window === 'undefined') return;
  writeScopedRecord(window.sessionStorage, TAB_TEAM_STORAGE_KEY, record);
}

export function readUserLastTeamId(userId: string | null | undefined): string | null {
  const uid = normalizeId(userId);
  if (!uid || typeof window === 'undefined') return null;
  const record = readScopedRecord(window.localStorage, LAST_TEAM_STORAGE_KEY);
  if (!record || record.userId !== uid) return null;
  return record.teamId;
}

export function writeUserLastTeamId(userId: string | null | undefined, teamId: string | null): void {
  const uid = normalizeId(userId);
  if (!uid || typeof window === 'undefined') return;
  const tid = normalizeId(teamId);
  if (tid) {
    writeScopedRecord(window.localStorage, LAST_TEAM_STORAGE_KEY, { userId: uid, teamId: tid });
    return;
  }
  const existing = readScopedRecord(window.localStorage, LAST_TEAM_STORAGE_KEY);
  if (!existing || existing.userId === uid) {
    writeScopedRecord(window.localStorage, LAST_TEAM_STORAGE_KEY, null);
  }
}

export function removeUserLastTeamId(userId: string | null | undefined): void {
  writeUserLastTeamId(userId, null);
}

export function readExplicitTeamIdFromSearch(search: string | null | undefined): string | null {
  if (!search) return null;
  const normalized = search.startsWith('?') ? search.slice(1) : search;
  if (!normalized) return null;
  const params = new URLSearchParams(normalized);
  return normalizeId(params.get(TEAM_ID_QUERY_PARAM));
}

export function buildHrefWithoutTeamId(href: string): string | null {
  try {
    const url = new URL(href, 'http://localhost');
    if (!url.searchParams.has(TEAM_ID_QUERY_PARAM)) return null;
    url.searchParams.delete(TEAM_ID_QUERY_PARAM);
    const nextSearch = url.searchParams.toString();
    return `${url.pathname}${nextSearch ? `?${nextSearch}` : ''}${url.hash}`;
  } catch {
    return null;
  }
}

export function stripExplicitTeamIdFromLocation(replaceHref?: (nextHref: string) => void): void {
  if (typeof window === 'undefined') return;
  const nextHref = buildHrefWithoutTeamId(window.location.href);
  if (nextHref === null) return;
  try {
    if (replaceHref) {
      replaceHref(nextHref);
    } else {
      window.history.replaceState(window.history.state, '', nextHref);
    }
  } catch {
    // Ignore history API restrictions in synthetic test environments.
  }
}

/**
 * Selects a deterministic landing team matching backend ResolveDefaultMembership priority:
 *  1. first healthy ACTIVE non-suspended team
 *  2. first ACTIVE team (suspended lifeline)
 *  3. first visible team (e.g. owner-restorable PENDING_DELETION)
 */
export function selectDefaultTeamId(teams: readonly TeamMembership[]): string | null {
  if (teams.length === 0) return null;

  let lifelineId: string | null = null;
  let fallbackId: string | null = null;

  for (const entry of teams) {
    const team = entry.team;
    const id = normalizeId(team?.id);
    if (!id) continue;
    if (fallbackId === null) {
      fallbackId = id;
    }
    const status = (team?.status ?? '').trim().toUpperCase();
    if (status === 'ACTIVE' && !team?.suspended) {
      return id;
    }
    if (lifelineId === null && status === 'ACTIVE') {
      lifelineId = id;
    }
  }

  return lifelineId ?? fallbackId;
}

/**
 * Resolves the target team for the current tab and reports whether an explicit ?team_id=
 * hint was rejected because it does not match any accessible membership:
 *  - Single-tenant always locks to the sole default team.
 *  - Multi-tenant resolves: explicit ?team_id= deep link -> current tab state (same user) ->
 *    same-browser localStorage preference (same user) -> healthy deterministic fallback.
 */
export function resolveTargetTeam(input: ResolveTargetTeamInput): ResolveTargetTeamResult {
  const { teams, multiTenant } = input;
  const requestedExplicit = normalizeId(input.explicitTeamId);

  if (teams.length === 0) {
    return { teamId: null, explicitTeamDenied: Boolean(requestedExplicit) };
  }

  if (!multiTenant) {
    const soleTeamId = normalizeId(teams[0]?.team?.id);
    return {
      teamId: soleTeamId,
      explicitTeamDenied: Boolean(requestedExplicit && requestedExplicit !== soleTeamId),
    };
  }

  const selectable = (candidate: string | null | undefined): string | null => {
    const id = normalizeId(candidate);
    if (!id) return null;
    return teams.some((entry) => entry.team?.id === id) ? id : null;
  };

  const uid = normalizeId(input.userId);

  const explicit = selectable(requestedExplicit);
  if (explicit) {
    return { teamId: explicit, explicitTeamDenied: false };
  }
  const explicitTeamDenied = Boolean(requestedExplicit);

  const ownerMatches = !uid || input.currentOwnerUserId === null || input.currentOwnerUserId === uid;
  if (ownerMatches) {
    const current = selectable(input.currentActiveTeamId);
    if (current) {
      return { teamId: current, explicitTeamDenied };
    }
  }

  const fromLocal = selectable(input.localLastTeamId);
  if (fromLocal) {
    return { teamId: fromLocal, explicitTeamDenied };
  }

  return { teamId: selectDefaultTeamId(teams), explicitTeamDenied };
}

/**
 * Resolves the target team ID for the current tab.
 */
export function resolveTargetTeamId(input: ResolveTargetTeamInput): string | null {
  return resolveTargetTeam(input).teamId;
}

export interface TeamStoreState {
  readonly activeTeamId: string | null;
  readonly activeTeamUserId: string | null;
  readonly setActiveTeamId: (next: string | null, options?: SetActiveTeamOptions) => void;
}

const initialTabRecord = readTabTeamRecord();

export const useTeamStore = create<TeamStoreState>((set, get) => ({
  activeTeamId: initialTabRecord?.teamId ?? null,
  activeTeamUserId: initialTabRecord?.userId ?? null,
  setActiveTeamId(next, options) {
    const normalized = normalizeId(next);
    const hasExplicitUser = Boolean(options && 'userId' in options);
    const nextUserId = normalized ? (hasExplicitUser ? normalizeId(options?.userId) : get().activeTeamUserId) : null;

    writeTabTeamRecord(normalized ? { userId: nextUserId, teamId: normalized } : null);
    if (options?.persistPreference && normalized && nextUserId) {
      writeUserLastTeamId(nextUserId, normalized);
    }

    if (get().activeTeamId === normalized && get().activeTeamUserId === nextUserId) {
      return;
    }
    set({
      activeTeamId: normalized,
      activeTeamUserId: nextUserId,
    });
  },
}));

export function getActiveTeamId(): string | null {
  return useTeamStore.getState().activeTeamId;
}

export function getActiveTeamUserId(): string | null {
  return useTeamStore.getState().activeTeamUserId;
}

export function setActiveTeamId(next: string | null, options?: SetActiveTeamOptions): void {
  useTeamStore.getState().setActiveTeamId(next, options);
}

export function useActiveTeamId(): string | null {
  return useTeamStore((state) => state.activeTeamId);
}

export function useActiveTeamUserId(): string | null {
  return useTeamStore((state) => state.activeTeamUserId);
}
