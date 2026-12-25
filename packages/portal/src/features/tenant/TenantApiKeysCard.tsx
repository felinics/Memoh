import { zodResolver } from '@hookform/resolvers/zod';
import { CredentialKind, isInvalidPageTokenError } from '@memoh/api-sdk';
import {
  AlertDialog,
  Badge,
  Button,
  CalloutBanner,
  CopyButton,
  CursorPagination,
  Dialog,
  DialogBody,
  DialogFooter,
  FieldStack,
  Input,
  SecretInput,
  SectionAction,
  Select,
  SettingsRow,
  SettingsSection,
  Skeleton,
  cn,
} from '@memoh/ui';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { Key, Plus } from 'lucide-react';
import { useId, useMemo, useState } from 'react';
import { Controller, useForm, useWatch } from 'react-hook-form';
import { toast } from 'sonner';
import { z } from 'zod';
import { credentialClient } from '#shared/api/clients';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { useScopeLabels } from '#shared/api/scopeContext';
import { CredentialScopePicker, resolveExpiryOptionLabel } from '#shared/auth/scopePicker';
import { useLocale, useMessages } from '#shared/i18n';
import {
  TENANT_API_KEY_DEFAULT_SCOPES,
  TENANT_API_KEY_EXPIRY_OPTIONS,
  computeDefaultScopes,
  computeExpiryTimestamp,
  hasIncompleteWorkspaceScopes,
  pruneSelectedScopes,
  summarizeVisibleScopes,
  type TenantApiKeyExpiryOption,
} from '#shared/lib/credentialScopes';
import { formatDate, formatDateTime, timestampToDate } from '#shared/lib/format';
import { useActiveTenantId } from '#shared/session/tenantStore';
import { InlineRefreshErrorBanner } from '#shared/ui/InlineRefreshErrorBanner';
import { QueryErrorState } from '#shared/ui/QueryErrorState';

function createTenantApiKeyFormSchema(messages: { readonly required: string; readonly maxLength: string }) {
  return z.object({
    name: z.string().trim().min(1, messages.required).max(120, messages.maxLength),
    expiry: z.enum(TENANT_API_KEY_EXPIRY_OPTIONS),
  });
}

type CreateTenantApiKeyFormValues = z.infer<ReturnType<typeof createTenantApiKeyFormSchema>>;

interface PendingKeyAction {
  readonly id: string;
  readonly kind: 'rotate' | 'revoke';
}

