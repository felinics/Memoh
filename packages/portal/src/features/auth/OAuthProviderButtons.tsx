import { KeyRound } from 'lucide-react';
import { useState } from 'react';
import { buildOAuthStartUrl } from '#shared/auth/oauth';
import { useI18n } from '#shared/i18n';
import { cn } from '#shared/lib/cn';
import { Button } from '#shared/ui';

export interface OAuthProviderButtonsProps {
  readonly providers: readonly string[];
  readonly returnTo: string;
  readonly inviteToken: string;
  readonly signupInviteCode: string;
  readonly disabled?: boolean;
  readonly onNavigate?: (url: string) => void;
}

function providerLabel(
  provider: string,
  authCopy: {
    readonly continueWithGoogle: string;
    readonly continueWithGitHub: string;
    readonly continueWithApple: string;
    readonly continueWithOidc: string;
  },
): string {
  switch (provider) {
    case 'google':
      return authCopy.continueWithGoogle;
    case 'github':
      return authCopy.continueWithGitHub;
    case 'apple':
      return authCopy.continueWithApple;
    case 'oidc':
      return authCopy.continueWithOidc;
    default:
      return `${authCopy.continueWithOidc} (${provider})`;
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
  const { m, locale } = useI18n();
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
            loading={isActive}
            disabled={disabled || activeProvider !== null}
            onClick={() => startOAuth(provider)}
            className={cn(
              'login-oauth-btn h-[38px] w-full rounded-[var(--radius-md)]',
              isActive && 'login-oauth-btn--active',
            )}
          >
            <KeyRound size={15} aria-hidden="true" />
            {providerLabel(provider, m.auth)}
          </Button>
        );
      })}
    </div>
  );
}
