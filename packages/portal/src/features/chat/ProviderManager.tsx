import { AcpProbeHealth, AcpUsageStatus, OwnerScope } from '@memoh/api-sdk';
import {
  AlertDialog,
  Badge,
  Button,
  CalloutBanner,
  Dialog,
  DialogBody,
  DialogFooter,
  FieldStack,
  Input,
  Select,
  SettingsSection,
  Skeleton,
} from '@memoh/ui';
import { useQueryClient } from '@tanstack/react-query';
import { Plus } from 'lucide-react';
import { useId, useMemo, useState } from 'react';
import { toast } from 'sonner';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { isTenantAccessRevokedError, isUnauthenticatedError } from '#shared/api/errors';
import { useCurrentTenantQuery } from '#shared/auth/useAuth';
import { useMessages } from '#shared/i18n';
import { useActiveTenantId, useActiveTenantUserId } from '#shared/session/tenantStore';
import { CatalogStatus, ModelPicker, ModelStatus, queryError } from './ModelPicker';
import { EffectiveCatalogList, ModelSettingsEditor } from './ModelSettingsEditor';
import { ProviderEditor } from './ProviderEditor';
import {
  buildModelSettingsInput,
  draftFromModelSpec,
  modelSettingsDefaults,
  validateModelSettingsDraft,
  type ModelOverrideRuleDraft,
} from './modelSettings';
import {
  acpUsageKey,
  CatalogManagementState,
  CatalogRefreshOperation,
  CatalogRefreshStatus,
  cloneTimestamp,
  compareTimestamps,
  editableConfig,
  formValueToAdmissionMode,
  httpConfig,
  isProviderConflictError,
  modelCatalogKey,
  modelOptions,
  protocolLabels,
  providerClient,
  providerKey,
  reconcileProviderUpdate,
  reconcileSavedCatalog,
  supportsChat,
  useAcpClientUsage,
  useCatalogRefresh,
  useChatProviders,
  useHttpModel,
  useModelCatalog,
  useProviderMutation,
  type CatalogTakeoverConfirmationInput,
  type CatalogTakeoverPreview,
  type LlmProvider,
  type ModelSelection,
  type SavedProvider,
  type Timestamp,
} from './providerApi';

type Action = 'toggle' | 'probe' | 'probeAcp' | 'transferScope' | 'delete';
type Panel =
  | { kind: 'edit'; provider?: LlmProvider }
  | { kind: 'probe'; provider: LlmProvider; selection?: ModelSelection }
  | { kind: 'fill'; providerId: string }
  | { kind: 'takeover'; providerId: string; preview: CatalogTakeoverPreview; stale?: boolean }
  | { kind: 'catalog' | 'usage' | 'delete'; provider: LlmProvider };
type ActionInput = {
  action: Action;
  providerId: string;
  enabled: boolean;
  model: string;
  targetScope?: OwnerScope;
  expectedUpdatedAt?: Timestamp;
};
interface ProbeResult {
  ok: boolean;
  model: string;
  elapsedMs: bigint;
}
interface AcpProbeResult {
  acpProbed: true;
  provider?: LlmProvider;
}
interface ScopeTransferResult {
  scopeTransferred: true;
  provider?: LlmProvider;
}

function canFillWindows(provider: LlmProvider) {
  return (
    provider.enabled &&
    !!httpConfig(provider) &&
    provider.hasModelCatalog &&
    provider.models.some(({ id, contextWindow }) => !!id && contextWindow === undefined)
  );
}

export function ProviderManager() {
  const m = useMessages();
  const tenantId = useActiveTenantId();
  const userId = useActiveTenantUserId();
  if (!tenantId || !userId) return <p>{m.tenant_noTenantTitle()}</p>;
  return <ProviderList key={`${userId}:${tenantId}`} tenantId={tenantId} userId={userId} />;
}

