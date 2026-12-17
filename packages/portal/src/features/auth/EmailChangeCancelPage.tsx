import { Button, CalloutBanner, SurfaceCard } from '@memoh/ui';
import { useMutation } from '@tanstack/react-query';
import { Link, useLocation } from '@tanstack/react-router';
import { useState } from 'react';
import { toast } from 'sonner';
import memohLogoUrl from '#assets/memoh-logo.svg';
import { accountClient } from '#shared/api/clients';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { useSiteMetaQuery } from '#shared/auth/useAuth';
import { useMessages } from '#shared/i18n';
import { useSystemThemeFollow } from '#shared/theme/colorMode';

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
    <main className="relative flex min-h-dvh w-full flex-col items-center justify-center overflow-y-auto bg-surface px-4 py-10 text-ink dark:bg-page">
      <SurfaceCard className="relative z-10 w-full max-w-[440px] rounded-[var(--radius-card)] p-6">
        <div className="mb-6 flex items-center gap-3">
          <img
            src={memohLogoUrl}
            alt=""
            aria-hidden="true"
            data-sentry-unblock=""
            className="size-9 shrink-0 select-none"
          />
          <h1 data-sentry-unmask="" className="text-[19px] leading-tight font-medium tracking-[-0.02em] text-ink">
            {m.auth_emailChangeCancelTitle()}
          </h1>
        </div>

        {canceled ? (
          <div className="flex flex-col gap-4">
            <CalloutBanner tone="ok">
              <span data-sentry-unmask="">{m.auth_emailChangeCanceled()}</span>
            </CalloutBanner>
            <Link to="/login" className="text-center text-[13px] text-accent hover:underline">
              <span data-sentry-unmask="">{m.auth_signIn()}</span>
            </Link>
          </div>
        ) : !token || statusParam === 'invalid' ? (
          <div className="flex flex-col gap-4">
            <CalloutBanner tone="danger">
              <span data-sentry-unmask="">{m.auth_emailChangeInvalid()}</span>
            </CalloutBanner>
            <Link to="/login" className="text-center text-[13px] text-accent hover:underline">
              <span data-sentry-unmask="">{m.auth_signIn()}</span>
            </Link>
          </div>
        ) : (
          <div className="flex flex-col gap-4">
            <p data-sentry-unmask="" className="text-[13.5px] leading-relaxed text-ink-2">
              {m.auth_emailChangeCancelDesc()}
            </p>
            <Button
              variant="danger"
              data-sentry-unmask=""
              className="w-full"
              loading={cancelMutation.isPending}
              onClick={() => cancelMutation.mutate()}
            >
              {m.auth_emailChangeCancelConfirm()}
            </Button>
          </div>
        )}
      </SurfaceCard>
    </main>
  );
}
