import { create } from '@bufbuild/protobuf';
import { TimestampSchema, type Timestamp } from '@bufbuild/protobuf/wkt';
import {
  AcpProbeHealth,
  AuthMode,
  createClient,
  LlmProviderService,
  OwnerScope,
  parseApiError,
  ProviderTransport,
  type AcpClientUsage,
  type AcpConfigOption,
  type AcpEnvironment,
  type AcpProviderConfig,
  type GetMeResponse,
  type GetModelCatalogResponse,
  type GetModelCatalogResponse_Http,
  type LlmProvider,
  type RefreshModelCatalogResponse,
} from '@memoh/api-sdk';
import {
  CatalogAdmissionMode,
  CatalogManagementState,
  CatalogRefreshOperation,
  CatalogRefreshStatus,
  type CatalogProjectionInfo,
  type CatalogTakeoverPreview,
} from '@memoh/api-sdk/gen/memoh/llmrequests/v1/types_pb.js';
import {
  skipToken,
  useIsMutating,
  useMutation,
  useMutationState,
  useQuery,
  useQueryClient,
  type QueryClient,
} from '@tanstack/react-query';
import { useMemo } from 'react';
import { isUnauthenticatedError } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { portalTransport } from '#shared/api/transport';
import type { PortalMessages } from '#shared/i18n';
import { useActiveTenantId, useActiveTenantUserId, useTenantStore } from '#shared/session/tenantStore';
import { chatOptions, currentTenant, readForTenant } from './chatHistory';
import {
  buildModelSettingsInput,
  disabledModelIds,
  modelSettingsDefaults,
  normalizeModelSettings,
  sameModelSettings,
  uniqueStrings,
  type ModelOverrideRuleDraft,
  type ModelOverrideRuleInput,
} from './modelSettings';

export {
  CatalogAdmissionMode,
  CatalogManagementState,
  CatalogRefreshOperation,
  CatalogRefreshStatus,
  type CatalogProjectionInfo,
  type CatalogTakeoverPreview,
  type LlmProvider,
  type Timestamp,
};
export const providerClient = createClient(LlmProviderService, portalTransport);

export function cloneTimestamp(ts?: Timestamp): Timestamp | undefined {
  if (!ts) return undefined;
  return create(TimestampSchema, { seconds: ts.seconds, nanos: ts.nanos });
}

export function compareTimestamps(a?: Timestamp, b?: Timestamp): number {
  if (!a && !b) return 0;
  if (!a) return -1;
  if (!b) return 1;
  if (a.seconds !== b.seconds) return a.seconds < b.seconds ? -1 : 1;
  return a.nanos - b.nanos;
}

export function isProviderConflictError(error: unknown): boolean {
  const parsed = parseApiError(error);
  if (parsed.code === 'llmrequests.provider_name_conflict') return false;
  if (parsed.kind === 'conflict') return true;
  if (
    parsed.fieldViolations.some(
      (violation) =>
        violation.field === 'expected_updated_at' ||
        violation.field === 'confirmation.preview_token' ||
        violation.field === 'preview_token',
    )
  ) {
    return true;
  }
  return (
    parsed.kind === 'failed_precondition' &&
    (parsed.code.includes('conflict') || parsed.code.includes('stale') || parsed.code.includes('version'))
  );
}

export function hasExplicitProjectionAdmission(http?: GetModelCatalogResponse_Http): boolean {
  const mode = http?.projection?.admission;
  return (
    mode === CatalogAdmissionMode.OPEN ||
    mode === CatalogAdmissionMode.EMPTY ||
    mode === CatalogAdmissionMode.RESTRICTED
  );
}

export function resolveCatalogAdmission(http?: GetModelCatalogResponse_Http): CatalogAdmissionMode {
  const explicit = http?.projection?.admission;
  if (
    explicit === CatalogAdmissionMode.OPEN ||
    explicit === CatalogAdmissionMode.EMPTY ||
    explicit === CatalogAdmissionMode.RESTRICTED
  ) {
    return explicit;
  }
  if (!http?.catalog) return CatalogAdmissionMode.OPEN;
  if (http.catalog.models.length === 0) return CatalogAdmissionMode.EMPTY;
  return CatalogAdmissionMode.RESTRICTED;
}

export function admissionModeToFormValue(mode?: CatalogAdmissionMode): '' | 'open' | 'empty' | 'restricted' {
  switch (mode) {
    case CatalogAdmissionMode.OPEN:
      return 'open';
    case CatalogAdmissionMode.EMPTY:
      return 'empty';
    case CatalogAdmissionMode.RESTRICTED:
      return 'restricted';
    default:
      return '';
  }
}

export function formValueToAdmissionMode(value: string): CatalogAdmissionMode | undefined {
  switch (value) {
    case 'open':
      return CatalogAdmissionMode.OPEN;
    case 'empty':
      return CatalogAdmissionMode.EMPTY;
    case 'restricted':
      return CatalogAdmissionMode.RESTRICTED;
    default:
      return undefined;
  }
}

export function providerKey(tenantId: string | null, userId: string | null) {
  return [...portalQueryKeys.currentTenant(tenantId), 'chatProviders', userId] as const;
}

export function modelCatalogKey(tenantId: string | null, userId: string | null, providerId: string | undefined) {
  return [...providerKey(tenantId, userId), 'models', providerId] as const;
}

export function acpEnvironmentsKey(tenantId: string | null, userId: string | null) {
  return [...providerKey(tenantId, userId), 'acpEnvironments'] as const;
}

export function acpUsageKey(tenantId: string | null, userId: string | null, providerId: string | undefined) {
  return [...providerKey(tenantId, userId), 'acpUsage', providerId] as const;
}

function refreshKey(tenantId: string | null, userId: string | null) {
  return [...providerKey(tenantId, userId), 'refresh'] as const;
}

