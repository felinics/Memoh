import { Button, EmptyState, SettingsSection } from '@memoh/ui';
import { Plus, Users } from 'lucide-react';
import { useCallback, useEffect, useState } from 'react';
import { CreateTenantDialog } from '#shared/auth/CreateTenantDialog';
import { isMultiTenantDeployment } from '#shared/auth/capabilities';
import { useCurrentTenantQuery, useMeQuery, useMyTenantsQuery, useSiteMetaQuery } from '#shared/auth/useAuth';
import { DeepLinkAnchor } from '#shared/deeplink/DeepLinkAnchor';
import { parseTenantSettingsSearch, searchStrToRecord, type OssTenantModal } from '#shared/deeplink/catalog';
import { buildHrefWithUpdatedSearch, useOptionalPortalLocation } from '#shared/deeplink/routerLocation';
import { useMessages } from '#shared/i18n';
import { useActiveTenantId } from '#shared/session/tenantStore';
import { EntityIdFooterRow } from '#shared/ui/EntityIdFooterRow';
import { InlineRefreshErrorBanner } from '#shared/ui/InlineRefreshErrorBanner';
import { QueryErrorState } from '#shared/ui/QueryErrorState';
import { TenantApiKeysCard } from './TenantApiKeysCard';
import { TenantInfoCard } from './TenantInfoCard';
import { TenantInvitationsCard } from './TenantInvitationsCard';
import { TenantLifecycleCard } from './TenantLifecycleCard';
import { TenantMembersCard } from './TenantMembersCard';

