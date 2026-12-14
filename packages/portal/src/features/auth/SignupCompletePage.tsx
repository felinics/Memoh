import { useLocation, useNavigate } from '@tanstack/react-router';
import { sanitizeReturnTo } from '#shared/auth/returnTo';
import { useSiteMetaQuery } from '#shared/auth/useAuth';
import { useMessages } from '#shared/i18n';
import { PendingSignupFlow } from './SignupConsentDialog';

/**
 * Pre-signup confirmation and legal consent completion route (/signup/complete) for OAuth callbacks.
 * Renders directly in AuthShell (monochrome cardless login language) backed by the HttpOnly signup ticket cookie.
 */
export function SignupCompletePage() {
  useSiteMetaQuery();
  const m = useMessages();
  const location = useLocation();
  const navigate = useNavigate();

  const searchParams = new URLSearchParams(location.searchStr);
  const fallbackReturnTo = sanitizeReturnTo(searchParams.get('return_to'));
  const loginBackHref =
    fallbackReturnTo && fallbackReturnTo !== '/'
      ? `/login?return_to=${encodeURIComponent(fallbackReturnTo)}`
      : '/login';

  return (
    <PendingSignupFlow
      presentation="page"
      fallbackReturnTo={fallbackReturnTo}
      cancelLabel={m.common_cancel()}
      dismissLabel={m.auth_backToLogin()}
      onDismiss={() => {
        void navigate({ href: loginBackHref, replace: true });
      }}
    />
  );
}