export interface CatalogTakeoverConfirmationInput {
  previewToken: string;
  extraModelIds: string[];
  modelOverrides: ModelOverrideRuleInput[];
  admissionMode?: CatalogAdmissionMode;
}

export interface RefreshInput {
  providerId: string;
  afterSave?: boolean;
  modelsDevSource?: string;
  operation?: CatalogRefreshOperation;
  expectedUpdatedAt?: Timestamp;
  confirmation?: CatalogTakeoverConfirmationInput;
}

function refreshProviderId(input: unknown) {
  return input && typeof input === 'object' && 'providerId' in input && typeof input.providerId === 'string'
    ? input.providerId
    : undefined;
}

function useRefreshingProviders(tenantId: string | null, userId: string | null) {
  return useMutationState({
    filters: { mutationKey: refreshKey(tenantId, userId), exact: true, status: 'pending' },
    select: ({ state }) => refreshProviderId(state.variables),
  });
}

async function listProviders(tenantId: string, userId: string, signal: AbortSignal) {
  const items: LlmProvider[] = [];
  let pageToken = '';
  do {
    const page = await readForTenant({ tenantId, userId }, signal, (options) =>
      providerClient.listProviders({ pageToken, pageSize: 100 }, options),
    );
    items.push(...page.items);
    pageToken = page.nextPageToken;
  } while (pageToken);
  // Pagination follows creation order; display the most recently updated providers first.
  return items.sort((a, b) => {
    const cmp = compareTimestamps(b.updatedAt, a.updatedAt);
    if (cmp !== 0) return cmp;
    return a.id === b.id ? 0 : a.id > b.id ? -1 : 1;
  });
}

export function reconcileProviderUpdate(
  client: QueryClient,
  tenantId: string,
  userId: string,
  provider?: LlmProvider,
  creating = false,
): boolean {
  const me = client.getQueryCache().find<GetMeResponse>({ queryKey: portalQueryKeys.me });
  if (!userId || me?.state.data?.user?.id !== userId) return false;
  if (!currentTenant({ tenantId, userId })) return false;

  const listKey = providerKey(tenantId, userId);
  const listFilter = { queryKey: listKey, exact: true };
  const state = client.getQueryState<LlmProvider[]>(listKey);
  const current = provider && state?.data?.find((item) => item.id === provider.id);
  const cached = current?.updatedAt;
  const incoming = provider?.updatedAt;
  if (cached && incoming) {
    const cmp = compareTimestamps(incoming, cached);
    if (cmp < 0) return false;
    if (cmp === 0) return true;
  }
  if (provider && state?.status === 'success' && state.fetchStatus === 'idle' && !state.isInvalidated) {
    if (!current && !creating) return false;
    if (cached && incoming && state.data) {
      const next = [provider, ...state.data.filter((item) => item.id !== provider.id)].toSorted((a, b) => {
        const cmp = compareTimestamps(b.updatedAt, a.updatedAt);
        if (cmp !== 0) return cmp;
        return a.id === b.id ? 0 : a.id > b.id ? -1 : 1;
      });
      client.setQueryData(listKey, next);
      return true;
    }
  }
  // Even a create receipt can arrive after deletion. Only a fresh list may insert a missing row.
  // Invalidation alone reuses an in-flight initial read when the cache is empty.
  void client.cancelQueries(listFilter);
  void client.invalidateQueries(listFilter);
  return true;
}

export function useChatProviders() {
  const tenantId = useActiveTenantId();
  const userId = useActiveTenantUserId();
  return useQuery({
    queryKey: providerKey(tenantId, userId),
    queryFn: tenantId && userId ? ({ signal }) => listProviders(tenantId, userId, signal) : skipToken,
  });
}

export function useAcpEnvironments(enabled = true) {
  const tenantId = useActiveTenantId();
  const userId = useActiveTenantUserId();
  return useQuery<AcpEnvironment[]>({
    queryKey: acpEnvironmentsKey(tenantId, userId),
    enabled: enabled && !!tenantId && !!userId,
    queryFn:
      tenantId && userId
        ? ({ signal }) =>
            readForTenant({ tenantId, userId }, signal, async (options) => {
              const response = await providerClient.listAcpEnvironments({}, options);
              return response.items;
            })
        : skipToken,
  });
}

export function useAcpClientUsage(providerId: string | undefined, cached = false) {
  const tenantId = useActiveTenantId();
  const userId = useActiveTenantUserId();
  return useQuery<AcpClientUsage | undefined>({
    queryKey: acpUsageKey(tenantId, userId, providerId),
    queryFn:
      tenantId && userId && providerId
        ? ({ signal }) =>
            readForTenant({ tenantId, userId }, signal, async (options) => {
              const response = await providerClient.getAcpClientUsage({ providerId, cached }, options);
              return response.usage;
            })
        : skipToken,
  });
}

type Providers = ReturnType<typeof useChatProviders>;

export function useModelCatalog(providerId: string | undefined, kind: 'http' | 'acp') {
  const tenantId = useActiveTenantId();
  const userId = useActiveTenantUserId();
  const client = useQueryClient();
  const providersKey = providerKey(tenantId, userId);
  const queryKey = modelCatalogKey(tenantId, userId, providerId);
  const refreshing = useRefreshingProviders(tenantId, userId).includes(providerId ?? '');
  const query = useQuery({
    queryKey,
    enabled: !refreshing,
    queryFn:
      tenantId && userId && providerId
        ? ({ signal }) =>
            readForTenant({ tenantId, userId }, signal, async (options) => {
              const response: GetModelCatalogResponse = await providerClient.getModelCatalog({ providerId }, options);
              if (response.catalog.case !== kind) throw new Error('Unexpected model catalog protocol');
              return response.catalog;
            })
        : skipToken,
  });

  // A provider edit can invalidate both reads before the observers render again.
  function matches(key: readonly unknown[], data: unknown) {
    const state = client.getQueryState(key);
    return state?.status === 'success' && !state.isInvalidated && state.fetchStatus === 'idle' && state.data === data;
  }

  return {
    query,
    isCurrent: (providers: Providers) => matches(providersKey, providers.data) && matches(queryKey, query.data),
  };
}