function ProviderList({ tenantId, userId }: { tenantId: string; userId: string }) {
  const m = useMessages();
  const labels = protocolLabels(m);
  const queryClient = useQueryClient();
  const providers = useChatProviders();
  const tenant = useCurrentTenantQuery();
  const role = tenant.data?.myRole;
  const manager = role === 'OWNER' || role === 'ADMIN';
  const writable = tenant.isSuccess && manager;
  const { formatError } = usePortalErrorFormatter();
  const [panel, setPanel] = useState<Panel | null>(null);
  const tenantError = queryError(tenant);
  if (panel && !writable && panel.kind !== 'catalog' && panel.kind !== 'usage') {
    // Only an existing editor can survive a transient loss of role confirmation.
    const paused = panel.kind === 'edit' && manager && tenant.isError;
    if (!paused || isUnauthenticatedError(tenant.error) || isTenantAccessRevokedError(tenant.error)) setPanel(null);
  }

  function closePanel() {
    setPanel((open) => (open === panel ? null : open));
  }

  const fillProvider = panel?.kind === 'fill' && providers.data?.find(({ id }) => id === panel.providerId);
  const takeoverProvider = panel?.kind === 'takeover' && providers.data?.find(({ id }) => id === panel.providerId);
  const catalogProvider =
    panel?.kind === 'catalog'
      ? (providers.data?.find(({ id }) => id === panel.provider.id) ?? panel.provider)
      : undefined;
  const probe = useHttpModel(
    providers,
    writable && panel?.kind === 'probe' ? (panel.selection ?? { providerId: panel.provider.id }) : undefined,
    'probe',
  );
  const modelInputId = useId();

  const listKey = providerKey(tenantId, userId);
  const listFilter = { queryKey: listKey, exact: true };
  function updateList(provider?: LlmProvider, creating = false) {
    return reconcileProviderUpdate(queryClient, tenantId, userId, provider, creating);
  }

  function reloadCatalog(providerId: string) {
    void queryClient.invalidateQueries({ queryKey: modelCatalogKey(tenantId, userId, providerId), exact: true });
  }

  const { refresh, refreshing } = useCatalogRefresh(tenantId, userId, {
    onSuccess({ provider, filledContextWindows, preview, status }, { providerId, modelsDevSource, operation }) {
      if (
        (status === CatalogRefreshStatus.TAKEOVER_REQUIRED || status === CatalogRefreshStatus.PREVIEW_READY) &&
        preview
      ) {
        if (provider) {
          if (!updateList(provider)) return;
        } else if (preview.expectedUpdatedAt) {
          const cached = queryClient
            .getQueryState<LlmProvider[]>(listKey)
            ?.data?.find((item) => item.id === providerId)?.updatedAt;
          if (cached && compareTimestamps(preview.expectedUpdatedAt, cached) < 0) return;
        }
        setPanel({ kind: 'takeover', providerId, preview, stale: false });
        return;
      }
      if (
        modelsDevSource ||
        operation === CatalogRefreshOperation.SUPPLEMENT ||
        operation === CatalogRefreshOperation.CONFIRM_TAKEOVER
      ) {
        closePanel();
      }
      if (!updateList(provider)) return;
      reloadCatalog(providerId);
      if (operation === CatalogRefreshOperation.CONFIRM_TAKEOVER) {
        toast.success(m.chat_provider_takeoverConfirmed());
      } else if (modelsDevSource || operation === CatalogRefreshOperation.SUPPLEMENT) {
        if (filledContextWindows) toast.success(m.chat_provider_windowsFilled({ count: filledContextWindows }));
        else toast.info(m.chat_provider_noWindowMatches());
      } else if (provider?.hasModelCatalog && !provider.models.length) toast.info(m.chat_model_empty());
      else toast.success(m.chat_provider_refreshed());
    },
    onError(error, { providerId, afterSave, operation }) {
      if (afterSave) reloadCatalog(providerId);
      if (isProviderConflictError(error)) {
        void queryClient.invalidateQueries(listFilter);
        reloadCatalog(providerId);
        if (operation === CatalogRefreshOperation.CONFIRM_TAKEOVER) {
          setPanel((current) =>
            current?.kind === 'takeover' && current.providerId === providerId ? { ...current, stale: true } : current,
          );
          toast.error(m.chat_provider_takeoverPreviewStale());
          return;
        }
      }
      toast.error(afterSave ? m.chat_provider_savedRefreshFailed() : m.chat_provider_refreshFailed(), {
        description: formatError(error),
      });
    },
  });

  function saved(result: SavedProvider) {
    closePanel();
    const { provider, providerId, discoverModels } = result;
    if (!updateList(provider, !providerId)) return;
    const id = provider?.id || providerId;
    if (id) reconcileSavedCatalog(queryClient, modelCatalogKey(tenantId, userId, id), result);
    if (discoverModels) {
      if (id) {
        refresh({
          providerId: id,
          afterSave: true,
          operation: CatalogRefreshOperation.DISCOVER,
          expectedUpdatedAt: cloneTimestamp(provider?.updatedAt),
        });
      } else toast.error(m.chat_provider_savedRefreshFailed());
    }
  }

  const execute = useProviderMutation<
    ActionInput,
    ProbeResult | AcpProbeResult | ScopeTransferResult | SavedProvider | undefined
  >(
    tenantId,
    async ({ action, providerId, enabled, model, targetScope, expectedUpdatedAt }, options) => {
      if (action === 'probe') {
        const {
          ok,
          model: testedModel,
          elapsedMs,
        } = await providerClient.probeProvider({ providerId, model }, options);
        return { ok, model: testedModel, elapsedMs };
      }
      if (action === 'probeAcp') {
        const result = await providerClient.probeAcpProvider({ providerId }, options);
        return { acpProbed: true, provider: result.provider };
      }
      if (action === 'transferScope' && targetScope !== undefined) {
        const result = await providerClient.transferProviderScope({ providerId, targetScope }, options);
        return { scopeTransferred: true, provider: result.provider };
      }
      if (action === 'delete') {
        await providerClient.deleteProvider({ providerId }, options);
        return undefined;
      }
      const result = await providerClient.updateProvider(
        {
          providerId,
          enabled: !enabled,
          expectedUpdatedAt: cloneTimestamp(expectedUpdatedAt),
        },
        options,
      );
      return { providerId, ...result };
    },
    {
      onSuccess(result, { providerId }) {
        if (!result) {
          closePanel();
          void queryClient.cancelQueries(listFilter);
          queryClient.setQueryData<LlmProvider[]>(listKey, (list) => list?.filter((item) => item.id !== providerId));
          queryClient.removeQueries({ queryKey: modelCatalogKey(tenantId, userId, providerId) });
          void queryClient.invalidateQueries(listFilter);
        } else if ('acpProbed' in result) {
          if (result.provider) updateList(result.provider);
          reloadCatalog(providerId);
          toast.success(m.chat_provider_acpProbed());
        } else if ('scopeTransferred' in result) {
          if (result.provider) updateList(result.provider);
          toast.success(m.chat_provider_scopeTransferred());
        } else if ('ok' in result) {
          if (result.ok) {
            toast.success(m.chat_provider_connected({ model: result.model, ms: String(result.elapsedMs) }));
            closePanel();
          } else {
            toast.error(m.chat_provider_failed());
          }
        } else {
          saved(result);
        }
      },
      onError(error) {
        if (isProviderConflictError(error)) {
          void queryClient.invalidateQueries(listFilter);
        }
        toast.error(formatError(error));
      },
    },
  );

  function run(action: Action, provider: LlmProvider, model = '', targetScope?: OwnerScope) {
    if (!writable || execute.isPending || refreshing.includes(provider.id) || !editableConfig(provider)) return;
    void execute.submit({
      action,
      providerId: provider.id,
      enabled: provider.enabled,
      model,
      targetScope,
      expectedUpdatedAt: cloneTimestamp(provider.updatedAt),
    });
  }

  return (
    <SettingsSection
      unframed
      action={
        writable && (
          <Button variant="primary" size="sm" disabled={execute.isPending} onClick={() => setPanel({ kind: 'edit' })}>
            <Plus size={14} aria-hidden="true" />
            {m.chat_provider_add()}
          </Button>
        )
      }
    >
      {(tenant.isPending || providers.isPending) && <Skeleton className="h-20 w-full" />}
      {panel?.kind !== 'edit' && tenantError}
      {queryError(providers)}
      {providers.data && (
        <ul className="divide-y divide-card-border rounded-[var(--radius-card)] border border-card-border bg-surface">
          {!providers.data.length && <li className="p-6 text-center text-sm text-ink-2">{m.chat_provider_empty()}</li>}
          {providers.data.map((provider) => {
            const config = httpConfig(provider);
            const editable = editableConfig(provider);
            const acpCfg = provider.protocolConfig.case === 'acp' ? provider.protocolConfig.value : undefined;
            const isAcp = !!acpCfg;
            const model = config ? config.value.defaultModel : acpCfg?.defaultConfigOverrides['model'];
            const discovering = refreshing.includes(provider.id);
            const busy = execute.isPending || discovering;
            return (
              <li key={provider.id} className="flex flex-wrap items-center gap-2 p-3.5">
                <div className="min-w-0 flex-[1_1_14rem]">
                  <div className="flex flex-wrap items-center gap-2 text-sm font-medium">
                    <span className="break-all">{provider.displayName}</span>
                    <Badge tone={provider.enabled ? 'ok' : 'neutral'}>
                      {provider.enabled ? m.common_enabled() : m.common_disabled()}
                    </Badge>
                    <Badge tone={provider.ownerScope === OwnerScope.USER ? 'accent' : 'neutral'}>
                      {provider.ownerScope === OwnerScope.USER
                        ? m.chat_provider_scopeUser()
                        : m.chat_provider_scopeTenant()}
                    </Badge>
                    {config && provider.catalogState === CatalogManagementState.LEGACY && (
                      <Badge tone="warning">{m.chat_provider_catalogStateLegacy()}</Badge>
                    )}
                    {config && provider.catalogState === CatalogManagementState.LAYERED && (
                      <Badge tone="ok">{m.chat_provider_catalogStateLayered()}</Badge>
                    )}
                    {acpCfg && acpCfg.environmentOnline !== undefined && (
                      <Badge tone={acpCfg.environmentOnline ? 'ok' : 'warning'}>
                        {acpCfg.environmentOnline ? m.chat_provider_acpOnline() : m.chat_provider_acpOffline()}
                      </Badge>
                    )}
                    {acpCfg && acpCfg.lastProbe && (
                      <Badge
                        tone={
                          acpCfg.lastProbe.status === AcpProbeHealth.HEALTHY
                            ? 'ok'
                            : acpCfg.lastProbe.status === AcpProbeHealth.FAILED ||
                                acpCfg.lastProbe.status === AcpProbeHealth.OFFLINE
                              ? 'danger'
                              : 'neutral'
                        }
                      >
                        {acpProbeHealthLabel(m, acpCfg.lastProbe.status)}
                      </Badge>
                    )}
                  </div>
                  <div className="mt-1 flex flex-wrap gap-x-3 text-[12.5px] text-ink-2">
                    <span>{config ? labels[config.case] : isAcp ? labels.acp : m.chat_provider_unknown()}</span>
                    {model && <span className="break-all font-mono">{model}</span>}
                    {acpCfg && <span className="break-all font-mono">{acpCfg.command}</span>}
                    {acpCfg && (acpCfg.environmentName || acpCfg.environmentId) && (
                      <span className="break-all">{acpCfg.environmentName || acpCfg.environmentId}</span>
                    )}
                    {config && provider.hasModelCatalog && provider.models.length > 0 && (
                      <span>{m.chat_provider_modelCount({ count: provider.models.length })}</span>
                    )}
                    {config && (provider.modelSettings?.extraModelIds.length ?? 0) > 0 && (
                      <Badge tone="neutral">
                        {m.chat_provider_extraCount({ count: provider.modelSettings!.extraModelIds.length })}
                      </Badge>
                    )}
                    {config && (provider.modelSettings?.modelOverrides.length ?? 0) > 0 && (
                      <Badge tone="neutral">
                        {m.chat_provider_ruleCount({ count: provider.modelSettings!.modelOverrides.length })}
                      </Badge>
                    )}
                    {config && provider.hasModelCatalog && !provider.models.length && (
                      <span>{m.chat_model_empty()}</span>
                    )}
                    {config && !provider.hasModelCatalog && (
                      <span className="[overflow-wrap:anywhere]">{m.chat_model_noCatalog()}</span>
                    )}
                    {config &&
                      provider.hasModelCatalog &&
                      provider.models.length > 0 &&
                      !provider.models.some((spec) => (!model || spec.id === model) && supportsChat(spec)) && (
                        <span>{m.chat_model_window()}</span>
                      )}
                    {config?.case === 'deepSeekResponses' &&
                      provider.hasModelCatalog &&
                      provider.models.length > 0 &&
                      provider.models.some((spec) => (!model || spec.id === model) && supportsChat(spec)) &&
                      !provider.models.some(
                        (spec) =>
                          (!model || spec.id === model) &&
                          supportsChat(spec) &&
                          modelOptions(config.case, spec).levels.length > 0,
                      ) && <span>{m.chat_model_effortRefresh()}</span>}
                    {(!editable || provider.readOnly || (tenant.isSuccess && !manager)) && (
                      <span>{m.chat_provider_readOnly()}</span>
                    )}
                  </div>
                </div>
                {(isAcp || config) && (
                  <div className="flex flex-wrap gap-1">
                    <Button size="xs" variant="ghost" onClick={() => setPanel({ kind: 'catalog', provider })}>
                      {m.chat_provider_catalog()}
                    </Button>
                    {isAcp && (
                      <Button size="xs" variant="ghost" onClick={() => setPanel({ kind: 'usage', provider })}>
                        {m.chat_provider_acpUsage()}
                      </Button>
                    )}
                  </div>
                )}
                {writable && editable && !provider.readOnly && (
                  <div className="flex flex-wrap gap-1">
                    <Button size="xs" disabled={busy} onClick={() => setPanel({ kind: 'edit', provider })}>
                      {m.common_edit()}
                    </Button>
                    <Button
                      size="xs"
                      variant="ghost"
                      disabled={busy}
                      loading={
                        execute.isPending &&
                        execute.variables?.action === 'transferScope' &&
                        execute.variables?.providerId === provider.id
                      }
                      onClick={() =>
                        run(
                          'transferScope',
                          provider,
                          '',
                          provider.ownerScope === OwnerScope.USER ? OwnerScope.TENANT : OwnerScope.USER,
                        )
                      }
                    >
                      {provider.ownerScope === OwnerScope.USER
                        ? m.chat_provider_transferToTeam()
                        : m.chat_provider_transferToPersonal()}
                    </Button>
                    {isAcp && (
                      <Button
                        size="xs"
                        variant="ghost"
                        disabled={busy || !provider.enabled}
                        loading={
                          execute.isPending &&
                          execute.variables?.action === 'probeAcp' &&
                          execute.variables?.providerId === provider.id
                        }
                        onClick={() => run('probeAcp', provider)}
                      >
                        {m.chat_provider_acpProbe()}
                      </Button>
                    )}
                    {config && (
                      <>
                        <Button
                          size="xs"
                          variant="ghost"
                          disabled={busy || !provider.enabled}
                          loading={discovering}
                          onClick={() =>
                            refresh({
                              providerId: provider.id,
                              operation: CatalogRefreshOperation.DISCOVER,
                              expectedUpdatedAt: cloneTimestamp(provider.updatedAt),
                            })
                          }
                        >
                          {m.chat_provider_refresh()}
                        </Button>
                        {canFillWindows(provider) && (
                          <Button
                            size="xs"
                            variant="ghost"
                            disabled={busy}
                            onClick={() => setPanel({ kind: 'fill', providerId: provider.id })}
                          >
                            {m.chat_provider_fillWindows()}
                          </Button>
                        )}
                        <Button
                          size="xs"
                          variant="ghost"
                          disabled={busy || !provider.enabled}
                          onClick={() => setPanel({ kind: 'probe', provider })}
                        >
                          {m.chat_provider_probe()}
                        </Button>
                      </>
                    )}
                    <Button
                      size="xs"
                      variant="ghost"
                      disabled={busy}
                      loading={
                        execute.isPending &&
                        execute.variables?.action === 'toggle' &&
                        execute.variables?.providerId === provider.id
                      }
                      onClick={() => run('toggle', provider)}
                    >
                      {provider.enabled ? m.chat_provider_disable() : m.chat_provider_enable()}
                    </Button>
                    <Button
                      size="xs"
                      variant="dangerGhost"
                      disabled={busy}
                      onClick={() => setPanel({ kind: 'delete', provider })}
                    >
                      {m.common_delete()}
                    </Button>
                  </div>
                )}
              </li>
            );
          })}
        </ul>
      )}
      {panel?.kind === 'edit' && (
        <ProviderEditor
          tenantId={tenantId}
          provider={panel.provider}
          refreshError={tenantError}
          onClose={closePanel}
          onSaved={saved}
        />
      )}
      {writable && panel?.kind === 'delete' && (
        <AlertDialog
          open
          title={m.chat_provider_delete()}
          description={m.chat_provider_deleteHint()}
          detail={panel.provider.displayName}
          confirmLabel={m.common_delete()}
          loading={execute.isPending}
          onOpenChange={(open) => !open && closePanel()}
          onConfirm={() => run('delete', panel.provider)}
        />
      )}
      {catalogProvider &&
        (httpConfig(catalogProvider) ? (
          <HttpCatalog
            provider={catalogProvider}
            writable={writable && !!editableConfig(catalogProvider) && !catalogProvider.readOnly}
            busy={execute.isPending || refreshing.includes(catalogProvider.id)}
            refreshing={refreshing.includes(catalogProvider.id)}
            onRefresh={() =>
              refresh({
                providerId: catalogProvider.id,
                operation: CatalogRefreshOperation.DISCOVER,
                expectedUpdatedAt: cloneTimestamp(catalogProvider.updatedAt),
              })
            }
            onEdit={() => setPanel({ kind: 'edit', provider: catalogProvider })}
            close={closePanel}
          />
        ) : (
          <AcpCatalog provider={catalogProvider} close={closePanel} />
        ))}
      {panel?.kind === 'usage' && (
        <AcpUsageDialog tenantId={tenantId} userId={userId} provider={panel.provider} close={closePanel} />
      )}
      {writable && fillProvider && canFillWindows(fillProvider) && (
        <FillContextWindows
          provider={fillProvider}
          busy={execute.isPending || refreshing.includes(fillProvider.id)}
          close={closePanel}
          onFill={(modelsDevSource) =>
            refresh({
              providerId: fillProvider.id,
              operation: CatalogRefreshOperation.SUPPLEMENT,
              modelsDevSource: modelsDevSource || undefined,
              expectedUpdatedAt: cloneTimestamp(fillProvider.updatedAt),
            })
          }
        />
      )}
      {writable && panel?.kind === 'takeover' && takeoverProvider && (
        <CatalogTakeoverDialog
          key={panel.providerId}
          provider={takeoverProvider}
          preview={panel.preview}
          stale={!!panel.stale}
          busy={execute.isPending || refreshing.includes(takeoverProvider.id)}
          close={closePanel}
          onRefreshPreview={() =>
            refresh({
              providerId: takeoverProvider.id,
              operation: CatalogRefreshOperation.PREVIEW_TAKEOVER,
              expectedUpdatedAt: cloneTimestamp(takeoverProvider.updatedAt),
            })
          }
          onConfirm={(confirmation) =>
            refresh({
              providerId: takeoverProvider.id,
              operation: CatalogRefreshOperation.CONFIRM_TAKEOVER,
              expectedUpdatedAt: cloneTimestamp(panel.preview.expectedUpdatedAt ?? takeoverProvider.updatedAt),
              confirmation,
            })
          }
        />
      )}
      {writable && panel?.kind === 'probe' && (
        <Dialog
          open
          title={m.chat_provider_probe()}
          description={panel.provider.displayName}
          loading={execute.isPending}
          onOpenChange={(open) => !open && closePanel()}
        >
          <DialogBody>
            <FieldStack label={m.chat_provider_probeModel()} htmlFor={modelInputId} hint={m.chat_provider_probeHint()}>
              <ModelStatus target={probe} />
              <ModelPicker
                field
                id={modelInputId}
                disabled={execute.isPending}
                target={probe}
                onChange={(selection) => setPanel({ ...panel, selection })}
              />
            </FieldStack>
          </DialogBody>
          <DialogFooter>
            <Button variant="ghost" disabled={execute.isPending} onClick={closePanel}>
              {m.common_cancel()}
            </Button>
            <Button
              variant="primary"
              loading={execute.isPending}
              disabled={!probe.valid}
              onClick={() => {
                if (probe.canSubmit()) run('probe', panel.provider, probe.model.trim());
              }}
            >
              {m.chat_provider_probe()}
            </Button>
          </DialogFooter>
        </Dialog>
      )}
    </SettingsSection>
  );
}

