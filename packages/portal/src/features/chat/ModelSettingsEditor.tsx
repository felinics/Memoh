import { Badge, Button, Checkbox, FieldStack, IconButton, Input, Select, SurfaceCard } from '@memoh/ui';
import { ArrowDown, ArrowUp, Plus, Trash2 } from 'lucide-react';
import { useId, useMemo, useState } from 'react';
import { useMessages, type PortalMessages } from '#shared/i18n';
import {
  allowedEffortLevelsForProtocol,
  computeRuleOverlaps,
  createRuleDraft,
  formatTokenCount,
  matchedRuleIndicesForModel,
  parsePositiveTokenLimit,
  reorderItem,
  uniqueStrings,
  validateExtraModelId,
  type ModelOverrideRuleDraft,
  type ModelSettings,
  type ModelSettingsValidationErrors,
  type ModelSpec,
  type OverrideFieldKey,
} from './modelSettings';
import { SERVICE_TIER_ORDER, effortLabel, eligibleWindow, tierLabel } from './providerApi';

interface ModelSettingsEditorProps {
  protocol: string;
  extraModelIds: string[];
  modelOverrides: ModelOverrideRuleDraft[];
  savedCatalogModels?: readonly ModelSpec[];
  savedModelSettings?: ModelSettings;
  validation: ModelSettingsValidationErrors;
  showRequiredErrors: boolean;
  disabled: boolean;
  onExtraModelIdsChange: (next: string[]) => void;
  onModelOverridesChange: (next: ModelOverrideRuleDraft[]) => void;
}

function overrideFieldLabel(m: PortalMessages, field: OverrideFieldKey): string {
  switch (field) {
    case 'contextWindow':
      return m.chat_provider_ruleFieldContext();
    case 'maxOutputTokens':
      return m.chat_provider_ruleFieldMaxOutput();
    case 'effort':
      return m.chat_provider_ruleFieldEffort();
    case 'serviceTiers':
      return m.chat_provider_ruleFieldTiers();
  }
}