export interface ModelSelection {
  providerId: string;
  // Only an omitted model follows the configured default. An empty custom ID is an unfinished edit.
  model?: string;
  custom?: boolean;
  reasoningEffort?: string;
  serviceTier?: string;
  acpConfigOverrides?: Record<string, string>;
}

type ModelSpec = LlmProvider['models'][number];

export const EFFORT_LEVEL_ORDER = ['auto', 'none', 'minimal', 'low', 'medium', 'high', 'xhigh', 'max'] as const;
export const SERVICE_TIER_ORDER = ['priority', 'flex', 'ultrafast'] as const;

const effortLabels = new Map<string, (m: PortalMessages) => string>([
  ['auto', (m) => m.chat_control_auto()],
  ['none', (m) => m.chat_control_none()],
  ['minimal', (m) => m.chat_control_minimal()],
  ['low', (m) => m.chat_control_low()],
  ['medium', (m) => m.chat_control_medium()],
  ['high', (m) => m.chat_control_high()],
  ['xhigh', (m) => m.chat_control_xhigh()],
  ['max', (m) => m.chat_control_max()],
]);

const tierLabels = new Map<string, (m: PortalMessages) => string>([
  ['default', (m) => m.chat_model_default()],
  ['priority', (m) => m.chat_tier_fast()],
  ['flex', (m) => m.chat_tier_flex()],
  ['ultrafast', (m) => m.chat_tier_ultrafast()],
]);

export function effortLabel(m: PortalMessages, level: string) {
  return effortLabels.get(level)?.(m);
}

export function modelOptions(protocol: HttpConfig['case'], spec?: ModelSpec) {
  const effort = protocol !== 'messages' && spec?.supportsReasoning !== false ? spec?.effort : undefined;
  const levels = uniqueStrings(effort?.supportedLevels ?? []).flatMap((value) => {
    const label = effortLabels.get(value);
    return label ? [{ value, label }] : [];
  });
  const defaultLevel = levels.find(({ value }) => value === effort?.defaultLevel)?.value;
  const tiers = protocol === 'responses' ? uniqueStrings(['default', ...(spec?.serviceTiers ?? [])]) : [];
  return { levels, defaultLevel, tiers: tiers.filter((tier) => tierLabels.has(tier)) };
}

export function tierLabel(m: PortalMessages, tier: string) {
  return tierLabels.get(tier)?.(m);
}

export function targetLabel(m: PortalMessages, target: HttpModel) {
  const { model, effectiveLevel, serviceTier, unavailable, isAcp, acpConfigOverrides } = target;
  const provider = target.provider?.label;
  if (isAcp && provider) {
    const primary = model || provider;
    const secondary = Object.entries(acpConfigOverrides ?? {})
      .filter(([key, value]) => key !== 'model' && !!value)
      .sort(([a], [b]) => a.localeCompare(b))
      .map(([, value]) => value)
      .join(' · ');
    const offlineTag = target.provider?.environmentOnline === false ? m.chat_provider_acpOffline() : undefined;
    const detail = [secondary, offlineTag].filter(Boolean).join(' · ') || undefined;
    const text = [primary, detail, model ? provider : m.chat_provider_acpDefaultModel()].filter(Boolean).join('\n');
    return { model: primary, effort: detail, tier: undefined, text };
  }
  const showOptions = !!model && !unavailable;
  const effort = showOptions && effectiveLevel ? effortLabels.get(effectiveLevel)?.(m) : undefined;
  const tier = showOptions && serviceTier && serviceTier !== 'default' ? tierLabel(m, serviceTier) : undefined;
  const text = model ? [model, effort, tier, provider].filter(Boolean).join('\n') : m.chat_model_choose();
  return { model, effort, tier, text };
}

export function eligibleWindow(model: ModelSpec) {
  return (
    (model.contextWindow === undefined || model.contextWindow > 0n) &&
    (model.inputTokenLimit === undefined || model.inputTokenLimit > 0n)
  );
}

export function supportsChat(model: ModelSpec) {
  return model.supportsTools !== false && eligibleWindow(model);
}

function catalogStatus(protocol: HttpConfig['case'], entries: ModelSpec[] | undefined, probe: boolean) {
  return {
    available: entries?.length !== 0,
    needsRefresh:
      !probe &&
      !entries?.some(
        (spec) =>
          supportsChat(spec) && (protocol !== 'deepSeekResponses' || modelOptions(protocol, spec).levels.length),
      ),
  };
}

type ProviderConnection =
  | {
      value: string;
      label: string;
      protocol: 'acp';
      available: boolean;
      needsRefresh: boolean;
      isAcp: true;
      acpConfig: AcpProviderConfig;
      environmentOnline: boolean | undefined;
      probeStatus: AcpProbeHealth;
    }
  | {
      value: string;
      label: string;
      protocol: HttpConfig['case'];
      available: boolean;
      needsRefresh: boolean;
      isAcp: false;
      acpConfig: undefined;
      environmentOnline: undefined;
      probeStatus: undefined;
    };

