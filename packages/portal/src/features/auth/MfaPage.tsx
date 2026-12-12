import { AuthOutcome } from '@memoh/api-sdk';
import { useQueryClient } from '@tanstack/react-query';
import { KeyRound, ShieldCheck } from 'lucide-react';
import { useState, type FormEvent } from 'react';
import { useNavigate, useSearchParams } from 'react-router';
import { toast } from 'sonner';
import { authClient } from '#shared/api/clients';
import { formatErrorMessage } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { sanitizeReturnTo } from '#shared/auth/returnTo';
import { useI18n } from '#shared/i18n';
import { performPasskeyAssertion, supportsWebAuthn } from '#shared/lib/webauthn';
import { clearPendingMfaChallenge, getPendingMfaChallenge } from '#shared/session/mfaSession';
import { setActiveTeamId } from '#shared/session/teamStore';
import { Button, Input } from '#shared/ui';
import { AuthShell } from './AuthShell';

/**
 * Second-factor verification route (/login/mfa).
 * Supports both in-memory MFA tickets handed off by password/OTP RPCs and cookie-bound MFA tickets
 * set by OAuth/OIDC callbacks (sending an empty mfaTicket lets the backend resolve the HttpOnly cookie).
 */
export function MfaPage() {
  const { m } = useI18n();
  const navigate = useNavigate();
  const [searchParams] = useSearchParams();
  const queryClient = useQueryClient();

  const pending = getPendingMfaChallenge();
  const mfaTicket = pending?.ticket ?? '';
  const returnTo = sanitizeReturnTo(searchParams.get('return_to') ?? pending?.returnTo);

  const queryMethods = (searchParams.get('methods') ?? '')
    .split(',')
    .map((item) => item.trim().toLowerCase())
    .filter(Boolean);
  const methods = queryMethods.length > 0 ? queryMethods : (pending?.methods ?? []);

  const canUsePasskey = supportsWebAuthn() && (methods.length === 0 || methods.includes('passkey'));
  const canUseTotp = methods.length === 0 || methods.includes('totp') || methods.includes('recovery_code');

  const [code, setCode] = useState('');
  const [useRecovery, setUseRecovery] = useState(false);
  const [submitting, setSubmitting] = useState(false);

  async function completeAuthenticated(activeTeamId: string | undefined) {
    clearPendingMfaChallenge();
    if (activeTeamId) {
      setActiveTeamId(activeTeamId);
    }
    await queryClient.invalidateQueries({ queryKey: portalQueryKeys.me });
    await queryClient.invalidateQueries({ queryKey: portalQueryKeys.myTeams });
    await navigate(returnTo, { replace: true });
  }

  async function handleVerifyCode(event: FormEvent) {
    event.preventDefault();
    if (!code.trim() || submitting) return;
    setSubmitting(true);
    try {
      const resp = await authClient.verifyMFAChallenge({
        mfaTicket,
        totpCode: useRecovery ? '' : code.trim(),
        recoveryCode: useRecovery ? code.trim() : '',
      });
      if (resp.outcome === AuthOutcome.AUTHENTICATED) {
        await completeAuthenticated(resp.activeTeamId);
        return;
      }
      toast.error(m.common.unknownError);
    } catch (error) {
      toast.error(formatErrorMessage(error, m.common.unknownError));
    } finally {
      setSubmitting(false);
    }
  }

  async function handlePasskeyMfa() {
    if (submitting) return;
    setSubmitting(true);
    try {
      const beginResp = await authClient.beginPasskeyMFAChallenge({ mfaTicket });
      const assertionJson = await performPasskeyAssertion(beginResp.optionsJson);
      const finishResp = await authClient.finishPasskeyMFAChallenge({
        mfaTicket,
        challengeId: beginResp.challengeId,
        assertionJson,
      });
      if (finishResp.outcome === AuthOutcome.AUTHENTICATED) {
        await completeAuthenticated(finishResp.activeTeamId);
        return;
      }
      toast.error(m.common.unknownError);
    } catch (error) {
      toast.error(formatErrorMessage(error, m.common.unknownError));
    } finally {
      setSubmitting(false);
    }
  }

  return (
    <AuthShell headline={m.auth.mfaTitle} subtitle={m.auth.mfaSubtitle}>
      <div className="flex w-full flex-col gap-3">
        <div className="mb-1 flex justify-center">
          <span className="grid size-10 place-items-center rounded-full bg-surface text-ink-2 ring-1 ring-card-border">
            <ShieldCheck size={18} />
          </span>
        </div>

        {canUsePasskey && (
          <Button
            type="button"
            variant={canUseTotp ? 'secondary' : 'primary'}
            size="md"
            loading={submitting}
            disabled={submitting}
            onClick={() => void handlePasskeyMfa()}
            className="h-[38px] w-full rounded-[var(--radius-md)]"
          >
            <KeyRound size={15} />
            {m.auth.mfaPasskeyButton}
          </Button>
        )}

        {canUsePasskey && canUseTotp && (
          <div className="my-0.5 flex items-center gap-3 text-[12px] text-ink-3">
            <span className="h-px flex-1 bg-line" />
            <span>{m.common.or}</span>
            <span className="h-px flex-1 bg-line" />
          </div>
        )}

        {canUseTotp && (
          <form className="flex w-full flex-col gap-2.5" onSubmit={(event) => void handleVerifyCode(event)}>
            <Input
              type="text"
              autoFocus={!canUsePasskey}
              required
              autoComplete="one-time-code"
              placeholder={m.auth.mfaCodePlaceholder}
              aria-label={m.auth.mfaCodeLabel}
              value={code}
              onChange={(event) => setCode(event.target.value)}
              disabled={submitting}
              className="login-input text-center tracking-widest"
            />
            <Button
              type="submit"
              variant="primary"
              size="md"
              loading={submitting}
              disabled={!code.trim()}
              className="mt-1 h-[38px] w-full rounded-[var(--radius-md)]"
            >
              {m.auth.mfaVerify}
            </Button>
          </form>
        )}

        <div className="mt-1 flex items-center justify-between text-[13px] text-ink-3">
          {canUseTotp ? (
            <button
              type="button"
              className="cursor-pointer hover:text-ink"
              onClick={() => {
                setUseRecovery((prev) => !prev);
                setCode('');
              }}
            >
              {useRecovery ? m.auth.mfaTotpToggle : m.auth.mfaRecoveryToggle}
            </button>
          ) : (
            <span />
          )}
          <button
            type="button"
            className="cursor-pointer hover:text-ink"
            onClick={() => {
              clearPendingMfaChallenge();
              void navigate('/login', { replace: true });
            }}
          >
            {m.common.back}
          </button>
        </div>
      </div>
    </AuthShell>
  );
}
