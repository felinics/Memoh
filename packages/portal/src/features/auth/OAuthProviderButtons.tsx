import { Button, cn } from '@memoh/ui';
import { useEffect, useState } from 'react';
import { createPortal } from 'react-dom';
import { formatOAuthProviderName } from '#shared/auth/labels';
import { setPendingOAuthMethod } from '#shared/auth/lastAuthMethod';
import { buildOAuthStartUrl } from '#shared/auth/oauth';
import { useLocale, useMessages } from '#shared/i18n';
import { OAuthProviderIcon } from '#shared/ui/OAuthProviderIcon';

const TOPBAR_SHOW_DELAY_MS = 1000;

export interface OAuthProviderButtonsProps {
  readonly providers: readonly string[];
  readonly providerDisplayNames?: ReadonlyMap<string, string>;
  readonly returnTo: string;
  readonly inviteToken: string;
  readonly signupInviteCode: string;
  readonly disabled?: boolean;
  /** Provider slug promoted to index 0 with primary button styling when present in `providers`. */
  readonly primaryProvider?: string | null;
  /** Provider slug displaying a subtle last-used pill badge without altering order or primary styling. */
  readonly lastUsedProvider?: string | null;
  readonly onBeforeStart?: () => void;
  readonly onNavigate?: (url: string) => void;
}

export function OAuthProviderButtons({
  providers,
  providerDisplayNames,
  returnTo,
  inviteToken,
  signupInviteCode,
  disabled = false,
  primaryProvider = null,
  lastUsedProvider = null,
  onBeforeStart,
  onNavigate,
}: OAuthProviderButtonsProps) {
  const m = useMessages();
  const { locale } = useLocale();
  const [activeProvider, setActiveProvider] = useState<string | null>(null);
  const [topbarVisible, setTopbarVisible] = useState(false);
  const [topbarGrown, setTopbarGrown] = useState(false);

  useEffect(() => {
    if (typeof window === 'undefined') return undefined;
    const handlePageShow = (event: PageTransitionEvent) => {
      if (!event.persisted) return;
      setActiveProvider(null);
      setTopbarVisible(false);
      setTopbarGrown(false);
    };
    window.addEventListener('pageshow', handlePageShow);
    return () => window.removeEventListener('pageshow', handlePageShow);
  }, []);

  useEffect(() => {
    if (!activeProvider) {
      return undefined;
    }
    let raf1 = 0;
    let raf2 = 0;
    const timer = window.setTimeout(() => {
      setTopbarVisible(true);
      raf1 = window.requestAnimationFrame(() => {
        raf2 = window.requestAnimationFrame(() => {
          setTopbarGrown(true);
        });
      });
    }, TOPBAR_SHOW_DELAY_MS);
    return () => {
      window.clearTimeout(timer);
      window.cancelAnimationFrame(raf1);
      window.cancelAnimationFrame(raf2);
    };
  }, [activeProvider]);

  if (providers.length === 0) return null;

  const normalizedPrimary = primaryProvider?.trim().toLowerCase() || null;
  const normalizedLastUsed = lastUsedProvider?.trim().toLowerCase() || null;

  const orderedProviders =
    normalizedPrimary && providers.includes(normalizedPrimary)
      ? [normalizedPrimary, ...providers.filter((provider) => provider !== normalizedPrimary)]
      : providers;

  function startOAuth(provider: string) {
    if (disabled || activeProvider) return;
    onBeforeStart?.();
    setTopbarVisible(false);
    setTopbarGrown(false);
    setActiveProvider(provider);
    setPendingOAuthMethod(provider);
    const targetUrl = buildOAuthStartUrl(provider, {
      returnTo,
      inviteToken,
      signupInviteCode,
      locale,
    });
    if (onNavigate) {
      onNavigate(targetUrl);
    } else if (typeof window !== 'undefined') {
      window.location.assign(targetUrl);
    }
  }

  return (
    <>
      {topbarVisible &&
        typeof document !== 'undefined' &&
        createPortal(
          <div className="login-oauth-topbar" aria-hidden="true">
            <div className={cn('login-oauth-topbar-fill', topbarGrown && 'login-oauth-topbar-fill--grown')} />
          </div>,
          document.body,
        )}

      <div className="flex w-full flex-col gap-2.5">
        {orderedProviders.map((provider) => {
          const isActive = activeProvider === provider;
          const isPrimary = normalizedPrimary === provider;
          const isLastUsed = normalizedLastUsed === provider;
          return (
            <Button
              key={provider}
              type="button"
              variant={isPrimary ? 'primary' : 'secondary'}
              size="md"
              data-sentry-unmask=""
              loading={isActive}
              leadingIcon={<OAuthProviderIcon provider={provider} />}
              disabled={disabled || activeProvider !== null}
              onClick={() => startOAuth(provider)}
              className={cn(
                'w-full gap-2.5',
                isPrimary ? 'login-primary-btn' : 'login-oauth-btn',
                isActive && 'login-oauth-btn--active',
              )}
            >
              <span className={isPrimary ? undefined : 'login-oauth-label'}>
                {m.auth_continueWithProvider({
                  provider: formatOAuthProviderName(provider, m, providerDisplayNames),
                })}
              </span>
              {isLastUsed && (
                <span data-sentry-unmask="" className="login-last-used-badge">
                  {m.auth_lastUsed()}
                </span>
              )}
            </Button>
          );
        })}
      </div>
    </>
  );
}