export function useHttpModel(
  providers: Providers,
  selection: ModelSelection | undefined,
  purpose: 'chat' | 'bound' | 'probe',
  thinkingBudgetTokens?: bigint,
) {
  const connections = useMemo(
    () =>
      (providers.data ?? []).flatMap<ProviderConnection>((provider) => {
        if (!provider.enabled) return [];
        if (
          purpose !== 'probe' &&
          provider.protocolConfig.case === 'acp' &&
          provider.capabilities?.transport === ProviderTransport.DEVICE_ACP
        ) {
          const acpCfg: AcpProviderConfig = provider.protocolConfig.value;
          return [
            {
              value: provider.id,
              label: provider.displayName,
              protocol: 'acp' as const,
              available: true,
              needsRefresh: false,
              isAcp: true as const,
              acpConfig: acpCfg,
              environmentOnline: acpCfg.environmentOnline,
              probeStatus: acpCfg.lastProbe?.status ?? AcpProbeHealth.UNKNOWN,
            },
          ];
        }
        const config = httpConfig(provider);
        if (!config || provider.capabilities?.transport !== ProviderTransport.HTTP) return [];
        const protocol = config.case;
        const entries = provider.hasModelCatalog ? provider.models : undefined;
        return [
          {
            value: provider.id,
            label: provider.displayName,
            protocol,
            ...catalogStatus(protocol, entries, purpose === 'probe'),
            isAcp: false as const,
            acpConfig: undefined,
            environmentOnline: undefined,
            probeStatus: undefined,
          },
        ];
      }),
    [providers.data, purpose],
  );
  const providerId = selection?.providerId ?? '';
  const provider = connections.find((option) => option.value === providerId);
  const providerRecord = useMemo(
    () => (providers.data ?? []).find((item) => item.id === providerId),
    [providers.data, providerId],
  );
  const isAcp = !!provider?.isAcp;
  const { query, isCurrent } = useModelCatalog(!isAcp ? provider?.value : undefined, 'http');
  const http = query.data?.case === 'http' ? query.data.value : undefined;
  const projection = http?.projection;
  const explicitAdmission = hasExplicitProjectionAdmission(http);
  const admission = http ? resolveCatalogAdmission(http) : undefined;
  const disabledIds = useMemo(
    () => disabledModelIds(http?.modelSettings ?? providerRecord?.modelSettings),
    [http?.modelSettings, providerRecord?.modelSettings],
  );
  const models = useMemo(() => {
    if (!http) return undefined;
    if (admission === CatalogAdmissionMode.OPEN) return undefined;
    if (admission === CatalogAdmissionMode.EMPTY) return new Map<string, ModelSpec>();
    const raw = http.catalog?.models ?? [];
    const candidates = purpose !== 'probe' ? raw.filter(supportsChat) : raw;
    return new Map(candidates.map((spec) => [spec.id, spec]));
  }, [admission, http, purpose]);
  const knownModels = useMemo(() => {
    if (!projection?.knownModels.length) return new Map<string, ModelSpec>();
    const raw = projection.knownModels.filter((spec) => !disabledIds.has(spec.id));
    const candidates = purpose !== 'probe' ? raw.filter(supportsChat) : raw;
    return new Map(candidates.map((spec) => [spec.id, spec]));
  }, [disabledIds, projection, purpose]);
  // The selected connection's catalog takes precedence over the list snapshot.
  const providerOptions = connections.flatMap<ProviderConnection>((option) => {
    if (option.isAcp) return [option];
    const current =
      option === provider && http
        ? {
            ...option,
            ...catalogStatus(
              option.protocol,
              admission === CatalogAdmissionMode.OPEN
                ? undefined
                : admission === CatalogAdmissionMode.EMPTY
                  ? []
                  : (http.catalog?.models ?? []),
              purpose === 'probe' || (admission === CatalogAdmissionMode.OPEN && explicitAdmission),
            ),
          }
        : option;
    return current.available ? [current] : [];
  });
  const acpConfig = provider?.acpConfig;
  const acpOptions: AcpConfigOption[] = useMemo(
    () => (acpConfig?.cachedConfigOptions ?? []).filter((opt) => opt.choices.length > 0),
    [acpConfig],
  );
  const acpConfigOverrides = useMemo(() => {
    if (!isAcp || !acpConfig) return undefined;
    const base = selection?.acpConfigOverrides ?? acpConfig.defaultConfigOverrides;
    return base ? { ...base } : {};
  }, [isAcp, acpConfig, selection?.acpConfigOverrides]);
  const providerConfiguredDefault =
    !isAcp && providerRecord ? (httpConfig(providerRecord)?.value.defaultModel ?? '') : '';
  const configured = isAcp ? (acpConfig?.defaultConfigOverrides['model'] ?? '') : (http?.defaultModel ?? '');
  const allowCustom =
    !isAcp && !!http && admission === CatalogAdmissionMode.OPEN && (purpose === 'probe' || explicitAdmission);
  const isDisabledModel = (id: string): boolean => {
    if (!id) return false;
    if (disabledIds.has(id)) return true;
    if (admission === CatalogAdmissionMode.RESTRICTED && projection?.knownModels.length) {
      const inKnown = projection.knownModels.some((entry) => entry.id === id);
      const inActive = (http?.catalog?.models ?? []).some((entry) => entry.id === id);
      if (inKnown && !inActive) return true;
    }
    return false;
  };
  const defaultDisabled =
    !isAcp && !!providerConfiguredDefault && !configured && isDisabledModel(providerConfiguredDefault);
  const defaultModel = isAcp
    ? configured
    : configured.trim() && !isDisabledModel(configured) && (allowCustom || models?.has(configured))
      ? configured
      : '';
  const protocol = provider?.protocol;
  const firstProbeModel =
    !isAcp && purpose === 'probe' && !defaultDisabled && models?.size
      ? (Array.from(models.values()).find(
          (entry) => protocol !== 'deepSeekResponses' || !!modelOptions(protocol, entry).defaultLevel,
        )?.id ??
        models.keys().next().value ??
        '')
      : '';
  const model = isAcp
    ? (selection?.model ?? selection?.acpConfigOverrides?.['model'] ?? defaultModel)
    : (selection?.model ?? (defaultDisabled ? providerConfiguredDefault : defaultModel || firstProbeModel));
  const providersReady = providers.isSuccess && providers.fetchStatus === 'idle';
  const ready = isAcp
    ? providersReady && !!provider
    : providersReady && !!provider && query.isEnabled && query.isSuccess && query.fetchStatus === 'idle' && !!http;
  const modelDisabled = !isAcp && ready && isDisabledModel(model);
  const allKnownDisabled =
    !isAcp &&
    ready &&
    admission === CatalogAdmissionMode.RESTRICTED &&
    (models?.size ?? 0) === 0 &&
    !!projection?.knownModels.length &&
    (http?.catalog?.models.length ?? 0) === 0;
  const rawKnownSpec =
    admission === CatalogAdmissionMode.OPEN ? projection?.knownModels.find((entry) => entry.id === model) : undefined;
  const spec = models?.get(model) ?? (admission === CatalogAdmissionMode.OPEN ? knownModels.get(model) : undefined);
  const openIneligible =
    !isAcp &&
    admission === CatalogAdmissionMode.OPEN &&
    purpose !== 'probe' &&
    !!rawKnownSpec &&
    !supportsChat(rawKnownSpec);
  const allowed = isAcp || (!modelDisabled && !openIneligible && (allowCustom || !!spec));
  const needsCatalog =
    !isAcp && ready && purpose !== 'probe' && admission === CatalogAdmissionMode.OPEN && !explicitAdmission;
  const windowUnavailable =
    !isAcp &&
    ready &&
    purpose !== 'probe' &&
    !modelDisabled &&
    !spec &&
    (openIneligible ||
      !!http?.catalog?.models.some((entry) => (!model || entry.id === model) && !eligibleWindow(entry))) &&
    (!!model || !models?.size);
  const deepSeek = protocol === 'deepSeekResponses';
  const options = protocol && protocol !== 'acp' ? modelOptions(protocol, spec) : undefined;
  const { levels = [], defaultLevel, tiers = [] } = options ?? {};
  const reasoningDisabled = spec?.supportsReasoning === false;
  const budget = thinkingBudgetTokens ?? 0n;
  const limit = spec?.maxOutputTokens;
  const invalidBudget =
    protocol === 'messages' && budget > 0n && (reasoningDisabled || (limit !== undefined && budget >= limit));
  const reasoningEffort = !isAcp ? selection?.reasoningEffort || undefined : undefined;
  const serviceTier = !isAcp ? selection?.serviceTier || undefined : undefined;
  const listed = levels.some(({ value }) => value === reasoningEffort);
  const selectedLevel = reasoningEffort === 'auto' && !listed ? undefined : reasoningEffort;
  // Only DeepSeek substitutes the catalog default before dispatch.
  const effectiveLevel = selectedLevel ?? (deepSeek ? defaultLevel : undefined);
  const invalidLevel =
    !isAcp &&
    !!reasoningEffort &&
    reasoningEffort !== 'auto' &&
    !listed &&
    (purpose !== 'bound' ||
      deepSeek ||
      protocol === 'messages' ||
      (protocol === 'geminiInteractions' && reasoningEffort === 'none') ||
      !!spec?.effort ||
      reasoningDisabled);
  const invalidTier = !isAcp && !!serviceTier && serviceTier !== 'default' && !tiers.includes(serviceTier);
  // Probes cannot supply an explicit reasoning level.
  const effortUnavailable =
    !isAcp &&
    ready &&
    deepSeek &&
    allowed &&
    (!models || !!model) &&
    (!levels.length || (purpose === 'probe' && !defaultLevel));
  const unavailable =
    (providersReady && !!selection && !provider) ||
    needsCatalog ||
    (!isAcp &&
      ready &&
      (admission === CatalogAdmissionMode.EMPTY ||
        models?.size === 0 ||
        modelDisabled ||
        (!!model && (!allowed || invalidTier || invalidLevel || invalidBudget))));
  const hasModel = isAcp ? true : purpose === 'bound' ? !!model : !!model.trim();
  const valid = ready && hasModel && !unavailable && !effortUnavailable && (!deepSeek || !!effectiveLevel);
  const custom =
    allowCustom &&
    (!!selection?.custom ||
      (!defaultModel && knownModels.size === 0) ||
      (!!model && model !== defaultModel && !knownModels.has(model)));

  return {
    providers,
    providersReady,
    providerOptions,
    provider,
    providerId,
    isAcp,
    acpConfig,
    acpOptions,
    acpConfigOverrides,
    query,
    models,
    knownModels,
    projection,
    admission,
    allowCustom,
    modelDisabled,
    allKnownDisabled,
    levels,
    effectiveLevel,
    reasoningEffort,
    invalidBudget,
    serviceTier,
    invalidTier,
    effortUnavailable,
    defaultModel,
    model,
    custom,
    needsCatalog,
    windowUnavailable,
    ready,
    valid,
    unavailable,
    isCurrent: () => ready && (isAcp ? providersReady : isCurrent(providers)),
    canSubmit: () => valid && (isAcp ? providersReady : isCurrent(providers)),
  };
}

