import { SegmentedTabs } from '@memoh/ui';
import { useQuery } from '@tanstack/react-query';
import { useCallback, useState } from 'react';
import { accountClient } from '#shared/api/clients';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { FEATURE_IAM_EMAIL_CHANGE, hasSiteFeature, parseAuthCapabilities } from '#shared/auth/capabilities';
import { useMeQuery, useSiteMetaQuery } from '#shared/auth/useAuth';
import { DeepLinkAnchor } from '#shared/deeplink/DeepLinkAnchor';
import {
  inferAccountTabFromSearch,
  parseAccountSettingsSearch,
  searchStrToRecord,
  type OssAccountTab,
} from '#shared/deeplink/catalog';
import { buildHrefWithUpdatedSearch, useOptionalPortalLocation } from '#shared/deeplink/routerLocation';
import { useMessages } from '#shared/i18n';
import { DangerZoneCard } from './DangerZoneCard';
import { EmailChangeCard } from './EmailChangeCard';
import { MfaPasskeyCard } from './MfaPasskeyCard';
import { OAuthConnectionsCard } from './OAuthConnectionsCard';
import { PasswordCard } from './PasswordCard';
import { PersonalTokensCard } from './PersonalTokensCard';
import { ProfileCard } from './ProfileCard';
import { SessionsCard } from './SessionsCard';

export function AccountSection() {
  const m = useMessages();
  const location = useOptionalPortalLocation();
  const [localTab, setLocalTab] = useState<OssAccountTab>('profile');

  const parsedSearch = location.hasRouter ? parseAccountSettingsSearch(searchStrToRecord(location.searchStr)) : {};
  const tab: OssAccountTab = location.hasRouter ? inferAccountTabFromSearch(parsedSearch, location.hash) : localTab;
  const mfaSetupModalRequested = location.hasRouter && parsedSearch.modal === 'mfa-setup';
  const hashFocus = location.hasRouter ? location.hash.replace(/^#/, '').trim() : '';
  const passkeysFocused =
    location.hasRouter &&
    (parsedSearch.focus === 'account.security.passkeys' || hashFocus === 'account.security.passkeys');

  const handleTabChange = useCallback(
    (nextTab: OssAccountTab) => {
      if (!location.hasRouter) {
        setLocalTab(nextTab);
        return;
      }
      const nextHref = buildHrefWithUpdatedSearch(
        location.href,
        {
          tab: nextTab === 'profile' ? null : nextTab,
          modal: nextTab === 'security' ? parsedSearch.modal : null,
          focus: null,
        },
        { clearHash: true },
      );
      location.navigateHref(nextHref, { replace: true });
    },
    [location, parsedSearch.modal],
  );

  const oauthLinkError = parsedSearch.error;
  const oauthLinkedProvider = parsedSearch.oauth_linked;
  const handleOAuthLinkResultHandled = useCallback(() => {
    if (!location.hasRouter) return;
    const nextHref = buildHrefWithUpdatedSearch(location.href, { error: null, oauth_linked: null });
    if (nextHref !== location.href) {
      location.navigateHref(nextHref, { replace: true });
    }
  }, [location]);

  const handleClearModal = useCallback(() => {
    if (!location.hasRouter) return;
    const nextHref = buildHrefWithUpdatedSearch(location.href, { modal: null });
    if (nextHref !== location.href) {
      location.navigateHref(nextHref, { replace: true });
    }
  }, [location]);

  const meQuery = useMeQuery();
  const siteMetaQuery = useSiteMetaQuery();
  const mfaQuery = useQuery({
    queryKey: portalQueryKeys.mfaStatus,
    queryFn: () => accountClient.getMFAStatus({}),
  });

  const user = meQuery.data?.user;
  const capabilities = siteMetaQuery.data?.capabilities;
  const authCaps = parseAuthCapabilities(capabilities, false);
  const emailChangeEnabled = hasSiteFeature(capabilities, FEATURE_IAM_EMAIL_CHANGE);

  return (
    <div className="flex flex-col gap-5">
      <div>
        <SegmentedTabs<OssAccountTab>
          value={tab}
          onValueChange={handleTabChange}
          items={[
            { value: 'profile', label: <span data-sentry-unmask="">{m.account_tabProfile()}</span> },
            { value: 'security', label: <span data-sentry-unmask="">{m.account_tabSecurity()}</span> },
            { value: 'tokens', label: <span data-sentry-unmask="">{m.account_tabTokens()}</span> },
          ]}
        />
      </div>

      {tab === 'profile' && (
        <div className="flex flex-col gap-6">
          <DeepLinkAnchor id="account.profile">
            <ProfileCard
              key={`${user?.id ?? 'anon'}:${user?.displayName ?? ''}:${user?.locale ?? ''}`}
              user={user}
              webAuthnRpId={authCaps.webAuthnRpId}
              showEmailRow={!siteMetaQuery.isPending && !emailChangeEnabled}
              loading={meQuery.isPending}
              error={meQuery.isError && !meQuery.data ? meQuery.error : null}
              refreshError={meQuery.isError && meQuery.data ? meQuery.error : null}
              retrying={meQuery.isFetching}
              onRetry={() => void meQuery.refetch()}
            />
          </DeepLinkAnchor>
          {!siteMetaQuery.isPending && emailChangeEnabled && (
            <DeepLinkAnchor id="account.email">
              <EmailChangeCard
                currentEmail={user?.email}
                userId={user?.id}
                displayName={user?.displayName}
                webAuthnRpId={authCaps.webAuthnRpId}
              />
            </DeepLinkAnchor>
          )}
          <OAuthConnectionsCard
            linkResult={
              oauthLinkError || oauthLinkedProvider
                ? { error: oauthLinkError, linkedProvider: oauthLinkedProvider }
                : undefined
            }
            onLinkResultHandled={handleOAuthLinkResultHandled}
          />
          <DangerZoneCard />
        </div>
      )}

      {tab === 'security' && (
        <div className="flex flex-col gap-6">
          {!siteMetaQuery.isPending && authCaps.supportsPassword && (
            <DeepLinkAnchor id="account.security.password">
              <PasswordCard
                hasPassword={Boolean(mfaQuery.data?.hasPassword)}
                loading={mfaQuery.isPending}
                error={mfaQuery.isError && !mfaQuery.data ? mfaQuery.error : null}
                refreshError={mfaQuery.isError && mfaQuery.data ? mfaQuery.error : null}
                retrying={mfaQuery.isFetching}
                onRetry={() => void mfaQuery.refetch()}
              />
            </DeepLinkAnchor>
          )}
          <MfaPasskeyCard
            autoOpenSetup={mfaSetupModalRequested}
            autoOpenPasskeys={passkeysFocused}
            onSetupModalDismiss={handleClearModal}
          />
          <DeepLinkAnchor id="account.security.sessions">
            <SessionsCard />
          </DeepLinkAnchor>
        </div>
      )}

      {tab === 'tokens' && (
        <div className="flex flex-col gap-6">
          <DeepLinkAnchor id="account.tokens">
            <PersonalTokensCard />
          </DeepLinkAnchor>
        </div>
      )}
    </div>
  );
}