function FillContextWindows({
  provider,
  busy,
  close,
  onFill,
}: {
  provider: LlmProvider;
  busy: boolean;
  close: () => void;
  onFill: (source: string) => void;
}) {
  const m = useMessages();
  const id = useId();
  const [source, setSource] = useState('');
  const key = source.trim();
  return (
    <Dialog
      open
      title={m.chat_provider_fillWindows()}
      description={provider.displayName}
      mobilePresentation="sheet"
      loading={busy}
      onOpenChange={(open) => !open && close()}
    >
      <form
        className="flex min-h-0 flex-col"
        onSubmit={(event) => {
          event.preventDefault();
          if (!busy) onFill(key);
        }}
      >
        <DialogBody>
          <FieldStack label={m.chat_provider_windowSource()} htmlFor={id} hint={m.chat_provider_fillWindowsAutoHint()}>
            <Input
              id={id}
              value={source}
              placeholder={m.chat_provider_windowSourceOptionalPlaceholder()}
              autoComplete="off"
              autoCapitalize="none"
              spellCheck={false}
              disabled={busy}
              onChange={(event) => setSource(event.target.value)}
            />
            <div className="flex flex-wrap gap-1">
              {['openai', 'deepseek', 'google', 'anthropic', 'openrouter'].map((value) => (
                <Button
                  key={value}
                  type="button"
                  size="xs"
                  variant={key === value ? 'secondary' : 'ghost'}
                  aria-pressed={key === value}
                  disabled={busy}
                  onClick={() => setSource(key === value ? '' : value)}
                >
                  {value}
                </Button>
              ))}
            </div>
          </FieldStack>
        </DialogBody>
        <DialogFooter>
          <Button type="button" variant="ghost" disabled={busy} onClick={close}>
            {m.common_cancel()}
          </Button>
          <Button type="submit" variant="primary" loading={busy} disabled={busy}>
            {m.chat_provider_fillWindows()}
          </Button>
        </DialogFooter>
      </form>
    </Dialog>
  );
}