export function ModelSettingsEditor({
  protocol,
  extraModelIds,
  modelOverrides,
  savedCatalogModels,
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
        ...(savedCatalogModels ?? []).map((spec) => spec.id),
        ...extraModelIds.map((id) => id.trim()).filter(Boolean),
      ]),
    [savedCatalogModels, extraModelIds],
  );
  const overlaps = useMemo(() => computeRuleOverlaps(modelOverrides, knownModelIds), [modelOverrides, knownModelIds]);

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

  function toggleLevel(index: number, level: string, checked: boolean) {
    const rule = modelOverrides[index]!;
    const current = uniqueStrings(rule.effortLevels);
    const nextLevels = checked ? uniqueStrings([...current, level]) : current.filter((item) => item !== level);
    const nextDefault = !checked && rule.effortDefault === level ? '' : rule.effortDefault;
    updateRule(index, { effortLevels: nextLevels, effortDefault: nextDefault });
  }

  function toggleTier(index: number, tier: string, checked: boolean) {
    const rule = modelOverrides[index]!;
    const current = uniqueStrings(rule.serviceTiers);
    const nextTiers = checked ? uniqueStrings([...current, tier]) : current.filter((item) => item !== tier);
    updateRule(index, { serviceTiers: nextTiers });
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
              const parsedMaxOut = parsePositiveTokenLimit(rule.maxOutputTokens);
              const pattern = rule.pattern.trim();
              const matchedCount = pattern
                ? knownModelIds.filter((modelId) => matchedRuleIndicesForModel([rule], modelId).length > 0).length
                : 0;
              const overlap = overlaps[index];
              const allLevels = uniqueStrings([...protocolLevels, ...rule.effortLevels]);
              const defaultChoices = rule.effortLevels.length > 0 ? uniqueStrings(rule.effortLevels) : protocolLevels;
              const allTiers = uniqueStrings([...SERVICE_TIER_ORDER, ...rule.serviceTiers]);
              const hasEffort = rule.effortLevels.length > 0 || rule.effortDefault.trim().length > 0;
              return (
                <SurfaceCard key={rule.localId} bordered padding="sm" className="grid min-w-0 gap-3">
                  <div className="flex flex-wrap items-center justify-between gap-2">
                    <div className="flex flex-wrap items-center gap-2">
                      <Badge tone="neutral">{m.chat_provider_overrideRuleNumber({ index: index + 1 })}</Badge>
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
                  <div className="grid min-w-0 gap-3 sm:grid-cols-2">
                    <FieldStack
                      label={m.chat_provider_ruleContextWindow()}
                      htmlFor={`${ruleId}-ctx`}
                      hint={
                        parsedCtx !== undefined
                          ? m.chat_provider_ruleTokensPreview({ count: formatTokenCount(parsedCtx) })
                          : undefined
                      }
                      error={ruleErrors?.contextWindow}
                    >
                      <Input
                        id={`${ruleId}-ctx`}
                        inputMode="numeric"
                        placeholder={m.chat_provider_ruleLeaveBlank()}
                        value={rule.contextWindow}
                        disabled={disabled}
                        invalid={!!ruleErrors?.contextWindow}
                        autoComplete="off"
                        onChange={(event) => updateRule(index, { contextWindow: event.target.value })}
                      />
                    </FieldStack>
                    <FieldStack
                      label={m.chat_provider_ruleMaxOutputTokens()}
                      htmlFor={`${ruleId}-maxout`}
                      hint={
                        parsedMaxOut !== undefined
                          ? m.chat_provider_ruleTokensPreview({ count: formatTokenCount(parsedMaxOut) })
                          : undefined
                      }
                      error={ruleErrors?.maxOutputTokens}
                    >
                      <Input
                        id={`${ruleId}-maxout`}
                        inputMode="numeric"
                        placeholder={m.chat_provider_ruleLeaveBlank()}
                        value={rule.maxOutputTokens}
                        disabled={disabled}
                        invalid={!!ruleErrors?.maxOutputTokens}
                        autoComplete="off"
                        onChange={(event) => updateRule(index, { maxOutputTokens: event.target.value })}
                      />
                    </FieldStack>
                  </div>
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
                            onClick={() => updateRule(index, { effortLevels: [], effortDefault: '' })}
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
                        <div className="flex flex-wrap gap-x-3 gap-y-2">
                          {allLevels.map((level) => {
                            const checkboxId = `${ruleId}-effort-${level}`;
                            return (
                              <span key={level} className="inline-flex items-center gap-1.5 text-[12.5px] text-ink">
                                <Checkbox
                                  id={checkboxId}
                                  checked={rule.effortLevels.includes(level)}
                                  disabled={disabled}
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
                      <FieldStack label={m.chat_provider_ruleEffortDefault()} htmlFor={`${ruleId}-effort-default`}>
                        <Select
                          id={`${ruleId}-effort-default`}
                          variant="field"
                          disabled={disabled}
                          value={rule.effortDefault}
                          onValueChange={(value) => updateRule(index, { effortDefault: value })}
                          options={[
                            { value: '', label: m.chat_provider_ruleEffortNoDefault() },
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
                      <div className="flex flex-wrap gap-x-3 gap-y-2">
                        {allTiers.map((tier) => {
                          const checkboxId = `${ruleId}-tier-${tier}`;
                          return (
                            <span key={tier} className="inline-flex items-center gap-1.5 text-[12.5px] text-ink">
                              <Checkbox
                                id={checkboxId}
                                checked={rule.serviceTiers.includes(tier)}
                                disabled={disabled}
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
                    rule.serviceTiers.length > 0 && (
                      <FieldStack label={m.chat_provider_ruleServiceTiers()} error={ruleErrors?.serviceTiers}>
                        <div className="flex flex-wrap items-center gap-2">
                          {rule.serviceTiers.map((tier) => (
                            <Badge key={tier} tone="danger">
                              {tierLabel(m, tier) ?? tier}
                            </Badge>
                          ))}
                          <Button
                            type="button"
                            size="xs"
                            variant="ghost"
                            disabled={disabled}
                            onClick={() => updateRule(index, { serviceTiers: [] })}
                          >
                            {m.common_clear()}
                          </Button>
                        </div>
                      </FieldStack>
                    )
                  )}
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
}

export function EffectiveCatalogList({ protocol, models, modelSettings }: EffectiveCatalogListProps) {
  const m = useMessages();
  const extraSet = new Set((modelSettings?.extraModelIds ?? []).map((id) => id.trim()).filter(Boolean));
  const rules = modelSettings?.modelOverrides ?? [];

  return (
    <div className="grid min-w-0 gap-2 text-[13px] [overflow-wrap:anywhere]">
      <p className="text-[12.5px] leading-relaxed text-ink-2">{m.chat_provider_effectiveCatalogHint()}</p>
      {models.length === 0 ? (
        <p className="text-[12.5px] text-ink-3">{m.chat_model_empty()}</p>
      ) : (
        <ul className="divide-y divide-card-border rounded-control border border-card-border bg-surface">
          {models.map((spec) => {
            const matchedRules = matchedRuleIndicesForModel(rules, spec.id);
            const isExtra = extraSet.has(spec.id);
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
              spec.maxOutputTokens !== undefined
                ? m.chat_provider_catalogMaxOutput({ value: formatTokenCount(spec.maxOutputTokens) })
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

            return (
              <li key={spec.id} className="grid gap-1 px-3 py-2">
                <div className="flex flex-wrap items-center gap-1.5">
                  <span className="font-medium text-ink">
                    {spec.displayName && spec.displayName !== spec.id ? spec.displayName : spec.id}
                  </span>
                  {spec.displayName && spec.displayName !== spec.id && (
                    <code className="text-[12px] text-ink-2">{spec.id}</code>
                  )}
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
              </li>
            );
          })}
        </ul>
      )}
    </div>
  );
}
