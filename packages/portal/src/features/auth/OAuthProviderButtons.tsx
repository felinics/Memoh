import { Button, cn } from '@memoh/ui';
import { useEffect, useState } from 'react';
import { createPortal } from 'react-dom';
import { buildOAuthStartUrl } from '#shared/auth/oauth';
import { useLocale, useMessages, type PortalMessages } from '#shared/i18n';
import { OAuthProviderIcon } from '#shared/ui/OAuthProviderIcon';

const TOPBAR_SHOW_DELAY_MS = 1000;

export interface OAuthProviderButtonsProps {
  readonly providers: readonly string[];
  readonly returnTo: string;
  readonly inviteToken: string;
  readonly signupInviteCode: string;
  readonly disabled?: boolean;
  readonly onNavigate?: (url: string) => void;
}

function providerLabel(provider: string, m: PortalMessages): string {
  switch (provider.trim().toLowerCase()) {
    case 'google':
      return m.auth_continueWithGoogle();
    case 'github':
      return m.auth_continueWithGitHub();
    case 'microsoft':
      return m.auth_continueWithMicrosoft();
    case 'apple':
      return m.auth_continueWithApple();
    case 'oidc':
      return m.auth_continueWithOidc();
    default:
      return `${m.auth_continueWithOidc()} (${provider})`;
  }
}

export function OAuthProviderButtons({
  providers,
  returnTo,
  inviteToken,
  signupInviteCode,
  disabled = false,
  onNavigate,
}: OAuthProviderButtonsProps) {
  const m = useMessages();
  const { locale } = useLocale();
  const [activeProvider, setActiveProvider] = useState<string | null>(null);
  const [topbarVisible, setTopbarVisible] = useState(false);
  const [topbarGrown, setTopbarGrown] = useState(false);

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

  function startOAuth(provider: string) {
    if (disabled || activeProvider) return;
    setTopbarVisible(false);
    setTopbarGrown(false);
    setActiveProvider(provider);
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

      <div className="flex w-full flex-col gap-2">
        {providers.map((provider) => {
          const isActive = activeProvider === provider;
          return (
            <Button
              key={provider}
              type="button"
              variant="secondary"
              size="md"
              data-sentry-unmask=""
              loading={isActive}
              leadingIcon={<OAuthProviderIcon provider={provider} />}
              disabled={disabled || activeProvider !== null}
              onClick={() => startOAuth(provider)}
              className={cn(
                'login-oauth-btn h-[38px] w-full rounded-[var(--radius-md)]',
                isActive && 'login-oauth-btn--active',
              )}
            >
              <span className="login-oauth-label">{providerLabel(provider, m)}</span>
            </Button>
          );
        })}
      </div>
    </>
  );
}
