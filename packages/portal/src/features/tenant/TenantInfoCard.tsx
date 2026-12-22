import type { GetCurrentTenantResponse, ListMyTenantsResponse, SiteCapabilities, Tenant } from '@memoh/api-sdk';
import {
  Badge,
  Button,
  FieldError,
  IconButton,
  InlineEditField,
  SectionAction,
  SettingsRow,
  SettingsSection,
  Skeleton,
} from '@memoh/ui';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { Pencil, Plus } from 'lucide-react';
import { useRef, useState } from 'react';
import { toast } from 'sonner';
import { tenantClient } from '#shared/api/clients';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { isTenantSlugTakenError } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { TENANT_ID_HEADER } from '#shared/api/transport';
import { CreateTenantDialog } from '#shared/auth/CreateTenantDialog';
import { FEATURE_IAM_AVATAR_UPLOAD, hasSiteFeature } from '#shared/auth/capabilities';
import { formatTenantRoleLabel } from '#shared/auth/labels';
import { useMessages } from '#shared/i18n';
import { getActiveTenantId, useActiveTenantId } from '#shared/session/tenantStore';
import { AvatarEditor, type AvatarUploadPayload } from '#shared/ui/AvatarEditor';
import { QueryErrorState } from '#shared/ui/QueryErrorState';

const MAX_DISPLAY_NAME_LENGTH = 120;
const TENANT_SLUG_RE = /^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])$/;
const EDIT_TRIGGER_CLASS =
  'shrink-0 opacity-0 transition-opacity group-hover/row:opacity-100 focus-visible:opacity-100 [@media(hover:none)]:opacity-100 max-md:size-9';

export interface TenantInfoCardProps {
  readonly tenant: Tenant | undefined;
  readonly capabilities?: SiteCapabilities;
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
  capabilities,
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
  const { applyFormError, formatError } = usePortalErrorFormatter();
  const queryClient = useQueryClient();
  const activeTenantId = useActiveTenantId();

  const [createTenantOpen, setCreateTenantOpen] = useState(false);

  const [editingName, setEditingName] = useState(false);
  const [nameError, setNameError] = useState<string | null>(null);
  const nameSavingRef = useRef(false);

  const [editingSlug, setEditingSlug] = useState(false);
  const [slugError, setSlugError] = useState<string | null>(null);
  const slugSavingRef = useRef(false);

  const currentDisplayName = tenant?.displayName ?? '';
  const currentSlug = tenant?.slug ?? '';

