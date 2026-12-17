import { zodResolver } from '@hookform/resolvers/zod';
import { Badge, Button, CalloutBanner, FieldStack, Input, Select, Spinner, SurfaceCard } from '@memoh/ui';
import { useMutation, useQuery } from '@tanstack/react-query';
import { useLocation } from '@tanstack/react-router';
import { Terminal } from 'lucide-react';
import { useId, useMemo, useState } from 'react';
import { useForm, useWatch } from 'react-hook-form';
import { toast } from 'sonner';
import { z } from 'zod';
import memohLogoUrl from '#assets/memoh-logo.svg';
import { authClient } from '#shared/api/clients';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { isTransientLoadError } from '#shared/api/errors';
import { useScopeLabels } from '#shared/api/scopeContext';
import { isMultiTenantDeployment } from '#shared/auth/capabilities';
import { useMyTeamsQuery, useSiteMetaQuery } from '#shared/auth/useAuth';
import { useLocale, useMessages } from '#shared/i18n';
import { formatDateTime } from '#shared/lib/format';
import { QueryErrorState } from '#shared/ui/QueryErrorState';

function createDeviceCodeSchema(requiredMessage: string) {
  return z.object({
    code: z.string().trim().min(1, requiredMessage),
  });
}

type DeviceCodeFormValues = z.infer<ReturnType<typeof createDeviceCodeSchema>>;

/**
 * RFC 8628 customer CLI device authorization consent page (/device).
 */
