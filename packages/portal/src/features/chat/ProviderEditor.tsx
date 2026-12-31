import {
  Button,
  CalloutBanner,
  Checkbox,
  Dialog,
  DialogBody,
  DialogFooter,
  FieldStack,
  Input,
  Select,
  Switch,
  Textarea,
} from '@memoh/ui';
import { useQueryClient } from '@tanstack/react-query';
import { useId, useMemo, useRef, useState, type ReactElement } from 'react';
import { Controller, useForm, useWatch } from 'react-hook-form';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { useMessages, type PortalMessages } from '#shared/i18n';
import { useActiveTenantUserId } from '#shared/session/tenantStore';
import { CatalogStatus, modelOption } from './ModelPicker';
import { EffectiveCatalogList, ModelSettingsEditor } from './ModelSettingsEditor';
import {
  disabledModelIdsFromDrafts,
  validateModelSettingsDraft,
  type ModelSettingsValidationErrors,
  type RuleValidationErrors,
} from './modelSettings';
import {
  CatalogAdmissionMode,
  cloneTimestamp,
  deepSeekBaseUrl,
  editableProtocolFields,
  eligibleWindow,
  isProviderConflictError,
  modelCatalogKey,
  protocolLabels,
  providerClient,
  providerDefaults,
  reconcileProviderUpdate,
  resolveCatalogAdmission,
  saveProvider,
  supportsChat,
  useAcpEnvironments,
  useModelCatalog,
  useProviderMutation,
  type LlmProvider,
  type ProviderFields,
  type SavedProvider,
  type Timestamp,
} from './providerApi';

interface ProviderEditorProps {
  tenantId: string;
  provider?: LlmProvider;
  refreshError: ReactElement | null;
  onClose: () => void;
  onSaved: (result: SavedProvider) => void;
}

type ErrorField = keyof ProviderFields | 'root.key' | 'root.clearSecret';
const advancedFields: ErrorField[] = ['organization', 'apiVersion', 'betaHeaders', 'store'];