  const updateNameMutation = useMutation({
    mutationFn: (input: { readonly nextName: string }) => tenantClient.updateTenant({ displayName: input.nextName }),
    onSuccess() {
      setNameError(null);
      setEditingName(false);
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.currentTenant(activeTenantId) });
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.myTenants });
      toast.success(m.common_saved());
    },
    onError(mutationError) {
      let fieldMessage: string | null = null;
      const result = applyFormError(mutationError, {
        fields: ['displayName'] as const,
        aliases: { display_name: 'displayName' },
        setError(_field, err) {
          fieldMessage = err.message ?? null;
        },
        fieldLabels: {
          display_name: m.tenant_name(),
        },
        fallback: m.common_unknownError(),
      });
      setNameError(fieldMessage ?? result.summary ?? m.common_unknownError());
    },
    onSettled() {
      nameSavingRef.current = false;
    },
  });

  const updateSlugMutation = useMutation({
    mutationFn: (input: { readonly nextSlug: string }) => tenantClient.updateTenant({ slug: input.nextSlug }),
    onSuccess() {
      setSlugError(null);
      setEditingSlug(false);
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.currentTenant(activeTenantId) });
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.myTenants });
      toast.success(m.common_saved());
    },
    onError(mutationError) {
      if (isTenantSlugTakenError(mutationError)) {
        setSlugError(m.tenant_slugTakenError());
        return;
      }
      let fieldMessage: string | null = null;
      const result = applyFormError(mutationError, {
        fields: ['slug'] as const,
        setError(_field, err) {
          fieldMessage = err.message ?? null;
        },
        fieldLabels: {
          slug: m.tenant_slug(),
        },
        fallback: m.common_unknownError(),
      });
      setSlugError(fieldMessage ?? result.summary ?? m.common_unknownError());
    },
    onSettled() {
      slugSavingRef.current = false;
    },
  });

  function applyTenantAvatarUpdate(updatedTenant: Tenant | undefined, targetTenantId: string) {
    const liveActiveTenantId = getActiveTenantId();
    if (!liveActiveTenantId) return;
    if (updatedTenant) {
      queryClient.setQueryData<GetCurrentTenantResponse>(portalQueryKeys.currentTenant(targetTenantId), (prev) =>
        prev ? { ...prev, tenant: updatedTenant } : prev,
      );
      queryClient.setQueryData<ListMyTenantsResponse>(portalQueryKeys.myTenants, (prev) =>
        prev
          ? {
              ...prev,
              items: prev.items.map((item) =>
                item.tenant?.id === targetTenantId ? { ...item, tenant: updatedTenant } : item,
              ),
            }
          : prev,
      );
    }
    void queryClient.invalidateQueries({ queryKey: portalQueryKeys.currentTenant(targetTenantId) });
    void queryClient.invalidateQueries({ queryKey: portalQueryKeys.myTenants });
    if (liveActiveTenantId === targetTenantId) {
      toast.success(m.common_saved());
    }
  }

  const uploadAvatarMutation = useMutation({
    mutationFn: ({
      payload,
      targetTenantId,
    }: {
      readonly payload: AvatarUploadPayload;
      readonly targetTenantId: string;
    }) =>
      tenantClient.uploadTenantAvatar(
        {
          imageData: payload.imageData,
          contentType: payload.contentType,
        },
        { headers: { [TENANT_ID_HEADER]: targetTenantId } },
      ),
    onSuccess(resp, variables) {
      applyTenantAvatarUpdate(resp?.tenant, variables.targetTenantId);
    },
    onError(mutationError, variables) {
      if (getActiveTenantId() !== variables.targetTenantId) return;
      toast.error(formatError(mutationError, m.common_unknownError()));
    },
  });

  const deleteAvatarMutation = useMutation({
    mutationFn: ({ targetTenantId }: { readonly targetTenantId: string }) =>
      tenantClient.deleteTenantAvatar({}, { headers: { [TENANT_ID_HEADER]: targetTenantId } }),
    onSuccess(resp, variables) {
      applyTenantAvatarUpdate(resp?.tenant, variables.targetTenantId);
    },
    onError(mutationError, variables) {
      if (getActiveTenantId() !== variables.targetTenantId) return;
      toast.error(formatError(mutationError, m.common_unknownError()));
    },
  });

  function openCreateTenant() {
    if (onOpenCreateTenant) {
      onOpenCreateTenant();
    } else {
      setCreateTenantOpen(true);
    }
  }

  function startEditingName() {
    if (!canManageTenant || updateNameMutation.isPending) return;
    setNameError(null);
    setEditingName(true);
  }

  function handleCommitName(rawValue: string) {
    if (nameSavingRef.current || updateNameMutation.isPending) return;
    const trimmed = rawValue.trim();
    if (trimmed.length === 0) {
      setNameError(m.error_violation_required());
      return;
    }
    if (trimmed.length > MAX_DISPLAY_NAME_LENGTH) {
      setNameError(m.error_violation_max_length_max({ max: String(MAX_DISPLAY_NAME_LENGTH) }));
      return;
    }
    if (trimmed === currentDisplayName.trim()) {
      setNameError(null);
      setEditingName(false);
      return;
    }
    nameSavingRef.current = true;
    setNameError(null);
    updateNameMutation.mutate({ nextName: trimmed });
  }

  function handleCancelName() {
    if (nameSavingRef.current || updateNameMutation.isPending) return;
    setNameError(null);
    setEditingName(false);
  }

  function startEditingSlug() {
    if (!multiTenant || !canManageTenant || updateSlugMutation.isPending) return;
    setSlugError(null);
    setEditingSlug(true);
  }

  function handleCommitSlug(rawValue: string) {
    if (slugSavingRef.current || updateSlugMutation.isPending) return;
    const normalized = rawValue.trim().toLowerCase();
    if (normalized === currentSlug.trim().toLowerCase()) {
      setSlugError(null);
      setEditingSlug(false);
      return;
    }
    if (!TENANT_SLUG_RE.test(normalized)) {
      setSlugError(m.tenant_slugFormatError());
      return;
    }
    slugSavingRef.current = true;
    setSlugError(null);
    updateSlugMutation.mutate({ nextSlug: normalized });
  }

  function handleCancelSlug() {
    if (slugSavingRef.current || updateSlugMutation.isPending) return;
    setSlugError(null);
    setEditingSlug(false);
  }

  const effectiveDisplayName = updateNameMutation.isPending
    ? updateNameMutation.variables.nextName
    : currentDisplayName;
  const effectiveSlug = updateSlugMutation.isPending ? updateSlugMutation.variables.nextSlug : currentSlug;
  const identityName = (effectiveDisplayName || effectiveSlug).trim();
  const isEditingName = canManageTenant && editingName;
  const isEditingSlug = multiTenant && canManageTenant && editingSlug;
  const canEditAvatar = Boolean(tenant) && canManageTenant && hasSiteFeature(capabilities, FEATURE_IAM_AVATAR_UPLOAD);
  const createTenantAction = multiTenant ? (
    <SectionAction data-sentry-unmask="" onClick={openCreateTenant}>
      <Plus size={13} aria-hidden="true" />
      {m.tenant_createTenant()}
    </SectionAction>
  ) : undefined;

  return (
    <>
      {loading ? (
        <SettingsSection>
          <SettingsRow summary>
            <div className="flex min-w-0 flex-1 items-center gap-4">
              <Skeleton className="size-14 shrink-0 rounded-xl" />
              <div className="min-w-0 flex-1 space-y-1.5">
                <Skeleton className="h-4 w-36" />
                {multiTenant && <Skeleton className="h-3 w-28" />}
              </div>
            </div>
          </SettingsRow>
        </SettingsSection>
      ) : error ? (
        <SettingsSection action={createTenantAction}>
          <QueryErrorState compact error={error} onRetry={onRetry} retrying={retrying} />
        </SettingsSection>
      ) : (
        <SettingsSection>
          <SettingsRow summary stack="sm">
            <div className="flex min-w-0 flex-1 items-center gap-4">
              <AvatarEditor
                shape="square"
                size="xl"
                src={tenant?.avatarUrl || null}
                name={identityName || undefined}
                editable={canEditAvatar}
                uploading={uploadAvatarMutation.isPending}
                deleting={deleteAvatarMutation.isPending}
                dialogTitle={m.tenant_avatarChange()}
                triggerLabel={m.tenant_avatarChange()}
                onUpload={(payload) => {
                  const targetTenantId = tenant?.id ?? activeTenantId;
                  if (!targetTenantId) return undefined;
                  return uploadAvatarMutation.mutateAsync({ payload, targetTenantId });
                }}
                onDelete={() => {
                  const targetTenantId = tenant?.id ?? activeTenantId;
                  if (!targetTenantId) return undefined;
                  return deleteAvatarMutation.mutateAsync({ targetTenantId });
                }}
              />
              <div className="min-w-0 flex-1">
                <div className="flex h-8 items-center gap-1.5">
                  {isEditingName ? (
                    <InlineEditField
                      defaultValue={currentDisplayName}
                      allowEmpty
                      maxLength={MAX_DISPLAY_NAME_LENGTH}
                      selectOnMount
                      pending={updateNameMutation.isPending}
                      confirmLabel={m.common_confirm()}
                      cancelLabel={m.common_cancel()}
                      aria-label={m.tenant_name()}
                      aria-invalid={Boolean(nameError)}
                      placeholder={m.tenant_name()}
                      onValueChange={() => {
                        if (nameError) setNameError(null);
                      }}
                      onCommit={handleCommitName}
                      onCancel={handleCancelName}
                    />
                  ) : (
                    <>
                      <span className="truncate text-[14.5px] font-medium text-ink">{identityName || '—'}</span>
                      {myRole && (
                        <Badge tone="neutral" className="shrink-0" data-sentry-unmask="">
                          {formatTenantRoleLabel(myRole, m)}
                        </Badge>
                      )}
                      {canManageTenant && (
                        <IconButton
                          label={m.tenant_editName()}
                          size="sm"
                          quiet
                          className={EDIT_TRIGGER_CLASS}
                          disabled={updateNameMutation.isPending}
                          onClick={startEditingName}
                        >
                          <Pencil size={13} strokeWidth={1.65} aria-hidden="true" />
                        </IconButton>
                      )}
                    </>
                  )}
                </div>
                <FieldError message={nameError ?? undefined} />
                {multiTenant && (
                  <>
                    <div className="flex min-h-7 items-center gap-1.5">
                      {isEditingSlug ? (
                        <InlineEditField
                          defaultValue={currentSlug}
                          allowEmpty
                          selectOnMount
                          pending={updateSlugMutation.isPending}
                          confirmLabel={m.common_confirm()}
                          cancelLabel={m.common_cancel()}
                          aria-label={m.tenant_slug()}
                          aria-invalid={Boolean(slugError)}
                          className="font-mono text-[12.5px]"
                          autoCapitalize="none"
                          autoCorrect="off"
                          spellCheck={false}
                          placeholder={m.tenant_slugPlaceholder()}
                          onValueChange={() => {
                            if (slugError) setSlugError(null);
                          }}
                          onCommit={handleCommitSlug}
                          onCancel={handleCancelSlug}
                        />
                      ) : (
                        <>
                          <span className="truncate font-mono text-[12.5px] text-ink-3 select-text">
                            {effectiveSlug ? `@${effectiveSlug}` : '—'}
                          </span>
                          {canManageTenant && (
                            <IconButton
                              label={m.tenant_editSlug()}
                              size="sm"
                              quiet
                              className={EDIT_TRIGGER_CLASS}
                              disabled={updateSlugMutation.isPending}
                              onClick={startEditingSlug}
                            >
                              <Pencil size={13} strokeWidth={1.65} aria-hidden="true" />
                            </IconButton>
                          )}
                        </>
                      )}
                    </div>
                    <FieldError message={slugError ?? undefined} />
                  </>
                )}
              </div>
            </div>
            {multiTenant && !isEditingName && !isEditingSlug && (
              <div className="flex shrink-0 items-center sm:justify-end">
                <Button variant="secondary" size="sm" data-sentry-unmask="" onClick={openCreateTenant}>
                  <Plus size={14} aria-hidden="true" />
                  {m.tenant_createTenant()}
                </Button>
              </div>
            )}
          </SettingsRow>
        </SettingsSection>
      )}

      {multiTenant && !onOpenCreateTenant && (
        <CreateTenantDialog open={createTenantOpen} onOpenChange={setCreateTenantOpen} />
      )}
    </>
  );
}
