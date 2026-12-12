import { zodResolver } from '@hookform/resolvers/zod';
import {
  Button,
  CalloutBanner,
  Dialog,
  FieldStack,
  Input,
  InputOTP,
  SettingsRow,
  SettingsSection,
  Skeleton,
} from '@memoh/ui';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { Mail } from 'lucide-react';
import { useId, useMemo, useState } from 'react';
import { Controller, useForm, useWatch } from 'react-hook-form';
import { toast } from 'sonner';
import { z } from 'zod';
import { accountClient } from '#shared/api/clients';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { isStepUpCanceledError } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { useStepUp } from '#shared/auth/stepUpContext';
import { useMessages } from '#shared/i18n';
import { InlineRefreshErrorBanner } from '#shared/ui/InlineRefreshErrorBanner';
import { QueryErrorState } from '#shared/ui/QueryErrorState';

function createBeginEmailChangeSchema(invalidEmailError: string) {
  return z.object({
    newEmail: z
      .string()
      .trim()
      .pipe(z.email({ error: invalidEmailError })),
  });
}

type BeginEmailChangeValues = z.infer<ReturnType<typeof createBeginEmailChangeSchema>>;

function createConfirmEmailChangeSchema(otpLengthError: string) {
  return z.object({
    newCode: z.string().trim().min(6, otpLengthError),
    oldCode: z.string().trim(),
  });
}

type ConfirmEmailChangeValues = z.infer<ReturnType<typeof createConfirmEmailChangeSchema>>;

interface ActiveEmailChange {
  readonly requestId: string;
  readonly newEmail: string;
  readonly requiresOldEmailConfirm: boolean;
}

export interface EmailChangeCardProps {
  readonly currentEmail: string | undefined;
}

