import { useQuery } from '@tanstack/react-query';
import { accountClient } from '#shared/api/clients';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { FEATURE_IAM_EMAIL_CHANGE, hasSiteFeature, parseAuthCapabilities } from '#shared/auth/capabilities';
import { useMeQuery, useSiteMetaQuery } from '#shared/auth/useAuth';
import { DangerZoneCard } from './DangerZoneCard';
import { EmailChangeCard } from './EmailChangeCard';
import { MfaPasskeyCard } from './MfaPasskeyCard';
import { OAuthConnectionsCard } from './OAuthConnectionsCard';
import { PasswordCard } from './PasswordCard';
import { PersonalTokensCard } from './PersonalTokensCard';
import { ProfileCard } from './ProfileCard';
import { SessionsCard } from './SessionsCard';

export function AccountSection() {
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
    <div className="flex flex-col gap-6">
      <ProfileCard key={`${user?.id ?? 'anon'}:${user?.displayName ?? ''}:${user?.locale ?? ''}`} user={user} />
      {authCaps.supportsPassword && <PasswordCard hasPassword={Boolean(mfaQuery.data?.hasPassword)} />}
      {emailChangeEnabled && <EmailChangeCard />}
      <MfaPasskeyCard />
      <OAuthConnectionsCard />
      <SessionsCard />
      <PersonalTokensCard />
      <DangerZoneCard />
    </div>
  );
}
