import { SegmentedTabs } from '@memoh/ui';
import { useQuery } from '@tanstack/react-query';
import { useState } from 'react';
import { accountClient } from '#shared/api/clients';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { FEATURE_IAM_EMAIL_CHANGE, hasSiteFeature, parseAuthCapabilities } from '#shared/auth/capabilities';
import { useMeQuery, useSiteMetaQuery } from '#shared/auth/useAuth';
import { useMessages } from '#shared/i18n';
import { DangerZoneCard } from './DangerZoneCard';
import { EmailChangeCard } from './EmailChangeCard';
import { MfaPasskeyCard } from './MfaPasskeyCard';
import { OAuthConnectionsCard } from './OAuthConnectionsCard';
import { PasswordCard } from './PasswordCard';
import { PersonalTokensCard } from './PersonalTokensCard';
import { ProfileCard } from './ProfileCard';
import { SessionsCard } from './SessionsCard';

type AccountTab = 'profile' | 'security' | 'tokens';

export function AccountSection() {
  const m = useMessages();
  const [tab, setTab] = useState<AccountTab>('profile');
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
        <SegmentedTabs<AccountTab>
          value={tab}
          onValueChange={setTab}
          items={[
            { value: 'profile', label: <span data-sentry-unmask="">{m.account_tabProfile()}</span> },
            { value: 'security', label: <span data-sentry-unmask="">{m.account_tabSecurity()}</span> },
            { value: 'tokens', label: <span data-sentry-unmask="">{m.account_tabTokens()}</span> },
          ]}
        />
      </div>

      {tab === 'profile' && (
        <div className="flex flex-col gap-6">
          <ProfileCard
            key={`${user?.id ?? 'anon'}:${user?.displayName ?? ''}:${user?.locale ?? ''}`}
            user={user}
            showEmailRow={!siteMetaQuery.isPending && !emailChangeEnabled}
            loading={meQuery.isPending}
            error={meQuery.isError ? meQuery.error : null}
            retrying={meQuery.isFetching}
            onRetry={() => void meQuery.refetch()}
          />
          {!siteMetaQuery.isPending && emailChangeEnabled && <EmailChangeCard currentEmail={user?.email} />}
          <OAuthConnectionsCard />
          <DangerZoneCard />
        </div>
      )}

      {tab === 'security' && (
        <div className="flex flex-col gap-6">
          {!siteMetaQuery.isPending && authCaps.supportsPassword && (
            <PasswordCard
              hasPassword={Boolean(mfaQuery.data?.hasPassword)}
              loading={mfaQuery.isPending}
              error={mfaQuery.isError ? mfaQuery.error : null}
              retrying={mfaQuery.isFetching}
              onRetry={() => void mfaQuery.refetch()}
            />
          )}
          <MfaPasskeyCard />
          <SessionsCard />
        </div>
      )}

      {tab === 'tokens' && (
        <div className="flex flex-col gap-6">
          <PersonalTokensCard />
        </div>
      )}
    </div>
  );
}
