import type { SiteCapabilities } from '@memoh/api-sdk';
import { Button } from '@memoh/ui';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { Fingerprint } from 'lucide-react';
import { useEffect, useState } from 'react';
import { toast } from 'sonner';
import { accountClient } from '#shared/api/clients';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { isUserCanceledError } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { FEATURE_IAM_PASSKEY, hasSiteFeature } from '#shared/auth/capabilities';
import { useStepUp } from '#shared/auth/stepUpContext';
import { useMeQuery, useSiteMetaQuery } from '#shared/auth/useAuth';
import { useMessages } from '#shared/i18n';
import { isPlatformAuthenticatorAvailable, performPasskeyRegistration, supportsWebAuthn } from '#shared/lib/webauthn';
import { RecoveryCodesDialog } from './RecoveryCodesDialog';

export const PASSKEY_NUDGE_DISMISSED_PREFIX = 'memoh:passkey-nudge-dismissed:';

export function getPasskeyNudgeDismissedKey(userId: string): string {
  return `${PASSKEY_NUDGE_DISMISSED_PREFIX}${userId}`;
}

function readPasskeyNudgeDismissed(userId: string): boolean {
  if (typeof window === 'undefined' || !userId) {
    return false;
  }
  try {
    return window.localStorage.getItem(getPasskeyNudgeDismissedKey(userId)) === '1';
  } catch {
    return false;
  }
}

function persistPasskeyNudgeDismissed(userId: string): void {
  if (typeof window === 'undefined' || !userId) {
    return;
  }
  try {
    window.localStorage.setItem(getPasskeyNudgeDismissedKey(userId), '1');
  } catch {
    // Ignore storage restrictions in private browsing modes.
  }
}

export interface PasskeyEnrollPromptProps {
  readonly capabilities?: SiteCapabilities;
  readonly userId?: string;
}

/**
 * Dismissible post-login banner encouraging passkey enrollment when the server enables passkeys,
 * the current device exposes a platform authenticator, and the account has zero passkeys enrolled.
 */
export function PasskeyEnrollPrompt({
  capabilities: capabilitiesProp,
  userId: userIdProp,
}: PasskeyEnrollPromptProps = {}) {
  const m = useMessages();
  const { formatError } = usePortalErrorFormatter();
  const queryClient = useQueryClient();
  const { runWithStepUp } = useStepUp();

  const siteMetaQuery = useSiteMetaQuery({ enabled: capabilitiesProp === undefined });
  const meQuery = useMeQuery({ enabled: userIdProp === undefined });

  const capabilities = capabilitiesProp ?? siteMetaQuery.data?.capabilities;
  const userId = (userIdProp ?? meQuery.data?.user?.id ?? '').trim();

  const passkeyEnabled = hasSiteFeature(capabilities, FEATURE_IAM_PASSKEY);
  const browserSupportsPasskey = supportsWebAuthn();

  const [dismissedUserId, setDismissedUserId] = useState<string | null>(null);
  const [platformAvailable, setPlatformAvailable] = useState(false);
  const [recoveryCodes, setRecoveryCodes] = useState<string[] | null>(null);

  const dismissed = Boolean(userId) && (dismissedUserId === userId || readPasskeyNudgeDismissed(userId));
  const probeEligible = passkeyEnabled && browserSupportsPasskey && Boolean(userId) && !dismissed;

  useEffect(() => {
    if (!probeEligible) {
      setPlatformAvailable(false);
      return undefined;
    }
    let active = true;
    void isPlatformAuthenticatorAvailable().then((available) => {
      if (active) {
        setPlatformAvailable(available);
      }
    });
    return () => {
      active = false;
    };
  }, [probeEligible]);

  const mfaQuery = useQuery({
    queryKey: portalQueryKeys.mfaStatus,
    queryFn: () => accountClient.getMFAStatus({}),
    enabled: probeEligible && platformAvailable,
  });

  const enrollMutation = useMutation({
    mutationFn: () =>
      runWithStepUp(async () => {
        const beginResp = await accountClient.beginPasskeyRegistration({});
        const attestationJson = await performPasskeyRegistration(beginResp.optionsJson);
        return accountClient.finishPasskeyRegistration({
          challengeId: beginResp.challengeId,
          nickname: '',
          credentialCreationResponseJson: attestationJson,
          requireLoginMfa: false,
        });
      }),
    onSuccess(resp) {
      if (resp.recoveryCodes.length > 0) {
        setRecoveryCodes([...resp.recoveryCodes]);
      }
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.passkeys });
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.mfaStatus });
      toast.success(m.common_saved());
    },
    onError(error) {
      if (isUserCanceledError(error)) {
        return;
      }
      toast.error(formatError(error, m.common_unknownError()));
    },
  });

  function handleDismiss() {
    if (!userId || enrollMutation.isPending) return;
    persistPasskeyNudgeDismissed(userId);
    setDismissedUserId(userId);
  }

  const showBanner = probeEligible && platformAvailable && mfaQuery.isSuccess && mfaQuery.data.passkeyCount === 0;
  const isFirstStrongFactor = mfaQuery.isSuccess && !mfaQuery.data.totpEnabled;

  if (!showBanner && recoveryCodes === null) {
    return null;
  }

  return (
    <>
      {showBanner && (
        <section
          aria-label={m.account_passkeyEnrollPromptTitle()}
          className="flex flex-wrap items-center justify-between gap-3 border-b border-line bg-surface px-4 py-2.5 text-[13px]"
        >
          <div className="flex min-w-0 items-center gap-2.5">
            <Fingerprint size={16} className="shrink-0 text-ink-2" aria-hidden="true" />
            <div className="flex min-w-0 flex-wrap items-baseline gap-x-2 gap-y-0.5">
              <span data-sentry-unmask="" className="font-medium text-ink">
                {m.account_passkeyEnrollPromptTitle()}
              </span>
              <span data-sentry-unmask="" className="text-ink-3">
                {isFirstStrongFactor
                  ? m.account_passkeyEnrollPromptFirstFactorDesc()
                  : m.account_passkeyEnrollPromptDesc()}
              </span>
            </div>
          </div>
          <div className="flex shrink-0 items-center gap-2">
            <Button
              type="button"
              variant="ghost"
              size="xs"
              data-sentry-unmask=""
              disabled={enrollMutation.isPending}
              onClick={handleDismiss}
            >
              {m.account_passkeyEnrollPromptDismiss()}
            </Button>
            <Button
              type="button"
              variant="secondary"
              size="xs"
              data-sentry-unmask=""
              loading={enrollMutation.isPending}
              onClick={() => enrollMutation.mutate()}
            >
              {m.account_passkeyEnrollPromptAction()}
            </Button>
          </div>
        </section>
      )}

      <RecoveryCodesDialog codes={recoveryCodes} onClose={() => setRecoveryCodes(null)} />
    </>
  );
}
