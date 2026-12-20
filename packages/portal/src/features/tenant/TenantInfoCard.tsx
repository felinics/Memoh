import { zodResolver } from '@hookform/resolvers/zod';
import type { Tenant } from '@memoh/api-sdk';
import {
  Avatar,
  Badge,
  Button,
  FieldError,
  InlineCopyText,
  Input,
  SectionAction,
  SettingsRow,
  SettingsSection,
  Skeleton,
} from '@memoh/ui';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { Plus } from 'lucide-react';
import { useMemo, useState } from 'react';
import { useForm, useWatch } from 'react-hook-form';
import { toast } from 'sonner';
import { z } from 'zod';
import { tenantClient } from '#shared/api/clients';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { isTenantSlugTakenError } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { CreateTenantDialog } from '#shared/auth/CreateTenantDialog';
import { formatTenantRoleLabel } from '#shared/auth/labels';
import { useMessages } from '#shared/i18n';
import { useActiveTenantId } from '#shared/session/tenantStore';
import { QueryErrorState } from '#shared/ui/QueryErrorState';

const TENANT_SLUG_RE = /^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])$/;

function createUpdateTenantSchema(messages: {
  readonly required: string;
  readonly maxLength: string;
  readonly slugFormatError: string;
}) {
  return z.object({
    displayName: z.string().trim().min(1, messages.required).max(120, messages.maxLength),
    slug: z.string().trim().toLowerCase().regex(TENANT_SLUG_RE, messages.slugFormatError),
  });
}

type UpdateTenantFormValues = z.infer<ReturnType<typeof createUpdateTenantSchema>>;

export interface TenantInfoCardProps {
  readonly tenant: Tenant | undefined;
  readonly myRole: string;
  readonly canManageTenant: boolean;
  readonly multiTenant: boolean;
  readonly loading?: boolean;
  readonly error?: unknown;
  readonly retrying?: boolean;
  readonly onRetry?: () => void;
  /** Optional external handler when CreateTenantDialog is controlled at the parent section level. */
  readonly onOpenCreateTenant?: () => void;
}