const EXTRA_MODEL_FIELD_RE = /^model_settings\.extra_model_ids(?:\[(\d+)\]|\.(\d+))$/;
const RULE_FIELD_RE =
  /^model_settings\.model_overrides(?:\[(\d+)\]|\.(\d+))(?:\.([a-z_]+)(?:\.([a-z_]+))?(?:\..*|\[.*)?)?$/;

function mapModelSettingsViolations(
  violations: ReadonlyArray<{ field: string; formatted: string; reason: string }>,
  extraCount: number,
  ruleCount: number,
): { mapped: ModelSettingsValidationErrors; remaining: string[] } {
  const extraModelIds: Record<number, string> = {};
  const modelOverrides: Record<number, RuleValidationErrors> = {};
  const remaining: string[] = [];
  let hasErrors = false;

  for (const violation of violations) {
    const extraMatch = EXTRA_MODEL_FIELD_RE.exec(violation.field);
    if (extraMatch) {
      const idx = Number(extraMatch[1] ?? extraMatch[2]);
      if (Number.isInteger(idx) && idx >= 0 && idx < extraCount) {
        extraModelIds[idx] = violation.reason;
        hasErrors = true;
        continue;
      }
    }
    const ruleMatch = RULE_FIELD_RE.exec(violation.field);
    if (ruleMatch) {
      const idx = Number(ruleMatch[1] ?? ruleMatch[2]);
      if (Number.isInteger(idx) && idx >= 0 && idx < ruleCount) {
        const current: RuleValidationErrors = modelOverrides[idx] ?? {};
        const leaf = ruleMatch[3];
        const subleaf = ruleMatch[4];
        if (leaf === 'pattern') current.pattern = violation.reason;
        else if (leaf === 'member') current.member = violation.reason;
        else if (leaf === 'clear') current.clear = violation.reason;
        else if (leaf === 'context_window') current.contextWindow = violation.reason;
        else if (leaf === 'max_output_tokens') current.maxOutputTokens = violation.reason;
        else if (leaf === 'effort') current.effort = violation.reason;
        else if (leaf === 'service_tiers') current.serviceTiers = violation.reason;
        else if (leaf === 'set') {
          if (subleaf === 'context_window') current.contextWindow = violation.reason;
          else if (subleaf === 'input_token_limit') current.inputTokenLimit = violation.reason;
          else if (subleaf === 'max_output_tokens') current.maxOutputTokens = violation.reason;
          else if (subleaf === 'effective_context_window_percent') {
            current.effectiveContextWindowPercent = violation.reason;
          } else if (subleaf === 'auto_compaction_token_limit') {
            current.autoCompactionTokenLimit = violation.reason;
          } else if (subleaf === 'display_name') current.displayName = violation.reason;
          else if (subleaf === 'supports_tools') current.supportsTools = violation.reason;
          else if (subleaf === 'supports_reasoning') current.supportsReasoning = violation.reason;
          else if (subleaf === 'supports_vision') current.supportsVision = violation.reason;
          else if (subleaf === 'effort_levels') current.effort = violation.reason;
          else if (subleaf === 'default_effort') current.defaultEffort = violation.reason;
          else if (subleaf === 'service_tiers') current.serviceTiers = violation.reason;
          else current.rule = violation.reason;
        } else current.rule = violation.reason;
        modelOverrides[idx] = current;
        hasErrors = true;
        continue;
      }
    }
    remaining.push(violation.formatted);
  }

  return { mapped: { extraModelIds, modelOverrides, hasErrors }, remaining };
}

function mergeValidationErrors(
  client: ModelSettingsValidationErrors,
  server: ModelSettingsValidationErrors | null,
): ModelSettingsValidationErrors {
  if (!server?.hasErrors) return client;
  const extraModelIds: Record<number, string> = { ...server.extraModelIds, ...client.extraModelIds };
  const modelOverrides: Record<number, RuleValidationErrors> = {};
  const ruleKeys = new Set([
    ...Object.keys(server.modelOverrides).map(Number),
    ...Object.keys(client.modelOverrides).map(Number),
  ]);
  for (const idx of ruleKeys) {
    modelOverrides[idx] = { ...server.modelOverrides[idx], ...client.modelOverrides[idx] };
  }
  return { extraModelIds, modelOverrides, hasErrors: client.hasErrors || server.hasErrors };
}

function modelSettingsFieldLabels(m: PortalMessages): Record<string, string> {
  return {
    catalog_admission: m.chat_provider_admissionMode(),
    'catalog_admission.mode': m.chat_provider_admissionMode(),
    model_settings: m.chat_provider_modelSettings(),
    'model_settings.extra_model_ids': m.chat_provider_extraModels(),
    'model_settings.model_overrides': m.chat_provider_overrideRules(),
    'model_settings.model_overrides.pattern': m.chat_provider_rulePattern(),
    'model_settings.model_overrides.literal': m.chat_provider_ruleLiteral(),
    'model_settings.model_overrides.member': m.chat_provider_ruleDisable(),
    'model_settings.model_overrides.clear': m.chat_provider_ruleStateClear(),
    'model_settings.model_overrides.context_window': m.chat_provider_ruleContextWindow(),
    'model_settings.model_overrides.max_output_tokens': m.chat_provider_ruleMaxOutputTokens(),
    'model_settings.model_overrides.effort': m.chat_provider_ruleEffort(),
    'model_settings.model_overrides.effort.supported_levels': m.chat_provider_ruleEffort(),
    'model_settings.model_overrides.effort.default_level': m.chat_provider_ruleEffortDefault(),
    'model_settings.model_overrides.service_tiers': m.chat_provider_ruleServiceTiers(),
    'model_settings.model_overrides.set.context_window': m.chat_provider_ruleContextWindow(),
    'model_settings.model_overrides.set.input_token_limit': m.chat_provider_ruleInputTokenLimit(),
    'model_settings.model_overrides.set.max_output_tokens': m.chat_provider_ruleMaxOutputTokens(),
    'model_settings.model_overrides.set.effective_context_window_percent': m.chat_provider_ruleEffectivePercent(),
    'model_settings.model_overrides.set.auto_compaction_token_limit': m.chat_provider_ruleAutoCompactionLimit(),
    'model_settings.model_overrides.set.display_name': m.chat_provider_ruleDisplayName(),
    'model_settings.model_overrides.set.supports_tools': m.chat_provider_ruleSupportsTools(),
    'model_settings.model_overrides.set.supports_reasoning': m.chat_provider_ruleSupportsReasoning(),
    'model_settings.model_overrides.set.supports_vision': m.chat_provider_ruleSupportsVision(),
    'model_settings.model_overrides.set.effort_levels': m.chat_provider_ruleEffort(),
    'model_settings.model_overrides.set.default_effort': m.chat_provider_ruleEffortDefault(),
    'model_settings.model_overrides.set.service_tiers': m.chat_provider_ruleServiceTiers(),
    extra_model_ids: m.chat_provider_extraModels(),
    model_overrides: m.chat_provider_overrideRules(),
    pattern: m.chat_provider_rulePattern(),
    context_window: m.chat_provider_ruleContextWindow(),
    input_token_limit: m.chat_provider_ruleInputTokenLimit(),
    max_output_tokens: m.chat_provider_ruleMaxOutputTokens(),
    effective_context_window_percent: m.chat_provider_ruleEffectivePercent(),
    auto_compaction_token_limit: m.chat_provider_ruleAutoCompactionLimit(),
    effort: m.chat_provider_ruleEffort(),
    supported_levels: m.chat_provider_ruleEffort(),
    default_level: m.chat_provider_ruleEffortDefault(),
    effort_levels: m.chat_provider_ruleEffort(),
    default_effort: m.chat_provider_ruleEffortDefault(),
    service_tiers: m.chat_provider_ruleServiceTiers(),
    supports_tools: m.chat_provider_ruleSupportsTools(),
    supports_reasoning: m.chat_provider_ruleSupportsReasoning(),
    supports_vision: m.chat_provider_ruleSupportsVision(),
  };
}

function admissionModeLabel(m: PortalMessages, mode: CatalogAdmissionMode): string {
  switch (mode) {
    case CatalogAdmissionMode.OPEN:
      return m.chat_provider_admissionOpen();
    case CatalogAdmissionMode.EMPTY:
      return m.chat_provider_admissionEmpty();
    case CatalogAdmissionMode.RESTRICTED:
      return m.chat_provider_admissionRestricted();
    default:
      return m.chat_provider_admissionOpen();
  }
}

export function ProviderEditor({ tenantId, provider, refreshError, onClose, onSaved }: ProviderEditorProps) {
  const m = useMessages();
  const { applyFormError } = usePortalErrorFormatter();
  const queryClient = useQueryClient();
  const userId = useActiveTenantUserId();
  const id = useId();
  const keyInput = useRef<HTMLInputElement>(null);
  const advanced = useRef<HTMLDetailsElement>(null);
  const [baseProvider, setBaseProvider] = useState<LlmProvider | undefined>(provider);
  const [expectedUpdatedAt, setExpectedUpdatedAt] = useState<Timestamp | undefined>(() =>
    cloneTimestamp(provider?.updatedAt),
  );
  const [casConflict, setCasConflict] = useState(false);
  const [casReloaded, setCasReloaded] = useState(false);
  const [submitAttempted, setSubmitAttempted] = useState(false);
  const [serverModelErrors, setServerModelErrors] = useState<ModelSettingsValidationErrors | null>(null);
  const labels = protocolLabels(m);
  const protocols = Object.keys(labels).filter((key): key is ProviderFields['protocol'] =>
    Object.hasOwn(editableProtocolFields, key),
  );
  const {
    clearErrors,
    control,
    getValues,
    register,
    handleSubmit,
    reset,
    setError,
    setValue,
    formState: { errors, isSubmitting: submitting },
  } = useForm<ProviderFields>({
    defaultValues: providerDefaults(provider),
  });
  const [protocol, auth, enabled, clearSecret, extraModelIds, modelOverrides] = useWatch({
    control,
    name: ['protocol', 'auth', 'enabled', 'clearSecret', 'extraModelIds', 'modelOverrides'],
  });
  const activeProvider = baseProvider ?? provider;
  const isAcp = protocol === 'acp';
  const acpEnvs = useAcpEnvironments(isAcp && !activeProvider);
  const acpEnvId = useWatch({ control, name: 'acpEnvironmentId' });
  const acpCurrentModel = useWatch({ control, name: 'defaultModel' });
  const acpCachedModelOption =
    activeProvider?.protocolConfig.case === 'acp'
      ? activeProvider.protocolConfig.value.cachedConfigOptions.find((opt) => opt.id === 'model')
      : undefined;
  const needsCustomUrl = !isAcp && (protocol === 'chatCompletions' || auth === 'none');
  const needsKey = !isAcp && auth === 'key' && enabled && !activeProvider?.hasSecret;
  const canClear = !isAcp && activeProvider?.hasSecret && (auth === 'none' || !enabled);
  const { query } = useModelCatalog(!isAcp ? activeProvider?.id : undefined, 'http');
  const http = query.data?.case === 'http' ? query.data.value : undefined;
  const currentAdmission = http ? resolveCatalogAdmission(http) : undefined;
  const draftDisabledSet = useMemo(() => disabledModelIdsFromDrafts(modelOverrides), [modelOverrides]);
  const choices = useMemo(
    () =>
      (http?.catalog?.models ?? [])
        .filter((spec) => supportsChat(spec) && !draftDisabledSet.has(spec.id))
        .map(modelOption),
    [draftDisabledSet, http],
  );
  const extraChoices = useMemo(() => {
    const listed = new Set(choices.map((choice) => choice.value));
    const seen = new Set<string>();
    const options: Array<{ value: string; label: string; triggerLabel: string; trailing: string }> = [];
    for (const raw of extraModelIds) {
      const value = raw.trim();
      if (
        !value ||
        value.includes('*') ||
        (protocol === 'geminiInteractions' &&
          (value.startsWith('models/') || value.includes('/') || /\s/.test(value))) ||
        listed.has(value) ||
        draftDisabledSet.has(value) ||
        seen.has(value)
      ) {
        continue;
      }
      seen.add(value);
      options.push({
        value,
        label: value,
        triggerLabel: value,
        trailing: m.chat_provider_extraModelUnverified(),
      });
    }
    return options;
  }, [choices, draftDisabledSet, extraModelIds, m, protocol]);
  const allChoices = useMemo(() => [...choices, ...extraChoices], [choices, extraChoices]);
  const modelsReady = query.isEnabled && query.isSuccess && query.fetchStatus === 'idle' && !!http;
  const clientModelValidation = useMemo(
    () =>
      isAcp
        ? { extraModelIds: {}, modelOverrides: {}, hasErrors: false }
        : validateModelSettingsDraft(extraModelIds, modelOverrides, protocol, m),
    [extraModelIds, isAcp, m, modelOverrides, protocol],
  );
  const modelValidation = useMemo(
    () => mergeValidationErrors(clientModelValidation, serverModelErrors),
    [clientModelValidation, serverModelErrors],
  );
  // Read the password only at dispatch, never from mutation variables or form state.
  const save = useProviderMutation(
    tenantId,
    (values: ProviderFields, options) =>
      saveProvider(options, activeProvider, values, keyInput.current?.value.trim() || undefined, {
        expectedUpdatedAt,
        currentAdmission,
      }),
    {
      onSuccess: (result) => {
        setCasConflict(false);
        setCasReloaded(false);
        if (result) onSaved(result);
        else onClose();
      },
      onError(error, values) {
        if (activeProvider && isProviderConflictError(error)) {
          setCasConflict(true);
          setCasReloaded(false);
          return;
        }
        const prefix = editableProtocolFields[values.protocol];
        const result = applyFormError<ErrorField>(error, {
          fields: [
            'displayName',
            'baseUrl',
            'defaultModel',
            'auth',
            'acpEnvironmentId',
            'acpCommand',
            'acpArgs',
            'root.key',
            'root.clearSecret',
            ...advancedFields,
          ],
          fieldLabels: modelSettingsFieldLabels(m),
          aliases: {
            display_name: 'displayName',
            base_url: 'baseUrl',
            default_model: 'defaultModel',
            auth_mode: 'auth',
            api_key: 'root.key',
            clear_secret: 'root.clearSecret',
            [`${prefix}.base_url`]: 'baseUrl',
            [`${prefix}.default_model`]: 'defaultModel',
            'deepseek_responses.base_url': 'baseUrl',
            'deepseek_responses.default_model': 'defaultModel',
            'responses.organization': 'organization',
            'chat_completions.organization': 'organization',
            'gemini_interactions.store': 'store',
            'messages.api_version': 'apiVersion',
            'messages.beta_headers': 'betaHeaders',
            'acp.environment_id': 'acpEnvironmentId',
            'acp.command': 'acpCommand',
            'acp.args': 'acpArgs',
          },
          setError(name, fieldError, options) {
            if (advanced.current && advancedFields.includes(name)) advanced.current.open = true;
            setError(name, fieldError, options);
          },
        });
        if (values.protocol !== 'acp' && result.unmatchedViolations.length > 0) {
          const { mapped, remaining } = mapModelSettingsViolations(
            result.unmatchedViolations,
            values.extraModelIds.length,
            values.modelOverrides.length,
          );
          if (mapped.hasErrors) setServerModelErrors(mapped);
          const summary = remaining.length > 0 ? remaining.join(' ') : mapped.hasErrors ? null : result.summary;
          if (summary) setError('root.server', { message: summary });
        } else if (result.summary) {
          setError('root.server', { message: result.summary });
        }
      },
    },
  );

  const reloadLatest = useProviderMutation(
    tenantId,
    async (providerId: string, options) => {
      const res = await providerClient.getProvider({ providerId }, options);
      return res.provider;
    },
    {
      onSuccess(latest) {
        if (!latest) return;
        // Preserve the user's unsaved draft while advancing the CAS baseline timestamp.
        setBaseProvider(latest);
        setExpectedUpdatedAt(cloneTimestamp(latest.updatedAt));
        setCasConflict(false);
        setCasReloaded(true);
        if (userId) {
          reconcileProviderUpdate(queryClient, tenantId, userId, latest);
          void queryClient.invalidateQueries({
            queryKey: modelCatalogKey(tenantId, userId, latest.id),
            exact: true,
          });
        }
      },
      onError(error) {
        const result = applyFormError<ErrorField>(error, { fields: [], setError });
        if (result.summary) setError('root.server', { message: result.summary });
      },
    },
  );

  const isSubmitting = submitting || save.isPending || reloadLatest.isPending;
  const canSubmit = !refreshError && !isSubmitting;
  const clearError = errors.root?.clearSecret?.message;
  const summary = [!canClear && clearError, errors.root?.server?.message].filter(Boolean).join(' ');

  function editSecret(clear?: boolean) {
    clearErrors('root.key');
    clearErrors('root.clearSecret');
    if (clear !== undefined) setValue('clearSecret', clear);
  }

  function changeProtocol(next: ProviderFields['protocol']) {
    setSubmitAttempted(false);
    setServerModelErrors(null);
    reset({
      ...providerDefaults(),
      displayName: getValues('displayName'),
      ownerScope: getValues('ownerScope'),
      enabled,
      protocol: next,
      auth: next === 'acp' ? 'none' : 'key',
      baseUrl: next === 'deepSeekResponses' ? deepSeekBaseUrl : '',
    });
  }

  function updateDefaultUrl(nextAuth: string) {
    const current = getValues('baseUrl').trim();
    if (current && !(protocol === 'deepSeekResponses' && current === deepSeekBaseUrl)) return;
    clearErrors('baseUrl');
    setValue('baseUrl', protocol === 'deepSeekResponses' && nextAuth === 'key' ? deepSeekBaseUrl : '');
  }

  async function submit(values: ProviderFields) {
    setSubmitAttempted(true);
    setCasReloaded(false);
    if (values.protocol !== 'acp') {
      const check = validateModelSettingsDraft(values.extraModelIds, values.modelOverrides, values.protocol, m);
      if (check.hasErrors) return;
      const draftDisabled = disabledModelIdsFromDrafts(values.modelOverrides);
      const draftExtraSet = new Set(
        values.extraModelIds
          .map((item) => item.trim())
          .filter(
            (item) =>
              item &&
              !item.includes('*') &&
              !draftDisabled.has(item) &&
              (values.protocol !== 'geminiInteractions' ||
                (!item.startsWith('models/') && !item.includes('/') && !/\s/.test(item))),
          ),
      );
      const allowedDefault =
        !values.defaultModel ||
        values.defaultModel === providerDefaults(activeProvider).defaultModel ||
        (!draftDisabled.has(values.defaultModel.trim()) &&
          ((modelsReady && choices.some(({ value }) => value === values.defaultModel)) ||
            draftExtraSet.has(values.defaultModel.trim())));
      if (!allowedDefault) {
        setError('defaultModel', { message: m.chat_provider_notListed() });
        return;
      }
    }
    if (values.protocol !== 'acp' && values.auth === 'none' && activeProvider?.hasSecret && !values.clearSecret) {
      setError('root.clearSecret', { message: m.chat_provider_confirmClear() });
      return;
    }
    if (needsKey && !keyInput.current?.value.trim()) {
      setError('root.key', { message: m.error_violation_required() });
      keyInput.current?.focus();
      return;
    }
    // Errors are mapped to fields by the mutation callback; keep the form submitting until settlement.
    await save.submit(values);
  }

  function defaultModelField() {
    const fieldId = `${id}-defaultModel`;
    return (
      <Controller
        control={control}
        name="defaultModel"
        render={({ field, fieldState }) => (
          <FieldStack
            label={m.chat_provider_model()}
            htmlFor={fieldId}
            error={fieldState.error?.message}
            hint={
              modelsReady && http.catalog && field.value && !allChoices.some((choice) => choice.value === field.value)
                ? m.chat_provider_notListed()
                : undefined
            }
          >
            <Select
              id={fieldId}
              ref={field.ref}
              variant="field"
              value={field.value}
              placeholder={field.value}
              aria-invalid={fieldState.invalid}
              disabled={isSubmitting || (!modelsReady && !extraChoices.length) || (!allChoices.length && !field.value)}
              options={[{ value: '', label: m.chat_provider_noDefault() }, ...allChoices]}
              onValueChange={field.onChange}
            />
          </FieldStack>
        )}
      />
    );
  }

  return (
    <Dialog
      open
      size={isAcp ? 'lg' : 'xl'}
      mobilePresentation="sheet"
      title={provider ? m.chat_provider_edit() : m.chat_provider_add()}
      loading={isSubmitting}
      onOpenChange={(open) => !open && onClose()}
    >
      <form
        className="flex min-h-0 flex-1 flex-col"
        autoComplete="off"
        noValidate
        onSubmit={(event) => (canSubmit ? void handleSubmit(submit)(event) : event.preventDefault())}
      >
        <DialogBody>
          {refreshError}
          {casConflict && activeProvider && (
            <CalloutBanner
              className="mb-3"
              tone="warning"
              title={m.chat_provider_casConflictTitle()}
              description={m.chat_provider_casConflictHint()}
              action={
                <Button
                  type="button"
                  size="xs"
                  variant="secondary"
                  loading={reloadLatest.isPending}
                  onClick={() => void reloadLatest.submit(activeProvider.id)}
                >
                  {m.chat_provider_casConflictReload()}
                </Button>
              }
            />
          )}
          {casReloaded && (
            <CalloutBanner className="mb-3" tone="info" description={m.chat_provider_casConflictReloaded()} />
          )}
          <fieldset disabled={isSubmitting} className="grid min-w-0 gap-3 sm:grid-cols-2">
            <FieldStack
              label={m.chat_provider_name()}
              htmlFor={`${id}-name`}
              error={errors.displayName?.message}
              required
            >
              <Input
                id={`${id}-name`}
                invalid={!!errors.displayName}
                {...register('displayName', { validate: (name) => !!name.trim() || m.error_violation_required() })}
              />
            </FieldStack>
            <FieldStack label={m.chat_provider_protocol()} htmlFor={`${id}-protocol`}>
              <Controller
                control={control}
                name="protocol"
                render={({ field }) => (
                  <Select
                    id={`${id}-protocol`}
                    variant="field"
                    disabled={!!provider || isSubmitting}
                    value={field.value}
                    onValueChange={changeProtocol}
                    options={protocols.map((value) => ({ value, label: labels[value] }))}
                  />
                )}
              />
            </FieldStack>
            {!provider && (
              <FieldStack className="sm:col-span-2" label={m.chat_provider_scope()} htmlFor={`${id}-scope`}>
                <Controller
                  control={control}
                  name="ownerScope"
                  render={({ field }) => (
                    <Select
                      id={`${id}-scope`}
                      variant="field"
                      disabled={isSubmitting}
                      value={field.value}
                      onValueChange={field.onChange}
                      options={[
                        { value: 'tenant', label: m.chat_provider_scopeTenant() },
                        { value: 'user', label: m.chat_provider_scopeUser() },
                      ]}
                    />
                  )}
                />
              </FieldStack>
            )}
            {isAcp ? (
              <>
                <FieldStack
                  label={m.chat_provider_acpEnvironment()}
                  htmlFor={`${id}-acp-env`}
                  error={errors.acpEnvironmentId?.message}
                  required
                >
                  <Input
                    id={`${id}-acp-env`}
                    disabled={!!provider || isSubmitting}
                    invalid={!!errors.acpEnvironmentId}
                    {...register('acpEnvironmentId', {
                      validate: (val) => !!val.trim() || m.error_violation_required(),
                    })}
                  />
                  {!provider && (acpEnvs.data?.length ?? 0) > 0 && (
                    <div className="flex flex-wrap gap-1 pt-1">
                      {acpEnvs.data!.map((env) => (
                        <Button
                          key={env.workspaceId}
                          type="button"
                          size="xs"
                          variant={acpEnvId.trim() === env.workspaceId ? 'secondary' : 'ghost'}
                          disabled={isSubmitting}
                          onClick={() => {
                            clearErrors('acpEnvironmentId');
                            setValue('acpEnvironmentId', env.workspaceId, { shouldDirty: true });
                          }}
                        >
                          {env.name || env.workspaceId} (
                          {env.online ? m.chat_provider_acpOnline() : m.chat_provider_acpOffline()})
                        </Button>
                      ))}
                    </div>
                  )}
                </FieldStack>
                <FieldStack
                  label={m.chat_provider_acpCommand()}
                  htmlFor={`${id}-acp-cmd`}
                  error={errors.acpCommand?.message}
                  required
                >
                  <Input
                    id={`${id}-acp-cmd`}
                    placeholder="claude"
                    invalid={!!errors.acpCommand}
                    {...register('acpCommand', {
                      validate: (val) => !!val.trim() || m.error_violation_required(),
                    })}
                  />
                </FieldStack>
                <FieldStack
                  className="sm:col-span-2"
                  label={m.chat_provider_acpArgs()}
                  htmlFor={`${id}-acp-args`}
                  error={errors.acpArgs?.message}
                >
                  <Textarea id={`${id}-acp-args`} rows={2} invalid={!!errors.acpArgs} {...register('acpArgs')} />
                </FieldStack>
                <FieldStack
                  className="sm:col-span-2"
                  label={m.chat_provider_acpModel()}
                  htmlFor={`${id}-acp-model`}
                  error={errors.defaultModel?.message}
                >
                  <Input id={`${id}-acp-model`} invalid={!!errors.defaultModel} {...register('defaultModel')} />
                  {acpCachedModelOption && acpCachedModelOption.choices.length > 0 && (
                    <div className="flex flex-wrap gap-1 pt-1">
                      {acpCachedModelOption.choices.map((choice) => (
                        <Button
                          key={choice.value}
                          type="button"
                          size="xs"
                          variant={acpCurrentModel.trim() === choice.value ? 'secondary' : 'ghost'}
                          disabled={isSubmitting}
                          onClick={() => {
                            clearErrors('defaultModel');
                            setValue('defaultModel', choice.value, { shouldDirty: true });
                          }}
                        >
                          {choice.name || choice.value}
                        </Button>
                      ))}
                    </div>
                  )}
                </FieldStack>
              </>
            ) : (
              <>
                <FieldStack
                  className="sm:col-span-2"
                  label={m.chat_provider_url()}
                  htmlFor={`${id}-url`}
                  error={errors.baseUrl?.message}
                  required={needsCustomUrl}
                >
                  <Input
                    id={`${id}-url`}
                    type="url"
                    placeholder={needsCustomUrl ? undefined : m.chat_provider_defaultUrl()}
                    invalid={!!errors.baseUrl}
                    {...register('baseUrl', {
                      validate: (url) => {
                        if (!needsCustomUrl || url.trim()) return true;
                        if (protocol === 'chatCompletions') return m.chat_provider_compatibleUrl();
                        return m.chat_provider_customUrl();
                      },
                    })}
                  />
                </FieldStack>
                <FieldStack label={m.chat_provider_auth()} htmlFor={`${id}-auth`} error={errors.auth?.message}>
                  <Controller
                    control={control}
                    name="auth"
                    render={({ field }) => (
                      <Select
                        id={`${id}-auth`}
                        ref={field.ref}
                        variant="field"
                        value={field.value}
                        disabled={isSubmitting}
                        options={[
                          { value: 'key', label: m.chat_provider_key() },
                          { value: 'none', label: m.chat_provider_none() },
                        ]}
                        onValueChange={(value) => {
                          updateDefaultUrl(value);
                          clearErrors('auth');
                          field.onChange(value);
                          editSecret(false);
                        }}
                      />
                    )}
                  />
                </FieldStack>
              </>
            )}
            {auth === 'key' && !clearSecret && !isAcp && (
              <FieldStack
                label={m.chat_provider_key()}
                htmlFor={`${id}-key`}
                required={needsKey}
                error={errors.root?.key?.message}
              >
                <Input
                  key={protocol}
                  id={`${id}-key`}
                  ref={keyInput}
                  type="password"
                  autoComplete="new-password"
                  data-sentry-block=""
                  invalid={!!errors.root?.key}
                  onChange={() => editSecret()}
                  placeholder={provider?.hasSecret ? m.chat_provider_keep() : undefined}
                />
              </FieldStack>
            )}
            {canClear && (
              <FieldStack className="sm:col-span-2" error={clearError}>
                <label className="flex items-center gap-2 text-[13px] text-ink">
                  <Checkbox checked={clearSecret} disabled={isSubmitting} onCheckedChange={editSecret} />
                  {m.chat_provider_clear()}
                </label>
              </FieldStack>
            )}
            {!isAcp &&
              (provider ? (
                <div className="grid min-w-0 gap-3 sm:col-span-2">
                  <CatalogStatus query={query} />
                  {((modelsReady && !choices.length) || query.isError) && (
                    <div className="grid gap-1 text-[13px] text-ink-2">
                      {modelsReady && !choices.length && (
                        <p>
                          {currentAdmission === CatalogAdmissionMode.EMPTY
                            ? m.chat_model_empty()
                            : !http.catalog
                              ? m.chat_model_noCatalog()
                              : http.catalog.models.some((spec) => !eligibleWindow(spec))
                                ? m.chat_model_window()
                                : m.chat_model_empty()}
                        </p>
                      )}
                      <p>{m.chat_provider_manualHint()}</p>
                    </div>
                  )}
                  {defaultModelField()}
                  {modelsReady && currentAdmission !== undefined && (
                    <FieldStack
                      label={m.chat_provider_admissionMode()}
                      htmlFor={`${id}-admission`}
                      hint={m.chat_provider_admissionModeHint()}
                    >
                      <Controller
                        control={control}
                        name="catalogAdmission"
                        render={({ field }) => (
                          <Select
                            id={`${id}-admission`}
                            ref={field.ref}
                            variant="field"
                            disabled={isSubmitting}
                            value={field.value}
                            onValueChange={field.onChange}
                            options={[
                              {
                                value: '',
                                label: m.chat_provider_admissionKeep({
                                  mode: admissionModeLabel(m, currentAdmission),
                                }),
                              },
                              { value: 'open', label: m.chat_provider_admissionOpen() },
                              { value: 'empty', label: m.chat_provider_admissionEmpty() },
                              { value: 'restricted', label: m.chat_provider_admissionRestricted() },
                            ]}
                          />
                        )}
                      />
                    </FieldStack>
                  )}
                </div>
              ) : (
                <p className="text-[13px] text-ink-2 sm:col-span-2">{m.chat_provider_discoverHint()}</p>
              ))}
            {!isAcp && (
              <ModelSettingsEditor
                protocol={protocol}
                extraModelIds={extraModelIds}
                modelOverrides={modelOverrides}
                savedCatalogModels={http?.catalog?.models}
                projection={http?.projection}
                savedModelSettings={provider ? (http?.modelSettings ?? provider.modelSettings) : undefined}
                validation={modelValidation}
                showRequiredErrors={submitAttempted}
                disabled={isSubmitting}
                onExtraModelIdsChange={(next) => {
                  setServerModelErrors(null);
                  setValue('extraModelIds', next, { shouldDirty: true });
                }}
                onModelOverridesChange={(next) => {
                  setServerModelErrors(null);
                  setValue('modelOverrides', next, { shouldDirty: true });
                }}
              />
            )}
            {!isAcp && provider && (http?.catalog || (http?.projection?.knownModels.length ?? 0) > 0) && (
              <details className="min-w-0 sm:col-span-2">
                <summary className="cursor-pointer text-[13px] font-medium text-ink">
                  {m.chat_provider_effectiveCatalog({
                    count: http?.projection?.knownModels.length || http?.catalog?.models.length || 0,
                  })}
                </summary>
                <div className="mt-2">
                  <EffectiveCatalogList
                    protocol={protocol}
                    models={http?.catalog?.models ?? []}
                    modelSettings={http?.modelSettings ?? provider.modelSettings}
                    projection={http?.projection}
                  />
                </div>
              </details>
            )}
            {protocol !== 'deepSeekResponses' && !isAcp && (
              <details key={protocol} ref={advanced} className="min-w-0 sm:col-span-2">
                <summary className="cursor-pointer text-[13px] font-medium text-ink">
                  {m.chat_provider_advanced()}
                </summary>
                <div className="mt-3 grid min-w-0 gap-3 sm:grid-cols-2">
                  {(protocol === 'responses' || protocol === 'chatCompletions') && (
                    <FieldStack
                      className="sm:col-span-2"
                      label={m.chat_provider_org()}
                      htmlFor={`${id}-org`}
                      error={errors.organization?.message}
                    >
                      <Input id={`${id}-org`} invalid={!!errors.organization} {...register('organization')} />
                    </FieldStack>
                  )}
                  {protocol === 'chatCompletions' && (
                    <Controller
                      control={control}
                      name="systemForDeveloper"
                      render={({ field }) => (
                        <label className="flex items-center gap-2 text-[13px] text-ink sm:col-span-2">
                          <Checkbox checked={field.value} onCheckedChange={field.onChange} disabled={isSubmitting} />
                          {m.chat_provider_systemForDeveloper()}
                        </label>
                      )}
                    />
                  )}
                  {protocol === 'messages' && (
                    <>
                      <FieldStack
                        label={m.chat_provider_version()}
                        htmlFor={`${id}-version`}
                        error={errors.apiVersion?.message}
                      >
                        <Input id={`${id}-version`} invalid={!!errors.apiVersion} {...register('apiVersion')} />
                      </FieldStack>
                      <FieldStack
                        label={m.chat_provider_beta()}
                        htmlFor={`${id}-beta`}
                        error={errors.betaHeaders?.message}
                      >
                        <Textarea
                          id={`${id}-beta`}
                          rows={2}
                          invalid={!!errors.betaHeaders}
                          {...register('betaHeaders')}
                        />
                      </FieldStack>
                    </>
                  )}
                  {protocol === 'geminiInteractions' && (
                    <FieldStack
                      className="sm:col-span-2"
                      label={m.chat_provider_store()}
                      htmlFor={`${id}-store`}
                      error={errors.store?.message}
                    >
                      <Controller
                        control={control}
                        name="store"
                        render={({ field }) => (
                          <Select
                            id={`${id}-store`}
                            ref={field.ref}
                            variant="field"
                            value={field.value}
                            onValueChange={field.onChange}
                            aria-invalid={!!errors.store}
                            disabled={isSubmitting}
                            options={[
                              { value: 'default', label: m.chat_provider_storeDefault() },
                              { value: 'true', label: m.chat_provider_storeOn() },
                              { value: 'false', label: m.chat_provider_storeOff() },
                            ]}
                          />
                        )}
                      />
                    </FieldStack>
                  )}
                </div>
              </details>
            )}
            <label className="flex items-center gap-2 text-[13px] text-ink sm:col-span-2">
              <Switch
                checked={enabled}
                disabled={isSubmitting}
                onCheckedChange={(checked) => {
                  setValue('enabled', checked);
                  if (auth === 'key') editSecret(checked ? false : undefined);
                  else clearErrors('root.key');
                }}
              />
              {m.common_enabled()}
            </label>
          </fieldset>
          {summary && (
            <CalloutBanner className="mt-3" tone="danger">
              {summary}
            </CalloutBanner>
          )}
        </DialogBody>
        <DialogFooter>
          <Button type="button" variant="ghost" disabled={isSubmitting} onClick={onClose}>
            {m.common_cancel()}
          </Button>
          <Button type="submit" variant="primary" loading={isSubmitting} disabled={!canSubmit}>
            {provider ? m.common_save() : m.common_create()}
          </Button>
        </DialogFooter>
      </form>
    </Dialog>
  );
}
