import type { TenantMembership } from '@memoh/api-sdk';
import { create } from 'zustand';

/** Per-tab active tenant context stored in window.sessionStorage (isolated across browser tabs). */
export const TAB_TENANT_STORAGE_KEY = 'memoh:tab-tenant-id';
/** Same-browser last-visited tenant stored in window.localStorage (scoped by userId, preserved across normal logout). */
export const LAST_TENANT_STORAGE_KEY = 'memoh:last-tenant';
/** URL query parameter recognized as an explicit one-shot deep-link tenant override. */
export const TENANT_ID_QUERY_PARAM = 'team_id';

export interface ScopedTenantRecord {
  readonly userId: string | null;
  readonly tenantId: string;
}

export interface SetActiveTenantOptions {
  /** Binds the active tenant to a specific authenticated user ID; omit to preserve existing owner binding. */
  readonly userId?: string | null;
  /** Also persists { userId, tenantId } to window.localStorage when userId is known. */
  readonly persistPreference?: boolean;
}

export interface ResolveTargetTenantInput {
  readonly userId: string | null | undefined;
  readonly tenants: readonly TenantMembership[];
  readonly multiTenant: boolean;
  readonly currentActiveTenantId: string | null;
  readonly currentOwnerUserId: string | null;
  readonly explicitTenantId?: string | null;
  readonly localLastTenantId?: string | null;
}

export interface ResolveTargetTenantResult {
  readonly tenantId: string | null;
  readonly explicitTenantDenied: boolean;
}

function normalizeId(raw: string | null | undefined): string | null {
  const trimmed = raw?.trim();
  return trimmed ? trimmed : null;
}

function isPlainRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

function readScopedRecord(storage: Storage | undefined, key: string): ScopedTenantRecord | null {
  if (!storage) return null;
  try {
    const raw = storage.getItem(key);
    if (!raw) return null;
    const parsed: unknown = JSON.parse(raw);
    if (!isPlainRecord(parsed)) return null;
    const tenantId = typeof parsed.tenantId === 'string' ? normalizeId(parsed.tenantId) : null;
    if (!tenantId) return null;
    const userId = typeof parsed.userId === 'string' ? normalizeId(parsed.userId) : null;
    return { userId, tenantId };
  } catch {
    return null;
  }
}

function writeScopedRecord(storage: Storage | undefined, key: string, record: ScopedTenantRecord | null): void {
  if (!storage) return;
  try {
    if (record?.tenantId) {
      storage.setItem(
        key,
        JSON.stringify({
          userId: normalizeId(record.userId),
          tenantId: record.tenantId,
        }),
      );
    } else {
      storage.removeItem(key);
    }
  } catch {
    // Ignore storage restrictions in private browsing mode.
  }
}

export function readTabTenantRecord(): ScopedTenantRecord | null {
  if (typeof window === 'undefined') return null;
  return readScopedRecord(window.sessionStorage, TAB_TENANT_STORAGE_KEY);
}

export function writeTabTenantRecord(record: ScopedTenantRecord | null): void {
  if (typeof window === 'undefined') return;
  writeScopedRecord(window.sessionStorage, TAB_TENANT_STORAGE_KEY, record);
}

export function readUserLastTenantId(userId: string | null | undefined): string | null {
  const uid = normalizeId(userId);
  if (!uid || typeof window === 'undefined') return null;
  const record = readScopedRecord(window.localStorage, LAST_TENANT_STORAGE_KEY);
  if (!record || record.userId !== uid) return null;
  return record.tenantId;
}

export function writeUserLastTenantId(userId: string | null | undefined, tenantId: string | null): void {
  const uid = normalizeId(userId);
  if (!uid || typeof window === 'undefined') return;
  const tid = normalizeId(tenantId);
  if (tid) {
    writeScopedRecord(window.localStorage, LAST_TENANT_STORAGE_KEY, { userId: uid, tenantId: tid });
    return;
  }
  const existing = readScopedRecord(window.localStorage, LAST_TENANT_STORAGE_KEY);
  if (!existing || existing.userId === uid) {
    writeScopedRecord(window.localStorage, LAST_TENANT_STORAGE_KEY, null);
  }
}

export function removeUserLastTenantId(userId: string | null | undefined): void {
  writeUserLastTenantId(userId, null);
}

export function readExplicitTenantIdFromSearch(search: string | null | undefined): string | null {
  if (!search) return null;
  const normalized = search.startsWith('?') ? search.slice(1) : search;
  if (!normalized) return null;
  const params = new URLSearchParams(normalized);
  return normalizeId(params.get(TENANT_ID_QUERY_PARAM));
}

export function buildHrefWithoutTenantId(href: string): string | null {
  try {
    const url = new URL(href, 'http://localhost');
    if (!url.searchParams.has(TENANT_ID_QUERY_PARAM)) return null;
    url.searchParams.delete(TENANT_ID_QUERY_PARAM);
    const nextSearch = url.searchParams.toString();
    return `${url.pathname}${nextSearch ? `?${nextSearch}` : ''}${url.hash}`;
  } catch {
    return null;
  }
}

