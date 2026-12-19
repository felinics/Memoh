import { Button, CalloutBanner } from '@memoh/ui';
import { useMutation } from '@tanstack/react-query';
import { Link, useLocation } from '@tanstack/react-router';
import { useState } from 'react';
import { toast } from 'sonner';
import { accountClient } from '#shared/api/clients';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { useSiteMetaQuery } from '#shared/auth/useAuth';
import { useMessages } from '#shared/i18n';
import { useSystemThemeFollow } from '#shared/theme/colorMode';
import { AuthFullscreenLayout } from './AuthFullscreenLayout';

function readFragmentToken(): string {
  if (typeof window === 'undefined') return '';
  const raw = window.location.hash.replace(/^#/, '').trim();
  return raw.startsWith('mc_ecc_') ? raw : '';
}

/**
 * Emergency email-change cancellation page (/settings/email-change).
 * Zero side effects on GET/mount so link scanners cannot trigger cancellation;
 * requires an explicit user click to submit CancelEmailChange with the #mc_ecc_ fragment token.
 */
export function EmailChangeCancelPage() {
  useSystemThemeFollow();
  useSiteMetaQuery();
  const m = useMessages();
  const { formatError } = usePortalErrorFormatter();
  const location = useLocation();
  const searchParams = new URLSearchParams(location.searchStr);
  const statusParam = searchParams.get('status')?.trim().toLowerCase() ?? '';
  const [token] = useState<string>(readFragmentToken);
  const [canceled, setCanceled] = useState(statusParam === 'canceled');

  const cancelMutation = useMutation({
    mutationFn: () => accountClient.cancelEmailChange({ cancelToken: token }),
    onSuccess() {
      setCanceled(true);
      if (typeof window !== 'undefined' && window.location.hash) {
        window.history.replaceState(null, '', `${window.location.pathname}${window.location.search}`);
      }
      toast.success(m.auth_emailChangeCanceled());
    },
    onError(error) {
      toast.error(formatError(error, m.common_unknownError()));
    },
  });

  return (
    <AuthFullscreenLayout title={m.auth_emailChangeCancelTitle()} maxWidthClassName="max-w-[440px]">
      {canceled ? (
        <div className="flex flex-1 flex-col gap-4 md:flex-none">
          <CalloutBanner tone="ok">
            <span data-sentry-unmask="">{m.auth_emailChangeCanceled()}</span>
          </CalloutBanner>
          <Link to="/login" className="text-center text-[13px] text-accent hover:underline">
            <span data-sentry-unmask="">{m.auth_signIn()}</span>
          </Link>
        </div>
      ) : !token || statusParam === 'invalid' ? (
        <div className="flex flex-1 flex-col gap-4 md:flex-none">
          <CalloutBanner tone="danger">
            <span data-sentry-unmask="">{m.auth_emailChangeInvalid()}</span>
          </CalloutBanner>
          <Link to="/login" className="text-center text-[13px] text-accent hover:underline">
            <span data-sentry-unmask="">{m.auth_signIn()}</span>
          </Link>
        </div>
      ) : (
        <div className="flex flex-1 flex-col gap-4 md:flex-none">
          <p data-sentry-unmask="" className="text-[13.5px] leading-relaxed text-ink-2">
            {m.auth_emailChangeCancelDesc()}
          </p>
          <div className="flex flex-col gap-2 max-md:mt-auto max-md:pt-6">
            <Button
              variant="danger"
              size="lg"
              data-sentry-unmask=""
              className="w-full"
              loading={cancelMutation.isPending}
              onClick={() => cancelMutation.mutate()}
            >
              {m.auth_emailChangeCancelConfirm()}
            </Button>
          </div>
        </div>
      )}
    </AuthFullscreenLayout>
  );
}
