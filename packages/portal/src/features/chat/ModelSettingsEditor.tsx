import { Badge, Button, Checkbox, FieldStack, IconButton, Input, Select, SurfaceCard } from '@memoh/ui';
import { ArrowDown, ArrowUp, Plus, Trash2 } from 'lucide-react';
import { useId, useMemo, useState } from 'react';
import { useMessages, type PortalMessages } from '#shared/i18n';
import {
  allowedEffortLevelsForProtocol,
  CatalogAdmissionMode,
  CatalogManagementState,
  computeRuleOverlaps,
  createRuleDraft,
  disabledModelIds,
  formatTokenCount,
  isExactRuleSelector,
  matchedRuleIndicesForModel,
  ModelFieldSource,
  ModelMemberAction,
  ModelOverrideClearField,
  normalizeClearFields,
  parseEffectiveContextPercent,
  parsePositiveTokenLimit,
  provenanceByModelId,
  reorderItem,
  uniqueStrings,
  validateExtraModelId,
  type BoolOverrideValue,
  type ModelOverrideRuleDraft,
  type ModelSettings,
  type ModelSettingsValidationErrors,
  type ModelSpec,
  type OverrideFieldKey,
} from './modelSettings';
import { SERVICE_TIER_ORDER, effortLabel, eligibleWindow, tierLabel, type CatalogProjectionInfo } from './providerApi';

interface ModelSettingsEditorProps {
  protocol: string;
  extraModelIds: string[];
  modelOverrides: ModelOverrideRuleDraft[];
  savedCatalogModels?: readonly ModelSpec[];
  projection?: CatalogProjectionInfo;
  savedModelSettings?: ModelSettings;
  validation: ModelSettingsValidationErrors;
  showRequiredErrors: boolean;
  disabled: boolean;
  onExtraModelIdsChange: (next: string[]) => void;
  onModelOverridesChange: (next: ModelOverrideRuleDraft[]) => void;
}

const CLEAR_SELECT_VALUE = '__clear__';

function overrideFieldLabel(m: PortalMessages, field: OverrideFieldKey): string {
  switch (field) {
    case 'contextWindow':
      return m.chat_provider_ruleFieldContext();
    case 'inputTokenLimit':
      return m.chat_provider_ruleFieldInputLimit();
    case 'maxOutputTokens':
      return m.chat_provider_ruleFieldMaxOutput();
    case 'effectiveContextWindowPercent':
      return m.chat_provider_ruleFieldEffectivePercent();
    case 'autoCompactionTokenLimit':
      return m.chat_provider_ruleFieldAutoCompaction();
    case 'displayName':
      return m.chat_provider_ruleFieldDisplayName();
    case 'supportsTools':
      return m.chat_provider_ruleFieldSupportsTools();
    case 'supportsReasoning':
      return m.chat_provider_ruleFieldSupportsReasoning();
    case 'supportsVision':
      return m.chat_provider_ruleFieldSupportsVision();
    case 'effortLevels':
      return m.chat_provider_ruleFieldEffort();
    case 'defaultEffort':
      return m.chat_provider_ruleFieldEffortDefault();
    case 'serviceTiers':
      return m.chat_provider_ruleFieldTiers();
    case 'member':
      return m.chat_provider_ruleFieldMember();
  }
}

function provenanceFieldLabel(m: PortalMessages, key: string): string | undefined {
  switch (key) {
    case 'context_window':
      return m.chat_provider_ruleFieldContext();
    case 'input_token_limit':
      return m.chat_provider_ruleFieldInputLimit();
    case 'max_output_tokens':
      return m.chat_provider_ruleFieldMaxOutput();
    case 'effective_context_window_percent':
      return m.chat_provider_ruleFieldEffectivePercent();
    case 'auto_compaction_token_limit':
      return m.chat_provider_ruleFieldAutoCompaction();
    case 'display_name':
      return m.chat_provider_ruleFieldDisplayName();
    case 'supports_tools':
      return m.chat_provider_ruleFieldSupportsTools();
    case 'supports_reasoning':
      return m.chat_provider_ruleFieldSupportsReasoning();
    case 'supports_vision':
      return m.chat_provider_ruleFieldSupportsVision();
    case 'effort_levels':
      return m.chat_provider_ruleFieldEffort();
    case 'default_effort':
      return m.chat_provider_ruleFieldEffortDefault();
    case 'service_tiers':
      return m.chat_provider_ruleFieldTiers();
    default:
      return undefined;
  }
}

function fieldSourceMeta(
  m: PortalMessages,
  source: ModelFieldSource,
): { label: string; tone: 'neutral' | 'surface' | 'accent' | 'warning' } | undefined {
  switch (source) {
    case ModelFieldSource.UPSTREAM:
      return { label: m.chat_provider_sourceUpstream(), tone: 'neutral' };
    case ModelFieldSource.REFERENCE:
      return { label: m.chat_provider_sourceReference(), tone: 'surface' };
    case ModelFieldSource.BUILTIN:
      return { label: m.chat_provider_sourceBuiltin(), tone: 'surface' };
    case ModelFieldSource.OVERRIDE:
      return { label: m.chat_provider_sourceOverride(), tone: 'accent' };
    case ModelFieldSource.CLEARED:
      return { label: m.chat_provider_sourceCleared(), tone: 'warning' };
    default:
      return undefined;
  }
}

function admissionBadge(
  m: PortalMessages,
  mode?: CatalogAdmissionMode,
): { label: string; tone: 'neutral' | 'warning' | 'accent' } | undefined {
  switch (mode) {
    case CatalogAdmissionMode.OPEN:
      return { label: m.chat_model_openCatalog(), tone: 'accent' };
    case CatalogAdmissionMode.EMPTY:
      return { label: m.chat_model_emptyCatalog(), tone: 'warning' };
    case CatalogAdmissionMode.RESTRICTED:
      return { label: m.chat_model_restrictedCatalog(), tone: 'neutral' };
    default:
      return undefined;
  }
}

function managementStateBadge(
  m: PortalMessages,
  state?: CatalogManagementState,
): { label: string; tone: 'neutral' | 'ok' | 'warning' } | undefined {
  switch (state) {
    case CatalogManagementState.LEGACY:
      return { label: m.chat_provider_catalogStateLegacy(), tone: 'warning' };
    case CatalogManagementState.LAYERED:
      return { label: m.chat_provider_catalogStateLayered(), tone: 'ok' };
    default:
      return undefined;
  }
}

