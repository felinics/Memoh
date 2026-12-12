import type { TeamMembership } from '@memoh/api-sdk';
import { create } from 'zustand';

/** Per-tab active team context stored in window.sessionStorage (isolated across browser tabs). */
export const TAB_TEAM_STORAGE_KEY = 'memoh:tab-team-id';
/** User-keyed last-visited team map stored in window.localStorage (isolated across accounts on shared devices). */
export const USER_LAST_TEAM_STORAGE_KEY = 'memoh:last-team-by-user';
/** URL query parameter recognized as an explicit deep-link team override. */
export const TEAM_ID_QUERY_PARAM = 'team_id';

const MAX_STORED_USERS = 16;

export interface TabTeamRecord {
  readonly userId: string | null;
  readonly teamId: string;
}

export interface SetActiveTeamOptions {
  /** Binds the active team to a specific authenticated user ID; omit to preserve existing owner binding. */
  readonly userId?: string | null;
  /** Also writes the team ID into the user-keyed localStorage preference map when userId is known. */
  readonly persistPreference?: boolean;
  /** Records that the explicit ?team_id= query parameter at this href has been consumed. */
  readonly consumedExplicitHref?: string | null;
}

export interface ResolveTargetTeamInput {
  readonly userId: string | null | undefined;
  readonly teams: readonly TeamMembership[];
  readonly multiTenant: boolean;
  readonly currentActiveTeamId: string | null;
  readonly currentOwnerUserId: string | null;
  readonly explicitTeamId?: string | null;
  readonly serverLastTeamId?: string | null;
  readonly tabRecord?: TabTeamRecord | null;
  readonly localLastTeamId?: string | null;
}

function normalizeId(raw: string | null | undefined): string | null {
  const trimmed = raw?.trim();
  return trimmed ? trimmed : null;
}

function isPlainRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