export function TenantApiKeysCard({ canManageTenant }: { readonly canManageTenant: boolean }) {
  const m = useMessages();
  const { locale } = useLocale();
  const { formatError, applyFormError } = usePortalErrorFormatter();
  const { lookupScope } = useScopeLabels();
  const queryClient = useQueryClient();
  const activeTenantId = useActiveTenantId();
  const apiKeyNameId = useId();
  const apiKeyExpiryId = useId();
  const [renderedAtMs] = useState(() => Date.now());

  const [cursorState, setCursorState] = useState<{ readonly tenantId: string | null; readonly token: string }>({
    tenantId: activeTenantId,
    token: '',
  });
  const pageToken = cursorState.tenantId === activeTenantId ? cursorState.token : '';
  const setPageToken = (token: string) => setCursorState({ tenantId: activeTenantId, token });
  const [apiKeyOpen, setApiKeyOpen] = useState(false);
  const [revealedKey, setRevealedKey] = useState<string | null>(null);
  const [draftScopes, setDraftScopes] = useState<readonly string[] | null>(null);
  const [scopesTouched, setScopesTouched] = useState(false);
  const [syncedGrantableKey, setSyncedGrantableKey] = useState<string | null>(null);
  const [pendingRowAction, setPendingRowAction] = useState<PendingKeyAction | null>(null);
  const [confirmRowAction, setConfirmRowAction] = useState<PendingKeyAction | null>(null);

  const requiredError = m.error_violation_required();
  const maxLengthError = m.error_violation_max_length_max({ max: '120' });
  const createTenantApiKeySchema = useMemo(
    () => createTenantApiKeyFormSchema({ required: requiredError, maxLength: maxLengthError }),
    [requiredError, maxLengthError],
  );

  const {
    control,
    register,
    handleSubmit,
    reset,
    setError,
    formState: { errors },
  } = useForm<CreateTenantApiKeyFormValues>({
    resolver: zodResolver(createTenantApiKeySchema),
    defaultValues: { name: '', expiry: 'never' },
  });

  const watchedApiKeyName = useWatch({ control, name: 'name' }) ?? '';

  const apiKeysQuery = useQuery({
    queryKey: portalQueryKeys.tenantApiKeys(activeTenantId, pageToken),
    queryFn: () => credentialClient.listTenantAPIKeys({ pageSize: 20, pageToken }),
    enabled: Boolean(activeTenantId),
    placeholderData: (previousData, previousQuery) =>
      previousQuery?.queryKey[2] === activeTenantId ? previousData : undefined,
  });

  const grantableScopesQuery = useQuery({
    queryKey: portalQueryKeys.grantableScopes(CredentialKind.TENANT_API_KEY, activeTenantId ?? ''),
    queryFn: () => credentialClient.getGrantableScopes({ kind: CredentialKind.TENANT_API_KEY }),
    enabled: apiKeyOpen && !revealedKey && Boolean(activeTenantId),
  });

  const grantableScopes = grantableScopesQuery.data?.scopes ?? [];
  const defaultScopes = computeDefaultScopes(grantableScopes, TENANT_API_KEY_DEFAULT_SCOPES);
  const grantableKey = grantableScopesQuery.data ? `${activeTenantId ?? ''}:${grantableScopes.join(',')}` : null;
  if (grantableKey !== null && grantableKey !== syncedGrantableKey) {
    setSyncedGrantableKey(grantableKey);
    if (draftScopes !== null) {
      setDraftScopes(pruneSelectedScopes(draftScopes, grantableScopes));
    }
  }

  const effectiveScopes = draftScopes === null ? defaultScopes : pruneSelectedScopes(draftScopes, grantableScopes);
  const incompleteWorkspace = hasIncompleteWorkspaceScopes(effectiveScopes);
  const showScopesRequiredError =
    !grantableScopesQuery.isPending &&
    !grantableScopesQuery.isError &&
    grantableScopes.length > 0 &&
    effectiveScopes.length === 0 &&
    (scopesTouched || defaultScopes.length === 0);

  const createApiKeyMutation = useMutation({
    mutationFn: ({ values, scopes }: { readonly values: CreateTenantApiKeyFormValues; readonly scopes: string[] }) => {
      const expiresAt = computeExpiryTimestamp(values.expiry);
      return credentialClient.createTenantAPIKey({
        name: values.name,
        scopes,
        ...(expiresAt ? { expiresAt } : {}),
      });
    },
    onSuccess(resp) {
      setRevealedKey(resp.rawKey);
      reset({ name: '', expiry: 'never' });
      setDraftScopes(null);
      setScopesTouched(false);
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.tenantApiKeysRoot(activeTenantId) });
    },
    onError(error) {
      const result = applyFormError(error, {
        fields: ['name', 'expiry'] as const,
        aliases: { expires_at: 'expiry' },
        setError,
        fieldLabels: {
          name: m.credential_nameLabel(),
          expiry: m.credential_expirationLabel(),
          expires_at: m.credential_expirationLabel(),
        },
        fallback: m.common_unknownError(),
      });
      if (result.summary) {
        toast.error(result.summary);
      }
    },
  });

  const rotateApiKeyMutation = useMutation({
    mutationFn: (keyId: string) => credentialClient.rotateTenantAPIKey({ keyId }),
    onMutate(keyId) {
      setPendingRowAction({ id: keyId, kind: 'rotate' });
    },
    onSuccess(resp) {
      setConfirmRowAction(null);
      setRevealedKey(resp.rawKey);
      setApiKeyOpen(true);
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.tenantApiKeysRoot(activeTenantId) });
    },
    onError(error) {
      toast.error(formatError(error, m.common_unknownError()));
    },
    onSettled() {
      setPendingRowAction(null);
    },
  });

  const revokeApiKeyMutation = useMutation({
    mutationFn: (keyId: string) => credentialClient.revokeTenantAPIKey({ keyId }),
    onMutate(keyId) {
      setPendingRowAction({ id: keyId, kind: 'revoke' });
    },
    onSuccess() {
      setConfirmRowAction(null);
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.tenantApiKeysRoot(activeTenantId) });
      toast.success(m.common_saved());
    },
    onError(error) {
      toast.error(formatError(error, m.common_unknownError()));
    },
    onSettled() {
      setPendingRowAction(null);
    },
  });

  const apiKeys = apiKeysQuery.data?.items ?? [];
  const nextPageToken = apiKeysQuery.data?.nextPageToken ?? '';
  const prevPageToken = apiKeysQuery.data?.prevPageToken ?? '';
  const rowBusy = rotateApiKeyMutation.isPending || revokeApiKeyMutation.isPending;

  const expiryOptions = TENANT_API_KEY_EXPIRY_OPTIONS.map((option: TenantApiKeyExpiryOption) => ({
    value: option,
    label: resolveExpiryOptionLabel(option, m),
  }));

  function handleDialogOpenChange(nextOpen: boolean) {
    if (!nextOpen && createApiKeyMutation.isPending) {
      return;
    }
    setApiKeyOpen(nextOpen);
  }

  function handleOpenCreateDialog() {
    setRevealedKey(null);
    reset({ name: '', expiry: 'never' });
    setDraftScopes(null);
    setScopesTouched(false);
    setSyncedGrantableKey(null);
    setApiKeyOpen(true);
  }

  function onSubmitCreate(values: CreateTenantApiKeyFormValues) {
    if (grantableScopesQuery.isPending || grantableScopesQuery.isError) {
      return;
    }
    if (effectiveScopes.length === 0 || incompleteWorkspace) {
      setScopesTouched(true);
      return;
    }
    createApiKeyMutation.mutate({ values, scopes: effectiveScopes });
  }

  return (
    <>
      <SettingsSection
        title={m.tenant_apiKeysSection()}
        action={
          canManageTenant ? (
            <SectionAction
              data-sentry-unmask=""
              disabled={rotateApiKeyMutation.isPending}
              onClick={handleOpenCreateDialog}
            >
              <Plus size={13} />
              {m.tenant_createApiKey()}
            </SectionAction>
          ) : undefined
        }
        footer={
          nextPageToken || prevPageToken ? (
            <CursorPagination
              prevPageToken={prevPageToken}
              nextPageToken={nextPageToken}
              loading={apiKeysQuery.isFetching}
              prevLabel={m.common_prev()}
              nextLabel={m.common_next()}
              onNavigate={setPageToken}
            />
          ) : undefined
        }
      >
        {Boolean(activeTenantId) && apiKeysQuery.isPending ? (
          <SettingsRow>
            <div className="flex w-full items-center justify-between py-1">
              <div className="space-y-1.5">
                <Skeleton className="h-4 w-36" />
                <Skeleton className="h-3 w-52" />
              </div>
              <Skeleton className="h-6 w-20" />
            </div>
          </SettingsRow>
        ) : apiKeysQuery.isError && (!apiKeysQuery.data || isInvalidPageTokenError(apiKeysQuery.error)) ? (
          <QueryErrorState
            compact
            error={apiKeysQuery.error}
            onRetry={() => void apiKeysQuery.refetch()}
            retrying={apiKeysQuery.isFetching}
            onResetPage={() => setPageToken('')}
          />
        ) : (
          <>
            {apiKeysQuery.isError && (
              <div className="p-3">
                <InlineRefreshErrorBanner
                  error={apiKeysQuery.error}
                  onRetry={() => void apiKeysQuery.refetch()}
                  retrying={apiKeysQuery.isFetching}
                />
              </div>
            )}
            {apiKeys.length === 0 ? (
              <SettingsRow>
                <span data-sentry-unmask="" className="text-[13px] text-ink-3">
                  {m.common_empty()}
                </span>
              </SettingsRow>
            ) : (
              <div
                aria-busy={apiKeysQuery.isFetching || undefined}
                className={cn('transition-opacity', apiKeysQuery.isPlaceholderData && 'opacity-60')}
              >
                {apiKeys.map((key) => {
                  const isRevoked = Boolean(key.revokedAt);
                  const expiresDate = timestampToDate(key.expiresAt);
                  const isExpired = Boolean(!isRevoked && expiresDate && expiresDate.getTime() <= renderedAtMs);
                  const statusTone = isRevoked ? 'neutral' : isExpired ? 'warning' : 'ok';
                  const statusLabel = isRevoked
                    ? m.common_revoked()
                    : isExpired
                      ? m.credential_expired()
                      : m.common_active();
                  const expiryText = key.expiresAt
                    ? m.credential_expiresOn({ date: formatDate(key.expiresAt, locale) })
                    : m.credential_expiryNever();
                  const { visible, overflowCount } = summarizeVisibleScopes(key.scopes);
                  const rotatingThis =
                    rotateApiKeyMutation.isPending &&
                    pendingRowAction?.id === key.id &&
                    pendingRowAction.kind === 'rotate';
                  const revokingThis =
                    revokeApiKeyMutation.isPending &&
                    pendingRowAction?.id === key.id &&
                    pendingRowAction.kind === 'revoke';

                  return (
                    <SettingsRow
                      key={key.id}
                      align="start"
                      stack="sm"
                      leading={<Key size={15} className="mt-0.5 text-ink-2" />}
                      label={
                        <span className="inline-flex flex-wrap items-center gap-2">
                          <span>{key.name}</span>
                          <Badge tone={statusTone} data-sentry-unmask="">
                            {statusLabel}
                          </Badge>
                        </span>
                      }
                      description={
                        <span className="flex flex-col gap-1.5">
                          <span>
                            {[
                              `${key.keyPrefix}…`,
                              formatDateTime(key.createdAt, locale),
                              expiryText,
                              ...(key.scopes.length > 0
                                ? [m.credential_scopeCount({ count: String(key.scopes.length) })]
                                : []),
                            ].join(', ')}
                          </span>
                          {visible.length > 0 && (
                            <span className="flex flex-wrap items-center gap-1">
                              {visible.map((scope) => {
                                const label = lookupScope(scope);
                                return (
                                  <Badge
                                    key={scope}
                                    tone="neutral"
                                    title={scope}
                                    data-sentry-unmask={label ? '' : undefined}
                                    className={label ? 'text-[11px]' : 'font-mono text-[11px]'}
                                  >
                                    {label ?? scope}
                                  </Badge>
                                );
                              })}
                              {overflowCount > 0 && (
                                <Badge
                                  tone="neutral"
                                  title={key.scopes
                                    .map((scope) => {
                                      const label = lookupScope(scope);
                                      return label ? `${label} (${scope})` : scope;
                                    })
                                    .join(', ')}
                                  className="text-[11px]"
                                >
                                  +{overflowCount}
                                </Badge>
                              )}
                            </span>
                          )}
                        </span>
                      }
                    >
                      {canManageTenant && !isRevoked && (
                        <div className="flex items-center gap-1.5">
                          {!isExpired && (
                            <Button
                              variant="ghost"
                              size="sm"
                              data-sentry-unmask=""
                              loading={rotatingThis}
                              disabled={rowBusy}
                              onClick={() => setConfirmRowAction({ id: key.id, kind: 'rotate' })}
                            >
                              {m.account_rotate()}
                            </Button>
                          )}
                          <Button
                            variant="dangerGhost"
                            size="sm"
                            data-sentry-unmask=""
                            loading={revokingThis}
                            disabled={rowBusy}
                            onClick={() => setConfirmRowAction({ id: key.id, kind: 'revoke' })}
                          >
                            {m.account_revokeToken()}
                          </Button>
                        </div>
                      )}
                    </SettingsRow>
                  );
                })}
              </div>
            )}
          </>
        )}
      </SettingsSection>

      <AlertDialog
        open={confirmRowAction !== null}
        onOpenChange={(next) => {
          if (!next && !rowBusy) setConfirmRowAction(null);
        }}
        title={
          <span data-sentry-unmask="">
            {confirmRowAction?.kind === 'rotate'
              ? m.tenant_rotateApiKeyConfirmTitle()
              : m.tenant_revokeApiKeyConfirmTitle()}
          </span>
        }
        description={
          <span data-sentry-unmask="">
            {confirmRowAction?.kind === 'rotate'
              ? m.tenant_rotateApiKeyConfirmDesc()
              : m.tenant_revokeApiKeyConfirmDesc()}
          </span>
        }
        confirmLabel={confirmRowAction?.kind === 'rotate' ? m.account_rotate() : m.account_revokeToken()}
        cancelLabel={m.common_cancel()}
        tone="danger"
        loading={confirmRowAction?.kind === 'rotate' ? rotateApiKeyMutation.isPending : revokeApiKeyMutation.isPending}
        onConfirm={() => {
          if (!confirmRowAction) return;
          if (confirmRowAction.kind === 'rotate') {
            rotateApiKeyMutation.mutate(confirmRowAction.id);
          } else {
            revokeApiKeyMutation.mutate(confirmRowAction.id);
          }
        }}
      />

      <Dialog
        open={apiKeyOpen}
        onOpenChange={handleDialogOpenChange}
        title={<span data-sentry-unmask="">{m.tenant_createApiKey()}</span>}
        closeLabel={m.common_close()}
        maxWidthClassName="max-w-[520px]"
        mobilePresentation="sheet"
        loading={createApiKeyMutation.isPending}
      >
        {revealedKey ? (
          <>
            <DialogBody className="flex flex-col gap-3">
              <CalloutBanner tone="warning">
                <span data-sentry-unmask="">{m.account_secretOnceNotice()}</span>
              </CalloutBanner>
              <div data-sentry-block="" className="flex items-center gap-2">
                <SecretInput
                  readOnly
                  value={revealedKey}
                  aria-label={m.tenant_apiKeysSection()}
                  className="flex-1"
                  inputClassName="font-mono text-[12.5px]"
                />
                <CopyButton value={revealedKey} copyLabel={m.common_copy()} copiedLabel={m.common_copied()} />
              </div>
            </DialogBody>
            <DialogFooter>
              <Button variant="primary" size="sm" data-sentry-unmask="" onClick={() => setApiKeyOpen(false)}>
                {m.common_close()}
              </Button>
            </DialogFooter>
          </>
        ) : (
          <form
            className="flex min-h-0 flex-1 flex-col"
            noValidate
            onSubmit={(event) => void handleSubmit(onSubmitCreate)(event)}
          >
            <DialogBody className="flex flex-col gap-3.5">
              <FieldStack
                label={<span data-sentry-unmask="">{m.credential_nameLabel()}</span>}
                htmlFor={apiKeyNameId}
                error={errors.name?.message}
                required
              >
                <Input
                  id={apiKeyNameId}
                  placeholder={m.tenant_apiKeyNamePlaceholder()}
                  disabled={createApiKeyMutation.isPending}
                  aria-invalid={Boolean(errors.name)}
                  {...register('name')}
                />
              </FieldStack>

              <FieldStack
                label={<span data-sentry-unmask="">{m.credential_expirationLabel()}</span>}
                htmlFor={apiKeyExpiryId}
              >
                <Controller
                  control={control}
                  name="expiry"
                  render={({ field }) => (
                    <Select
                      variant="field"
                      id={apiKeyExpiryId}
                      name={field.name}
                      aria-label={m.credential_expirationLabel()}
                      value={field.value}
                      onValueChange={field.onChange}
                      disabled={createApiKeyMutation.isPending}
                      options={expiryOptions}
                    />
                  )}
                />
              </FieldStack>

              <CredentialScopePicker
                grantableScopes={grantableScopes}
                selectedScopes={effectiveScopes}
                defaultScopes={defaultScopes}
                loading={grantableScopesQuery.isPending}
                error={grantableScopesQuery.isError ? grantableScopesQuery.error : null}
                retrying={grantableScopesQuery.isFetching}
                disabled={createApiKeyMutation.isPending}
                validationError={
                  incompleteWorkspace
                    ? m.credential_workspaceScopesIncomplete()
                    : showScopesRequiredError
                      ? m.credential_scopesRequired()
                      : undefined
                }
                onRetry={() => void grantableScopesQuery.refetch()}
                onChange={(next) => {
                  setScopesTouched(true);
                  setDraftScopes(next);
                }}
                onResetDefault={() => {
                  setScopesTouched(false);
                  setDraftScopes(null);
                }}
              />
            </DialogBody>

            <DialogFooter>
              <Button
                variant="secondary"
                size="sm"
                data-sentry-unmask=""
                disabled={createApiKeyMutation.isPending}
                onClick={() => handleDialogOpenChange(false)}
              >
                {m.common_cancel()}
              </Button>
              <Button
                type="submit"
                variant="primary"
                size="sm"
                data-sentry-unmask=""
                loading={createApiKeyMutation.isPending}
                disabled={
                  !watchedApiKeyName.trim() ||
                  grantableScopesQuery.isPending ||
                  grantableScopesQuery.isError ||
                  effectiveScopes.length === 0 ||
                  incompleteWorkspace
                }
              >
                {m.common_create()}
              </Button>
            </DialogFooter>
          </form>
        )}
      </Dialog>
    </>
  );
}
