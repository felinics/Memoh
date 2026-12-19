import { AlertDialog, Button, SettingsRow, SettingsSection, Skeleton } from '@memoh/ui';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { useEffect, useEffectEvent, useState } from 'react';
import { toast } from 'sonner';
import { accountClient } from '#shared/api/clients';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { isStepUpCanceledError } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { parseAuthCapabilities } from '#shared/auth/capabilities';
import { formatOAuthProviderName } from '#shared/auth/labels';
import { useStepUp } from '#shared/auth/stepUpContext';
import { useSiteMetaQuery } from '#shared/auth/useAuth';
import { ossPortalHref } from '#shared/deeplink/catalog';
import { useMessages } from '#shared/i18n';
import { InlineRefreshErrorBanner } from '#shared/ui/InlineRefreshErrorBanner';
import { OAuthProviderIcon } from '#shared/ui/OAuthProviderIcon';
import { QueryErrorState } from '#shared/ui/QueryErrorState';
import { isBlockingPreconditionError } from './preconditions';

interface PendingOAuthAction {
  readonly kind: 'link' | 'unlink';
  readonly provider: string;
}

/** Outcome appended to the account settings URL by the OAuth link callback redirect. */
export interface OAuthLinkResult {
  readonly error?: string;
  readonly linkedProvider?: string;
}

export interface OAuthConnectionsCardProps {
  readonly linkResult?: OAuthLinkResult;
  /** Called once the link outcome has been announced so callers can scrub it from the URL. */
  readonly onLinkResultHandled?: () => void;
}

const OAUTH_LINK_RESULT_TOAST_ID = 'oauth-link-result';

