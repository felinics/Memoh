import { AcpProbeHealth, AcpUsageStatus, OwnerScope } from '@memoh/api-sdk';
import {
  AlertDialog,
  Badge,
  Button,
  Dialog,
  DialogBody,
  DialogFooter,
  FieldStack,
  Input,
  SettingsSection,
  Skeleton,
} from '@memoh/ui';
import { useQueryClient } from '@tanstack/react-query';
import { Plus } from 'lucide-react';
import { useId, useState } from 'react';
import { toast } from 'sonner';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { isTenantAccessRevokedError, isUnauthenticatedError } from '#shared/api/errors';
import { useCurrentTenantQuery } from '#shared/auth/useAuth';
import { useMessages } from '#shared/i18n';
import { useActiveTenantId, useActiveTenantUserId } from '#shared/session/tenantStore';
import { CatalogStatus, ModelPicker, ModelStatus, queryError } from './ModelPicker';
import { EffectiveCatalogList } from './ModelSettingsEditor';
import { ProviderEditor } from './ProviderEditor';
import {
  acpUsageKey,
  editableConfig,
  httpConfig,
  modelCatalogKey,
  modelOptions,
  protocolLabels,
  providerClient,
  providerKey,
  reconcileSavedCatalog,
  supportsChat,
  useAcpClientUsage,
  useCatalogRefresh,
  useChatProviders,
  useHttpModel,
  useModelCatalog,
  useProviderMutation,
  type LlmProvider,
  type ModelSelection,
  type SavedProvider,
} from './providerApi';

type Action = 'toggle' | 'probe' | 'probeAcp' | 'transferScope' | 'delete';
type Panel =
  | { kind: 'edit'; provider?: LlmProvider }
  | { kind: 'probe'; provider: LlmProvider; selection?: ModelSelection }
  | { kind: 'fill'; providerId: string }
  | { kind: 'catalog' | 'usage' | 'delete'; provider: LlmProvider };
type ActionInput = {
  action: Action;
  providerId: string;
  enabled: boolean;
  model: string;
  targetScope?: OwnerScope;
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
    const state = queryClient.getQueryState<LlmProvider[]>(listKey);
    const current = provider && state?.data?.find((item) => item.id === provider.id);
    const cached = current?.updatedAt;
    const incoming = provider?.updatedAt;
    if (cached && incoming) {
      if (cached.seconds > incoming.seconds || (cached.seconds === incoming.seconds && cached.nanos > incoming.nanos)) {
        return false;
      }
      if (cached.seconds === incoming.seconds && cached.nanos === incoming.nanos) return true;
    }
    if (provider && state?.status === 'success' && state.fetchStatus === 'idle' && !state.isInvalidated) {
      if (!current && !creating) return false;
      if (cached && incoming && state.data) {
        queryClient.setQueryData(listKey, [provider, ...state.data.filter((item) => item.id !== provider.id)]);
        return true;
      }
    }
    // Even a create receipt can arrive after deletion. Only a fresh list may insert a missing row.
    // Invalidation alone reuses an in-flight initial read when the cache is empty.
    void queryClient.cancelQueries(listFilter);
    void queryClient.invalidateQueries(listFilter);
    return true;
  }

  function reloadCatalog(providerId: string) {
    void queryClient.invalidateQueries({ queryKey: modelCatalogKey(tenantId, userId, providerId), exact: true });
  }

  const { refresh, refreshing } = useCatalogRefresh(tenantId, userId, {
    onSuccess({ provider, filledContextWindows }, { providerId, modelsDevSource }) {
      if (modelsDevSource) closePanel();
      if (!updateList(provider)) return;
      reloadCatalog(providerId);
      if (modelsDevSource) {
        if (filledContextWindows) toast.success(m.chat_provider_windowsFilled({ count: filledContextWindows }));
        else toast.info(m.chat_provider_noWindowMatches());
      } else if (provider?.hasModelCatalog && !provider.models.length) toast.info(m.chat_model_empty());
      else toast.success(m.chat_provider_refreshed());
    },
    onError(error, { providerId, afterSave }) {
      if (afterSave) reloadCatalog(providerId);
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
      if (id) refresh({ providerId: id, afterSave: true });
      else toast.error(m.chat_provider_savedRefreshFailed());
    }
  }

  const execute = useProviderMutation<
    ActionInput,
    ProbeResult | AcpProbeResult | ScopeTransferResult | SavedProvider | undefined
  >(
    tenantId,
    async ({ action, providerId, enabled, model, targetScope }, options) => {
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
      const result = await providerClient.updateProvider({ providerId, enabled: !enabled }, options);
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
        toast.error(formatError(error));
      },
    },
  );

  function run(action: Action, provider: LlmProvider, model = '', targetScope?: OwnerScope) {
    if (!writable || execute.isPending || refreshing.includes(provider.id) || !editableConfig(provider)) return;
    void execute.submit({ action, providerId: provider.id, enabled: provider.enabled, model, targetScope });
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
                          onClick={() => refresh({ providerId: provider.id })}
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
            onRefresh={() => refresh({ providerId: catalogProvider.id })}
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
          onFill={(modelsDevSource) => refresh({ providerId: fillProvider.id, modelsDevSource })}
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
          if (!busy && key) onFill(key);
        }}
      >
        <DialogBody>
          <FieldStack label={m.chat_provider_windowSource()} htmlFor={id} hint={m.chat_provider_fillWindowsHint()}>
            <Input
              id={id}
              value={source}
              placeholder={m.chat_provider_windowSourcePlaceholder()}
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
                  onClick={() => setSource(value)}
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
          <Button type="submit" variant="primary" loading={busy} disabled={!key || busy}>
            {m.chat_provider_fillWindows()}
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
  return (
    <Dialog
      open
      size="xl"
      mobilePresentation="sheet"
      title={m.chat_provider_effectiveCatalog({ count: http?.catalog ? models.length : provider.models.length })}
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
            {http.catalog ? (
              <EffectiveCatalogList
                protocol={config.case}
                models={models}
                modelSettings={http.modelSettings ?? provider.modelSettings}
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