function CatalogTakeoverDialog({
  provider,
  preview,
  stale,
  busy,
  close,
  onRefreshPreview,
  onConfirm,
}: {
  provider: LlmProvider;
  preview: CatalogTakeoverPreview;
  stale: boolean;
  busy: boolean;
  close: () => void;
  onRefreshPreview: () => void;
  onConfirm: (confirmation: CatalogTakeoverConfirmationInput) => void;
}) {
  const m = useMessages();
  const id = useId();
  const config = httpConfig(provider);
  const protocol = config?.case ?? 'responses';
  const initial = useMemo(() => modelSettingsDefaults(provider.modelSettings), [provider.modelSettings]);
  const [extraModelIds, setExtraModelIds] = useState<string[]>(() => initial.extraModelIds);
  const [modelOverrides, setModelOverrides] = useState<ModelOverrideRuleDraft[]>(() => initial.modelOverrides);
  const [admissionChoice, setAdmissionChoice] = useState<'' | 'open' | 'empty' | 'restricted'>('');
  const [submitAttempted, setSubmitAttempted] = useState(false);

  const legacySpecMap = useMemo(() => new Map(provider.models.map((spec) => [spec.id, spec])), [provider.models]);
  const validation = useMemo(
    () => validateModelSettingsDraft(extraModelIds, modelOverrides, protocol, m),
    [extraModelIds, m, modelOverrides, protocol],
  );

  const hasAnyDiff =
    preview.addedModelIds.length > 0 ||
    preview.removedModelIds.length > 0 ||
    preview.changedModelIds.length > 0 ||
    preview.legacyManualModelIds.length > 0;

  function toggleKeepExtra(modelId: string) {
    setExtraModelIds((prev) =>
      prev.some((entry) => entry.trim() === modelId)
        ? prev.filter((entry) => entry.trim() !== modelId)
        : [...prev, modelId],
    );
  }

  function convertLegacyToRule(modelId: string) {
    if (modelOverrides.some((rule) => rule.literal && rule.pattern.trim() === modelId)) return;
    const spec = legacySpecMap.get(modelId);
    const draft = spec
      ? draftFromModelSpec(spec, protocol)
      : draftFromModelSpec(
          { $typeName: 'memoh.llmrequests.v1.ModelSpec', id: modelId, displayName: '', serviceTiers: [] },
          protocol,
        );
    setModelOverrides((prev) => [...prev, draft]);
  }

  function submit(event: React.FormEvent<HTMLFormElement>) {
    event.preventDefault();
    setSubmitAttempted(true);
    if (busy || stale || validation.hasErrors) return;
    const built = buildModelSettingsInput(extraModelIds, modelOverrides);
    const admissionMode = formValueToAdmissionMode(admissionChoice);
    onConfirm({
      previewToken: preview.previewToken,
      extraModelIds: built.extraModelIds,
      modelOverrides: built.modelOverrides,
      admissionMode,
    });
  }

  return (
    <Dialog
      open
      size="xl"
      mobilePresentation="sheet"
      title={m.chat_provider_takeoverTitle()}
      description={provider.displayName}
      loading={busy}
      onOpenChange={(open) => !open && close()}
    >
      <form className="flex min-h-0 flex-1 flex-col" noValidate onSubmit={submit}>
        <DialogBody>
          <div className="grid min-w-0 gap-4">
            <p className="text-[13px] leading-relaxed text-ink-2">{m.chat_provider_takeoverHint()}</p>
            {stale && (
              <CalloutBanner
                tone="warning"
                description={m.chat_provider_takeoverPreviewStale()}
                action={
                  <Button type="button" size="xs" variant="secondary" disabled={busy} onClick={onRefreshPreview}>
                    {m.chat_provider_takeoverPreview()}
                  </Button>
                }
              />
            )}
            {preview.defaultModelChanged && (
              <CalloutBanner tone="warning" description={m.chat_provider_takeoverDefaultChanged()} />
            )}
            {!hasAnyDiff ? (
              <p className="text-[13px] text-ink-2">{m.chat_provider_takeoverNoChanges()}</p>
            ) : (
              <div className="grid gap-3 text-[13px]">
                {preview.addedModelIds.length > 0 && (
                  <FieldStack label={m.chat_provider_takeoverAdded({ count: preview.addedModelIds.length })}>
                    <div className="flex flex-wrap gap-1.5">
                      {preview.addedModelIds.map((modelId) => (
                        <Badge key={modelId} tone="ok">
                          <code className="font-mono">{modelId}</code>
                        </Badge>
                      ))}
                    </div>
                  </FieldStack>
                )}
                {preview.removedModelIds.length > 0 && (
                  <FieldStack label={m.chat_provider_takeoverRemoved({ count: preview.removedModelIds.length })}>
                    <div className="flex flex-wrap gap-1.5">
                      {preview.removedModelIds.map((modelId) => (
                        <Badge key={modelId} tone="danger">
                          <code className="font-mono">{modelId}</code>
                        </Badge>
                      ))}
                    </div>
                  </FieldStack>
                )}
                {preview.changedModelIds.length > 0 && (
                  <FieldStack label={m.chat_provider_takeoverChanged({ count: preview.changedModelIds.length })}>
                    <div className="flex flex-wrap gap-1.5">
                      {preview.changedModelIds.map((modelId) => (
                        <Badge key={modelId} tone="warning">
                          <code className="font-mono">{modelId}</code>
                        </Badge>
                      ))}
                    </div>
                  </FieldStack>
                )}
                {preview.legacyManualModelIds.length > 0 && (
                  <FieldStack
                    label={m.chat_provider_takeoverLegacyManual({ count: preview.legacyManualModelIds.length })}
                  >
                    <ul className="divide-y divide-card-border rounded-control border border-card-border bg-surface">
                      {preview.legacyManualModelIds.map((modelId) => {
                        const keptExtra = extraModelIds.some((entry) => entry.trim() === modelId);
                        const hasRule = modelOverrides.some((rule) => rule.literal && rule.pattern.trim() === modelId);
                        return (
                          <li key={modelId} className="flex flex-wrap items-center justify-between gap-2 px-3 py-2">
                            <code className="min-w-0 flex-1 break-all font-mono text-[12.5px] text-ink">{modelId}</code>
                            <div className="flex flex-wrap items-center gap-1.5">
                              <Button
                                type="button"
                                size="xs"
                                variant={keptExtra ? 'secondary' : 'ghost'}
                                aria-pressed={keptExtra}
                                disabled={busy}
                                onClick={() => toggleKeepExtra(modelId)}
                              >
                                {m.chat_provider_takeoverKeepExtra()}
                              </Button>
                              <Button
                                type="button"
                                size="xs"
                                variant={hasRule ? 'secondary' : 'ghost'}
                                disabled={busy || hasRule}
                                onClick={() => convertLegacyToRule(modelId)}
                              >
                                {m.chat_provider_takeoverConvertRule()}
                              </Button>
                            </div>
                          </li>
                        );
                      })}
                    </ul>
                  </FieldStack>
                )}
              </div>
            )}
            <FieldStack label={m.chat_provider_admissionMode()} htmlFor={`${id}-takeover-admission`}>
              <Select
                id={`${id}-takeover-admission`}
                variant="field"
                disabled={busy}
                value={admissionChoice}
                onValueChange={(value) => setAdmissionChoice(value as '' | 'open' | 'empty' | 'restricted')}
                options={[
                  {
                    value: '',
                    label: m.chat_provider_admissionKeep({
                      mode: m.chat_provider_admissionRestricted(),
                    }),
                  },
                  { value: 'restricted', label: m.chat_provider_admissionRestricted() },
                  { value: 'open', label: m.chat_provider_admissionOpen() },
                  { value: 'empty', label: m.chat_provider_admissionEmpty() },
                ]}
              />
            </FieldStack>
            <ModelSettingsEditor
              protocol={protocol}
              extraModelIds={extraModelIds}
              modelOverrides={modelOverrides}
              savedCatalogModels={provider.models}
              savedModelSettings={provider.modelSettings}
              validation={validation}
              showRequiredErrors={submitAttempted}
              disabled={busy}
              onExtraModelIdsChange={setExtraModelIds}
              onModelOverridesChange={setModelOverrides}
            />
          </div>
        </DialogBody>
        <DialogFooter>
          <Button type="button" variant="ghost" disabled={busy} onClick={close}>
            {m.common_cancel()}
          </Button>
          <Button type="button" variant="secondary" disabled={busy} onClick={onRefreshPreview}>
            {m.chat_provider_takeoverPreview()}
          </Button>
          <Button type="submit" variant="primary" loading={busy} disabled={busy || stale}>
            {m.chat_provider_takeoverConfirm()}
          </Button>
        </DialogFooter>
      </form>
    </Dialog>
  );
}

