import { useLocation, useNavigate } from '@tanstack/react-router';
import { useSiteMetaQuery } from '#shared/auth/useAuth';
import { ossPortalHref } from '#shared/deeplink/catalog';
import { sanitizeReturnTo } from '#shared/deeplink/safeReturnTo';
import { useMessages } from '#shared/i18n';
import { PendingSignupFlow } from './SignupConsentView';

/**
 * Unified pre-signup confirmation and legal consent completion route (/signup/complete)
 * for both OAuth callbacks and Email OTP signups.
 * Renders directly in AuthShell (monochrome cardless login language) backed by the HttpOnly signup ticket cookie.
 */
export function SignupCompletePage() {
  useSiteMetaQuery();
  const m = useMessages();
  const location = useLocation();
  const navigate = useNavigate();

  const searchParams = new URLSearchParams(location.searchStr);
  const fallbackReturnTo = sanitizeReturnTo(searchParams.get('return_to'));
  const loginBackHref = ossPortalHref.login(fallbackReturnTo !== '/' ? { return_to: fallbackReturnTo } : undefined);

  return (
    <PendingSignupFlow
      fallbackReturnTo={fallbackReturnTo}
      cancelLabel={m.common_cancel()}
      dismissLabel={m.auth_backToLogin()}
      onDismiss={() => {
        void navigate({ href: loginBackHref, replace: true });
      }}
    />
  );
}