export function readTabTeamRecord(): TabTeamRecord | null {
  if (typeof window === 'undefined') return null;
  try {
    const raw = window.sessionStorage.getItem(TAB_TEAM_STORAGE_KEY);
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

export function writeTabTeamRecord(record: TabTeamRecord | null): void {
  if (typeof window === 'undefined') return;
  try {
    if (record?.teamId) {
      window.sessionStorage.setItem(
        TAB_TEAM_STORAGE_KEY,
        JSON.stringify({
          userId: normalizeId(record.userId),
          teamId: record.teamId,
        }),
      );
    } else {
      window.sessionStorage.removeItem(TAB_TEAM_STORAGE_KEY);
    }
  } catch {
    // Ignore storage restrictions in private browsing mode.
  }
}

function readUserLastTeamMap(): Map<string, string> {
  const result = new Map<string, string>();
  if (typeof window === 'undefined') return result;
  try {
    const raw = window.localStorage.getItem(USER_LAST_TEAM_STORAGE_KEY);
    if (!raw) return result;
    const parsed: unknown = JSON.parse(raw);
    if (!isPlainRecord(parsed)) return result;
    for (const [key, value] of Object.entries(parsed)) {
      const uid = normalizeId(key);
      const tid = typeof value === 'string' ? normalizeId(value) : null;
      if (uid && tid) {
        result.set(uid, tid);
      }
    }
  } catch {
    // Ignore corrupt or restricted localStorage.
  }
  return result;
}

function writeUserLastTeamMap(map: Map<string, string>): void {
  if (typeof window === 'undefined') return;
  try {
    if (map.size === 0) {
      window.localStorage.removeItem(USER_LAST_TEAM_STORAGE_KEY);
      return;
    }
    const entries = [...map.entries()].slice(-MAX_STORED_USERS);
    const out: Record<string, string> = {};
    for (const [uid, tid] of entries) {
      out[uid] = tid;
    }
    window.localStorage.setItem(USER_LAST_TEAM_STORAGE_KEY, JSON.stringify(out));
  } catch {
    // Ignore storage restrictions in private browsing mode.
  }
}

export function readUserLastTeamId(userId: string | null | undefined): string | null {
  const uid = normalizeId(userId);
  if (!uid) return null;
  return readUserLastTeamMap().get(uid) ?? null;
}

export function writeUserLastTeamId(userId: string | null | undefined, teamId: string | null): void {
  const uid = normalizeId(userId);
  if (!uid) return;
  const tid = normalizeId(teamId);
  const map = readUserLastTeamMap();
  map.delete(uid);
  if (tid) {
    map.set(uid, tid);
  }
  writeUserLastTeamMap(map);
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
  markExplicitTeamHrefConsumed(null);
}

/**
 * Selects a deterministic landing team matching backend ResolveDefaultMembership priority:
 *  1. preferredTeamId when present in teams
 *  2. first healthy ACTIVE non-suspended team
 *  3. first ACTIVE team (suspended lifeline)
 *  4. first visible team (e.g. owner-restorable PENDING_DELETION)
 */
export function selectDefaultTeamId(teams: readonly TeamMembership[], preferredTeamId?: string | null): string | null {
  if (teams.length === 0) return null;

  const preferred = normalizeId(preferredTeamId);
  if (preferred && teams.some((entry) => entry.team?.id === preferred)) {
    return preferred;
  }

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
 * Evaluates the 4-tier team resolution funnel:
 *  - Single-tenant always locks to the sole default workspace.
 *  - Multi-tenant resolves: explicit deep-link -> current tab state (same user) ->
 *    server persisted last_team_id -> user-keyed localStorage -> healthy deterministic fallback.
 */
export function resolveTargetTeamId(input: ResolveTargetTeamInput): string | null {
  const { teams, multiTenant } = input;
  if (teams.length === 0) return null;

  if (!multiTenant) {
    return normalizeId(teams[0]?.team?.id);
  }

  const selectable = (candidate: string | null | undefined): string | null => {
    const id = normalizeId(candidate);
    if (!id) return null;
    return teams.some((entry) => entry.team?.id === id) ? id : null;
  };

  const uid = normalizeId(input.userId);

  // Tier 1: Explicit deep-link override (e.g. ?team_id=...).
  const explicit = selectable(input.explicitTeamId);
  if (explicit) return explicit;

  // Tier 2: Current tab in-memory team when unbound (post-login handoff) or owned by this user.
  const ownerMatches = !uid || input.currentOwnerUserId === null || input.currentOwnerUserId === uid;
  if (ownerMatches) {
    const current = selectable(input.currentActiveTeamId);
    if (current) return current;
  }

  // Tier 3: Current tab sessionStorage record belonging to this user.
  if (input.tabRecord && (!uid || input.tabRecord.userId === null || input.tabRecord.userId === uid)) {
    const fromTab = selectable(input.tabRecord.teamId);
    if (fromTab) return fromTab;
  }

  // Tier 4: Server-persisted cross-device preference (GetMe.user.lastTeamId).
  const fromServer = selectable(input.serverLastTeamId);
  if (fromServer) return fromServer;

  // Tier 5: User-keyed localStorage fallback.
  const fromLocal = selectable(input.localLastTeamId);
  if (fromLocal) return fromLocal;

  // Tier 6: Deterministic healthy fallback.
  return selectDefaultTeamId(teams);
}

export interface TeamStoreState {
  readonly activeTeamId: string | null;
  readonly activeTeamUserId: string | null;
  readonly consumedExplicitHref: string | null;
  readonly setActiveTeamId: (next: string | null, options?: SetActiveTeamOptions) => void;
  readonly markExplicitTeamHrefConsumed: (href: string | null) => void;
}

const initialTabRecord = readTabTeamRecord();

export const useTeamStore = create<TeamStoreState>((set, get) => ({
  activeTeamId: initialTabRecord?.teamId ?? null,
  activeTeamUserId: initialTabRecord?.userId ?? null,
  consumedExplicitHref: null,
  setActiveTeamId(next, options) {
    const normalized = normalizeId(next);
    const hasExplicitUser = Boolean(options && 'userId' in options);
    const nextUserId = normalized ? (hasExplicitUser ? normalizeId(options?.userId) : get().activeTeamUserId) : null;
    const nextConsumedHref =
      options && 'consumedExplicitHref' in options
        ? (options.consumedExplicitHref ?? null)
        : normalized === null
          ? null
          : get().consumedExplicitHref;

    writeTabTeamRecord(normalized ? { userId: nextUserId, teamId: normalized } : null);
    if (options?.persistPreference && normalized && nextUserId) {
      writeUserLastTeamId(nextUserId, normalized);
    }

    if (
      get().activeTeamId === normalized &&
      get().activeTeamUserId === nextUserId &&
      get().consumedExplicitHref === nextConsumedHref
    ) {
      return;
    }
    set({
      activeTeamId: normalized,
      activeTeamUserId: nextUserId,
      consumedExplicitHref: nextConsumedHref,
    });
  },
  markExplicitTeamHrefConsumed(href) {
    const normalized = href ?? null;
    if (get().consumedExplicitHref === normalized) return;
    set({ consumedExplicitHref: normalized });
  },
}));

export function getActiveTeamId(): string | null {
  return useTeamStore.getState().activeTeamId;
}

export function getActiveTeamUserId(): string | null {
  return useTeamStore.getState().activeTeamUserId;
}

export function getConsumedExplicitHref(): string | null {
  return useTeamStore.getState().consumedExplicitHref;
}

export function markExplicitTeamHrefConsumed(href: string | null): void {
  useTeamStore.getState().markExplicitTeamHrefConsumed(href);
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

export function useConsumedExplicitHref(): string | null {
  return useTeamStore((state) => state.consumedExplicitHref);
}
