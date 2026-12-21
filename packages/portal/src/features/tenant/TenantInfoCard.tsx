import type { Tenant } from '@memoh/api-sdk';
import {
  Avatar,
  Badge,
  Button,
  FieldError,
  IconButton,
  InlineInput,
  SectionAction,
  SettingsRow,
  SettingsSection,
  Skeleton,
} from '@memoh/ui';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { Check, Pencil, Plus, X } from 'lucide-react';
import { useRef, useState, type KeyboardEvent } from 'react';
import { toast } from 'sonner';
import { tenantClient } from '#shared/api/clients';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { isTenantSlugTakenError } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { CreateTenantDialog } from '#shared/auth/CreateTenantDialog';
import { formatTenantRoleLabel } from '#shared/auth/labels';
import { useMessages } from '#shared/i18n';
import { useActiveTenantId } from '#shared/session/tenantStore';
import { QueryErrorState } from '#shared/ui/QueryErrorState';

const MAX_DISPLAY_NAME_LENGTH = 120;
const TENANT_SLUG_RE = /^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])$/;
const EDIT_TRIGGER_CLASS =
  'shrink-0 opacity-0 transition-opacity group-hover/row:opacity-100 focus-visible:opacity-100 [@media(hover:none)]:opacity-100 max-md:size-9';