export function ModelSettingsEditor({
  protocol,
  extraModelIds,
  modelOverrides,
  savedCatalogModels,
  projection,
  savedModelSettings,
  validation,
  showRequiredErrors,
  disabled,
  onExtraModelIdsChange,
  onModelOverridesChange,
}: ModelSettingsEditorProps) {
  const m = useMessages();
  const baseId = useId();
  const [newExtraId, setNewExtraId] = useState('');
  const [newExtraError, setNewExtraError] = useState<string | undefined>();

  const savedExtraSet = useMemo(
    () => new Set((savedModelSettings?.extraModelIds ?? []).map((id) => id.trim()).filter(Boolean)),
    [savedModelSettings],
  );
  const savedCatalogIds = useMemo(
    () => new Set((savedCatalogModels ?? []).map((spec) => spec.id)),
    [savedCatalogModels],
  );
  const knownModelIds = useMemo(
    () =>
      uniqueStrings([
        ...(projection?.knownModels ?? []).map((spec) => spec.id),
        ...(savedCatalogModels ?? []).map((spec) => spec.id),
        ...extraModelIds.map((id) => id.trim()).filter(Boolean),
      ]),
    [projection, savedCatalogModels, extraModelIds],
  );
  const overlaps = useMemo(() => computeRuleOverlaps(modelOverrides, knownModelIds), [modelOverrides, knownModelIds]);
  const isEmptyAdmission = projection?.admission === CatalogAdmissionMode.EMPTY;

  function addExtraModel() {
    const error = validateExtraModelId(newExtraId, extraModelIds, m, protocol);
    if (error) {
      setNewExtraError(error);
      return;
    }
    onExtraModelIdsChange([...extraModelIds, newExtraId.trim()]);
    setNewExtraId('');
    setNewExtraError(undefined);
  }

  function updateRule(index: number, patch: Partial<Omit<ModelOverrideRuleDraft, 'localId'>>) {
    onModelOverridesChange(modelOverrides.map((rule, i) => (i === index ? { ...rule, ...patch } : rule)));
  }

  function setFieldCleared(
    index: number,
    field: ModelOverrideClearField,
    cleared: boolean,
    resetPatch?: Partial<Omit<ModelOverrideRuleDraft, 'localId'>>,
  ) {
    const rule = modelOverrides[index];
    if (!rule) return;
    const nextClear = cleared
      ? normalizeClearFields([...rule.clearFields, field])
      : rule.clearFields.filter((item) => item !== field);
    updateRule(index, { ...(cleared ? resetPatch : undefined), clearFields: nextClear });
  }

  function toggleLevel(index: number, level: string, checked: boolean) {
    const rule = modelOverrides[index];
    if (!rule) return;
    const current = uniqueStrings(rule.effortLevels);
    const nextLevels = checked ? uniqueStrings([...current, level]) : current.filter((item) => item !== level);
    const nextDefault = !checked && rule.effortDefault === level ? '' : rule.effortDefault;
    const nextClear = rule.clearFields.filter((item) => item !== ModelOverrideClearField.EFFORT_LEVELS);
    updateRule(index, {
      effortLevelsMode: nextLevels.length > 0 ? 'set' : 'keep',
      effortLevels: nextLevels,
      effortDefault: nextDefault,
      clearFields: nextClear,
    });
  }

  function toggleTier(index: number, tier: string, checked: boolean) {
    const rule = modelOverrides[index];
    if (!rule) return;
    const current = uniqueStrings(rule.serviceTiers);
    const nextTiers = checked ? uniqueStrings([...current, tier]) : current.filter((item) => item !== tier);
    const nextClear = rule.clearFields.filter((item) => item !== ModelOverrideClearField.SERVICE_TIERS);
    updateRule(index, {
      serviceTiersMode: nextTiers.length > 0 ? 'set' : 'keep',
      serviceTiers: nextTiers,
      clearFields: nextClear,
    });
  }

  function updateBoolField(
    index: number,
    key: 'supportsTools' | 'supportsReasoning' | 'supportsVision',
    clearField: ModelOverrideClearField,
    value: string,
  ) {
    const rule = modelOverrides[index];
    if (!rule) return;
    if (value === CLEAR_SELECT_VALUE) {
      updateRule(index, {
        [key]: 'keep',
        clearFields: normalizeClearFields([...rule.clearFields, clearField]),
      });
      return;
    }
    const nextValue: BoolOverrideValue = value === 'true' || value === 'false' ? value : 'keep';
    updateRule(index, {
      [key]: nextValue,
      clearFields: rule.clearFields.filter((item) => item !== clearField),
    });
  }

  const isResponses = protocol === 'responses';
  const isMessages = protocol === 'messages';
  const protocolLevels = useMemo(() => allowedEffortLevelsForProtocol(protocol), [protocol]);

  return (
    <div className="grid min-w-0 gap-4 sm:col-span-2">
      <div className="grid min-w-0 gap-2">
        <h3 className="text-[13.5px] font-medium text-ink">{m.chat_provider_extraModels()}</h3>
        <p className="text-[12.5px] leading-relaxed text-ink-2">
          {m.chat_provider_extraModelsHint()}
          {protocol === 'geminiInteractions' ? ` ${m.chat_provider_extraModelGemini()}` : ''}
        </p>
        {isEmptyAdmission && (
          <p className="text-[12px] text-status-warning">{m.chat_provider_extraModelsEmptyCatalogNote()}</p>
        )}
        <div className="flex items-start gap-2">
          <div className="min-w-0 flex-1">
            <Input
              id={`${baseId}-extra-add`}
              aria-label={m.chat_provider_extraModelPlaceholder()}
              placeholder={m.chat_provider_extraModelPlaceholder()}
              className="font-mono"
              value={newExtraId}
              disabled={disabled}
              invalid={!!newExtraError}
              autoComplete="off"
              autoCapitalize="none"
              spellCheck={false}
              onChange={(event) => {
                setNewExtraId(event.target.value);
                if (newExtraError) setNewExtraError(undefined);
              }}
              onKeyDown={(event) => {
                if (event.key === 'Enter') {
                  event.preventDefault();
                  if (!disabled) addExtraModel();
                }
              }}
            />
            {newExtraError && <p className="mt-1 text-[12px] text-danger">{newExtraError}</p>}
          </div>
          <Button type="button" size="sm" variant="secondary" disabled={disabled} onClick={addExtraModel}>
            <Plus size={14} aria-hidden="true" />
            {m.chat_provider_extraModelAdd()}
          </Button>
        </div>
        {validation.extraListError && <p className="text-[12px] text-danger">{validation.extraListError}</p>}
        {extraModelIds.length === 0 ? (
          <p className="text-[12.5px] text-ink-3">{m.chat_provider_extraModelsEmpty()}</p>
        ) : (
          <ul className="divide-y divide-card-border rounded-control border border-card-border bg-surface">
            {extraModelIds.map((rawId, index) => {
              const trimmed = rawId.trim();
              const rowError = validation.extraModelIds[index];
              const isSaved = savedExtraSet.has(trimmed);
              const inCatalog = savedCatalogIds.has(trimmed);
              return (
                <li key={`${trimmed}:${index}`} className="grid gap-1 px-3 py-2">
                  <div className="flex flex-wrap items-center gap-2">
                    <span className="min-w-0 flex-1 break-all font-mono text-[12.5px] text-ink">{rawId}</span>
                    {savedModelSettings !== undefined && (
                      <Badge tone={inCatalog && isSaved ? 'ok' : 'neutral'}>
                        {inCatalog && isSaved
                          ? m.chat_provider_extraModelInCatalog()
                          : m.chat_provider_extraModelPending()}
                      </Badge>
                    )}
                    <div className="flex shrink-0 items-center gap-0.5">
                      <IconButton
                        size="xs"
                        label={m.chat_provider_extraModelMoveUp({ id: trimmed || String(index + 1) })}
                        disabled={disabled || index === 0}
                        onClick={() => onExtraModelIdsChange(reorderItem(extraModelIds, index, index - 1))}
                      >
                        <ArrowUp size={13} aria-hidden="true" />
                      </IconButton>
                      <IconButton
                        size="xs"
                        label={m.chat_provider_extraModelMoveDown({ id: trimmed || String(index + 1) })}
                        disabled={disabled || index === extraModelIds.length - 1}
                        onClick={() => onExtraModelIdsChange(reorderItem(extraModelIds, index, index + 1))}
                      >
                        <ArrowDown size={13} aria-hidden="true" />
                      </IconButton>
                      <IconButton
                        size="xs"
                        label={m.chat_provider_extraModelRemove({ id: trimmed || String(index + 1) })}
                        disabled={disabled}
                        onClick={() => onExtraModelIdsChange(extraModelIds.filter((_, i) => i !== index))}
                      >
                        <Trash2 size={13} aria-hidden="true" />
                      </IconButton>
                    </div>
                  </div>
                  {rowError && <p className="text-[12px] text-danger">{rowError}</p>}
                </li>
              );
            })}
          </ul>
        )}
      </div>

      <div className="grid min-w-0 gap-2">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <h3 className="text-[13.5px] font-medium text-ink">{m.chat_provider_overrideRules()}</h3>
          <Button
            type="button"
            size="xs"
            variant="secondary"
            disabled={disabled}
            onClick={() => onModelOverridesChange([...modelOverrides, createRuleDraft()])}
          >
            <Plus size={13} aria-hidden="true" />
            {m.chat_provider_overrideRuleAdd()}
          </Button>
        </div>
        <p className="text-[12.5px] leading-relaxed text-ink-2">{m.chat_provider_overrideRulesHint()}</p>
        {validation.rulesListError && <p className="text-[12px] text-danger">{validation.rulesListError}</p>}
        {modelOverrides.length === 0 ? (
          <p className="text-[12.5px] text-ink-3">{m.chat_provider_overrideRulesEmpty()}</p>
        ) : (
          <div className="grid gap-2.5">
            {modelOverrides.map((rule, index) => {
              const ruleId = `${baseId}-${rule.localId}`;
              const ruleErrors = validation.modelOverrides[index];
              const showPatternError = ruleErrors?.pattern && (showRequiredErrors || rule.pattern.trim().length > 0);
              const showRuleEmptyError = ruleErrors?.rule && showRequiredErrors;
              const parsedCtx = parsePositiveTokenLimit(rule.contextWindow);
              const parsedInputLimit = parsePositiveTokenLimit(rule.inputTokenLimit);
              const parsedMaxOut = parsePositiveTokenLimit(rule.maxOutputTokens);
              const parsedEffectivePct = parseEffectiveContextPercent(rule.effectiveContextWindowPercent);
              const parsedAutoCompact = parsePositiveTokenLimit(rule.autoCompactionTokenLimit);
              const pattern = rule.pattern.trim();
              const matchedCount = pattern
                ? knownModelIds.filter((modelId) => matchedRuleIndicesForModel([rule], modelId).length > 0).length
                : 0;
              const overlap = overlaps[index];
              const allLevels = uniqueStrings([...protocolLevels, ...rule.effortLevels]);
              const defaultChoices = rule.effortLevels.length > 0 ? uniqueStrings(rule.effortLevels) : protocolLevels;
              const allTiers = uniqueStrings([...SERVICE_TIER_ORDER, ...rule.serviceTiers]);
              const clearSet = new Set(rule.clearFields);
              const ctxCleared = clearSet.has(ModelOverrideClearField.CONTEXT_WINDOW);
              const inputCleared = clearSet.has(ModelOverrideClearField.INPUT_TOKEN_LIMIT);
              const maxOutCleared = clearSet.has(ModelOverrideClearField.MAX_OUTPUT_TOKENS);
              const pctCleared = clearSet.has(ModelOverrideClearField.EFFECTIVE_CONTEXT_WINDOW_PERCENT);
              const autoCompactCleared = clearSet.has(ModelOverrideClearField.AUTO_COMPACTION_TOKEN_LIMIT);
              const displayNameCleared = clearSet.has(ModelOverrideClearField.DISPLAY_NAME);
              const toolsCleared = clearSet.has(ModelOverrideClearField.SUPPORTS_TOOLS);
              const reasoningCleared = clearSet.has(ModelOverrideClearField.SUPPORTS_REASONING);
              const visionCleared = clearSet.has(ModelOverrideClearField.SUPPORTS_VISION);
              const effortLevelsCleared = clearSet.has(ModelOverrideClearField.EFFORT_LEVELS);
              const defaultEffortCleared = clearSet.has(ModelOverrideClearField.DEFAULT_EFFORT);
              const tiersCleared = clearSet.has(ModelOverrideClearField.SERVICE_TIERS);
              const hasEffort =
                rule.effortLevelsMode === 'set' ||
                rule.effortLevels.length > 0 ||
                rule.effortDefault.trim().length > 0 ||
                effortLevelsCleared ||
                defaultEffortCleared;
              const hasTiers = rule.serviceTiersMode === 'set' || rule.serviceTiers.length > 0 || tiersCleared;
              const exactSelector = isExactRuleSelector(pattern, rule.literal);
              const isDisabledMember = rule.member === ModelMemberAction.DISABLE;
              const boolOptions = [
                { value: 'keep', label: m.chat_provider_ruleStateKeep() },
                { value: 'true', label: m.chat_provider_ruleBoolTrue() },
                { value: 'false', label: m.chat_provider_ruleBoolFalse() },
                { value: CLEAR_SELECT_VALUE, label: m.chat_provider_ruleStateClear() },
              ];
              return (
                <SurfaceCard key={rule.localId} bordered padding="sm" className="grid min-w-0 gap-3">
                  <div className="flex flex-wrap items-center justify-between gap-2">
                    <div className="flex flex-wrap items-center gap-2">
                      <Badge tone="neutral">{m.chat_provider_overrideRuleNumber({ index: index + 1 })}</Badge>
                      {rule.literal && <Badge tone="surface">{m.chat_provider_ruleLiteral()}</Badge>}
                      {isDisabledMember && <Badge tone="danger">{m.chat_provider_catalogDisabled()}</Badge>}
                      {pattern && knownModelIds.length > 0 && (
                        <span className="text-[12px] text-ink-2">
                          {m.chat_provider_ruleMatches({ matched: matchedCount, total: knownModelIds.length })}
                        </span>
                      )}
                    </div>
                    <div className="flex shrink-0 items-center gap-0.5">
                      <IconButton
                        size="xs"
                        label={m.chat_provider_overrideRuleMoveUp({ index: index + 1 })}
                        disabled={disabled || index === 0}
                        onClick={() => onModelOverridesChange(reorderItem(modelOverrides, index, index - 1))}
                      >
                        <ArrowUp size={13} aria-hidden="true" />
                      </IconButton>
                      <IconButton
                        size="xs"
                        label={m.chat_provider_overrideRuleMoveDown({ index: index + 1 })}
                        disabled={disabled || index === modelOverrides.length - 1}
                        onClick={() => onModelOverridesChange(reorderItem(modelOverrides, index, index + 1))}
                      >
                        <ArrowDown size={13} aria-hidden="true" />
                      </IconButton>
                      <IconButton
                        size="xs"
                        label={m.chat_provider_overrideRuleRemove({ index: index + 1 })}
                        disabled={disabled}
                        onClick={() => onModelOverridesChange(modelOverrides.filter((_, i) => i !== index))}
                      >
                        <Trash2 size={13} aria-hidden="true" />
                      </IconButton>
                    </div>
                  </div>
                  {overlap && overlap.laterRuleIndices.length > 0 && (
                    <p className="text-[12px] text-ink-2">
                      {m.chat_provider_ruleOverriddenBy({
                        rules: overlap.laterRuleIndices.map((idx) => idx + 1).join(', '),
                        fields: overlap.fields.map((field) => overrideFieldLabel(m, field)).join(', '),
                      })}
                    </p>
                  )}
                  <FieldStack
                    label={m.chat_provider_rulePattern()}
                    htmlFor={`${ruleId}-pattern`}
                    required
                    error={showPatternError ? ruleErrors?.pattern : undefined}
                  >
                    <Input
                      id={`${ruleId}-pattern`}
                      className="font-mono"
                      placeholder={m.chat_provider_rulePatternPlaceholder()}
                      value={rule.pattern}
                      disabled={disabled}
                      invalid={!!showPatternError}
                      autoComplete="off"
                      autoCapitalize="none"
                      spellCheck={false}
                      onChange={(event) => updateRule(index, { pattern: event.target.value })}
                    />
                  </FieldStack>
                  <div className="flex flex-wrap items-center gap-x-4 gap-y-2">
                    <span className="inline-flex items-center gap-1.5 text-[12.5px] text-ink">
                      <Checkbox
                        id={`${ruleId}-literal`}
                        checked={rule.literal}
                        disabled={disabled}
                        onCheckedChange={(checked) => updateRule(index, { literal: checked })}
                      />
                      <label htmlFor={`${ruleId}-literal`} className="cursor-pointer select-none">
                        {m.chat_provider_ruleLiteral()}
                      </label>
                    </span>
                    <span className="inline-flex items-center gap-1.5 text-[12.5px] text-ink">
                      <Checkbox
                        id={`${ruleId}-disable`}
                        checked={isDisabledMember}
                        disabled={disabled || (!isDisabledMember && !!pattern && !exactSelector)}
                        onCheckedChange={(checked) =>
                          updateRule(index, {
                            member: checked ? ModelMemberAction.DISABLE : ModelMemberAction.UNSPECIFIED,
                          })
                        }
                      />
                      <label htmlFor={`${ruleId}-disable`} className="cursor-pointer select-none">
                        {m.chat_provider_ruleDisable()}
                      </label>
                    </span>
                  </div>
                  {ruleErrors?.member ? (
                    <p className="text-[12px] text-danger">{ruleErrors.member}</p>
                  ) : (
                    isDisabledMember && <p className="text-[12px] text-ink-2">{m.chat_provider_ruleDisableHint()}</p>
                  )}

                  <p className="text-[12px] font-medium text-ink-2">{m.chat_provider_ruleSectionLimits()}</p>
                  <div className="grid min-w-0 gap-3 sm:grid-cols-2">
                    <FieldStack
                      label={m.chat_provider_ruleContextWindow()}
                      htmlFor={`${ruleId}-ctx`}
                      hint={
                        !ctxCleared && parsedCtx !== undefined
                          ? m.chat_provider_ruleTokensPreview({ count: formatTokenCount(parsedCtx) })
                          : undefined
                      }
                      error={ruleErrors?.contextWindow}
                    >
                      <div className="flex items-center gap-1.5">
                        <Input
                          id={`${ruleId}-ctx`}
                          inputMode="numeric"
                          placeholder={
                            ctxCleared ? m.chat_provider_ruleClearedPlaceholder() : m.chat_provider_ruleLeaveBlank()
                          }
                          value={rule.contextWindow}
                          disabled={disabled || (ctxCleared && !rule.contextWindow)}
                          invalid={!!ruleErrors?.contextWindow}
                          autoComplete="off"
                          onChange={(event) => updateRule(index, { contextWindow: event.target.value })}
                        />
                        <Button
                          type="button"
                          size="xs"
                          variant={ctxCleared ? 'secondary' : 'ghost'}
                          aria-pressed={ctxCleared}
                          aria-label={`${m.chat_provider_ruleStateClear()} ${m.chat_provider_ruleContextWindow()}`}
                          disabled={disabled}
                          onClick={() =>
                            setFieldCleared(index, ModelOverrideClearField.CONTEXT_WINDOW, !ctxCleared, {
                              contextWindow: '',
                            })
                          }
                        >
                          {m.chat_provider_ruleStateClear()}
                        </Button>
                      </div>
                    </FieldStack>
                    <FieldStack
                      label={m.chat_provider_ruleInputTokenLimit()}
                      htmlFor={`${ruleId}-input-limit`}
                      hint={
                        !inputCleared && parsedInputLimit !== undefined
                          ? m.chat_provider_ruleTokensPreview({ count: formatTokenCount(parsedInputLimit) })
                          : undefined
                      }
                      error={ruleErrors?.inputTokenLimit}
                    >
                      <div className="flex items-center gap-1.5">
                        <Input
                          id={`${ruleId}-input-limit`}
                          inputMode="numeric"
                          placeholder={
                            inputCleared ? m.chat_provider_ruleClearedPlaceholder() : m.chat_provider_ruleLeaveBlank()
                          }
                          value={rule.inputTokenLimit}
                          disabled={disabled || (inputCleared && !rule.inputTokenLimit)}
                          invalid={!!ruleErrors?.inputTokenLimit}
                          autoComplete="off"
                          onChange={(event) => updateRule(index, { inputTokenLimit: event.target.value })}
                        />
                        <Button
                          type="button"
                          size="xs"
                          variant={inputCleared ? 'secondary' : 'ghost'}
                          aria-pressed={inputCleared}
                          aria-label={`${m.chat_provider_ruleStateClear()} ${m.chat_provider_ruleInputTokenLimit()}`}
                          disabled={disabled}
                          onClick={() =>
                            setFieldCleared(index, ModelOverrideClearField.INPUT_TOKEN_LIMIT, !inputCleared, {
                              inputTokenLimit: '',
                            })
                          }
                        >
                          {m.chat_provider_ruleStateClear()}
                        </Button>
                      </div>
                    </FieldStack>
                    <FieldStack
                      label={m.chat_provider_ruleMaxOutputTokens()}
                      htmlFor={`${ruleId}-maxout`}
                      hint={
                        !maxOutCleared && parsedMaxOut !== undefined
                          ? m.chat_provider_ruleTokensPreview({ count: formatTokenCount(parsedMaxOut) })
                          : undefined
                      }
                      error={ruleErrors?.maxOutputTokens}
                    >
                      <div className="flex items-center gap-1.5">
                        <Input
                          id={`${ruleId}-maxout`}
                          inputMode="numeric"
                          placeholder={
                            maxOutCleared ? m.chat_provider_ruleClearedPlaceholder() : m.chat_provider_ruleLeaveBlank()
                          }
                          value={rule.maxOutputTokens}
                          disabled={disabled || (maxOutCleared && !rule.maxOutputTokens)}
                          invalid={!!ruleErrors?.maxOutputTokens}
                          autoComplete="off"
                          onChange={(event) => updateRule(index, { maxOutputTokens: event.target.value })}
                        />
                        <Button
                          type="button"
                          size="xs"
                          variant={maxOutCleared ? 'secondary' : 'ghost'}
                          aria-pressed={maxOutCleared}
                          aria-label={`${m.chat_provider_ruleStateClear()} ${m.chat_provider_ruleMaxOutputTokens()}`}
                          disabled={disabled}
                          onClick={() =>
                            setFieldCleared(index, ModelOverrideClearField.MAX_OUTPUT_TOKENS, !maxOutCleared, {
                              maxOutputTokens: '',
                            })
                          }
                        >
                          {m.chat_provider_ruleStateClear()}
                        </Button>
                      </div>
                    </FieldStack>
                    <FieldStack
                      label={m.chat_provider_ruleEffectivePercent()}
                      htmlFor={`${ruleId}-effective-pct`}
                      hint={!pctCleared && parsedEffectivePct !== undefined ? `${parsedEffectivePct}%` : undefined}
                      error={ruleErrors?.effectiveContextWindowPercent}
                    >
                      <div className="flex items-center gap-1.5">
                        <Input
                          id={`${ruleId}-effective-pct`}
                          inputMode="numeric"
                          placeholder={
                            pctCleared ? m.chat_provider_ruleClearedPlaceholder() : m.chat_provider_ruleLeaveBlank()
                          }
                          value={rule.effectiveContextWindowPercent}
                          disabled={disabled || (pctCleared && !rule.effectiveContextWindowPercent)}
                          invalid={!!ruleErrors?.effectiveContextWindowPercent}
                          autoComplete="off"
                          onChange={(event) => updateRule(index, { effectiveContextWindowPercent: event.target.value })}
                        />
                        <Button
                          type="button"
                          size="xs"
                          variant={pctCleared ? 'secondary' : 'ghost'}
                          aria-pressed={pctCleared}
                          aria-label={`${m.chat_provider_ruleStateClear()} ${m.chat_provider_ruleEffectivePercent()}`}
                          disabled={disabled}
                          onClick={() =>
                            setFieldCleared(
                              index,
                              ModelOverrideClearField.EFFECTIVE_CONTEXT_WINDOW_PERCENT,
                              !pctCleared,
                              { effectiveContextWindowPercent: '' },
                            )
                          }
                        >
                          {m.chat_provider_ruleStateClear()}
                        </Button>
                      </div>
                    </FieldStack>
                    <FieldStack
                      label={m.chat_provider_ruleAutoCompactionLimit()}
                      htmlFor={`${ruleId}-auto-compact`}
                      hint={
                        !autoCompactCleared && parsedAutoCompact !== undefined
                          ? m.chat_provider_ruleTokensPreview({ count: formatTokenCount(parsedAutoCompact) })
                          : undefined
                      }
                      error={ruleErrors?.autoCompactionTokenLimit}
                    >
                      <div className="flex items-center gap-1.5">
                        <Input
                          id={`${ruleId}-auto-compact`}
                          inputMode="numeric"
                          placeholder={
                            autoCompactCleared
                              ? m.chat_provider_ruleClearedPlaceholder()
                              : m.chat_provider_ruleLeaveBlank()
                          }
                          value={rule.autoCompactionTokenLimit}
                          disabled={disabled || (autoCompactCleared && !rule.autoCompactionTokenLimit)}
                          invalid={!!ruleErrors?.autoCompactionTokenLimit}
                          autoComplete="off"
                          onChange={(event) => updateRule(index, { autoCompactionTokenLimit: event.target.value })}
                        />
                        <Button
                          type="button"
                          size="xs"
                          variant={autoCompactCleared ? 'secondary' : 'ghost'}
                          aria-pressed={autoCompactCleared}
                          aria-label={`${m.chat_provider_ruleStateClear()} ${m.chat_provider_ruleAutoCompactionLimit()}`}
                          disabled={disabled}
                          onClick={() =>
                            setFieldCleared(
                              index,
                              ModelOverrideClearField.AUTO_COMPACTION_TOKEN_LIMIT,
                              !autoCompactCleared,
                              { autoCompactionTokenLimit: '' },
                            )
                          }
                        >
                          {m.chat_provider_ruleStateClear()}
                        </Button>
                      </div>
                    </FieldStack>
                  </div>

                  <p className="text-[12px] font-medium text-ink-2">{m.chat_provider_ruleSectionCapabilities()}</p>
                  <div className="grid min-w-0 gap-3 sm:grid-cols-2">
                    <FieldStack
                      className="sm:col-span-2"
                      label={m.chat_provider_ruleDisplayName()}
                      htmlFor={`${ruleId}-display-name`}
                      error={ruleErrors?.displayName}
                    >
                      <div className="flex items-center gap-1.5">
                        <Input
                          id={`${ruleId}-display-name`}
                          placeholder={
                            displayNameCleared
                              ? m.chat_provider_ruleClearedPlaceholder()
                              : m.chat_provider_ruleLeaveBlank()
                          }
                          value={rule.displayName}
                          disabled={disabled || (displayNameCleared && !rule.displayName)}
                          invalid={!!ruleErrors?.displayName}
                          autoComplete="off"
                          onChange={(event) => updateRule(index, { displayName: event.target.value })}
                        />
                        <Button
                          type="button"
                          size="xs"
                          variant={displayNameCleared ? 'secondary' : 'ghost'}
                          aria-pressed={displayNameCleared}
                          aria-label={`${m.chat_provider_ruleStateClear()} ${m.chat_provider_ruleDisplayName()}`}
                          disabled={disabled}
                          onClick={() =>
                            setFieldCleared(index, ModelOverrideClearField.DISPLAY_NAME, !displayNameCleared, {
                              displayName: '',
                            })
                          }
                        >
                          {m.chat_provider_ruleStateClear()}
                        </Button>
                      </div>
                    </FieldStack>
                    <FieldStack
                      label={m.chat_provider_ruleSupportsTools()}
                      htmlFor={`${ruleId}-tools`}
                      error={ruleErrors?.supportsTools}
                    >
                      <Select
                        id={`${ruleId}-tools`}
                        variant="field"
                        disabled={disabled}
                        value={toolsCleared ? CLEAR_SELECT_VALUE : rule.supportsTools}
                        options={boolOptions}
                        onValueChange={(value) =>
                          updateBoolField(index, 'supportsTools', ModelOverrideClearField.SUPPORTS_TOOLS, value)
                        }
                      />
                    </FieldStack>
                    <FieldStack
                      label={m.chat_provider_ruleSupportsReasoning()}
                      htmlFor={`${ruleId}-reasoning`}
                      error={ruleErrors?.supportsReasoning}
                    >
                      <Select
                        id={`${ruleId}-reasoning`}
                        variant="field"
                        disabled={disabled}
                        value={reasoningCleared ? CLEAR_SELECT_VALUE : rule.supportsReasoning}
                        options={boolOptions}
                        onValueChange={(value) =>
                          updateBoolField(index, 'supportsReasoning', ModelOverrideClearField.SUPPORTS_REASONING, value)
                        }
                      />
                    </FieldStack>
                    <FieldStack
                      label={m.chat_provider_ruleSupportsVision()}
                      htmlFor={`${ruleId}-vision`}
                      error={ruleErrors?.supportsVision}
                    >
                      <Select
                        id={`${ruleId}-vision`}
                        variant="field"
                        disabled={disabled}
                        value={visionCleared ? CLEAR_SELECT_VALUE : rule.supportsVision}
                        options={boolOptions}
                        onValueChange={(value) =>
                          updateBoolField(index, 'supportsVision', ModelOverrideClearField.SUPPORTS_VISION, value)
                        }
                      />
                    </FieldStack>
                  </div>

                  <p className="text-[12px] font-medium text-ink-2">{m.chat_provider_ruleSectionRouting()}</p>
                  {isMessages ? (
                    hasEffort ? (
                      <FieldStack label={m.chat_provider_ruleEffort()} error={ruleErrors?.effort}>
                        <div className="flex flex-wrap items-center gap-2">
                          <span className="text-[12.5px] text-ink-2">
                            {uniqueStrings([...rule.effortLevels, rule.effortDefault].filter(Boolean))
                              .map((level) => effortLabel(m, level) ?? level)
                              .join(', ')}
                          </span>
                          <Button
                            type="button"
                            size="xs"
                            variant="ghost"
                            disabled={disabled}
                            onClick={() =>
                              updateRule(index, {
                                effortLevelsMode: 'keep',
                                effortLevels: [],
                                effortDefault: '',
                                clearFields: rule.clearFields.filter(
                                  (item) =>
                                    item !== ModelOverrideClearField.EFFORT_LEVELS &&
                                    item !== ModelOverrideClearField.DEFAULT_EFFORT,
                                ),
                              })
                            }
                          >
                            {m.common_clear()}
                          </Button>
                        </div>
                      </FieldStack>
                    ) : (
                      <p className="text-[12px] text-ink-3">{m.chat_provider_ruleEffortMessagesHint()}</p>
                    )
                  ) : (
                    <>
                      <FieldStack
                        label={m.chat_provider_ruleEffort()}
                        hint={m.chat_provider_ruleEffortHint()}
                        error={ruleErrors?.effort}
                      >
                        <div className="mb-1.5 flex flex-wrap items-center gap-1.5">
                          <Button
                            type="button"
                            size="xs"
                            variant={
                              rule.effortLevelsMode === 'set' && rule.effortLevels.length === 0 && !effortLevelsCleared
                                ? 'secondary'
                                : 'ghost'
                            }
                            aria-pressed={
                              rule.effortLevelsMode === 'set' && rule.effortLevels.length === 0 && !effortLevelsCleared
                            }
                            disabled={disabled}
                            onClick={() => {
                              const settingEmpty = !(
                                rule.effortLevelsMode === 'set' &&
                                rule.effortLevels.length === 0 &&
                                !effortLevelsCleared
                              );
                              updateRule(index, {
                                effortLevelsMode: settingEmpty ? 'set' : 'keep',
                                effortLevels: [],
                                clearFields: rule.clearFields.filter(
                                  (item) => item !== ModelOverrideClearField.EFFORT_LEVELS,
                                ),
                              });
                            }}
                          >
                            {m.chat_provider_ruleStateSetEmpty()}
                          </Button>
                          <Button
                            type="button"
                            size="xs"
                            variant={effortLevelsCleared ? 'secondary' : 'ghost'}
                            aria-pressed={effortLevelsCleared}
                            aria-label={`${m.chat_provider_ruleStateClear()} ${m.chat_provider_ruleEffort()}`}
                            disabled={disabled}
                            onClick={() =>
                              setFieldCleared(index, ModelOverrideClearField.EFFORT_LEVELS, !effortLevelsCleared, {
                                effortLevelsMode: 'keep',
                                effortLevels: [],
                              })
                            }
                          >
                            {m.chat_provider_ruleStateClear()}
                          </Button>
                        </div>
                        <div className="flex flex-wrap gap-x-3 gap-y-2">
                          {allLevels.map((level) => {
                            const checkboxId = `${ruleId}-effort-${level}`;
                            return (
                              <span key={level} className="inline-flex items-center gap-1.5 text-[12.5px] text-ink">
                                <Checkbox
                                  id={checkboxId}
                                  checked={rule.effortLevels.includes(level)}
                                  disabled={disabled || effortLevelsCleared}
                                  onCheckedChange={(checked) => toggleLevel(index, level, checked)}
                                />
                                <label htmlFor={checkboxId} className="cursor-pointer select-none">
                                  {effortLabel(m, level) ?? level}
                                </label>
                              </span>
                            );
                          })}
                        </div>
                      </FieldStack>
                      <FieldStack
                        label={m.chat_provider_ruleEffortDefault()}
                        htmlFor={`${ruleId}-effort-default`}
                        error={ruleErrors?.defaultEffort}
                      >
                        <Select
                          id={`${ruleId}-effort-default`}
                          variant="field"
                          disabled={disabled}
                          value={defaultEffortCleared ? CLEAR_SELECT_VALUE : rule.effortDefault}
                          onValueChange={(value) => {
                            if (value === CLEAR_SELECT_VALUE) {
                              setFieldCleared(index, ModelOverrideClearField.DEFAULT_EFFORT, true, {
                                effortDefault: '',
                              });
                              return;
                            }
                            updateRule(index, {
                              effortDefault: value,
                              clearFields: rule.clearFields.filter(
                                (item) => item !== ModelOverrideClearField.DEFAULT_EFFORT,
                              ),
                            });
                          }}
                          options={[
                            { value: '', label: m.chat_provider_ruleEffortNoDefault() },
                            { value: CLEAR_SELECT_VALUE, label: m.chat_provider_ruleStateClear() },
                            ...defaultChoices.map((level) => ({
                              value: level,
                              label: effortLabel(m, level) ?? level,
                            })),
                            ...(rule.effortDefault && !defaultChoices.includes(rule.effortDefault)
                              ? [
                                  {
                                    value: rule.effortDefault,
                                    label: effortLabel(m, rule.effortDefault) ?? rule.effortDefault,
                                  },
                                ]
                              : []),
                          ]}
                        />
                      </FieldStack>
                    </>
                  )}
                  {isResponses ? (
                    <FieldStack
                      label={m.chat_provider_ruleServiceTiers()}
                      hint={m.chat_provider_ruleServiceTiersHint()}
                      error={ruleErrors?.serviceTiers}
                    >
                      <div className="mb-1.5 flex flex-wrap items-center gap-1.5">
                        <Button
                          type="button"
                          size="xs"
                          variant={
                            rule.serviceTiersMode === 'set' && rule.serviceTiers.length === 0 && !tiersCleared
                              ? 'secondary'
                              : 'ghost'
                          }
                          aria-pressed={
                            rule.serviceTiersMode === 'set' && rule.serviceTiers.length === 0 && !tiersCleared
                          }
                          disabled={disabled}
                          onClick={() => {
                            const settingEmpty = !(
                              rule.serviceTiersMode === 'set' &&
                              rule.serviceTiers.length === 0 &&
                              !tiersCleared
                            );
                            updateRule(index, {
                              serviceTiersMode: settingEmpty ? 'set' : 'keep',
                              serviceTiers: [],
                              clearFields: rule.clearFields.filter(
                                (item) => item !== ModelOverrideClearField.SERVICE_TIERS,
                              ),
                            });
                          }}
                        >
                          {m.chat_provider_ruleStateSetEmpty()}
                        </Button>
                        <Button
                          type="button"
                          size="xs"
                          variant={tiersCleared ? 'secondary' : 'ghost'}
                          aria-pressed={tiersCleared}
                          aria-label={`${m.chat_provider_ruleStateClear()} ${m.chat_provider_ruleServiceTiers()}`}
                          disabled={disabled}
                          onClick={() =>
                            setFieldCleared(index, ModelOverrideClearField.SERVICE_TIERS, !tiersCleared, {
                              serviceTiersMode: 'keep',
                              serviceTiers: [],
                            })
                          }
                        >
                          {m.chat_provider_ruleStateClear()}
                        </Button>
                      </div>
                      <div className="flex flex-wrap gap-x-3 gap-y-2">
                        {allTiers.map((tier) => {
                          const checkboxId = `${ruleId}-tier-${tier}`;
                          return (
                            <span key={tier} className="inline-flex items-center gap-1.5 text-[12.5px] text-ink">
                              <Checkbox
                                id={checkboxId}
                                checked={rule.serviceTiers.includes(tier)}
                                disabled={disabled || tiersCleared}
                                onCheckedChange={(checked) => toggleTier(index, tier, checked)}
                              />
                              <label htmlFor={checkboxId} className="cursor-pointer select-none">
                                {tierLabel(m, tier) ?? tier}
                              </label>
                            </span>
                          );
                        })}
                      </div>
                    </FieldStack>
                  ) : (
                    hasTiers && (
                      <FieldStack label={m.chat_provider_ruleServiceTiers()} error={ruleErrors?.serviceTiers}>
                        <div className="flex flex-wrap items-center gap-2">
                          {rule.serviceTiers.map((tier) => (
                            <Badge key={tier} tone="danger">
                              {tierLabel(m, tier) ?? tier}
                            </Badge>
                          ))}
                          {tiersCleared && <Badge tone="danger">{m.chat_provider_ruleStateClear()}</Badge>}
                          <Button
                            type="button"
                            size="xs"
                            variant="ghost"
                            disabled={disabled}
                            onClick={() =>
                              updateRule(index, {
                                serviceTiersMode: 'keep',
                                serviceTiers: [],
                                clearFields: rule.clearFields.filter(
                                  (item) => item !== ModelOverrideClearField.SERVICE_TIERS,
                                ),
                              })
                            }
                          >
                            {m.common_clear()}
                          </Button>
                        </div>
                      </FieldStack>
                    )
                  )}
                  {ruleErrors?.clear && <p className="text-[12px] text-danger">{ruleErrors.clear}</p>}
                  {showRuleEmptyError && <p className="text-[12px] text-danger">{ruleErrors?.rule}</p>}
                </SurfaceCard>
              );
            })}
          </div>
        )}
      </div>
    </div>
  );
}

