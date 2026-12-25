import { MemohApiError } from '@memoh/api-sdk';
import { createTestQueryClient } from '#shared/api/testProviders';
import { act, cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { PortalProviders } from '#app/PortalProviders';
import { getMessages, setActiveLocale } from '#shared/i18n';
import { CredentialScopePicker } from './CredentialScopePicker';

vi.mock('sonner', () => ({
  Toaster: () => null,
}));

const makeQueryClient = createTestQueryClient;

function providerDomainResolver(domain: string): string | undefined {
  if (domain === 'acme') return 'Provider Acme';
  if (domain === 'iam') return 'Provider Identity';
  return undefined;
}

function providerScopeResolver(scope: string): string | undefined {
  if (scope === 'acme:widgets:read') return 'Provider Read Widgets';
  if (scope === 'iam:tenant:read') return 'Provider Tenant Read';
  return undefined;
}

function localDomainResolver(domain: string): string | undefined {
  if (domain === 'iam') return 'Local Identity Override';
  if (domain === 'acme') return '   ';
  return undefined;
}

function localScopeResolver(scope: string): string | undefined {
  if (scope === 'iam:tenant:read') return 'Local Tenant Read Override';
  if (scope === 'acme:widgets:read') return '   ';
  return undefined;
}

describe('CredentialScopePicker', () => {
  beforeEach(() => {
    window.localStorage.clear();
    setActiveLocale('en-US');
  });

  afterEach(() => {
    cleanup();
    setActiveLocale('en-US');
  });

  it('composes local overrides, PortalProviders resolvers, built-in OSS Maps, and safe fallbacks across locales', () => {
    const qc = makeQueryClient();
    const onChange = vi.fn<(scopes: string[]) => void>();
    const onResetDefault = vi.fn<() => void>();

    render(
      <PortalProviders
        queryClient={qc}
        resolveScopeDomain={providerDomainResolver}
        resolveScopeLabel={providerScopeResolver}
      >
        <CredentialScopePicker
          grantableScopes={[
            'iam:tenant:read',
            'iam:tenant:write',
            'notifications:inbox:read',
            'workspace:team',
            'workspace:read',
            'workspace:write',
            'workspace:execute',
            'workspace:manage',
            'acme:widgets:read',
            'unknown:ops:run',
            'constructor:items:read',
            'toString',
          ]}
          selectedScopes={['iam:tenant:read']}
          defaultScopes={['iam:tenant:read']}
          resolveScopeDomain={localDomainResolver}
          resolveScopeLabel={localScopeResolver}
          onChange={onChange}
          onResetDefault={onResetDefault}
        />
      </PortalProviders>,
    );

    // Local override beats PortalProviders for iam domain and iam:tenant:read scope.
    expect(screen.getByText('Local Identity Override')).toBeTruthy();
    expect(screen.getByText('Local Tenant Read Override')).toBeTruthy();

    // Blank local override falls through to PortalProviders resolver for acme.
    expect(screen.getByText('Provider Acme')).toBeTruthy();
    expect(screen.getByText('Provider Read Widgets')).toBeTruthy();

    // Built-in OSS Maps resolve untranslated-by-host domains and scopes.
    const en = getMessages('en-US');
    expect(screen.getByText(en.credential_scopeGroup_notifications())).toBeTruthy();
    expect(screen.getByText(en.credential_scope_iam_tenant_write())).toBeTruthy();
    expect(screen.getByText(en.credential_scope_notifications_inbox_read())).toBeTruthy();
    expect(screen.getByText(en.credential_scopeGroup_workspace())).toBeTruthy();
    expect(screen.getByText(en.credential_scope_workspace_manage())).toBeTruthy();
    fireEvent.click(screen.getByText(en.credential_scope_workspace_team()));
    expect(onChange).toHaveBeenLastCalledWith(['iam:tenant:read', 'workspace:team']);
    fireEvent.click(screen.getByText(en.credential_scope_workspace_write()));
    expect(onChange).toHaveBeenCalledWith(['iam:tenant:read', 'workspace:write']);
    fireEvent.click(screen.getByText(en.credential_scope_workspace_execute()));
    expect(onChange).toHaveBeenCalledWith(['iam:tenant:read', 'workspace:execute']);

    // Unknown and prototype-key scopes/domains render safely without crashing or duplicating labels.
    expect(screen.getByText('Unknown')).toBeTruthy();
    expect(screen.getAllByText('unknown:ops:run')).toHaveLength(1);
    expect(screen.getByText('Constructor')).toBeTruthy();
    expect(screen.getAllByText('constructor:items:read')).toHaveLength(1);
    expect(screen.getAllByText('toString')).toHaveLength(1);

    // Switching active locale reactively updates built-in OSS domain & scope labels.
    act(() => {
      setActiveLocale('zh-CN');
    });
    const zh = getMessages('zh-CN');
    expect(screen.getByText(zh.credential_scopeGroup_notifications())).toBeTruthy();
    expect(screen.getByText(zh.credential_scope_iam_tenant_write())).toBeTruthy();
    expect(screen.getByText(zh.credential_scope_workspace_team())).toBeTruthy();
    expect(screen.getByText(zh.credential_scope_workspace_write())).toBeTruthy();
    expect(screen.getByText(zh.credential_scope_workspace_execute())).toBeTruthy();

    act(() => {
      setActiveLocale('ja-JP');
    });
    const ja = getMessages('ja-JP');
    expect(screen.getByText(ja.credential_scopeGroup_notifications())).toBeTruthy();
    expect(screen.getByText(ja.credential_scope_notifications_inbox_read())).toBeTruthy();
    expect(screen.getByText(ja.credential_scope_workspace_team())).toBeTruthy();
    expect(screen.getByText(ja.credential_scope_workspace_read())).toBeTruthy();
  });

  it('renders QueryErrorState with Retry and Reference ID on 5xx scope-load failures without leaking raw messages', () => {
    const qc = makeQueryClient();
    const onRetry = vi.fn<() => void>();
    const onChange = vi.fn<(scopes: string[]) => void>();
    const onResetDefault = vi.fn<() => void>();

    const serverError = new MemohApiError({
      code: 'internal_error',
      kind: 'internal',
      status: 500,
      message: 'RAW_SCOPE_BACKEND_FAILURE_NEVER_EXPOSED',
      retryable: false,
      retryAfterMs: null,
      requestId: 'req_scope_500',
      traceId: null,
      fieldViolations: [],
      metadata: {},
      cause: undefined,
    });

    render(
      <PortalProviders queryClient={qc}>
        <CredentialScopePicker
          grantableScopes={[]}
          selectedScopes={[]}
          defaultScopes={[]}
          error={serverError}
          onRetry={onRetry}
          onChange={onChange}
          onResetDefault={onResetDefault}
        />
      </PortalProviders>,
    );

    expect(screen.getByRole('alert')).toBeTruthy();
    expect(screen.queryByText('RAW_SCOPE_BACKEND_FAILURE_NEVER_EXPOSED')).toBeNull();
    expect(screen.getByText('req_scope_500')).toBeTruthy();

    fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
    expect(onRetry).toHaveBeenCalledTimes(1);
  });
});
