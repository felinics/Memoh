import { create } from '@bufbuild/protobuf';
import {
  CredentialKind,
  GetMeResponseSchema,
  ListMyTenantsResponseSchema,
  TenantMemberSchema,
  TenantMembershipSchema,
  TenantSchema,
  TenancyMode,
  UserSchema,
} from '@memoh/api-sdk';
import { QueryClient } from '@tanstack/react-query';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { PORTAL_LOGIN_STORAGE_KEY } from '#shared/session/sessionSync';
import {
  getActiveTenantId,
  getActiveTenantUserId,
  readUserLastTenantId,
  setActiveTenantId,
  writeUserLastTenantId,
} from '#shared/session/tenantStore';
import {
  invalidateTenantMetadata,
  prepareAuthenticatedSession,
  removeTenantFromMyTenantsCache,
  resetPortalTenantQueries,
  upsertMyTenantsCache,
} from './tenantLifecycle';

describe('tenantLifecycle cache and session handoff helpers', () => {
  beforeEach(() => {
    window.sessionStorage.clear();
    window.localStorage.clear();
    setActiveTenantId(null);
  });

  afterEach(() => {
    window.sessionStorage.clear();
    window.localStorage.clear();
    setActiveTenantId(null);
  });

  it('evicts stale prior-user queries while preserving siteMeta on prepareAuthenticatedSession', () => {
    const qc = new QueryClient();
    const onResetSession = vi.fn<() => void>();
    qc.setQueryData(portalQueryKeys.siteMeta, {
      edition: 'oss',
      capabilities: { tenancyMode: TenancyMode.MULTI },
    });
    qc.setQueryData(portalQueryKeys.me, create(GetMeResponseSchema, { user: create(UserSchema, { id: 'usr_old' }) }));
    qc.setQueryData(portalQueryKeys.myTenants, create(ListMyTenantsResponseSchema, { items: [] }));
    qc.setQueryData(portalQueryKeys.currentTenant('tnt_old'), { tenant: { id: 'tnt_old' } });

    prepareAuthenticatedSession(qc, {
      activeTenantId: 'tnt_new',
      userId: 'usr_new',
      onResetSession,
    });

    expect(onResetSession).toHaveBeenCalledTimes(1);
    expect(qc.getQueryData(portalQueryKeys.siteMeta)).toBeDefined();
    expect(qc.getQueryData(portalQueryKeys.me)).toBeUndefined();
    expect(qc.getQueryData(portalQueryKeys.myTenants)).toBeUndefined();
    expect(qc.getQueryData(portalQueryKeys.currentTenant('tnt_old'))).toBeUndefined();
    expect(getActiveTenantId()).toBe('tnt_new');
    expect(readUserLastTenantId('usr_new')).toBe('tnt_new');
    expect(window.localStorage.getItem(PORTAL_LOGIN_STORAGE_KEY)).toContain('"userId":"usr_new"');
  });

  it('preserves same-browser localStorage preference on multi-tenant relogin instead of clobbering with server default', () => {
    const qc = new QueryClient();
    qc.setQueryData(portalQueryKeys.siteMeta, {
      edition: 'oss',
      capabilities: { tenancyMode: TenancyMode.MULTI },
    });
    writeUserLastTenantId('usr_returning', 'tnt_remembered');

    prepareAuthenticatedSession(qc, {
      activeTenantId: 'tnt_server_default',
      userId: 'usr_returning',
    });

    // Tab activeTenantId is cleared so AuthGuard validates and restores tnt_remembered from localStorage.
    expect(getActiveTenantId()).toBeNull();
    expect(readUserLastTenantId('usr_returning')).toBe('tnt_remembered');
    expect(window.localStorage.getItem(PORTAL_LOGIN_STORAGE_KEY)).toContain('"userId":"usr_returning"');
  });

  it('preserves localStorage relogin memory and defers userId binding when siteMeta is not yet cached (OAuth -> MFA/Signup)', () => {
    const qc = new QueryClient();
    writeUserLastTenantId('usr_oauth', 'tnt_oauth_prev');

    prepareAuthenticatedSession(qc, {
      activeTenantId: 'tnt_default',
      userId: 'usr_oauth',
    });
    expect(getActiveTenantId()).toBeNull();
    expect(readUserLastTenantId('usr_oauth')).toBe('tnt_oauth_prev');

    // Fresh user without prior localStorage gets immediate activeTenantId with userId=null so AuthGuard binds & persists.
    prepareAuthenticatedSession(qc, {
      activeTenantId: 'tnt_fresh',
      userId: 'usr_fresh',
    });
    expect(getActiveTenantId()).toBe('tnt_fresh');
    expect(getActiveTenantUserId()).toBeNull();
  });

  it('invalidating a single key preserves its strict descendants and siblings', () => {
    const qc = new QueryClient();
    const current = portalQueryKeys.currentTenant('a');
    const keys = [current, [...current, 0], [...current, 0, 1], portalQueryKeys.currentTenant('b')];
    for (const key of keys) qc.setQueryData(key, true);
    invalidateTenantMetadata(qc, 'a');
    for (const key of keys) expect(qc.getQueryState(key)?.isInvalidated).toBe(key === current);
  });

  it('resets only tenant-scoped queries and optimistically updates myTenants cache cleanly', () => {
    const qc = new QueryClient();
    const mA = create(TenantMembershipSchema, {
      tenant: create(TenantSchema, { id: 'tnt_a', slug: 'a', displayName: 'A', status: 'ACTIVE' }),
      member: create(TenantMemberSchema, { tenantId: 'tnt_a', role: 'OWNER' }),
    });
    const mB = create(TenantMembershipSchema, {
      tenant: create(TenantSchema, { id: 'tnt_b', slug: 'b', displayName: 'B', status: 'ACTIVE' }),
      member: create(TenantMemberSchema, { tenantId: 'tnt_b', role: 'OWNER' }),
    });

    qc.setQueryData(portalQueryKeys.siteMeta, { edition: 'oss' });
    qc.setQueryData(portalQueryKeys.me, create(GetMeResponseSchema, { user: create(UserSchema, { id: 'usr_1' }) }));
    qc.setQueryData(portalQueryKeys.myTenants, create(ListMyTenantsResponseSchema, { items: [mA] }));
    qc.setQueryData(portalQueryKeys.unreadCount, { unreadCount: 3 });
    qc.setQueryData(portalQueryKeys.currentTenant('tnt_a'), { tenant: mA.tenant });
    qc.setQueryData(portalQueryKeys.tenantMembers('tnt_a', ''), { items: [] });
    qc.setQueryData(portalQueryKeys.grantableScopes(CredentialKind.TENANT_API_KEY, 'tnt_a'), { scopes: [] });
    qc.setQueryData(portalQueryKeys.grantableScopes(CredentialKind.PERSONAL_ACCESS_TOKEN, 'usr_1'), { scopes: [] });

    resetPortalTenantQueries(qc);
    expect(qc.getQueryData(portalQueryKeys.currentTenant('tnt_a'))).toBeUndefined();
    expect(qc.getQueryData(portalQueryKeys.tenantMembers('tnt_a', ''))).toBeUndefined();
    expect(qc.getQueryData(portalQueryKeys.grantableScopes(CredentialKind.TENANT_API_KEY, 'tnt_a'))).toBeUndefined();
    expect(qc.getQueryData(portalQueryKeys.siteMeta)).toBeDefined();
    expect(qc.getQueryData(portalQueryKeys.me)).toBeDefined();
    expect(qc.getQueryData(portalQueryKeys.myTenants)).toBeDefined();
    expect(qc.getQueryData(portalQueryKeys.unreadCount)).toBeDefined();
    expect(
      qc.getQueryData(portalQueryKeys.grantableScopes(CredentialKind.PERSONAL_ACCESS_TOKEN, 'usr_1')),
    ).toBeDefined();

    upsertMyTenantsCache(qc, mB);
    const remaining = removeTenantFromMyTenantsCache(qc, 'tnt_a');
    expect(remaining.map((entry) => entry.tenant?.id)).toEqual(['tnt_b']);
  });
});