function stopHandledEscape(event: KeyboardEvent<HTMLDivElement>) {
  if (event.key === 'Escape' && event.defaultPrevented) {
    event.stopPropagation();
    event.nativeEvent.stopPropagation();
  }
}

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

  const [editingName, setEditingName] = useState<string | null>(null);
  const [nameEditSessionKey, setNameEditSessionKey] = useState(0);
  const [nameError, setNameError] = useState<string | null>(null);
  const nameInputRef = useRef<HTMLInputElement>(null);
  const nameSavingRef = useRef(false);

  const [editingSlug, setEditingSlug] = useState<string | null>(null);
  const [slugEditSessionKey, setSlugEditSessionKey] = useState(0);
  const [slugError, setSlugError] = useState<string | null>(null);
  const slugInputRef = useRef<HTMLInputElement>(null);
  const slugSavingRef = useRef(false);

  const currentDisplayName = tenant?.displayName ?? '';
  const currentSlug = tenant?.slug ?? '';

  const updateNameMutation = useMutation({
    mutationFn: (input: { readonly nextName: string; readonly rawDraft: string }) =>
      tenantClient.updateTenant({ displayName: input.nextName }),
    onSuccess() {
      setNameError(null);
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.currentTenant(activeTenantId) });
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.myTenants });
      toast.success(m.common_saved());
    },
    onError(mutationError, variables) {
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
      const message = fieldMessage ?? result.summary ?? m.common_unknownError();
      setNameError(message);
      setEditingName(variables.rawDraft);
      setNameEditSessionKey((prev) => prev + 1);
      if (result.summary) {
        toast.error(result.summary);
      }
    },
    onSettled() {
      nameSavingRef.current = false;
    },
  });

  const updateSlugMutation = useMutation({
    mutationFn: (input: { readonly nextSlug: string; readonly rawDraft: string }) =>
      tenantClient.updateTenant({ slug: input.nextSlug }),
    onSuccess() {
      setSlugError(null);
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.currentTenant(activeTenantId) });
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.myTenants });
      toast.success(m.common_saved());
    },
    onError(mutationError, variables) {
      if (isTenantSlugTakenError(mutationError)) {
        setSlugError(m.tenant_slugTakenError());
        setEditingSlug(variables.rawDraft);
        setSlugEditSessionKey((prev) => prev + 1);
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
      const message = fieldMessage ?? result.summary ?? m.common_unknownError();
      setSlugError(message);
      setEditingSlug(variables.rawDraft);
      setSlugEditSessionKey((prev) => prev + 1);
      if (result.summary) {
        toast.error(result.summary);
      }
    },
    onSettled() {
      slugSavingRef.current = false;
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
    setEditingName(currentDisplayName);
    setNameEditSessionKey((prev) => prev + 1);
  }

  function handleCommitName(rawValue: string) {
    if (nameSavingRef.current || updateNameMutation.isPending) return;
    const trimmed = rawValue.trim();
    if (trimmed.length === 0) {
      setNameError(m.error_violation_required());
      setEditingName(rawValue);
      setNameEditSessionKey((prev) => prev + 1);
      return;
    }
    if (trimmed.length > MAX_DISPLAY_NAME_LENGTH) {
      setNameError(m.error_violation_max_length_max({ max: String(MAX_DISPLAY_NAME_LENGTH) }));
      setEditingName(rawValue);
      setNameEditSessionKey((prev) => prev + 1);
      return;
    }
    if (trimmed === currentDisplayName.trim()) {
      setNameError(null);
      setEditingName(null);
      return;
    }
    // InlineInput settles on blur or Enter. A failed save mounts a fresh input
    // with the attempted draft so the user can correct it and retry.
    nameSavingRef.current = true;
    setNameError(null);
    setEditingName(null);
    updateNameMutation.mutate({ nextName: trimmed, rawDraft: rawValue });
  }

  function handleCancelName() {
    setNameError(null);
    setEditingName(null);
  }

  function startEditingSlug() {
    if (!canManageTenant || updateSlugMutation.isPending) return;
    setSlugError(null);
    setEditingSlug(currentSlug);
    setSlugEditSessionKey((prev) => prev + 1);
  }

  function handleCommitSlug(rawValue: string) {
    if (slugSavingRef.current || updateSlugMutation.isPending) return;
    const normalized = rawValue.trim().toLowerCase();
    if (normalized === currentSlug.trim().toLowerCase()) {
      setSlugError(null);
      setEditingSlug(null);
      return;
    }
    if (!TENANT_SLUG_RE.test(normalized)) {
      setSlugError(m.tenant_slugFormatError());
      setEditingSlug(rawValue);
      setSlugEditSessionKey((prev) => prev + 1);
      return;
    }
    slugSavingRef.current = true;
    setSlugError(null);
    setEditingSlug(null);
    updateSlugMutation.mutate({ nextSlug: normalized, rawDraft: rawValue });
  }

  function handleCancelSlug() {
    setSlugError(null);
    setEditingSlug(null);
  }

  const effectiveDisplayName = updateNameMutation.isPending
    ? updateNameMutation.variables.nextName
    : currentDisplayName;
  const effectiveSlug = updateSlugMutation.isPending ? updateSlugMutation.variables.nextSlug : currentSlug;
  const identityName = (effectiveDisplayName || effectiveSlug).trim();
  const isEditingName = canManageTenant && editingName !== null;
  const isEditingSlug = canManageTenant && editingSlug !== null;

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
                <Skeleton className="h-3 w-28" />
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
              <Avatar shape="square" size="xl" name={identityName || undefined} />
              <div className="min-w-0 flex-1">
                <div className="flex h-8 items-center gap-1.5">
                  {isEditingName ? (
                    <>
                      <div
                        role="presentation"
                        className="flex max-w-64 min-w-0 flex-1 max-md:max-w-none"
                        onKeyDown={stopHandledEscape}
                      >
                        <InlineInput
                          key={nameEditSessionKey}
                          ref={nameInputRef}
                          defaultValue={editingName}
                          allowEmpty
                          maxLength={MAX_DISPLAY_NAME_LENGTH}
                          selectOnMount
                          aria-label={m.tenant_name()}
                          aria-invalid={Boolean(nameError)}
                          variant="field"
                          placeholder={m.tenant_name()}
                          onCommit={handleCommitName}
                          onCancel={handleCancelName}
                        />
                      </div>
                      <IconButton
                        label={m.common_confirm()}
                        size="sm"
                        className="max-md:size-9"
                        disabled={updateNameMutation.isPending}
                        onMouseDown={(event) => event.preventDefault()}
                        onClick={() => handleCommitName(nameInputRef.current?.value ?? editingName)}
                      >
                        <Check size={14} strokeWidth={1.75} aria-hidden="true" />
                      </IconButton>
                      <IconButton
                        label={m.common_cancel()}
                        size="sm"
                        quiet
                        className="max-md:size-9"
                        disabled={updateNameMutation.isPending}
                        onMouseDown={(event) => event.preventDefault()}
                        onClick={handleCancelName}
                      >
                        <X size={14} strokeWidth={1.75} aria-hidden="true" />
                      </IconButton>
                    </>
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
                <div className="flex min-h-7 items-center gap-1.5">
                  {isEditingSlug ? (
                    <>
                      <div
                        role="presentation"
                        className="flex max-w-64 min-w-0 flex-1 max-md:max-w-none"
                        onKeyDown={stopHandledEscape}
                      >
                        <InlineInput
                          key={slugEditSessionKey}
                          ref={slugInputRef}
                          defaultValue={editingSlug}
                          allowEmpty
                          selectOnMount
                          aria-label={m.tenant_slug()}
                          aria-invalid={Boolean(slugError)}
                          variant="field"
                          className="font-mono text-[12.5px]"
                          autoCapitalize="none"
                          autoCorrect="off"
                          spellCheck={false}
                          placeholder={m.tenant_slugPlaceholder()}
                          onCommit={handleCommitSlug}
                          onCancel={handleCancelSlug}
                        />
                      </div>
                      <IconButton
                        label={m.common_confirm()}
                        size="sm"
                        className="max-md:size-9"
                        disabled={updateSlugMutation.isPending}
                        onMouseDown={(event) => event.preventDefault()}
                        onClick={() => handleCommitSlug(slugInputRef.current?.value ?? editingSlug)}
                      >
                        <Check size={14} strokeWidth={1.75} aria-hidden="true" />
                      </IconButton>
                      <IconButton
                        label={m.common_cancel()}
                        size="sm"
                        quiet
                        className="max-md:size-9"
                        disabled={updateSlugMutation.isPending}
                        onMouseDown={(event) => event.preventDefault()}
                        onClick={handleCancelSlug}
                      >
                        <X size={14} strokeWidth={1.75} aria-hidden="true" />
                      </IconButton>
                    </>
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