function HttpCatalog({
  provider,
  writable,
  busy,
  refreshing,
  onRefresh,
  onEdit,
  close,
}: {
  provider: LlmProvider;
  writable: boolean;
  busy: boolean;
  refreshing: boolean;
  onRefresh: () => void;
  onEdit: () => void;
  close: () => void;
}) {
  const m = useMessages();
  const config = httpConfig(provider);
  const { query } = useModelCatalog(provider.id, 'http');
  const http = query.data?.case === 'http' ? query.data.value : undefined;
  const models = http?.catalog?.models ?? [];
  const knownCount = http?.projection?.knownModels.length || (http?.catalog ? models.length : provider.models.length);
  return (
    <Dialog
      open
      size="xl"
      mobilePresentation="sheet"
      title={m.chat_provider_effectiveCatalog({ count: knownCount })}
      description={provider.displayName}
      closeLabel={m.common_close()}
      onOpenChange={(open) => {
        if (!open) close();
      }}
    >
      <DialogBody>
        <CatalogStatus query={query} />
        {http && config && (
          <div className="grid gap-3 text-[13px]">
            {http.defaultModel && (
              <FieldStack label={m.chat_provider_model()}>
                <span className="break-all font-mono">{http.defaultModel}</span>
              </FieldStack>
            )}
            {http.catalog || http.projection ? (
              <EffectiveCatalogList
                protocol={config.case}
                models={models}
                modelSettings={http.modelSettings ?? provider.modelSettings}
                projection={http.projection}
              />
            ) : (
              <p className="text-ink-2 [overflow-wrap:anywhere]">{m.chat_model_noCatalog()}</p>
            )}
          </div>
        )}
      </DialogBody>
      <DialogFooter>
        {writable && (
          <>
            <Button variant="ghost" disabled={busy || !provider.enabled} loading={refreshing} onClick={onRefresh}>
              {m.chat_provider_refresh()}
            </Button>
            <Button variant="secondary" disabled={busy} onClick={onEdit}>
              {m.common_edit()}
            </Button>
          </>
        )}
        <Button variant="primary" onClick={close}>
          {m.common_close()}
        </Button>
      </DialogFooter>
    </Dialog>
  );
}