export type HttpModel = ReturnType<typeof useHttpModel>;

function sameOverrides(a?: Record<string, string>, b?: Record<string, string>) {
  const left = Object.entries(a ?? {}).filter(([, value]) => !!value);
  const right = Object.entries(b ?? {}).filter(([, value]) => !!value);
  if (left.length !== right.length) return false;
  const rightMap = new Map(right);
  return left.every(([key, value]) => rightMap.get(key) === value);
}

// A different target resets omitted options on the server. On the same model,
// omit unchanged options and explicitly clear settings withdrawn by the catalog.
export function modelChange(bound: HttpModel, next: ModelSelection) {
  const { providerId } = next;
  if (!providerId) return undefined;
  const nextOption = bound.providerOptions.find((option) => option.value === providerId);
  const targetIsAcp = nextOption?.isAcp || (providerId === bound.providerId && bound.isAcp);
  if (targetIsAcp) {
    const nextModel = (next.model ?? next.acpConfigOverrides?.['model'] ?? '').trim();
    const nextOverrides: Record<string, string> = { ...next.acpConfigOverrides };
    if (nextModel) nextOverrides['model'] = nextModel;
    else delete nextOverrides['model'];
    if (
      providerId === bound.providerId &&
      nextModel === bound.model &&
      sameOverrides(nextOverrides, bound.acpConfigOverrides)
    ) {
      return undefined;
    }
    return {
      providerId,
      model: nextModel,
      acpConfigOverrides: nextOverrides,
      replaceAcpConfigOverrides: true,
    };
  }
  const { model } = next;
  // Catalog IDs are exact. Unlike Unicode White_Space, JS trim also removes U+FEFF.
  if (!model || !/\P{White_Space}/u.test(model)) return undefined;
  let { reasoningEffort, serviceTier } = next;
  if (providerId === bound.providerId && model === bound.model) {
    if (reasoningEffort === bound.reasoningEffort) reasoningEffort = undefined;
    if (!bound.levels.length && (bound.invalidBudget || (bound.reasoningEffort && bound.reasoningEffort !== 'auto'))) {
      reasoningEffort = 'auto';
    }
    if (!serviceTier && bound.invalidTier && bound.provider?.protocol === 'responses') serviceTier = 'default';
    if (serviceTier === (bound.serviceTier ?? 'default')) serviceTier = undefined;
    if (!reasoningEffort && !serviceTier) return undefined;
  }
  return { providerId, model, reasoningEffort, serviceTier };
}