interface EffectiveCatalogListProps {
  protocol: string;
  models: readonly ModelSpec[];
  modelSettings?: ModelSettings;
  projection?: CatalogProjectionInfo;
}

export function EffectiveCatalogList({ protocol, models, modelSettings, projection }: EffectiveCatalogListProps) {
  const m = useMessages();
  const extraSet = new Set((modelSettings?.extraModelIds ?? []).map((id) => id.trim()).filter(Boolean));
  const rules = modelSettings?.modelOverrides ?? [];
  const disabledSet = disabledModelIds(modelSettings);
  const activeIds = new Set(models.map((spec) => spec.id));
  const displayedModels = projection?.knownModels.length ? projection.knownModels : models;
  const provenanceMap = provenanceByModelId(projection?.provenance);
  const admissionInfo = admissionBadge(m, projection?.admission);
  const stateInfo = managementStateBadge(m, projection?.managementState);

  return (
    <div className="grid min-w-0 gap-2 text-[13px] [overflow-wrap:anywhere]">
      {(admissionInfo || stateInfo) && (
        <div className="flex flex-wrap items-center gap-1.5">
          {admissionInfo && <Badge tone={admissionInfo.tone}>{admissionInfo.label}</Badge>}
          {stateInfo && <Badge tone={stateInfo.tone}>{stateInfo.label}</Badge>}
        </div>
      )}
      <p className="text-[12.5px] leading-relaxed text-ink-2">{m.chat_provider_effectiveCatalogHint()}</p>
      {displayedModels.length === 0 ? (
        <p className="text-[12.5px] text-ink-3">{m.chat_model_empty()}</p>
      ) : (
        <ul className="divide-y divide-card-border rounded-control border border-card-border bg-surface">
          {displayedModels.map((spec) => {
            const matchedRules = matchedRuleIndicesForModel(rules, spec.id);
            const isExtra = extraSet.has(spec.id);
            const isDisabled =
              disabledSet.has(spec.id) ||
              (projection?.admission === CatalogAdmissionMode.RESTRICTED &&
                projection.knownModels.length > 0 &&
                !activeIds.has(spec.id));
            const validWindow = eligibleWindow(spec);
            const noTools = spec.supportsTools === false;
            const levels = uniqueStrings(spec.effort?.supportedLevels ?? []);
            const tiers = protocol === 'responses' ? uniqueStrings(spec.serviceTiers) : [];
            const detailParts = [
              m.chat_provider_catalogContext({
                value:
                  spec.contextWindow !== undefined
                    ? formatTokenCount(spec.contextWindow)
                    : m.chat_provider_catalogUnknown(),
              }),
              spec.inputTokenLimit !== undefined
                ? m.chat_provider_catalogInputLimit({ value: formatTokenCount(spec.inputTokenLimit) })
                : undefined,
              spec.maxOutputTokens !== undefined
                ? m.chat_provider_catalogMaxOutput({ value: formatTokenCount(spec.maxOutputTokens) })
                : undefined,
              spec.effectiveContextWindowPercent !== undefined
                ? m.chat_provider_catalogEffectivePercent({ value: String(spec.effectiveContextWindowPercent) })
                : undefined,
              spec.autoCompactionTokenLimit !== undefined
                ? m.chat_provider_catalogAutoCompaction({ value: formatTokenCount(spec.autoCompactionTokenLimit) })
                : undefined,
              levels.length > 0
                ? `${m.chat_provider_ruleEffort()}: ${levels.map((level) => effortLabel(m, level) ?? level).join(', ')}${
                    spec.effort?.defaultLevel
                      ? ` (${m.chat_model_default()}: ${effortLabel(m, spec.effort.defaultLevel) ?? spec.effort.defaultLevel})`
                      : ''
                  }`
                : undefined,
              tiers.length > 0
                ? `${m.chat_provider_ruleServiceTiers()}: ${tiers.map((tier) => tierLabel(m, tier) ?? tier).join(', ')}`
                : undefined,
            ].filter(Boolean);
            const provenanceEntries = Object.entries(provenanceMap.get(spec.id) ?? {})
              .map(([fieldKey, source]) => {
                const fieldLabel = provenanceFieldLabel(m, fieldKey);
                const sourceMeta = fieldSourceMeta(m, source);
                if (!fieldLabel || !sourceMeta) return null;
                return { fieldKey, fieldLabel, sourceLabel: sourceMeta.label, tone: sourceMeta.tone };
              })
              .filter((entry): entry is NonNullable<typeof entry> => entry !== null);

            return (
              <li key={spec.id} className="grid gap-1 px-3 py-2">
                <div className="flex flex-wrap items-center gap-1.5">
                  <span className="font-medium text-ink">
                    {spec.displayName && spec.displayName !== spec.id ? spec.displayName : spec.id}
                  </span>
                  {spec.displayName && spec.displayName !== spec.id && (
                    <code className="text-[12px] text-ink-2">{spec.id}</code>
                  )}
                  {isDisabled && <Badge tone="danger">{m.chat_provider_catalogDisabled()}</Badge>}
                  {isExtra && <Badge tone="neutral">{m.chat_provider_catalogSourceExtra()}</Badge>}
                  {!validWindow && <Badge tone="danger">{m.chat_provider_catalogInvalidWindow()}</Badge>}
                  {noTools && <Badge tone="warning">{m.chat_provider_catalogNoTools()}</Badge>}
                  {matchedRules.length > 0 && (
                    <Badge tone="accent">
                      {m.chat_provider_catalogMatchedRules({
                        rules: matchedRules.map((idx) => `#${idx + 1}`).join(', '),
                      })}
                    </Badge>
                  )}
                </div>
                <p className="text-[12px] text-ink-2">{detailParts.join(' · ')}</p>
                {provenanceEntries.length > 0 && (
                  <div className="flex flex-wrap items-center gap-1" aria-label={m.chat_provider_catalogProvenance()}>
                    {provenanceEntries.map((entry) => (
                      <Badge key={entry.fieldKey} tone={entry.tone}>
                        {entry.fieldLabel}: {entry.sourceLabel}
                      </Badge>
                    ))}
                  </div>
                )}
              </li>
            );
          })}
        </ul>
      )}
    </div>
  );
}