export function EmailChangeCard({ currentEmail }: EmailChangeCardProps) {
  const m = useMessages();
  const { formatError, applyFormError } = usePortalErrorFormatter();
  const queryClient = useQueryClient();
  const { runWithStepUp } = useStepUp();
  const newEmailId = useId();

  const [dialogOpen, setDialogOpen] = useState(false);
  const [activeChange, setActiveChange] = useState<ActiveEmailChange | null>(null);
  const [dialogError, setDialogError] = useState<string | null>(null);

  const invalidEmailError = m.auth_validationInvalidEmail();
  const otpLengthError = m.auth_validationOtpLength();
  const beginEmailChangeSchema = useMemo(() => createBeginEmailChangeSchema(invalidEmailError), [invalidEmailError]);
  const confirmEmailChangeSchema = useMemo(() => createConfirmEmailChangeSchema(otpLengthError), [otpLengthError]);

  const beginForm = useForm<BeginEmailChangeValues>({
    resolver: zodResolver(beginEmailChangeSchema),
    defaultValues: { newEmail: '' },
  });

  const confirmForm = useForm<ConfirmEmailChangeValues>({
    resolver: zodResolver(confirmEmailChangeSchema),
    defaultValues: { newCode: '', oldCode: '' },
  });

  const watchedNewEmail = useWatch({ control: beginForm.control, name: 'newEmail' }) ?? '';
  const watchedNewCode = useWatch({ control: confirmForm.control, name: 'newCode' }) ?? '';
  const watchedOldCode = useWatch({ control: confirmForm.control, name: 'oldCode' }) ?? '';

  const pendingQuery = useQuery({
    queryKey: portalQueryKeys.pendingEmailChange,
    queryFn: () => accountClient.getPendingEmailChange({}),
  });

  const beginMutation = useMutation({
    mutationFn: async (values: BeginEmailChangeValues) => {
      const resp = await runWithStepUp(() => accountClient.beginEmailChange({ newEmail: values.newEmail }));
      return { resp, submittedEmail: values.newEmail };
    },
    onMutate() {
      setDialogError(null);
    },
    onSuccess({ resp, submittedEmail }) {
      beginForm.reset({ newEmail: '' });
      confirmForm.reset({ newCode: '', oldCode: '' });
      setDialogError(null);
      setActiveChange({
        requestId: resp.requestId,
        newEmail: submittedEmail,
        requiresOldEmailConfirm: resp.requiresOldEmailConfirmation,
      });
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.pendingEmailChange });
      toast.success(m.auth_otpSent());
    },
    onError(error) {
      if (isStepUpCanceledError(error)) return;
      const result = applyFormError(error, {
        fields: ['newEmail'] as const,
        aliases: { new_email: 'newEmail', email: 'newEmail' },
        setError: beginForm.setError,
        fieldLabels: { new_email: m.account_newEmail(), email: m.account_newEmail() },
        fallback: m.common_unknownError(),
      });
      setDialogError(result.summary);
    },
  });

  const confirmMutation = useMutation({
    mutationFn: ({ requestId, values }: { readonly requestId: string; readonly values: ConfirmEmailChangeValues }) =>
      accountClient.confirmEmailChange({
        requestId,
        newEmailCode: values.newCode,
        oldEmailCode: values.oldCode ? values.oldCode : undefined,
      }),
    onMutate() {
      setDialogError(null);
    },
    onSuccess() {
      confirmForm.reset({ newCode: '', oldCode: '' });
      setDialogError(null);
      setActiveChange(null);
      setDialogOpen(false);
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.pendingEmailChange });
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.me });
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.sessionsRoot });
      toast.success(m.common_saved());
    },
    onError(error) {
      const result = applyFormError(error, {
        fields: ['newCode', 'oldCode'] as const,
        aliases: {
          new_email_code: 'newCode',
          old_email_code: 'oldCode',
          code: 'newCode',
        },
        setError: confirmForm.setError,
        fieldLabels: {
          new_email_code: m.account_newEmailCode(),
          old_email_code: m.account_oldEmailCode(),
        },
        fallback: m.common_unknownError(),
      });
      setDialogError(result.summary);
    },
  });

  const abortMutation = useMutation({
    mutationFn: async (_opts: { readonly inDialog: boolean }) => {
      await accountClient.abortPendingEmailChange({});
    },
    onMutate({ inDialog }) {
      if (inDialog) {
        setDialogError(null);
      }
    },
    onSuccess() {
      confirmForm.reset({ newCode: '', oldCode: '' });
      setDialogError(null);
      setActiveChange(null);
      setDialogOpen(false);
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.pendingEmailChange });
      toast.success(m.common_saved());
    },
    onError(error, { inDialog }) {
      const message = formatError(error, m.common_unknownError());
      if (inDialog) {
        setDialogError(message);
        return;
      }
      toast.error(message);
    },
  });

  const pending = pendingQuery.data?.pending;
  const serverPending: ActiveEmailChange | null = pending?.requestId
    ? {
        requestId: pending.requestId,
        newEmail: pending.newEmail,
        requiresOldEmailConfirm: pending.requiresOldEmailConfirm,
      }
    : null;
  const stepTwoTarget = activeChange ?? serverPending;

  const dialogBusy = beginMutation.isPending || confirmMutation.isPending || abortMutation.isPending;

  function openChangeDialog() {
    beginForm.reset({ newEmail: '' });
    confirmForm.reset({ newCode: '', oldCode: '' });
    setDialogError(null);
    setActiveChange(serverPending);
    setDialogOpen(true);
  }

  function handleDialogOpenChange(nextOpen: boolean) {
    if (!nextOpen && dialogBusy) {
      return;
    }
    setDialogOpen(nextOpen);
    if (!nextOpen) {
      setDialogError(null);
      setActiveChange(null);
    }
  }

  function handleBeginSubmit(values: BeginEmailChangeValues) {
    const normalizedCurrent = (currentEmail ?? '').trim().toLowerCase();
    if (normalizedCurrent !== '' && values.newEmail.toLowerCase() === normalizedCurrent) {
      beginForm.setError('newEmail', { message: m.account_emailSameError() });
      return;
    }
    beginMutation.mutate(values);
  }

  const dialogTitle = stepTwoTarget ? m.account_confirmEmailChange() : m.account_beginEmailChange();
  const dialogDescription = stepTwoTarget
    ? stepTwoTarget.requiresOldEmailConfirm
      ? m.account_emailChangeStep2DualDesc()
      : m.account_emailChangeStep2Desc()
    : m.account_emailChangeStep1Desc();

  const initialQueryError = pendingQuery.isError && !pendingQuery.data;
  const staleRefreshError = pendingQuery.isError && Boolean(pendingQuery.data);

  return (
    <>
      <SettingsSection title={m.account_emailChangeSection()}>
        {staleRefreshError && (
          <div className="px-3.5 pt-3">
            <InlineRefreshErrorBanner
              error={pendingQuery.error}
              onRetry={() => void pendingQuery.refetch()}
              retrying={pendingQuery.isFetching}
            />
          </div>
        )}
        <SettingsRow
          leading={<Mail size={16} className="text-ink-2" aria-hidden="true" />}
          label={
            <span title={currentEmail} className="block truncate select-text">
              {currentEmail || '—'}
            </span>
          }
          description={serverPending ? `${m.account_pendingEmailNotice()} ${serverPending.newEmail}` : undefined}
        >
          {pendingQuery.isPending ? (
            <Skeleton className="h-7 w-24" />
          ) : initialQueryError ? null : serverPending ? (
            <div className="flex items-center gap-1.5">
              <Button
                variant="dangerGhost"
                size="sm"
                data-sentry-unmask=""
                loading={abortMutation.isPending}
                disabled={dialogBusy}
                onClick={() => abortMutation.mutate({ inDialog: false })}
              >
                {m.account_abortEmailChange()}
              </Button>
              <Button
                variant="secondary"
                size="sm"
                data-sentry-unmask=""
                disabled={dialogBusy}
                onClick={openChangeDialog}
              >
                {m.account_emailChangeContinue()}
              </Button>
            </div>
          ) : (
            <Button
              variant="secondary"
              size="sm"
              data-sentry-unmask=""
              disabled={dialogBusy}
              onClick={openChangeDialog}
            >
              {m.account_beginEmailChange()}
            </Button>
          )}
        </SettingsRow>
        {initialQueryError && (
          <>
            <div aria-hidden="true" className="mx-3.5 h-px bg-line" />
            <QueryErrorState
              compact
              error={pendingQuery.error}
              onRetry={() => void pendingQuery.refetch()}
              retrying={pendingQuery.isFetching}
            />
          </>
        )}
      </SettingsSection>

      <Dialog
        open={dialogOpen}
        onOpenChange={handleDialogOpenChange}
        title={<span data-sentry-unmask="">{dialogTitle}</span>}
        description={<span data-sentry-unmask="">{dialogDescription}</span>}
        closeLabel={m.common_close()}
        loading={dialogBusy}
      >
        {stepTwoTarget ? (
          <form
            data-sentry-block=""
            className="flex flex-col gap-4"
            noValidate
            onSubmit={(event) =>
              void confirmForm.handleSubmit((values) => {
                if (stepTwoTarget.requiresOldEmailConfirm && values.oldCode.length < 6) {
                  confirmForm.setError('oldCode', { message: m.account_oldEmailCode() });
                  return;
                }
                confirmMutation.mutate({ requestId: stepTwoTarget.requestId, values });
              })(event)
            }
          >
            {dialogError && <CalloutBanner tone="danger">{dialogError}</CalloutBanner>}
            <CalloutBanner tone="info">
              {m.account_pendingEmailNotice()} {stepTwoTarget.newEmail}
            </CalloutBanner>

            <FieldStack label={m.account_newEmailCode()} error={confirmForm.formState.errors.newCode?.message}>
              <div className="flex justify-center pt-0.5">
                <Controller
                  control={confirmForm.control}
                  name="newCode"
                  render={({ field }) => (
                    <InputOTP
                      maxLength={6}
                      separatorAfter={3}
                      value={field.value}
                      onValueChange={field.onChange}
                      aria-label={m.account_newEmailCode()}
                      aria-invalid={Boolean(confirmForm.formState.errors.newCode)}
                      disabled={dialogBusy}
                    />
                  )}
                />
              </div>
            </FieldStack>

            {stepTwoTarget.requiresOldEmailConfirm && (
              <FieldStack label={m.account_oldEmailCode()} error={confirmForm.formState.errors.oldCode?.message}>
                <div className="flex justify-center pt-0.5">
                  <Controller
                    control={confirmForm.control}
                    name="oldCode"
                    render={({ field }) => (
                      <InputOTP
                        maxLength={6}
                        separatorAfter={3}
                        value={field.value}
                        onValueChange={field.onChange}
                        aria-label={m.account_oldEmailCode()}
                        aria-invalid={Boolean(confirmForm.formState.errors.oldCode)}
                        disabled={dialogBusy}
                      />
                    )}
                  />
                </div>
              </FieldStack>
            )}

            <div className="flex items-center justify-between gap-2 pt-1">
              <Button
                type="button"
                variant="dangerGhost"
                size="sm"
                loading={abortMutation.isPending}
                disabled={confirmMutation.isPending}
                onClick={() => abortMutation.mutate({ inDialog: true })}
              >
                {m.account_abortEmailChange()}
              </Button>
              <Button
                type="submit"
                variant="primary"
                size="sm"
                loading={confirmMutation.isPending}
                disabled={
                  abortMutation.isPending ||
                  watchedNewCode.trim().length < 6 ||
                  (stepTwoTarget.requiresOldEmailConfirm && watchedOldCode.trim().length < 6)
                }
              >
                {m.account_confirmEmailChange()}
              </Button>
            </div>
          </form>
        ) : (
          <form
            className="flex flex-col gap-3.5"
            noValidate
            onSubmit={(event) => void beginForm.handleSubmit(handleBeginSubmit)(event)}
          >
            {dialogError && (
              <CalloutBanner tone="danger">
                <span data-sentry-unmask="">{dialogError}</span>
              </CalloutBanner>
            )}
            <div className="flex items-center justify-between gap-3 rounded-[var(--radius-control)] border border-line bg-inset px-3 py-2 text-[13px]">
              <span data-sentry-unmask="" className="shrink-0 text-ink-3">
                {m.account_currentEmail()}
              </span>
              <span title={currentEmail} className="min-w-0 truncate font-medium text-ink select-text">
                {currentEmail || '—'}
              </span>
            </div>

            <FieldStack
              label={<span data-sentry-unmask="">{m.account_newEmail()}</span>}
              htmlFor={newEmailId}
              error={beginForm.formState.errors.newEmail?.message}
            >
              <Input
                id={newEmailId}
                type="email"
                autoComplete="email"
                autoFocus
                placeholder={m.auth_emailPlaceholder()}
                aria-label={m.account_newEmail()}
                aria-invalid={Boolean(beginForm.formState.errors.newEmail)}
                disabled={beginMutation.isPending}
                {...beginForm.register('newEmail')}
              />
            </FieldStack>

            <div className="flex justify-end gap-2 pt-1">
              <Button
                type="button"
                variant="secondary"
                size="sm"
                data-sentry-unmask=""
                disabled={beginMutation.isPending}
                onClick={() => handleDialogOpenChange(false)}
              >
                {m.common_cancel()}
              </Button>
              <Button
                type="submit"
                variant="primary"
                size="sm"
                data-sentry-unmask=""
                loading={beginMutation.isPending}
                disabled={!watchedNewEmail.trim()}
              >
                {m.account_emailChangeSendCode()}
              </Button>
            </div>
          </form>
        )}
      </Dialog>
    </>
  );
}