type ProviderOptions = ReturnType<typeof chatOptions>;

interface ProviderMutationHandlers<Input, Output> {
  onSuccess: (result: Output, input: Input) => void;
  onError: (error: unknown, input: Input) => void;
}

function useChatRequest<Input, Output>(
  tenantId: string,
  request: (input: Input, options: ProviderOptions) => Promise<Output>,
  handlers: ProviderMutationHandlers<Input, Output>,
) {
  const cache = useQueryClient().getQueryCache();
  const userId = useActiveTenantUserId();
  return async (input: Input) => {
    const me = cache.find<GetMeResponse>({ queryKey: portalQueryKeys.me });
    if (!userId || me?.state.data?.user?.id !== userId) return;
    const session = { tenantId, userId };
    if (!currentTenant(session)) return;

    // Saving and discovery outlive the settings panel, but never a change of principal.
    const controller = new AbortController();
    const stopTenant = useTenantStore.subscribe(() => {
      if (!currentTenant(session)) controller.abort();
    });
    const stopUser = cache.subscribe(({ query, type }) => {
      if (query === me && (type === 'removed' || me.state.data?.user?.id !== userId)) controller.abort();
    });
    try {
      const result = await request(input, chatOptions(session, controller.signal));
      if (!controller.signal.aborted) handlers.onSuccess(result, input);
    } catch (error) {
      // A previous session's 401 must not reach the portal's global mutation handler.
      if (controller.signal.aborted) return;
      if (!isUnauthenticatedError(error)) handlers.onError(error, input);
      throw error;
    } finally {
      stopTenant();
      stopUser();
    }
  };
}

export function useProviderMutation<Input, Output>(
  tenantId: string,
  request: (input: Input, options: ProviderOptions) => Promise<Output>,
  handlers: ProviderMutationHandlers<Input, Output>,
) {
  return useChatMutation(tenantId, [...providerKey(tenantId, useActiveTenantUserId()), 'write'], request, handlers);
}

export function useChatMutation<Input, Output>(
  tenantId: string,
  mutationKey: readonly unknown[],
  request: (input: Input, options: ProviderOptions) => Promise<Output>,
  handlers: ProviderMutationHandlers<Input, Output>,
) {
  const client = useQueryClient();
  const mutationFn = useChatRequest(tenantId, request, handlers);
  const mutation = useMutation({ mutationKey, gcTime: 0, mutationFn });
  const pending = useIsMutating({ mutationKey });
  return {
    isPending: pending > 0,
    variables: mutation.isPending ? mutation.variables : undefined,
    async submit(input: Input) {
      // Include double submits before React renders and saves still running after navigation.
      if (client.isMutating({ mutationKey })) return;
      await mutation.mutateAsync(input).catch(() => undefined);
    },
  };
}

