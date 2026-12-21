import { useLocation, useNavigate } from '@tanstack/react-router';
import { useSiteMetaQuery } from '#shared/auth/useAuth';
import { TENANT_INVITE_PATH_PREFIX, ossPortalHref } from '#shared/deeplink/catalog';
import { sanitizeReturnTo } from '#shared/deeplink/safeReturnTo';
import { useMessages } from '#shared/i18n';
import { PendingSignupFlow } from './SignupConsentView';

/**
 * Unified pre-signup confirmation and legal consent completion route (/signup/complete)
 * for verified identity signups (Email OTP, Magic Link, OAuth callbacks, and Google One Tap).
 * Renders directly in AuthShell (monochrome cardless login language) backed by the HttpOnly signup ticket cookie.
 */
export function SignupCompletePage() {
  useSiteMetaQuery();
  const m = useMessages();
  const location = useLocation();
  const navigate = useNavigate();

  const searchParams = new URLSearchParams(location.searchStr);
  const fallbackReturnTo = sanitizeReturnTo(searchParams.get('return_to'));

  return (
    <PendingSignupFlow
      fallbackReturnTo={fallbackReturnTo}
      cancelLabel={m.common_cancel()}
      dismissLabel={m.auth_backToLogin()}
      onDismiss={(options) => {
        const effectiveReturnTo =
          options?.stripInviteReturnTo && fallbackReturnTo.startsWith(TENANT_INVITE_PATH_PREFIX)
            ? '/'
            : fallbackReturnTo;
        const loginBackHref = ossPortalHref.login(
          effectiveReturnTo !== '/' ? { return_to: effectiveReturnTo } : undefined,
        );
        void navigate({ href: loginBackHref, replace: true });
      }}
    />
  );
}
