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
import { keepPreviousData, useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { Key, Plus } from 'lucide-react';
import { useId, useMemo, useState } from 'react';
import { Controller, useForm, useWatch } from 'react-hook-form';
import { toast } from 'sonner';
import { z } from 'zod';
import { credentialClient } from '#shared/api/clients';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { useScopeLabels } from '#shared/api/scopeContext';
import { isMultiTenantDeployment } from '#shared/auth/capabilities';
import { CredentialScopePicker, resolveExpiryOptionLabel } from '#shared/auth/scopePicker';
import { useMyTenantsQuery, useSiteMetaQuery } from '#shared/auth/useAuth';
import { useLocale, useMessages } from '#shared/i18n';
import {
  PAT_DEFAULT_SCOPES,
  PAT_EXPIRY_OPTIONS,
  computeDefaultScopes,
  computeExpiryTimestamp,
  hasIncompleteWorkspaceScopes,
  pruneSelectedScopes,
  summarizeVisibleScopes,
  type PatExpiryOption,
} from '#shared/lib/credentialScopes';
import { formatDate, formatDateTime, timestampToDate } from '#shared/lib/format';
import { InlineRefreshErrorBanner } from '#shared/ui/InlineRefreshErrorBanner';
import { QueryErrorState } from '#shared/ui/QueryErrorState';

function createPatFormSchema(messages: { readonly required: string; readonly maxLength: string }) {
  return z.object({
    name: z.string().trim().min(1, messages.required).max(120, messages.maxLength),
    expiry: z.enum(PAT_EXPIRY_OPTIONS),
  });
}

type CreatePatFormValues = z.infer<ReturnType<typeof createPatFormSchema>>;

interface PendingPatAction {
  readonly id: string;
  readonly kind: 'rotate' | 'revoke';
}

export function PersonalTokensCard() {
  const m = useMessages();
  const { locale } = useLocale();
  const { formatError, applyFormError } = usePortalErrorFormatter();
  const { lookupScope } = useScopeLabels();
  const queryClient = useQueryClient();
  const patNameId = useId();
  const patTenantScopeId = useId();
  const patExpiryId = useId();
  const [renderedAtMs] = useState(() => Date.now());

  const siteMetaQuery = useSiteMetaQuery();
  const multiTenant = isMultiTenantDeployment(siteMetaQuery.data?.capabilities);
  const myTenantsQuery = useMyTenantsQuery({ enabled: multiTenant });

  const [pageToken, setPageToken] = useState('');
  const [patDialogOpen, setPatDialogOpen] = useState(false);
  const [revealedSecret, setRevealedSecret] = useState<string | null>(null);
  const [revealedSecretSource, setRevealedSecretSource] = useState<'create' | 'rotate'>('create');
  const [scopedTenantId, setScopedTenantId] = useState('');
  const [draftScopes, setDraftScopes] = useState<readonly string[] | null>(null);
  const [scopesTouched, setScopesTouched] = useState(false);
  const [syncedGrantableKey, setSyncedGrantableKey] = useState<string | null>(null);
  const [pendingRowAction, setPendingRowAction] = useState<PendingPatAction | null>(null);
  const [confirmRowAction, setConfirmRowAction] = useState<PendingPatAction | null>(null);

  const requiredError = m.error_violation_required();
  const maxLengthError = m.error_violation_max_length_max({ max: '120' });
  const createPatSchema = useMemo(
    () => createPatFormSchema({ required: requiredError, maxLength: maxLengthError }),
    [requiredError, maxLengthError],
  );

  const {
    control,
    register,
    handleSubmit,
    reset,
    setError,
    formState: { errors },
  } = useForm<CreatePatFormValues>({
    resolver: zodResolver(createPatSchema),
    defaultValues: { name: '', expiry: '90d' },
  });

  const watchedPatName = useWatch({ control, name: 'name' }) ?? '';

  const patsQuery = useQuery({
    queryKey: portalQueryKeys.pats(pageToken),
    queryFn: () => credentialClient.listPersonalAccessTokens({ pageSize: 20, pageToken }),
    placeholderData: keepPreviousData,
  });

  const effectiveScopedTenantId = multiTenant ? scopedTenantId : '';

  const grantableScopesQuery = useQuery({
    queryKey: portalQueryKeys.grantableScopes(CredentialKind.PERSONAL_ACCESS_TOKEN, effectiveScopedTenantId),
    queryFn: () =>
      credentialClient.getGrantableScopes({
        kind: CredentialKind.PERSONAL_ACCESS_TOKEN,
        scopedTenantId: effectiveScopedTenantId,
      }),
    enabled: patDialogOpen && !revealedSecret,
  });

  const grantableScopes = grantableScopesQuery.data?.scopes ?? [];
  const defaultScopes = computeDefaultScopes(grantableScopes, PAT_DEFAULT_SCOPES);
  const grantableKey = grantableScopesQuery.data ? `${effectiveScopedTenantId}:${grantableScopes.join(',')}` : null;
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

  const createPatMutation = useMutation({
    mutationFn: ({
      values,
      scopes,
      tenantId,
    }: {
      readonly values: CreatePatFormValues;
      readonly scopes: string[];
      readonly tenantId: string;
    }) => {
      const expiresAt = computeExpiryTimestamp(values.expiry);
      return credentialClient.createPersonalAccessToken({
        name: values.name,
        scopes,
        ...(expiresAt ? { expiresAt } : {}),
        ...(tenantId ? { scopedTenantId: tenantId } : {}),
      });
    },
    onSuccess(resp) {
      setRevealedSecret(resp.rawToken);
      reset({ name: '', expiry: '90d' });
      setScopedTenantId('');
      setDraftScopes(null);
      setScopesTouched(false);
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.patsRoot });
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

  const rotatePatMutation = useMutation({
    mutationFn: (tokenId: string) => credentialClient.rotatePersonalAccessToken({ tokenId }),
    onMutate(tokenId) {
      setPendingRowAction({ id: tokenId, kind: 'rotate' });
    },
    onSuccess(resp) {
      setConfirmRowAction(null);
      setRevealedSecretSource('rotate');
      setRevealedSecret(resp.rawToken);
      setPatDialogOpen(true);
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.patsRoot });
    },
    onError(error) {
      toast.error(formatError(error, m.common_unknownError()));
    },
    onSettled() {
      setPendingRowAction(null);
    },
  });

  const revokePatMutation = useMutation({
    mutationFn: (tokenId: string) => credentialClient.revokePersonalAccessToken({ tokenId }),
    onMutate(tokenId) {
      setPendingRowAction({ id: tokenId, kind: 'revoke' });
    },
    onSuccess() {
      setConfirmRowAction(null);
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.patsRoot });
      toast.success(m.common_saved());
    },
    onError(error) {
      toast.error(formatError(error, m.common_unknownError()));
    },
    onSettled() {
      setPendingRowAction(null);
    },
  });

  const pats = patsQuery.data?.items ?? [];
  const nextPageToken = patsQuery.data?.nextPageToken ?? '';
  const prevPageToken = patsQuery.data?.prevPageToken ?? '';
  const rowBusy = rotatePatMutation.isPending || revokePatMutation.isPending;

  const tenants = myTenantsQuery.data?.items ?? [];
  const tenantNamesById = new Map<string, string>();
  for (const entry of tenants) {
    const tenant = entry.tenant;
    if (tenant?.id) {
      tenantNamesById.set(tenant.id, tenant.displayName || tenant.slug || tenant.id);
    }
  }

  const tenantScopeOptions = [
    { value: '', label: m.credential_tenantScopeAll() },
    ...tenants
      .filter((entry) => Boolean(entry.tenant?.id))
      .map((entry) => ({
        value: entry.tenant?.id ?? '',
        label: entry.tenant?.displayName || entry.tenant?.slug || entry.tenant?.id || '',
      })),
  ];

  const expiryOptions = PAT_EXPIRY_OPTIONS.map((option: PatExpiryOption) => ({
    value: option,
    label: resolveExpiryOptionLabel(option, m),
  }));

  function handleDialogOpenChange(nextOpen: boolean) {
    if (!nextOpen && createPatMutation.isPending) {
      return;
    }
    setPatDialogOpen(nextOpen);
  }

  function handleOpenCreateDialog() {
    setRevealedSecretSource('create');
    setRevealedSecret(null);
    reset({ name: '', expiry: '90d' });
    setScopedTenantId('');
    setDraftScopes(null);
    setScopesTouched(false);
    setSyncedGrantableKey(null);
    setPatDialogOpen(true);
  }

  function onSubmitCreate(values: CreatePatFormValues) {
    if (grantableScopesQuery.isPending || grantableScopesQuery.isError) {
      return;
    }
    if (effectiveScopes.length === 0 || incompleteWorkspace) {
      setScopesTouched(true);
      return;
    }
    createPatMutation.mutate({ values, scopes: effectiveScopes, tenantId: effectiveScopedTenantId });
  }

  return (
    <>
      <SettingsSection
        title={m.account_patsSection()}
        action={
          <SectionAction data-sentry-unmask="" disabled={rotatePatMutation.isPending} onClick={handleOpenCreateDialog}>
            <Plus size={13} />
            {m.account_createPat()}
          </SectionAction>
        }
        footer={
          nextPageToken || prevPageToken ? (
            <CursorPagination
              prevPageToken={prevPageToken}
              nextPageToken={nextPageToken}
              loading={patsQuery.isFetching}
              prevLabel={m.common_prev()}
              nextLabel={m.common_next()}
              onNavigate={setPageToken}
            />
          ) : undefined
        }
      >
        {patsQuery.isPending ? (
          <SettingsRow>
            <div className="flex w-full items-center justify-between py-1">
              <div className="space-y-1.5">
                <Skeleton className="h-4 w-36" />
                <Skeleton className="h-3 w-48" />
              </div>
              <Skeleton className="h-6 w-20" />
            </div>
          </SettingsRow>
        ) : patsQuery.isError && (!patsQuery.data || isInvalidPageTokenError(patsQuery.error)) ? (
          <QueryErrorState
            compact
            error={patsQuery.error}
            onRetry={() => void patsQuery.refetch()}
            retrying={patsQuery.isFetching}
            onResetPage={() => setPageToken('')}
          />
        ) : (
          <>
            {patsQuery.isError && (
              <div className="p-3">
                <InlineRefreshErrorBanner
                  error={patsQuery.error}
                  onRetry={() => void patsQuery.refetch()}
                  retrying={patsQuery.isFetching}
                />
              </div>
            )}
            {pats.length === 0 ? (
              <SettingsRow>
                <span data-sentry-unmask="" className="text-[13px] text-ink-3">
                  {m.common_empty()}
                </span>
              </SettingsRow>
            ) : (
              <div
                aria-busy={patsQuery.isFetching || undefined}
                className={cn('transition-opacity', patsQuery.isPlaceholderData && 'opacity-60')}
              >
                {pats.map((pat) => {
                  const isRevoked = Boolean(pat.revokedAt);
                  const expiresDate = timestampToDate(pat.expiresAt);
                  const isExpired = Boolean(!isRevoked && expiresDate && expiresDate.getTime() <= renderedAtMs);
                  const statusTone = isRevoked ? 'neutral' : isExpired ? 'warning' : 'ok';
                  const statusLabel = isRevoked
                    ? m.common_revoked()
                    : isExpired
                      ? m.credential_expired()
                      : m.common_active();
                  const expiryText = pat.expiresAt
                    ? m.credential_expiresOn({ date: formatDate(pat.expiresAt, locale) })
                    : m.credential_expiryNever();
                  const scopedTenantName = pat.scopedTenantId
                    ? (tenantNamesById.get(pat.scopedTenantId) ?? pat.scopedTenantId)
                    : null;
                  const { visible, overflowCount } = summarizeVisibleScopes(pat.scopes);
                  const rotatingThis =
                    rotatePatMutation.isPending &&
                    pendingRowAction?.id === pat.id &&
                    pendingRowAction.kind === 'rotate';
                  const revokingThis =
                    revokePatMutation.isPending &&
                    pendingRowAction?.id === pat.id &&
                    pendingRowAction.kind === 'revoke';

                  return (
                    <SettingsRow
                      key={pat.id}
                      align="start"
                      stack="sm"
                      leading={<Key size={15} className="mt-0.5 text-ink-2" aria-hidden="true" />}
                      label={
                        <span className="inline-flex flex-wrap items-center gap-2">
                          <span>{pat.name}</span>
                          <Badge tone={statusTone} data-sentry-unmask="">
                            {statusLabel}
                          </Badge>
                          {scopedTenantName && (
                            <Badge tone="accent">{m.credential_tenantScopeLocked({ tenant: scopedTenantName })}</Badge>
                          )}
                        </span>
                      }
                      description={
                        <span className="flex flex-col gap-1.5">
                          <span>
                            {[
                              `${pat.tokenPrefix}…`,
                              formatDateTime(pat.createdAt, locale),
                              expiryText,
                              ...(pat.scopes.length > 0
                                ? [m.credential_scopeCount({ count: String(pat.scopes.length) })]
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
                                  title={pat.scopes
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
                      {!isRevoked && (
                        <div className="flex items-center gap-1.5">
                          {!isExpired && (
                            <Button
                              variant="ghost"
                              size="sm"
                              data-sentry-unmask=""
                              loading={rotatingThis}
                              disabled={rowBusy}
                              onClick={() => setConfirmRowAction({ id: pat.id, kind: 'rotate' })}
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
                            onClick={() => setConfirmRowAction({ id: pat.id, kind: 'revoke' })}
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
              ? m.account_rotatePatConfirmTitle()
              : m.account_revokePatConfirmTitle()}
          </span>
        }
        description={
          <span data-sentry-unmask="">
            {confirmRowAction?.kind === 'rotate' ? m.account_rotatePatConfirmDesc() : m.account_revokePatConfirmDesc()}
          </span>
        }
        confirmLabel={confirmRowAction?.kind === 'rotate' ? m.account_rotate() : m.account_revokeToken()}
        cancelLabel={m.common_cancel()}
        tone="danger"
        loading={confirmRowAction?.kind === 'rotate' ? rotatePatMutation.isPending : revokePatMutation.isPending}
        onConfirm={() => {
          if (!confirmRowAction) return;
          if (confirmRowAction.kind === 'rotate') {
            rotatePatMutation.mutate(confirmRowAction.id);
          } else {
            revokePatMutation.mutate(confirmRowAction.id);
          }
        }}
      />

      <Dialog
        open={patDialogOpen}
        onOpenChange={handleDialogOpenChange}
        title={
          <span data-sentry-unmask="">
            {revealedSecret && revealedSecretSource === 'rotate' ? m.account_rotatedPatTitle() : m.account_createPat()}
          </span>
        }
        mobilePresentation="sheet"
        closeLabel={m.common_close()}
        maxWidthClassName="max-w-[520px]"
        loading={createPatMutation.isPending}
      >
        {revealedSecret ? (
          <>
            <DialogBody className="flex flex-col gap-3">
              <CalloutBanner tone="warning">
                <span data-sentry-unmask="">{m.account_secretOnceNotice()}</span>
              </CalloutBanner>
              <div data-sentry-block="" className="flex items-center gap-2">
                <SecretInput
                  readOnly
                  value={revealedSecret}
                  aria-label={m.account_patsSection()}
                  className="flex-1"
                  inputClassName="font-mono text-[12.5px]"
                />
                <CopyButton value={revealedSecret} copyLabel={m.common_copy()} copiedLabel={m.common_copied()} />
              </div>
            </DialogBody>
            <DialogFooter>
              <Button variant="primary" size="sm" data-sentry-unmask="" onClick={() => setPatDialogOpen(false)}>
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
                htmlFor={patNameId}
                error={errors.name?.message}
                required
              >
                <Input
                  id={patNameId}
                  placeholder={m.account_patNamePlaceholder()}
                  disabled={createPatMutation.isPending}
                  aria-invalid={Boolean(errors.name)}
                  {...register('name')}
                />
              </FieldStack>

              {multiTenant && (
                <FieldStack
                  label={<span data-sentry-unmask="">{m.credential_tenantScopeLabel()}</span>}
                  htmlFor={patTenantScopeId}
                >
                  {myTenantsQuery.isPending ? (
                    <Skeleton className="h-9 w-full" />
                  ) : (
                    <Select
                      variant="field"
                      id={patTenantScopeId}
                      aria-label={m.credential_tenantScopeLabel()}
                      value={scopedTenantId}
                      disabled={createPatMutation.isPending}
                      options={tenantScopeOptions}
                      onValueChange={setScopedTenantId}
                    />
                  )}
                </FieldStack>
              )}

              <FieldStack
                label={<span data-sentry-unmask="">{m.credential_expirationLabel()}</span>}
                htmlFor={patExpiryId}
              >
                <Controller
                  control={control}
                  name="expiry"
                  render={({ field }) => (
                    <Select
                      variant="field"
                      id={patExpiryId}
                      name={field.name}
                      aria-label={m.credential_expirationLabel()}
                      value={field.value}
                      onValueChange={field.onChange}
                      disabled={createPatMutation.isPending}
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
                disabled={createPatMutation.isPending}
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
                disabled={createPatMutation.isPending}
                onClick={() => handleDialogOpenChange(false)}
              >
                {m.common_cancel()}
              </Button>
              <Button
                type="submit"
                variant="primary"
                size="sm"
                data-sentry-unmask=""
                loading={createPatMutation.isPending}
                disabled={
                  !watchedPatName.trim() ||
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