export function TenantSection() {
  const m = useMessages();
  const location = useOptionalPortalLocation();
  const meQuery = useMeQuery();
  const siteMetaQuery = useSiteMetaQuery();
  const activeTenantId = useActiveTenantId();
  const myTenantsQuery = useMyTenantsQuery({ enabled: Boolean(activeTenantId) });
  const activeMembership = myTenantsQuery.data?.items.find((entry) => entry.tenant?.id === activeTenantId);
  const isPendingDeletion = activeMembership?.tenant?.status?.toUpperCase() === 'PENDING_DELETION';
  const currentTenantQuery = useCurrentTenantQuery({ enabled: !isPendingDeletion });
  const [localModal, setLocalModal] = useState<OssTenantModal | null>(null);

  const parsedSearch = location.hasRouter ? parseTenantSettingsSearch(searchStrToRecord(location.searchStr)) : {};
  const requestedModal: OssTenantModal | null = location.hasRouter ? (parsedSearch.modal ?? null) : localModal;

  const setModal = useCallback(
    (nextModal: OssTenantModal | null) => {
      if (!location.hasRouter) {
        setLocalModal(nextModal);
        return;
      }
      const nextHref = buildHrefWithUpdatedSearch(location.href, { modal: nextModal });
      if (nextHref !== location.href) {
        location.navigateHref(nextHref, { replace: true });
      }
    },
    [location],
  );

  const multiTenant = isMultiTenantDeployment(siteMetaQuery.data?.capabilities);
  const tenant = currentTenantQuery.data?.tenant;
  const myRole = currentTenantQuery.data?.myRole ?? '';
  const canManageTenant = myRole === 'OWNER' || myRole === 'ADMIN';

  const canOpenCreateTenant = !siteMetaQuery.isPending && multiTenant;
  const canOpenInvite =
    Boolean(activeTenantId) &&
    !isPendingDeletion &&
    !currentTenantQuery.isPending &&
    !currentTenantQuery.isError &&
    canManageTenant;

  const createTenantOpen = requestedModal === 'create-team' && canOpenCreateTenant;
  const inviteOpen = requestedModal === 'invite' && canOpenInvite;

  useEffect(() => {
    if (!location.hasRouter || (!parsedSearch.modal && !parsedSearch.focus)) return;
    const updates: Record<string, null> = {};
    if (parsedSearch.modal === 'create-team' && !siteMetaQuery.isPending && !multiTenant) {
      updates.modal = null;
    } else if (parsedSearch.modal === 'invite') {
      if (
        !activeTenantId ||
        isPendingDeletion ||
        (!currentTenantQuery.isPending && (currentTenantQuery.isError || !canManageTenant))
      ) {
        updates.modal = null;
      }
    }
    if (
      parsedSearch.focus === 'team.general' &&
      Boolean(activeTenantId) &&
      !isPendingDeletion &&
      !siteMetaQuery.isPending &&
      !multiTenant
    ) {
      updates.focus = null;
    }
    if (Object.keys(updates).length === 0) return;
    const nextHref = buildHrefWithUpdatedSearch(location.href, updates);
    if (nextHref !== location.href) {
      location.navigateHref(nextHref, { replace: true });
    }
  }, [
    activeTenantId,
    canManageTenant,
    currentTenantQuery.isError,
    currentTenantQuery.isPending,
    isPendingDeletion,
    location,
    multiTenant,
    parsedSearch.focus,
    parsedSearch.modal,
    siteMetaQuery.isPending,
  ]);

  if (!activeTenantId) {
    return (
      <>
        <DeepLinkAnchor id="team.general">
          <SettingsSection title={m.tenant_infoSection()} unframed>
            <EmptyState
              icon={<Users size={18} />}
              title={<span data-sentry-unmask="">{m.tenant_noTenantTitle()}</span>}
              description={<span data-sentry-unmask="">{m.tenant_noTenantDesc()}</span>}
              action={
                multiTenant ? (
                  <Button variant="primary" size="sm" data-sentry-unmask="" onClick={() => setModal('create-team')}>
                    <Plus size={14} aria-hidden="true" />
                    {m.tenant_createTenant()}
                  </Button>
                ) : undefined
              }
            />
          </SettingsSection>
        </DeepLinkAnchor>
        {multiTenant && (
          <CreateTenantDialog open={createTenantOpen} onOpenChange={(next) => setModal(next ? 'create-team' : null)} />
        )}
      </>
    );
  }

  // PENDING_DELETION tenants are excluded from GetCurrentTenant on the server; render the restore card
  // directly from ListMyTenants so the OWNER can cancel deletion during the grace period.
  if (isPendingDeletion && activeMembership?.tenant) {
    return (
      <div className="flex flex-col gap-6">
        <DeepLinkAnchor id="team.general">
          <DeepLinkAnchor id="team.lifecycle">
            <TenantLifecycleCard tenant={activeMembership.tenant} myRole={activeMembership.member?.role ?? ''} />
          </DeepLinkAnchor>
        </DeepLinkAnchor>
        {multiTenant && activeMembership.tenant.id && (
          <EntityIdFooterRow label={m.tenant_id()} id={activeMembership.tenant.id} />
        )}
        {multiTenant && (
          <CreateTenantDialog open={createTenantOpen} onOpenChange={(next) => setModal(next ? 'create-team' : null)} />
        )}
      </div>
    );
  }

  if (currentTenantQuery.isError && !currentTenantQuery.data) {
    return (
      <QueryErrorState
        error={currentTenantQuery.error}
        onRetry={() => void currentTenantQuery.refetch()}
        retrying={currentTenantQuery.isFetching}
      />
    );
  }

  const tenantScopeKey = activeTenantId ?? tenant?.id ?? 'none';
  const myUserId = meQuery.data?.user?.id;
  const tenantLoading = Boolean(activeTenantId) && currentTenantQuery.isPending;
  const tenantError = currentTenantQuery.isError ? currentTenantQuery.error : null;

  return (
    <div className="flex flex-col gap-6">
      {currentTenantQuery.isError && (
        <InlineRefreshErrorBanner
          error={currentTenantQuery.error}
          onRetry={() => void currentTenantQuery.refetch()}
          retrying={currentTenantQuery.isFetching}
        />
      )}
      {multiTenant && (
        <DeepLinkAnchor id="team.general">
          <TenantInfoCard
            key={tenantScopeKey}
            tenant={tenant}
            myRole={myRole}
            canManageTenant={canManageTenant}
            multiTenant={multiTenant}
            loading={tenantLoading}
            error={tenantError}
            retrying={currentTenantQuery.isFetching}
            onRetry={() => void currentTenantQuery.refetch()}
            onOpenCreateTenant={() => setModal('create-team')}
          />
        </DeepLinkAnchor>
      )}
      <DeepLinkAnchor id="team.members">
        <TenantMembersCard
          key={`members:${tenantScopeKey}`}
          myUserId={myUserId}
          myRole={myRole}
          canManageTenant={canManageTenant}
          onOpenInvite={() => setModal('invite')}
        />
      </DeepLinkAnchor>
      <DeepLinkAnchor id="team.invitations">
        <TenantInvitationsCard
          key={`invitations:${tenantScopeKey}`}
          canManageTenant={canManageTenant}
          inviteOpen={inviteOpen}
          onInviteOpenChange={(next) => setModal(next ? 'invite' : null)}
        />
      </DeepLinkAnchor>
      <DeepLinkAnchor id="team.api-keys">
        <TenantApiKeysCard key={`apikeys:${tenantScopeKey}`} canManageTenant={canManageTenant} />
      </DeepLinkAnchor>
      {multiTenant && (
        <DeepLinkAnchor id="team.lifecycle">
          <TenantLifecycleCard
            tenant={tenant}
            myRole={myRole}
            loading={tenantLoading}
            error={tenantError}
            retrying={currentTenantQuery.isFetching}
            onRetry={() => void currentTenantQuery.refetch()}
          />
        </DeepLinkAnchor>
      )}
      {multiTenant && tenant?.id && <EntityIdFooterRow label={m.tenant_id()} id={tenant.id} />}
      {multiTenant && (
        <CreateTenantDialog open={createTenantOpen} onOpenChange={(next) => setModal(next ? 'create-team' : null)} />
      )}
    </div>
  );
}