export function useCatalogRefresh(
  tenantId: string,
  userId: string,
  handlers: ProviderMutationHandlers<RefreshInput, RefreshModelCatalogResponse>,
) {
  const client = useQueryClient();
  const mutationKey = refreshKey(tenantId, userId);
  const refreshing = useRefreshingProviders(tenantId, userId);
  const mutationFn = useChatRequest<RefreshInput, RefreshModelCatalogResponse>(
    tenantId,
    ({ providerId, modelsDevSource, operation, expectedUpdatedAt, confirmation }, options) => {
      const req: {
        providerId: string;
        modelsDevSource?: string;
        operation?: CatalogRefreshOperation;
        expectedUpdatedAt?: Timestamp;
        confirmation?: CatalogTakeoverConfirmationInput;
      } = { providerId };
      if (modelsDevSource) req.modelsDevSource = modelsDevSource;
      if (operation !== undefined && operation !== CatalogRefreshOperation.UNSPECIFIED) {
        req.operation = operation;
      }
      const expectedTs = cloneTimestamp(expectedUpdatedAt);
      if (expectedTs) req.expectedUpdatedAt = expectedTs;
      if (confirmation) req.confirmation = confirmation;
      return providerClient.refreshModelCatalog(req, options);
    },
    handlers,
  );

  function refresh(input: RefreshInput) {
    const { providerId, afterSave } = input;
    // Check the mutation cache synchronously, including clicks before the next render.
    const pending = client.isMutating({
      mutationKey,
      predicate: ({ state }) => refreshProviderId(state.variables) === providerId,
    });
    if (pending) return;
    const queryKey = modelCatalogKey(tenantId, userId, providerId);
    void client.cancelQueries({ queryKey, exact: true });
    if (afterSave) void client.invalidateQueries({ queryKey, exact: true, refetchType: 'none' });
    // A save can finish after the last settings observer has unsubscribed.
    const mutation = client.getMutationCache().build(client, { mutationKey, mutationFn });
    void mutation.execute(input).catch(() => undefined);
  }

  return { refresh, refreshing };
}

export const protocolFields = {
  responses: 'responses',
  deepSeekResponses: 'deep_seek_responses',
  chatCompletions: 'chat_completions',
  messages: 'messages',
  geminiInteractions: 'gemini_interactions',
} as const;

export const editableProtocolFields = {
  ...protocolFields,
  acp: 'acp',
} as const;

type HttpConfig = Extract<LlmProvider['protocolConfig'], { case: keyof typeof protocolFields }>;
type EditableConfig = Extract<LlmProvider['protocolConfig'], { case: keyof typeof editableProtocolFields }>;

export const deepSeekBaseUrl = 'https://api.deepseek.com';

export function protocolLabels(m: PortalMessages) {
  return {
    responses: 'OpenAI Responses',
    deepSeekResponses: 'DeepSeek Responses',
    chatCompletions: m.chat_provider_chatCompletions(),
    messages: 'Anthropic Messages',
    geminiInteractions: 'Gemini Interactions',
    acp: m.chat_provider_acp(),
  } satisfies Record<EditableConfig['case'], string>;
}

function isEditableConfig(config?: LlmProvider['protocolConfig']): config is EditableConfig {
  return !!config?.case && Object.hasOwn(editableProtocolFields, config.case);
}

export function editableConfig(provider?: LlmProvider) {
  const config = provider?.protocolConfig;
  return isEditableConfig(config) ? config : undefined;
}

function isHttpConfig(config?: LlmProvider['protocolConfig']): config is HttpConfig {
  return !!config?.case && Object.hasOwn(protocolFields, config.case);
}

export function httpConfig(provider?: LlmProvider) {
  const config = provider?.protocolConfig;
  return isHttpConfig(config) ? config : undefined;
}

export function providerDefaults(provider?: LlmProvider) {
  const config = editableConfig(provider);
  const settings =
    config && config.case !== 'acp' ? modelSettingsDefaults(provider?.modelSettings) : modelSettingsDefaults();
  return {
    displayName: provider?.displayName ?? '',
    auth: provider?.authMode === AuthMode.NONE ? 'none' : 'key',
    enabled: provider?.enabled ?? true,
    ownerScope: (provider?.ownerScope === OwnerScope.USER ? 'user' : 'tenant') as 'tenant' | 'user',
    clearSecret: false,
    extraModelIds: settings.extraModelIds as string[],
    modelOverrides: settings.modelOverrides as ModelOverrideRuleDraft[],
    catalogAdmission: '' as '' | 'open' | 'empty' | 'restricted',
    ...protocolDefaults(config),
  };
}

function protocolDefaults(config?: EditableConfig) {
  const store = config?.case === 'geminiInteractions' ? config.value.store : undefined;
  const acp = config?.case === 'acp' ? config.value : undefined;
  return {
    protocol: config?.case ?? 'responses',
    baseUrl:
      config && config.case !== 'acp'
        ? config.value.baseUrl || (config?.case === 'deepSeekResponses' ? deepSeekBaseUrl : '')
        : '',
    defaultModel:
      config && config.case !== 'acp' ? config.value.defaultModel : (acp?.defaultConfigOverrides['model'] ?? ''),
    store: store === undefined ? 'default' : String(store),
    systemForDeveloper: config?.case === 'chatCompletions' && config.value.systemForDeveloper,
    organization: config?.case === 'responses' || config?.case === 'chatCompletions' ? config.value.organization : '',
    apiVersion: config?.case === 'messages' ? config.value.apiVersion : '',
    betaHeaders: config?.case === 'messages' ? config.value.betaHeaders.join('\n') : '',
    acpEnvironmentId: acp?.environmentId ?? '',
    acpCommand: acp?.command ?? '',
    acpArgs: acp ? acp.args.join('\n') : '',
  };
}

export type ProviderFields = ReturnType<typeof providerDefaults>;
export interface SavedProvider {
  provider?: LlmProvider;
  providerId?: string;
  discoverModels: boolean;
}

export function reconcileSavedCatalog(
  client: QueryClient,
  queryKey: ReturnType<typeof modelCatalogKey>,
  { provider, discoverModels }: SavedProvider,
) {
  const filter = { queryKey, exact: true };
  if (!discoverModels) {
    // Even a rename can return a catalog replaced by another editor.
    void client.resetQueries(filter);
  } else if (!provider?.hasModelCatalog) {
    // Discovery may fail. Never keep a previous connection's models as a fallback.
    client.removeQueries(filter);
  }
}

export function lines(value: string) {
  return value
    .split('\n')
    .map((line) => line.trim())
    .filter(Boolean);
}