export function DevicePage() {
  const m = useMessages();
  const { locale } = useLocale();
  const { formatError } = usePortalErrorFormatter();
  const { lookupScope } = useScopeLabels();
  const location = useLocation();
  const codeFieldId = useId();
  const searchParams = new URLSearchParams(location.searchStr);
  const initialCode = (searchParams.get('user_code') ?? searchParams.get('code') ?? '').trim().toUpperCase();

  const [activeCode, setActiveCode] = useState(initialCode);
  const [overrideTeamId, setOverrideTeamId] = useState('');
  const [completedState, setCompletedState] = useState<'approved' | 'denied' | null>(null);

  const requiredMessage = m.error_violation_required();
  const deviceCodeSchema = useMemo(() => createDeviceCodeSchema(requiredMessage), [requiredMessage]);

  const {
    control,
    register,
    handleSubmit,
    formState: { errors },
  } = useForm<DeviceCodeFormValues>({
    resolver: zodResolver(deviceCodeSchema),
    defaultValues: { code: initialCode },
  });

  const watchedCode = useWatch({ control, name: 'code' }) ?? '';

  const siteMetaQuery = useSiteMetaQuery();
  const teamsQuery = useMyTeamsQuery();
  const multiTenant = isMultiTenantDeployment(siteMetaQuery.data?.capabilities);
  const teams = teamsQuery.data?.items ?? [];

  const inspectQuery = useQuery({
    queryKey: ['auth', 'device', 'inspect', activeCode],
    queryFn: () => authClient.inspectDeviceAuthorization({ userCode: activeCode }),
    enabled: Boolean(activeCode) && completedState === null,
    retry: false,
  });

  const approveMutation = useMutation({
    mutationFn: () =>
      authClient.approveDeviceAuthorization({
        userCode: activeCode,
        scopedTeamId: overrideTeamId || inspectQuery.data?.scopedTeamId || '',
      }),
    onSuccess() {
      setCompletedState('approved');
      toast.success(m.auth_deviceApproved());
    },
    onError(error) {
      toast.error(formatError(error, m.common_unknownError()));
    },
  });

  const denyMutation = useMutation({
    mutationFn: () => authClient.denyDeviceAuthorization({ userCode: activeCode }),
    onSuccess() {
      setCompletedState('denied');
      toast.success(m.auth_deviceDenied());
    },
    onError(error) {
      toast.error(formatError(error, m.common_unknownError()));
    },
  });

  function onSubmitLookup(values: DeviceCodeFormValues) {
    setCompletedState(null);
    setActiveCode(values.code.toUpperCase());
  }

  const details = inspectQuery.data;

  return (
    <main className="relative flex min-h-dvh w-full flex-col items-center justify-center overflow-y-auto bg-page px-4 py-10 text-ink">
      <SurfaceCard className="relative z-10 w-full max-w-[440px] rounded-[var(--radius-card)] p-6">
        <div className="mb-6 flex items-start gap-3">
          <img
            src={memohLogoUrl}
            alt=""
            aria-hidden="true"
            data-sentry-unblock=""
            className="mt-0.5 size-9 shrink-0 select-none"
          />
          <div className="flex flex-col gap-1">
            <h1 data-sentry-unmask="" className="text-[19px] leading-tight font-medium tracking-[-0.02em] text-ink">
              {m.auth_deviceTitle()}
            </h1>
            <p data-sentry-unmask="" className="text-[13px] leading-relaxed text-ink-3">
              {m.auth_deviceSubtitle()}
            </p>
          </div>
        </div>

        {completedState === 'approved' ? (
          <CalloutBanner tone="ok">
            <span data-sentry-unmask="">{m.auth_deviceApproved()}</span>
          </CalloutBanner>
        ) : completedState === 'denied' ? (
          <CalloutBanner tone="warning">
            <span data-sentry-unmask="">{m.auth_deviceDenied()}</span>
          </CalloutBanner>
        ) : !activeCode ? (
          <form
            className="flex flex-col gap-3.5"
            noValidate
            onSubmit={(event) => void handleSubmit(onSubmitLookup)(event)}
          >
            <FieldStack
              label={<span data-sentry-unmask="">{m.auth_deviceCodeLabel()}</span>}
              htmlFor={codeFieldId}
              error={errors.code?.message}
            >
              <Input
                id={codeFieldId}
                type="text"
                autoFocus
                autoCapitalize="characters"
                autoCorrect="off"
                spellCheck={false}
                enterKeyHint="go"
                placeholder={m.auth_deviceCodePlaceholder()}
                aria-invalid={Boolean(errors.code)}
                className="text-center font-mono tracking-widest uppercase"
                {...register('code')}
              />
            </FieldStack>
            <Button
              type="submit"
              variant="primary"
              data-sentry-unmask=""
              className="w-full"
              disabled={!watchedCode.trim()}
            >
              {m.auth_deviceLookup()}
            </Button>
          </form>
        ) : inspectQuery.isPending ? (
          <div className="flex items-center justify-center gap-2 py-8 text-[13.5px] text-ink-3">
            <Spinner />
            <span data-sentry-unmask="">{m.common_loading()}</span>
          </div>
        ) : inspectQuery.isError || !details ? (
          <div className="flex flex-col gap-3">
            {inspectQuery.isError ? (
              <QueryErrorState
                error={inspectQuery.error}
                fallback={m.common_unknownError()}
                onRetry={isTransientLoadError(inspectQuery.error) ? () => void inspectQuery.refetch() : undefined}
                retrying={inspectQuery.isFetching}
              />
            ) : (
              <CalloutBanner tone="danger">
                <span data-sentry-unmask="">{m.common_unknownError()}</span>
              </CalloutBanner>
            )}
            <Button variant="secondary" data-sentry-unmask="" className="w-full" onClick={() => setActiveCode('')}>
              {m.common_back()}
            </Button>
          </div>
        ) : (
          <div className="flex flex-col gap-4">
            <div className="flex flex-col gap-2.5 rounded-[var(--radius-control)] border border-line bg-inset p-3.5 text-[13px]">
              <div className="flex items-center justify-between gap-2">
                <span data-sentry-unmask="" className="inline-flex items-center gap-1.5 text-ink-3">
                  <Terminal size={14} aria-hidden="true" />
                  {m.auth_deviceClientName()}
                </span>
                <span className="font-medium text-ink">{details.clientName}</span>
              </div>

              <div className="flex flex-col gap-1.5">
                <span data-sentry-unmask="" className="text-ink-3">
                  {m.auth_deviceRequestedScopes()}
                </span>
                <div className="flex flex-wrap gap-1.5">
                  {details.requestedScopes.map((scope) => {
                    const label = lookupScope(scope);
                    return (
                      <Badge
                        key={scope}
                        tone="neutral"
                        title={scope}
                        data-sentry-unmask={label ? '' : undefined}
                        className={label ? undefined : 'font-mono'}
                      >
                        {label ?? scope}
                      </Badge>
                    );
                  })}
                </div>
              </div>

              <div className="flex items-center justify-between gap-2 text-[12.5px]">
                <span data-sentry-unmask="" className="text-ink-3">
                  {m.auth_deviceExpiresAt()}
                </span>
                <span className="text-ink-2">{formatDateTime(details.expiresAt, locale)}</span>
              </div>
            </div>

            {multiTenant && !details.scopedTeamId && teams.length > 0 && (
              <FieldStack label={<span data-sentry-unmask="">{m.auth_deviceScopedTeam()}</span>}>
                <Select
                  value={overrideTeamId}
                  disabled={approveMutation.isPending || denyMutation.isPending}
                  onChange={(event) => setOverrideTeamId(event.target.value)}
                  options={[
                    { value: '', label: m.auth_deviceAllTeams() },
                    ...teams
                      .filter((entry) => Boolean(entry.team?.id))
                      .map((entry) => ({
                        value: entry.team?.id ?? '',
                        label: entry.team?.displayName || entry.team?.slug || entry.team?.id || '',
                      })),
                  ]}
                />
              </FieldStack>
            )}

            <div className="flex items-center gap-2.5">
              <Button
                variant="primary"
                data-sentry-unmask=""
                className="flex-1"
                loading={approveMutation.isPending}
                disabled={denyMutation.isPending}
                onClick={() => approveMutation.mutate()}
              >
                {m.auth_deviceApprove()}
              </Button>
              <Button
                variant="secondary"
                data-sentry-unmask=""
                loading={denyMutation.isPending}
                disabled={approveMutation.isPending}
                onClick={() => denyMutation.mutate()}
              >
                {m.auth_deviceDeny()}
              </Button>
            </div>
          </div>
        )}
      </SurfaceCard>
    </main>
  );
}
