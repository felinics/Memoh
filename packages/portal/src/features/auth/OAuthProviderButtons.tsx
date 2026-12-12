import { Button, cn } from '@memoh/ui';
import { KeyRound } from 'lucide-react';
import { useState } from 'react';
import { buildOAuthStartUrl } from '#shared/auth/oauth';
import { useLocale, useMessages, type PortalMessages } from '#shared/i18n';

export interface OAuthProviderButtonsProps {
  readonly providers: readonly string[];
  readonly returnTo: string;
  readonly inviteToken: string;
  readonly signupInviteCode: string;
  readonly disabled?: boolean;
  readonly onNavigate?: (url: string) => void;
}

function providerLabel(provider: string, m: PortalMessages): string {
  switch (provider) {
    case 'google':
      return m.auth_continueWithGoogle();
    case 'github':
      return m.auth_continueWithGitHub();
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

  if (providers.length === 0) return null;

  function startOAuth(provider: string) {
    if (disabled || activeProvider) return;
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
            disabled={disabled || activeProvider !== null}
            onClick={() => startOAuth(provider)}
            className={cn(
              'login-oauth-btn h-[38px] w-full rounded-[var(--radius-md)]',
              isActive && 'login-oauth-btn--active',
            )}
          >
            <KeyRound size={15} aria-hidden="true" />
            {providerLabel(provider, m)}
          </Button>
        );
      })}
    </div>
  );
}