export function TenantInfoCard({
  tenant,
  myRole,
  canManageTenant,
  multiTenant,
  loading = false,
  error = null,
  retrying = false,
  onRetry,
  onOpenCreateTenant,
}: TenantInfoCardProps) {
  const m = useMessages();
  const { applyFormError } = usePortalErrorFormatter();
  const queryClient = useQueryClient();
  const activeTenantId = useActiveTenantId();

  const [createTenantOpen, setCreateTenantOpen] = useState(false);

  const requiredError = m.error_violation_required();
  const maxLengthError = m.error_violation_max_length_max({ max: '120' });
  const slugFormatError = m.tenant_slugFormatError();
  const updateTenantSchema = useMemo(
    () => createUpdateTenantSchema({ required: requiredError, maxLength: maxLengthError, slugFormatError }),
    [requiredError, maxLengthError, slugFormatError],
  );

  const updateForm = useForm<UpdateTenantFormValues>({
    resolver: zodResolver(updateTenantSchema),
    defaultValues: {
      displayName: tenant?.displayName ?? '',
      slug: tenant?.slug ?? '',
    },
  });

  const watchedTenantName = useWatch({ control: updateForm.control, name: 'displayName' }) ?? '';
  const watchedTenantSlug = useWatch({ control: updateForm.control, name: 'slug' }) ?? '';

  const trimmedTenantName = watchedTenantName.trim();
  const normalizedTenantSlug = watchedTenantSlug.trim().toLowerCase();
  const hasChanges =
    Boolean(tenant) &&
    (trimmedTenantName !== (tenant?.displayName ?? '') || normalizedTenantSlug !== (tenant?.slug ?? ''));

  const updateTenantMutation = useMutation({
    mutationFn: (values: UpdateTenantFormValues) => {
      const payload: { displayName?: string; slug?: string } = {};
      if (values.displayName !== (tenant?.displayName ?? '')) {
        payload.displayName = values.displayName;
      }
      if (values.slug !== (tenant?.slug ?? '')) {
        payload.slug = values.slug;
      }
      return tenantClient.updateTenant(payload);
    },
    onSuccess() {
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.currentTenant(activeTenantId) });
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.myTenants });
      toast.success(m.common_saved());
    },
    onError(mutationError) {
      if (isTenantSlugTakenError(mutationError)) {
        updateForm.setError('slug', { message: m.tenant_slugTakenError() });
        return;
      }
      const result = applyFormError(mutationError, {
        fields: ['displayName', 'slug'] as const,
        aliases: { display_name: 'displayName' },
        setError: updateForm.setError,
        fieldLabels: { display_name: m.tenant_name(), slug: m.tenant_slug() },
        fallback: m.common_unknownError(),
      });
      if (result.summary) {
        toast.error(result.summary);
      }
    },
  });

  const tenantLabel = (tenant?.displayName || tenant?.slug || '').trim();
  const createTenantAction = multiTenant ? (
    <SectionAction
      data-sentry-unmask=""
      onClick={() => {
        if (onOpenCreateTenant) {
          onOpenCreateTenant();
        } else {
          setCreateTenantOpen(true);
        }
      }}
    >
      <Plus size={13} />
      {m.tenant_createTenant()}
    </SectionAction>
  ) : undefined;

  return (
    <>
      {loading ? (
        <SettingsSection title={m.tenant_infoSection()} action={createTenantAction}>
          <SettingsRow className="py-3">
            <div className="flex w-full items-center justify-between gap-3">
              <div className="flex items-center gap-3.5">
                <Skeleton className="size-9 rounded-[var(--radius-control)]" />
                <div className="space-y-1.5">
                  <Skeleton className="h-4 w-36" />
                  <Skeleton className="h-3 w-28" />
                </div>
              </div>
              <Skeleton className="h-5 w-16 rounded-full" />
            </div>
          </SettingsRow>
          <SettingsRow>
            <div className="flex w-full items-center justify-between py-1">
              <Skeleton className="h-4 w-24" />
              <Skeleton className="h-9 w-56" />
            </div>
          </SettingsRow>
          <SettingsRow>
            <div className="flex w-full items-center justify-between py-1">
              <Skeleton className="h-4 w-16" />
              <Skeleton className="h-9 w-56" />
            </div>
          </SettingsRow>
          <SettingsRow>
            <div className="flex w-full items-center justify-between py-1">
              <Skeleton className="h-4 w-20" />
              <Skeleton className="h-4 w-44" />
            </div>
          </SettingsRow>
        </SettingsSection>
      ) : error ? (
        <SettingsSection title={m.tenant_infoSection()} action={createTenantAction}>
          <QueryErrorState compact error={error} onRetry={onRetry} retrying={retrying} />
        </SettingsSection>
      ) : (
        <form
          noValidate
          onSubmit={(event) =>
            void updateForm.handleSubmit((values) => {
              if (values.displayName === (tenant?.displayName ?? '') && values.slug === (tenant?.slug ?? '')) {
                return;
              }
              updateTenantMutation.mutate(values);
            })(event)
          }
        >
          <SettingsSection
            title={m.tenant_infoSection()}
            action={createTenantAction}
            footer={
              canManageTenant ? (
                <Button
                  type="submit"
                  variant="primary"
                  size="sm"
                  data-sentry-unmask=""
                  loading={updateTenantMutation.isPending}
                  disabled={!hasChanges || !trimmedTenantName || !normalizedTenantSlug}
                >
                  {m.common_save()}
                </Button>
              ) : undefined
            }
          >
            <SettingsRow className="py-3">
              <div className="flex min-w-0 flex-1 items-center justify-between gap-3">
                <div className="flex min-w-0 items-center gap-3.5">
                  <Avatar shape="square" size="md" name={tenantLabel || undefined} />
                  <div className="min-w-0">
                    <div className="truncate text-[14.5px] font-medium text-ink">{tenantLabel || '—'}</div>
                    <div className="mt-0.5 truncate font-mono text-[12px] text-ink-3">
                      {tenant?.slug ? `@${tenant.slug}` : '—'}
                    </div>
                  </div>
                </div>
                <Badge tone="accent">{myRole ? formatTenantRoleLabel(myRole, m) : '—'}</Badge>
              </div>
            </SettingsRow>
            <SettingsRow label={<span data-sentry-unmask="">{m.tenant_name()}</span>} stack="sm">
              <div className="w-full sm:w-64">
                <Input
                  aria-label={m.tenant_name()}
                  disabled={!canManageTenant || updateTenantMutation.isPending}
                  aria-invalid={Boolean(updateForm.formState.errors.displayName)}
                  {...updateForm.register('displayName')}
                />
                <FieldError message={updateForm.formState.errors.displayName?.message} />
              </div>
            </SettingsRow>
            <SettingsRow label={<span data-sentry-unmask="">{m.tenant_slug()}</span>} stack="sm">
              <div className="w-full sm:w-64">
                <Input
                  aria-label={m.tenant_slug()}
                  className="font-mono text-[13px]"
                  autoCapitalize="none"
                  autoCorrect="off"
                  spellCheck={false}
                  placeholder={m.tenant_slugPlaceholder()}
                  disabled={!canManageTenant || updateTenantMutation.isPending}
                  aria-invalid={Boolean(updateForm.formState.errors.slug)}
                  {...updateForm.register('slug')}
                />
                <FieldError message={updateForm.formState.errors.slug?.message} />
              </div>
            </SettingsRow>
            {tenant?.id && (
              <SettingsRow label={<span data-sentry-unmask="">{m.tenant_id()}</span>}>
                <InlineCopyText
                  value={tenant.id}
                  copyLabel={m.common_copy()}
                  copiedLabel={m.common_copied()}
                  onCopyResult={(ok) => {
                    if (ok) toast.success(m.common_copied());
                  }}
                  className="max-w-[16rem] text-[12.5px] max-md:max-w-[12rem]"
                >
                  {tenant.id}
                </InlineCopyText>
              </SettingsRow>
            )}
          </SettingsSection>
        </form>
      )}

      {multiTenant && !onOpenCreateTenant && (
        <CreateTenantDialog open={createTenantOpen} onOpenChange={setCreateTenantOpen} />
      )}
    </>
  );
}