function AcpCatalog({ provider, close }: { provider: LlmProvider; close: () => void }) {
  const m = useMessages();
  const { query } = useModelCatalog(provider.id, 'acp');
  const acp = query.data?.case === 'acp' ? query.data.value : undefined;
  const option = acp?.modelOption;
  const acpCfg = provider.protocolConfig.case === 'acp' ? provider.protocolConfig.value : undefined;
  const caps = acpCfg?.probedCapabilities;
  const lastProbe = acpCfg?.lastProbe;
  const cachedOptions = acpCfg?.cachedConfigOptions ?? [];
  return (
    <Dialog
      open
      title={m.chat_provider_catalog()}
      description={provider.displayName}
      closeLabel={m.common_close()}
      onOpenChange={(open) => {
        if (!open) close();
      }}
    >
      <DialogBody>
        <CatalogStatus query={query} />
        {(acp || acpCfg) && (
          <div className="grid gap-3 text-[13px] [overflow-wrap:anywhere]">
            {lastProbe && (
              <FieldStack label={m.chat_provider_acpProbe()}>
                <div className="flex flex-wrap items-center gap-2">
                  <Badge
                    tone={
                      lastProbe.status === AcpProbeHealth.HEALTHY
                        ? 'ok'
                        : lastProbe.status === AcpProbeHealth.FAILED || lastProbe.status === AcpProbeHealth.OFFLINE
                          ? 'danger'
                          : 'neutral'
                    }
                  >
                    {acpProbeHealthLabel(m, lastProbe.status)}
                  </Badge>
                  {lastProbe.latencyMs > 0n && <span className="text-ink-2">{String(lastProbe.latencyMs)} ms</span>}
                  {lastProbe.workingDirectory && (
                    <code className="text-xs text-ink-2">{lastProbe.workingDirectory}</code>
                  )}
                </div>
                {lastProbe.message && <p className="mt-1 text-xs text-danger">{lastProbe.message}</p>}
              </FieldStack>
            )}
            {caps && (
              <FieldStack label={m.chat_provider_acpCapabilities()}>
                <div className="flex flex-wrap gap-1.5">
                  {caps.protocolVersion > 0 && <Badge tone="neutral">v{caps.protocolVersion}</Badge>}
                  {caps.supportsResumeSession && <Badge tone="ok">resume</Badge>}
                  {caps.supportsLoadSession && <Badge tone="ok">load</Badge>}
                  {caps.supportsSystemPromptAppend && <Badge tone="ok">systemPrompt</Badge>}
                  {caps.supportsCompact && <Badge tone="ok">compact</Badge>}
                  {caps.availableCommands.map((cmd) => (
                    <Badge key={cmd} tone="neutral">
                      {cmd}
                    </Badge>
                  ))}
                </div>
              </FieldStack>
            )}
            {acp?.defaultModel && <FieldStack label={m.chat_provider_model()}>{acp.defaultModel}</FieldStack>}
            {cachedOptions.length > 0 ? (
              <FieldStack label={m.chat_provider_acpOptions()}>
                <div className="grid gap-2">
                  {cachedOptions.map((opt) => (
                    <div key={opt.id} className="rounded border border-card-border p-2">
                      <div className="flex flex-wrap items-center gap-2 font-medium">
                        <span>{opt.name || opt.id}</span>
                        <code className="text-xs text-ink-2">{opt.id}</code>
                        {opt.currentValue && <Badge tone="neutral">{opt.currentValue}</Badge>}
                      </div>
                      {opt.choices.length > 0 && (
                        <ul className="mt-1 grid gap-0.5 text-xs text-ink-2">
                          {opt.choices.map((choice) => (
                            <li key={choice.value} title={choice.description}>
                              {choice.name && choice.name !== choice.value && (
                                <span className="mr-1.5 text-ink">{choice.name}</span>
                              )}
                              <code>{choice.value}</code>
                            </li>
                          ))}
                        </ul>
                      )}
                    </div>
                  ))}
                </div>
              </FieldStack>
            ) : option ? (
              <>
                <FieldStack label={m.chat_model_observed()}>{option.currentValue || '—'}</FieldStack>
                {option.choices.length ? (
                  <ul className="grid gap-1">
                    {option.choices.map((choice) => (
                      <li key={choice.value} title={choice.description}>
                        {choice.name && choice.name !== choice.value && <span className="mr-2">{choice.name}</span>}
                        <code>{choice.value}</code>
                      </li>
                    ))}
                  </ul>
                ) : (
                  <p>{m.chat_model_empty()}</p>
                )}
              </>
            ) : (
              <p>{m.chat_model_noOption()}</p>
            )}
          </div>
        )}
      </DialogBody>
    </Dialog>
  );
}

