import { zodResolver } from '@hookform/resolvers/zod';
import { Badge, Button, CalloutBanner, FieldStack, Input, Select, Spinner } from '@memoh/ui';
import { useMutation, useQuery } from '@tanstack/react-query';
import { useLocation } from '@tanstack/react-router';
import { Terminal } from 'lucide-react';
import { useId, useMemo, useState } from 'react';
import { useForm, useWatch } from 'react-hook-form';
import { toast } from 'sonner';
import { z } from 'zod';
import { authClient } from '#shared/api/clients';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { isTransientLoadError } from '#shared/api/errors';
import { useScopeLabels } from '#shared/api/scopeContext';
import { isMultiTenantDeployment } from '#shared/auth/capabilities';
import { useMyTenantsQuery, useSiteMetaQuery } from '#shared/auth/useAuth';
import { useLocale, useMessages } from '#shared/i18n';
import { formatDateTime } from '#shared/lib/format';
import { QueryErrorState } from '#shared/ui/QueryErrorState';
import { AuthFullscreenLayout } from './AuthFullscreenLayout';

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
  const [overrideTenantId, setOverrideTenantId] = useState('');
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
  const tenantsQuery = useMyTenantsQuery();
  const multiTenant = isMultiTenantDeployment(siteMetaQuery.data?.capabilities);
  const tenants = tenantsQuery.data?.items ?? [];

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
        scopedTenantId: overrideTenantId || inspectQuery.data?.scopedTenantId || '',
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
    <AuthFullscreenLayout
      title={m.auth_deviceTitle()}
      subtitle={m.auth_deviceSubtitle()}
      maxWidthClassName="max-w-[440px]"
    >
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
          className="flex flex-1 flex-col gap-3.5 md:flex-none"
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
          <div className="flex flex-col gap-2 max-md:mt-auto max-md:pt-6">
            <Button
              type="submit"
              variant="primary"
              size="lg"
              data-sentry-unmask=""
              className="w-full"
              disabled={!watchedCode.trim()}
            >
              {m.auth_deviceLookup()}
            </Button>
          </div>
        </form>
      ) : inspectQuery.isPending ? (
        <div className="flex items-center justify-center gap-2 py-8 text-[13.5px] text-ink-3">
          <Spinner />
          <span data-sentry-unmask="">{m.common_loading()}</span>
        </div>
      ) : inspectQuery.isError || !details ? (
        <div className="flex flex-1 flex-col gap-3 md:flex-none">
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
          <div className="flex flex-col gap-2 max-md:mt-auto max-md:pt-6">
            <Button
              variant="secondary"
              size="lg"
              data-sentry-unmask=""
              className="w-full"
              onClick={() => setActiveCode('')}
            >
              {m.common_back()}
            </Button>
          </div>
        </div>
      ) : (
        <div className="flex flex-1 flex-col gap-4 md:flex-none">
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

          {multiTenant && !details.scopedTenantId && tenants.length > 0 && (
            <FieldStack label={<span data-sentry-unmask="">{m.auth_deviceScopedTenant()}</span>}>
              <Select
                variant="field"
                aria-label={m.auth_deviceScopedTenant()}
                value={overrideTenantId}
                disabled={approveMutation.isPending || denyMutation.isPending}
                onValueChange={setOverrideTenantId}
                options={[
                  { value: '', label: m.auth_deviceAllTenants() },
                  ...tenants
                    .filter((entry) => Boolean(entry.tenant?.id))
                    .map((entry) => ({
                      value: entry.tenant?.id ?? '',
                      label: entry.tenant?.displayName || entry.tenant?.slug || entry.tenant?.id || '',
                    })),
                ]}
              />
            </FieldStack>
          )}

          <div className="flex flex-col gap-2 max-md:mt-auto max-md:pt-6">
            <Button
              variant="primary"
              size="lg"
              data-sentry-unmask=""
              className="w-full"
              loading={approveMutation.isPending}
              disabled={denyMutation.isPending}
              onClick={() => approveMutation.mutate()}
            >
              {m.auth_deviceApprove()}
            </Button>
            <Button
              variant="secondary"
              size="lg"
              data-sentry-unmask=""
              className="w-full"
              loading={denyMutation.isPending}
              disabled={approveMutation.isPending}
              onClick={() => denyMutation.mutate()}
            >
              {m.auth_deviceDeny()}
            </Button>
          </div>
        </div>
      )}
    </AuthFullscreenLayout>
  );
}