function protocolSettings(fields: ReturnType<typeof protocolDefaults>) {
  const common = { baseUrl: fields.baseUrl.trim(), defaultModel: fields.defaultModel.trim() };
  const organization = fields.organization.trim();
  switch (fields.protocol) {
    case 'responses':
      return { case: 'responses', value: { ...common, organization } } as const;
    case 'deepSeekResponses':
      return { case: 'deepSeekResponses', value: common } as const;
    case 'chatCompletions':
      return {
        case: 'chatCompletions',
        value: { ...common, organization, systemForDeveloper: fields.systemForDeveloper },
      } as const;
    case 'messages':
      return {
        case: 'messages',
        value: { ...common, apiVersion: fields.apiVersion.trim(), betaHeaders: lines(fields.betaHeaders) },
      } as const;
    case 'geminiInteractions': {
      const store = fields.store === 'default' ? undefined : fields.store === 'true';
      return { case: 'geminiInteractions', value: { ...common, store } } as const;
    }
    case 'acp': {
      const defaultConfigOverrides: Record<string, string> = {};
      if (fields.defaultModel.trim()) defaultConfigOverrides['model'] = fields.defaultModel.trim();
      return {
        case: 'acp',
        value: {
          environmentId: fields.acpEnvironmentId.trim(),
          command: fields.acpCommand.trim(),
          args: lines(fields.acpArgs),
          defaultConfigOverrides,
        },
      } as const;
    }
    default:
      throw new Error('Unsupported provider protocol');
  }
}

export async function saveProvider(
  options: ProviderOptions,
  provider: LlmProvider | undefined,
  fields: ProviderFields,
  newKey: string | undefined,
  extra?: {
    expectedUpdatedAt?: Timestamp;
    currentAdmission?: CatalogAdmissionMode;
  },
): Promise<SavedProvider | undefined> {
  const displayName = fields.displayName.trim();
  const isAcp = fields.protocol === 'acp';
  const authMode = isAcp || fields.auth === 'none' ? AuthMode.NONE : AuthMode.API_KEY;
  const apiKey = authMode === AuthMode.API_KEY && !fields.clearSecret ? newKey : undefined;
  const { enabled } = fields;
  const protocolConfig = protocolSettings(fields);
  const nextModelSettings = isAcp ? undefined : buildModelSettingsInput(fields.extraModelIds, fields.modelOverrides);
  if (!provider) {
    const ownerScope = fields.ownerScope === 'user' ? OwnerScope.USER : OwnerScope.TENANT;
    const hasModelSettings =
      nextModelSettings && (nextModelSettings.extraModelIds.length > 0 || nextModelSettings.modelOverrides.length > 0);
    const result = await providerClient.createProvider(
      {
        displayName,
        ownerScope,
        protocolConfig,
        enabled,
        authMode,
        apiKey,
        modelSettings: hasModelSettings ? nextModelSettings : undefined,
      },
      options,
    );
    return { provider: result.provider, discoverModels: !isAcp && (result.provider?.enabled ?? enabled) };
  }

  const config = editableConfig(provider);
  if (!config || config.case !== protocolConfig.case) throw new Error('Provider protocol cannot change');

  // Compare only editable settings. A name-only edit must not replace a newer configuration.
  const initial = protocolSettings(protocolDefaults(config));
  const settingsChanged = JSON.stringify(protocolConfig) !== JSON.stringify(initial);
  const modelSettingsChanged =
    !isAcp &&
    nextModelSettings !== undefined &&
    !sameModelSettings(normalizeModelSettings(provider.modelSettings), nextModelSettings);
  const requestedAdmission = !isAcp ? formValueToAdmissionMode(fields.catalogAdmission) : undefined;
  const admissionChanged =
    requestedAdmission !== undefined &&
    (extra?.currentAdmission === undefined || requestedAdmission !== extra.currentAdmission);
  if (
    !settingsChanged &&
    !modelSettingsChanged &&
    !admissionChanged &&
    displayName === provider.displayName &&
    enabled === provider.enabled &&
    authMode === provider.authMode &&
    !apiKey &&
    !fields.clearSecret
  ) {
    return undefined;
  }
  // Updates replace the whole oneof. Preserve internal settings without putting them in the form.
  let updatedConfig: LlmProvider['protocolConfig'] | undefined;
  if (settingsChanged) {
    if (config.case === 'acp' && protocolConfig.case === 'acp') {
      const nextOverrides = { ...config.value.defaultConfigOverrides };
      if (protocolConfig.value.defaultConfigOverrides['model']) {
        nextOverrides['model'] = protocolConfig.value.defaultConfigOverrides['model'];
      } else {
        delete nextOverrides['model'];
      }
      updatedConfig = {
        case: 'acp',
        value: {
          ...config.value,
          ...protocolConfig.value,
          defaultConfigOverrides: nextOverrides,
        },
      };
    } else if (config.case !== 'acp' && protocolConfig.case !== 'acp') {
      updatedConfig = {
        case: config.case,
        value: { ...config.value, ...protocolConfig.value },
      } as LlmProvider['protocolConfig'];
    }
  }
  const result = await providerClient.updateProvider(
    {
      providerId: provider.id,
      displayName: displayName !== provider.displayName ? displayName : undefined,
      enabled: enabled !== provider.enabled ? enabled : undefined,
      authMode: authMode !== provider.authMode ? authMode : undefined,
      apiKey,
      clearSecret: fields.clearSecret,
      protocolConfig: updatedConfig,
      modelSettings: modelSettingsChanged ? nextModelSettings : undefined,
      expectedUpdatedAt: cloneTimestamp(extra?.expectedUpdatedAt ?? provider.updatedAt),
      catalogAdmission: admissionChanged ? { mode: requestedAdmission } : undefined,
    },
    options,
  );
  return { providerId: provider.id, provider: result.provider, discoverModels: !isAcp && result.discoverModels };
}
