import { Button, SettingsRow, SettingsSection, Skeleton } from '@memoh/ui';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { toast } from 'sonner';
import { accountClient } from '#shared/api/clients';
import { formatErrorMessage } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { parseAuthCapabilities } from '#shared/auth/capabilities';
import { useStepUp } from '#shared/auth/stepUpContext';
import { useSiteMetaQuery } from '#shared/auth/useAuth';
import { useMessages } from '#shared/i18n';
import { buildSettingsHref } from '#shared/lib/settingsHash';

export function OAuthConnectionsCard() {
  const m = useMessages();
  const queryClient = useQueryClient();
  const siteMetaQuery = useSiteMetaQuery();
  const { runWithStepUp } = useStepUp();

  const authCaps = parseAuthCapabilities(siteMetaQuery.data?.capabilities, false);

  const oauthQuery = useQuery({
    queryKey: portalQueryKeys.oauthIdentities,
    queryFn: () => accountClient.listOAuthIdentities({}),
  });

  const linkMutation = useMutation({
    mutationFn: (provider: string) =>
      runWithStepUp(() =>
        accountClient.beginOAuthLink({
          provider,
          returnTo: `/${buildSettingsHref('account')}`,
        }),
      ),
    onSuccess(resp) {
      if (resp.authorizeUrl && typeof window !== 'undefined') {
        window.location.assign(resp.authorizeUrl);
      }
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common_unknownError()));
    },
  });

  const unlinkMutation = useMutation({
    mutationFn: (provider: string) => runWithStepUp(() => accountClient.unlinkOAuthIdentity({ provider })),
    onSuccess() {
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.oauthIdentities });
      toast.success(m.common_saved());
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common_unknownError()));
    },
  });

  const linked = oauthQuery.data?.items ?? [];
  const linkedSet = new Set(linked.map((item) => item.provider.toLowerCase()));
  const linkableProviders = authCaps.oauthProviders.filter((provider) => !linkedSet.has(provider));

  if (oauthQuery.isPending) {
    return (
      <SettingsSection title={m.account_oauthSection()}>
        <SettingsRow>
          <div className="flex w-full items-center justify-between py-1">
            <Skeleton className="h-4 w-32" />
            <Skeleton className="h-6 w-16" />
          </div>
        </SettingsRow>
      </SettingsSection>
    );
  }

  if (linked.length === 0 && linkableProviders.length === 0) {
    return (
      <SettingsSection title={m.account_oauthSection()}>
        <SettingsRow>
          <span className="text-[13px] text-ink-3">{m.account_noOAuth()}</span>
        </SettingsRow>
      </SettingsSection>
    );
  }

  return (
    <SettingsSection title={m.account_oauthSection()}>
      {linked.map((identity) => (
        <SettingsRow key={identity.id} label={identity.provider} description={identity.providerEmail || identity.id}>
          <Button
            variant="dangerGhost"
            size="xs"
            disabled={unlinkMutation.isPending}
            onClick={() => unlinkMutation.mutate(identity.provider)}
          >
            {m.account_unlink()}
          </Button>
        </SettingsRow>
      ))}
      {linkableProviders.map((provider) => (
        <SettingsRow key={`link:${provider}`} label={provider} description={m.common_disabled()}>
          <Button
            variant="secondary"
            size="xs"
            loading={linkMutation.isPending}
            onClick={() => linkMutation.mutate(provider)}
          >
            {m.account_linkProvider()}
          </Button>
        </SettingsRow>
      ))}
    </SettingsSection>
  );
}