function AcpUsageDialog({
  tenantId,
  userId,
  provider,
  close,
}: {
  tenantId: string;
  userId: string;
  provider: LlmProvider;
  close: () => void;
}) {
  const m = useMessages();
  const queryClient = useQueryClient();
  const query = useAcpClientUsage(provider.id, false);
  const usage = query.data;
  const formatTimestamp = (ts?: { seconds: bigint }) =>
    ts ? new Date(Number(ts.seconds) * 1000).toLocaleString() : '—';
  return (
    <Dialog
      open
      title={m.chat_provider_acpUsageTitle()}
      description={provider.displayName}
      closeLabel={m.common_close()}
      onOpenChange={(open) => {
        if (!open) close();
      }}
    >
      <DialogBody>
        {query.isPending && <Skeleton className="h-20 w-full" />}
        {queryError(query, true)}
        {usage && (
          <div className="grid gap-3 text-[13px]">
            <div className="flex flex-wrap items-center gap-2">
              <Badge tone={usage.status === AcpUsageStatus.AVAILABLE ? 'ok' : 'neutral'}>
                {usage.fromCache ? m.chat_provider_acpUsageCached() : m.chat_provider_acpUsageFresh()}
              </Badge>
              {usage.fetchedAt && (
                <span className="text-xs text-ink-2">
                  {m.chat_provider_acpUsageFetchedAt()}: {formatTimestamp(usage.fetchedAt)}
                </span>
              )}
            </div>
            {usage.requestCount === 0n && usage.quotaGroups.length === 0 ? (
              <p className="text-ink-2">{m.chat_provider_acpUsageEmpty()}</p>
            ) : (
              <div className="grid grid-cols-2 gap-3">
                <FieldStack label={m.chat_provider_acpUsageRequests()}>
                  <span className="font-mono">{String(usage.requestCount)}</span>
                </FieldStack>
                <FieldStack label={m.chat_provider_acpUsageTotalTokens()}>
                  <span className="font-mono">{String(usage.totalTokens)}</span>
                </FieldStack>
                <FieldStack label={m.chat_provider_acpUsageInputOutput()}>
                  <span className="font-mono">
                    {String(usage.inputTokens)} / {String(usage.outputTokens)}
                  </span>
                </FieldStack>
                <FieldStack label={m.chat_provider_acpUsageLastUsed()}>
                  <span>{formatTimestamp(usage.lastUsedAt)}</span>
                </FieldStack>
              </div>
            )}
          </div>
        )}
      </DialogBody>
      <DialogFooter>
        <Button
          variant="ghost"
          loading={query.isFetching}
          onClick={() => {
            void queryClient.invalidateQueries({ queryKey: acpUsageKey(tenantId, userId, provider.id), exact: true });
          }}
        >
          {m.chat_provider_acpUsageRefresh()}
        </Button>
        <Button variant="primary" onClick={close}>
          {m.common_close()}
        </Button>
      </DialogFooter>
    </Dialog>
  );
}

function acpProbeHealthLabel(m: ReturnType<typeof useMessages>, status: AcpProbeHealth) {
  switch (status) {
    case AcpProbeHealth.HEALTHY:
      return m.chat_provider_acpHealthHealthy();
    case AcpProbeHealth.FAILED:
      return m.chat_provider_acpHealthFailed();
    case AcpProbeHealth.OFFLINE:
      return m.chat_provider_acpHealthOffline();
    default:
      return m.chat_provider_acpHealthUnknown();
  }
}