export function OAuthConnectionsCard({ linkResult, onLinkResultHandled }: OAuthConnectionsCardProps = {}) {
  const m = useMessages();
  const { formatError, formatErrorCode } = usePortalErrorFormatter();
  const queryClient = useQueryClient();
  const siteMetaQuery = useSiteMetaQuery();
  const { runWithStepUp } = useStepUp();
  const [pendingAction, setPendingAction] = useState<PendingOAuthAction | null>(null);
  const [unlinkTargetProvider, setUnlinkTargetProvider] = useState<string | null>(null);

  const authCaps = parseAuthCapabilities(siteMetaQuery.data?.capabilities, false);
  const linkError = linkResult?.error;
  const linkedProvider = linkResult?.linkedProvider;

  const announceLinkResult = useEffectEvent(() => {
    if (linkError) {
      toast.error(formatErrorCode(linkError, m.common_unknownError()), { id: OAUTH_LINK_RESULT_TOAST_ID });
    } else if (linkedProvider) {
      const normalizedProvider = linkedProvider.toLowerCase();
      // Only announce success for providers advertised by this site so untrusted query strings cannot spoof toasts.
      if (authCaps.oauthProviders.includes(normalizedProvider)) {
        const providerName = formatOAuthProviderName(normalizedProvider, m, authCaps.oauthProviderDisplayNames);
        toast.success(m.account_oauthLinked({ provider: providerName }), { id: OAUTH_LINK_RESULT_TOAST_ID });
        void queryClient.invalidateQueries({ queryKey: portalQueryKeys.oauthIdentities });
      }
    }
    onLinkResultHandled?.();
  });

  useEffect(() => {
    if (!linkError && !linkedProvider) return;
    // Wait for site metadata so custom provider display names resolve before announcing success.
    if (!linkError && siteMetaQuery.isPending) return;
    announceLinkResult();
  }, [linkError, linkedProvider, siteMetaQuery.isPending]);

  useEffect(() => {
    // Returning from the identity provider via browser Back restores this page from the back/forward cache
    // with the pre-redirect busy state; clear it so Connect and Unlink stay usable.
    function handlePageShow(event: PageTransitionEvent) {
      if (event.persisted) {
        setPendingAction(null);
      }
    }
    window.addEventListener('pageshow', handlePageShow);
    return () => window.removeEventListener('pageshow', handlePageShow);
  }, []);

  const oauthQuery = useQuery({
    queryKey: portalQueryKeys.oauthIdentities,
    queryFn: () => accountClient.listOAuthIdentities({}),
  });

  const linkMutation = useMutation({
    mutationFn: (provider: string) =>
      runWithStepUp(() =>
        accountClient.beginOAuthLink({
          provider,
          returnTo: ossPortalHref.settings('account'),
        }),
      ),
    onMutate(provider) {
      setPendingAction({ kind: 'link', provider });
    },
    onSuccess(resp) {
      if (resp.authorizeUrl && typeof window !== 'undefined') {
        window.location.assign(resp.authorizeUrl);
        return;
      }
      setPendingAction(null);
    },
    onError(error) {
      setPendingAction(null);
      if (isStepUpCanceledError(error)) return;
      toast.error(formatError(error, m.common_unknownError()));
    },
  });

  const unlinkMutation = useMutation({
    mutationFn: (provider: string) => runWithStepUp(() => accountClient.unlinkOAuthIdentity({ provider })),
    onMutate(provider) {
      setPendingAction({ kind: 'unlink', provider });
    },
    onSuccess() {
      setUnlinkTargetProvider(null);
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.oauthIdentities });
      toast.success(m.common_saved());
    },
    onError(error) {
      if (isStepUpCanceledError(error)) return;
      if (isBlockingPreconditionError(error)) {
        setUnlinkTargetProvider(null);
      }
      toast.error(formatError(error, m.common_unknownError()));
    },
    onSettled() {
      setPendingAction(null);
    },
  });

  const linked = oauthQuery.data?.items ?? [];
  const linkedSet = new Set(linked.map((item) => item.provider.toLowerCase()));
  const linkableProviders = authCaps.oauthProviders.filter((provider) => !linkedSet.has(provider));
  const rowBusy = linkMutation.isPending || unlinkMutation.isPending || pendingAction !== null;

  if (oauthQuery.isPending || siteMetaQuery.isPending) {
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

  if (oauthQuery.isError && !oauthQuery.data) {
    return (
      <SettingsSection title={m.account_oauthSection()}>
        <QueryErrorState
          compact
          error={oauthQuery.error}
          onRetry={() => void oauthQuery.refetch()}
          retrying={oauthQuery.isFetching}
        />
      </SettingsSection>
    );
  }

  if (linked.length === 0 && linkableProviders.length === 0) {
    return (
      <SettingsSection title={m.account_oauthSection()}>
        {oauthQuery.isError && (
          <div className="p-3">
            <InlineRefreshErrorBanner
              error={oauthQuery.error}
              onRetry={() => void oauthQuery.refetch()}
              retrying={oauthQuery.isFetching}
            />
          </div>
        )}
        <SettingsRow>
          <span data-sentry-unmask="" className="text-[13px] text-ink-3">
            {m.account_noOAuth()}
          </span>
        </SettingsRow>
      </SettingsSection>
    );
  }

  const unlinkProviderName = unlinkTargetProvider
    ? formatOAuthProviderName(unlinkTargetProvider, m, authCaps.oauthProviderDisplayNames)
    : '';

  return (
    <>
      <SettingsSection title={m.account_oauthSection()}>
        {oauthQuery.isError && (
          <div className="p-3">
            <InlineRefreshErrorBanner
              error={oauthQuery.error}
              onRetry={() => void oauthQuery.refetch()}
              retrying={oauthQuery.isFetching}
            />
          </div>
        )}
        {linked.map((identity) => (
          <SettingsRow
            key={identity.id}
            leading={<OAuthProviderIcon provider={identity.provider} />}
            label={formatOAuthProviderName(identity.provider, m, authCaps.oauthProviderDisplayNames)}
            description={identity.providerEmail || identity.id}
          >
            <Button
              variant="dangerGhost"
              size="sm"
              data-sentry-unmask=""
              loading={
                unlinkMutation.isPending &&
                pendingAction?.kind === 'unlink' &&
                pendingAction.provider === identity.provider
              }
              disabled={rowBusy}
              onClick={() => setUnlinkTargetProvider(identity.provider)}
            >
              {m.account_unlink()}
            </Button>
          </SettingsRow>
        ))}
        {linkableProviders.map((provider) => (
          <SettingsRow
            key={`link:${provider}`}
            leading={<OAuthProviderIcon provider={provider} />}
            label={formatOAuthProviderName(provider, m, authCaps.oauthProviderDisplayNames)}
            description={<span data-sentry-unmask="">{m.account_oauthNotConnected()}</span>}
          >
            <Button
              variant="secondary"
              size="sm"
              data-sentry-unmask=""
              loading={pendingAction?.kind === 'link' && pendingAction.provider === provider}
              disabled={rowBusy}
              onClick={() => linkMutation.mutate(provider)}
            >
              {m.account_linkProvider()}
            </Button>
          </SettingsRow>
        ))}
      </SettingsSection>

      <AlertDialog
        open={unlinkTargetProvider !== null}
        onOpenChange={(next) => {
          if (!next && !unlinkMutation.isPending) setUnlinkTargetProvider(null);
        }}
        title={m.account_oauthUnlinkConfirmTitle({ provider: unlinkProviderName })}
        description={<span data-sentry-unmask="">{m.account_oauthUnlinkConfirmDesc()}</span>}
        confirmLabel={m.account_unlink()}
        cancelLabel={m.common_cancel()}
        tone="danger"
        loading={unlinkMutation.isPending}
        onConfirm={() => {
          if (unlinkTargetProvider) {
            unlinkMutation.mutate(unlinkTargetProvider);
          }
        }}
      />
    </>
  );
}