export function stripExplicitTenantIdFromLocation(replaceHref?: (nextHref: string) => void): void {
  if (typeof window === 'undefined') return;
  const nextHref = buildHrefWithoutTenantId(window.location.href);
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
 * Selects a deterministic landing tenant matching backend ResolveDefaultMembership priority:
 *  1. first healthy ACTIVE non-suspended tenant
 *  2. first ACTIVE tenant (suspended lifeline)
 *  3. first visible tenant (e.g. owner-restorable PENDING_DELETION)
 */
export function selectDefaultTenantId(tenants: readonly TenantMembership[]): string | null {
  if (tenants.length === 0) return null;

  let lifelineId: string | null = null;
  let fallbackId: string | null = null;

  for (const entry of tenants) {
    const tenant = entry.tenant;
    const id = normalizeId(tenant?.id);
    if (!id) continue;
    if (fallbackId === null) {
      fallbackId = id;
    }
    const status = (tenant?.status ?? '').trim().toUpperCase();
    if (status === 'ACTIVE' && !tenant?.suspended) {
      return id;
    }
    if (lifelineId === null && status === 'ACTIVE') {
      lifelineId = id;
    }
  }

  return lifelineId ?? fallbackId;
}

/**
 * Resolves the target tenant for the current tab and reports whether an explicit ?team_id=
 * hint was rejected because it does not match any accessible membership:
 *  - Single-tenant always locks to the sole default tenant.
 *  - Multi-tenant resolves: explicit ?team_id= deep link -> current tab state (same user) ->
 *    same-browser localStorage preference (same user) -> healthy deterministic fallback.
 */
export function resolveTargetTenant(input: ResolveTargetTenantInput): ResolveTargetTenantResult {
  const { tenants, multiTenant } = input;
  const requestedExplicit = normalizeId(input.explicitTenantId);

  if (tenants.length === 0) {
    return { tenantId: null, explicitTenantDenied: Boolean(requestedExplicit) };
  }

  if (!multiTenant) {
    const soleTenantId = normalizeId(tenants[0]?.tenant?.id);
    return {
      tenantId: soleTenantId,
      explicitTenantDenied: Boolean(requestedExplicit && requestedExplicit !== soleTenantId),
    };
  }

  const selectable = (candidate: string | null | undefined): string | null => {
    const id = normalizeId(candidate);
    if (!id) return null;
    return tenants.some((entry) => entry.tenant?.id === id) ? id : null;
  };

  const uid = normalizeId(input.userId);

  const explicit = selectable(requestedExplicit);
  if (explicit) {
    return { tenantId: explicit, explicitTenantDenied: false };
  }
  const explicitTenantDenied = Boolean(requestedExplicit);

  const ownerMatches = !uid || input.currentOwnerUserId === null || input.currentOwnerUserId === uid;
  if (ownerMatches) {
    const current = selectable(input.currentActiveTenantId);
    if (current) {
      return { tenantId: current, explicitTenantDenied };
    }
  }

  const fromLocal = selectable(input.localLastTenantId);
  if (fromLocal) {
    return { tenantId: fromLocal, explicitTenantDenied };
  }

  return { tenantId: selectDefaultTenantId(tenants), explicitTenantDenied };
}

/**
 * Resolves the target tenant ID for the current tab.
 */
export function resolveTargetTenantId(input: ResolveTargetTenantInput): string | null {
  return resolveTargetTenant(input).tenantId;
}

export interface TenantStoreState {
  readonly activeTenantId: string | null;
  readonly activeTenantUserId: string | null;
  readonly setActiveTenantId: (next: string | null, options?: SetActiveTenantOptions) => void;
}

const initialTabRecord = readTabTenantRecord();

export const useTenantStore = create<TenantStoreState>((set, get) => ({
  activeTenantId: initialTabRecord?.tenantId ?? null,
  activeTenantUserId: initialTabRecord?.userId ?? null,
  setActiveTenantId(next, options) {
    const normalized = normalizeId(next);
    const hasExplicitUser = Boolean(options && 'userId' in options);
    const nextUserId = normalized ? (hasExplicitUser ? normalizeId(options?.userId) : get().activeTenantUserId) : null;

    writeTabTenantRecord(normalized ? { userId: nextUserId, tenantId: normalized } : null);
    if (options?.persistPreference && normalized && nextUserId) {
      writeUserLastTenantId(nextUserId, normalized);
    }

    if (get().activeTenantId === normalized && get().activeTenantUserId === nextUserId) {
      return;
    }
    set({
      activeTenantId: normalized,
      activeTenantUserId: nextUserId,
    });
  },
}));

export function getActiveTenantId(): string | null {
  return useTenantStore.getState().activeTenantId;
}

export function getActiveTenantUserId(): string | null {
  return useTenantStore.getState().activeTenantUserId;
}

export function setActiveTenantId(next: string | null, options?: SetActiveTenantOptions): void {
  useTenantStore.getState().setActiveTenantId(next, options);
}

export function useActiveTenantId(): string | null {
  return useTenantStore((state) => state.activeTenantId);
}

export function useActiveTenantUserId(): string | null {
  return useTenantStore((state) => state.activeTenantUserId);
}
