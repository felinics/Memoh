import type { LlmProvider } from '@memoh/api-sdk';
import {
  CatalogAdmissionMode,
  CatalogManagementState,
  CatalogRefreshOperation,
  CatalogRefreshStatus,
  ModelFieldSource,
  ModelMemberAction,
  ModelOverrideClearField,
  type ModelFieldProvenance,
} from '@memoh/api-sdk/gen/memoh/llmrequests/v1/types_pb.js';
import type { PortalMessages } from '#shared/i18n';

export {
  CatalogAdmissionMode,
  CatalogManagementState,
  CatalogRefreshOperation,
  CatalogRefreshStatus,
  ModelFieldSource,
  ModelMemberAction,
  ModelOverrideClearField,
  type ModelFieldProvenance,
};

export type ModelSettings = NonNullable<LlmProvider['modelSettings']>;
export type ModelOverrideRule = ModelSettings['modelOverrides'][number];
export type ModelSpec = LlmProvider['models'][number];
export type ModelEffort = NonNullable<ModelSpec['effort']>;

export type BoolOverrideValue = 'keep' | 'true' | 'false';
export type ListOverrideMode = 'keep' | 'set';

export interface ModelOverrideSetInput {
  contextWindow?: bigint;
  inputTokenLimit?: bigint;
  maxOutputTokens?: bigint;
  effectiveContextWindowPercent?: number;
  autoCompactionTokenLimit?: bigint;
  displayName?: string;
  supportsTools?: boolean;
  supportsReasoning?: boolean;
  supportsVision?: boolean;
  effortLevels?: { values: string[] };
  defaultEffort?: string;
  serviceTiers?: { values: string[] };
}

export interface ModelOverrideRuleInput {
  pattern: string;
  literal: boolean;
  set?: ModelOverrideSetInput;
  clear: ModelOverrideClearField[];
  member: ModelMemberAction;
}

export interface ModelSettingsInput {
  extraModelIds: string[];
  modelOverrides: ModelOverrideRuleInput[];
}

export interface ModelOverrideRuleDraft {
  localId: string;
  pattern: string;
  literal: boolean;
  member: ModelMemberAction;
  contextWindow: string;
  inputTokenLimit: string;
  maxOutputTokens: string;
  effectiveContextWindowPercent: string;
  autoCompactionTokenLimit: string;
  displayName: string;
  supportsTools: BoolOverrideValue;
  supportsReasoning: BoolOverrideValue;
  supportsVision: BoolOverrideValue;
  effortLevelsMode: ListOverrideMode;
  effortLevels: string[];
  effortDefault: string;
  serviceTiersMode: ListOverrideMode;
  serviceTiers: string[];
  clearFields: ModelOverrideClearField[];
}

export interface RuleValidationErrors {
  pattern?: string;
  member?: string;
  contextWindow?: string;
  inputTokenLimit?: string;
  maxOutputTokens?: string;
  effectiveContextWindowPercent?: string;
  autoCompactionTokenLimit?: string;
  displayName?: string;
  supportsTools?: string;
  supportsReasoning?: string;
  supportsVision?: string;
  effort?: string;
  defaultEffort?: string;
  serviceTiers?: string;
  clear?: string;
  rule?: string;
}

export interface ModelSettingsValidationErrors {
  extraModelIds: Record<number, string>;
  extraListError?: string;
  modelOverrides: Record<number, RuleValidationErrors>;
  rulesListError?: string;
  hasErrors: boolean;
}

export const MAX_EXTRA_MODEL_IDS = 128;
export const MAX_MODEL_OVERRIDES = 128;
export const MAX_DISPLAY_NAME_RUNES = 120;

export const KNOWN_SERVICE_TIERS = ['priority', 'flex', 'ultrafast'] as const;
const KNOWN_SERVICE_TIER_SET: ReadonlySet<string> = new Set(KNOWN_SERVICE_TIERS);

export const CLEAR_FIELD_PROVENANCE_KEY: Readonly<
  Record<Exclude<ModelOverrideClearField, ModelOverrideClearField.UNSPECIFIED>, string>
> = {
  [ModelOverrideClearField.CONTEXT_WINDOW]: 'context_window',
  [ModelOverrideClearField.INPUT_TOKEN_LIMIT]: 'input_token_limit',
  [ModelOverrideClearField.MAX_OUTPUT_TOKENS]: 'max_output_tokens',
  [ModelOverrideClearField.EFFECTIVE_CONTEXT_WINDOW_PERCENT]: 'effective_context_window_percent',
  [ModelOverrideClearField.AUTO_COMPACTION_TOKEN_LIMIT]: 'auto_compaction_token_limit',
  [ModelOverrideClearField.DISPLAY_NAME]: 'display_name',
  [ModelOverrideClearField.SUPPORTS_TOOLS]: 'supports_tools',
  [ModelOverrideClearField.SUPPORTS_REASONING]: 'supports_reasoning',
  [ModelOverrideClearField.SUPPORTS_VISION]: 'supports_vision',
  [ModelOverrideClearField.EFFORT_LEVELS]: 'effort_levels',
  [ModelOverrideClearField.DEFAULT_EFFORT]: 'default_effort',
  [ModelOverrideClearField.SERVICE_TIERS]: 'service_tiers',
};

const VALID_CLEAR_FIELD_SET: ReadonlySet<ModelOverrideClearField> = new Set([
  ModelOverrideClearField.CONTEXT_WINDOW,
  ModelOverrideClearField.INPUT_TOKEN_LIMIT,
  ModelOverrideClearField.MAX_OUTPUT_TOKENS,
  ModelOverrideClearField.EFFECTIVE_CONTEXT_WINDOW_PERCENT,
  ModelOverrideClearField.AUTO_COMPACTION_TOKEN_LIMIT,
  ModelOverrideClearField.DISPLAY_NAME,
  ModelOverrideClearField.SUPPORTS_TOOLS,
  ModelOverrideClearField.SUPPORTS_REASONING,
  ModelOverrideClearField.SUPPORTS_VISION,
  ModelOverrideClearField.EFFORT_LEVELS,
  ModelOverrideClearField.DEFAULT_EFFORT,
  ModelOverrideClearField.SERVICE_TIERS,
]);

export function allowedEffortLevelsForProtocol(protocol: string): readonly string[] {
  switch (protocol) {
    case 'responses':
      return ['auto', 'none', 'minimal', 'low', 'medium', 'high', 'xhigh', 'max'];
    case 'deepSeekResponses':
      return ['minimal', 'low', 'medium', 'high', 'xhigh', 'max'];
    case 'chatCompletions':
      return ['none', 'minimal', 'low', 'medium', 'high', 'xhigh'];
    case 'geminiInteractions':
      return ['minimal', 'low', 'medium', 'high'];
    case 'messages':
    case 'acp':
      return [];
    default:
      return ['auto', 'none', 'minimal', 'low', 'medium', 'high', 'xhigh', 'max'];
  }
}

export type OverrideFieldKey =
  | 'contextWindow'
  | 'inputTokenLimit'
  | 'maxOutputTokens'
  | 'effectiveContextWindowPercent'
  | 'autoCompactionTokenLimit'
  | 'displayName'
  | 'supportsTools'
  | 'supportsReasoning'
  | 'supportsVision'
  | 'effortLevels'
  | 'defaultEffort'
  | 'serviceTiers'
  | 'member';

export interface RuleOverlap {
  laterRuleIndices: number[];
  fields: OverrideFieldKey[];
}

let nextLocalRuleId = 1;

export function normalizeClearFields(fields: readonly ModelOverrideClearField[]): ModelOverrideClearField[] {
  const seen = new Set<ModelOverrideClearField>();
  for (const field of fields) {
    if (VALID_CLEAR_FIELD_SET.has(field)) {
      seen.add(field);
    }
  }
  return Array.from(seen).toSorted((a, b) => a - b);
}

export function createRuleDraft(overrides?: Partial<Omit<ModelOverrideRuleDraft, 'localId'>>): ModelOverrideRuleDraft {
  const effortLevels = overrides?.effortLevels ? [...overrides.effortLevels] : [];
  const serviceTiers = overrides?.serviceTiers ? [...overrides.serviceTiers] : [];
  return {
    localId: `rule-${nextLocalRuleId++}`,
    pattern: overrides?.pattern ?? '',
    literal: overrides?.literal ?? false,
    member: overrides?.member ?? ModelMemberAction.UNSPECIFIED,
    contextWindow: overrides?.contextWindow ?? '',
    inputTokenLimit: overrides?.inputTokenLimit ?? '',
    maxOutputTokens: overrides?.maxOutputTokens ?? '',
    effectiveContextWindowPercent: overrides?.effectiveContextWindowPercent ?? '',
    autoCompactionTokenLimit: overrides?.autoCompactionTokenLimit ?? '',
    displayName: overrides?.displayName ?? '',
    supportsTools: overrides?.supportsTools ?? 'keep',
    supportsReasoning: overrides?.supportsReasoning ?? 'keep',
    supportsVision: overrides?.supportsVision ?? 'keep',
    effortLevelsMode: overrides?.effortLevelsMode ?? (effortLevels.length > 0 ? 'set' : 'keep'),
    effortLevels,
    effortDefault: overrides?.effortDefault ?? '',
    serviceTiersMode: overrides?.serviceTiersMode ?? (serviceTiers.length > 0 ? 'set' : 'keep'),
    serviceTiers,
    clearFields: normalizeClearFields(overrides?.clearFields ?? []),
  };
}

function boolToDraft(value?: boolean): BoolOverrideValue {
  if (value === undefined) return 'keep';
  return value ? 'true' : 'false';
}

export function ruleToDraft(rule: ModelOverrideRule): ModelOverrideRuleDraft {
  const set = rule.set;
  const contextWindow = set?.contextWindow ?? rule.contextWindow;
  const maxOutputTokens = set?.maxOutputTokens ?? rule.maxOutputTokens;
  const hasSetEffortLevels = set?.effortLevels !== undefined;
  const legacyEffortLevels = uniqueStrings(rule.effort?.supportedLevels ?? []);
  const effortLevelsMode: ListOverrideMode = hasSetEffortLevels || legacyEffortLevels.length > 0 ? 'set' : 'keep';
  const effortLevels = hasSetEffortLevels ? uniqueStrings(set.effortLevels?.values ?? []) : legacyEffortLevels;
  const effortDefault = set?.defaultEffort ?? rule.effort?.defaultLevel ?? '';
  const hasSetServiceTiers = set?.serviceTiers !== undefined;
  const legacyServiceTiers = uniqueStrings(rule.serviceTiers);
  const serviceTiersMode: ListOverrideMode = hasSetServiceTiers || legacyServiceTiers.length > 0 ? 'set' : 'keep';
  const serviceTiers = hasSetServiceTiers ? uniqueStrings(set.serviceTiers?.values ?? []) : legacyServiceTiers;

  return createRuleDraft({
    pattern: rule.pattern,
    literal: rule.literal,
    member: rule.member,
    contextWindow: contextWindow !== undefined ? contextWindow.toString() : '',
    inputTokenLimit: set?.inputTokenLimit !== undefined ? set.inputTokenLimit.toString() : '',
    maxOutputTokens: maxOutputTokens !== undefined ? maxOutputTokens.toString() : '',
    effectiveContextWindowPercent:
      set?.effectiveContextWindowPercent !== undefined ? String(set.effectiveContextWindowPercent) : '',
    autoCompactionTokenLimit:
      set?.autoCompactionTokenLimit !== undefined ? set.autoCompactionTokenLimit.toString() : '',
    displayName: set?.displayName ?? '',
    supportsTools: boolToDraft(set?.supportsTools),
    supportsReasoning: boolToDraft(set?.supportsReasoning),
    supportsVision: boolToDraft(set?.supportsVision),
    effortLevelsMode,
    effortLevels,
    effortDefault,
    serviceTiersMode,
    serviceTiers,
    clearFields: rule.clear,
  });
}

export function draftFromModelSpec(spec: ModelSpec, protocol = 'responses'): ModelOverrideRuleDraft {
  const allowEffort = protocol !== 'messages';
  const allowTiers = protocol === 'responses';
  const levels = allowEffort ? uniqueStrings(spec.effort?.supportedLevels ?? []) : [];
  const effortDefault = allowEffort ? (spec.effort?.defaultLevel ?? '') : '';
  const tiers = allowTiers ? uniqueStrings(spec.serviceTiers) : [];
  return createRuleDraft({
    pattern: spec.id,
    literal: true,
    contextWindow: spec.contextWindow !== undefined && spec.contextWindow > 0n ? spec.contextWindow.toString() : '',
    inputTokenLimit:
      spec.inputTokenLimit !== undefined && spec.inputTokenLimit > 0n ? spec.inputTokenLimit.toString() : '',
    maxOutputTokens:
      spec.maxOutputTokens !== undefined && spec.maxOutputTokens > 0n ? spec.maxOutputTokens.toString() : '',
    effectiveContextWindowPercent:
      spec.effectiveContextWindowPercent !== undefined &&
      spec.effectiveContextWindowPercent >= 1 &&
      spec.effectiveContextWindowPercent <= 100
        ? String(spec.effectiveContextWindowPercent)
        : '',
    autoCompactionTokenLimit:
      spec.autoCompactionTokenLimit !== undefined && spec.autoCompactionTokenLimit > 0n
        ? spec.autoCompactionTokenLimit.toString()
        : '',
    displayName: spec.displayName && spec.displayName !== spec.id ? spec.displayName : '',
    supportsTools: boolToDraft(spec.supportsTools),
    supportsReasoning: boolToDraft(spec.supportsReasoning),
    supportsVision: boolToDraft(spec.supportsVision),
    effortLevelsMode: levels.length > 0 ? 'set' : 'keep',
    effortLevels: levels,
    effortDefault,
    serviceTiersMode: tiers.length > 0 ? 'set' : 'keep',
    serviceTiers: tiers,
  });
}

export function modelSettingsDefaults(settings?: ModelSettings) {
  return {
    extraModelIds: settings ? [...settings.extraModelIds] : [],
    modelOverrides: settings ? settings.modelOverrides.map(ruleToDraft) : [],
  };
}

export function uniqueStrings(values: readonly string[]): string[] {
  const seen = new Set<string>();
  const out: string[] = [];
  for (const value of values) {
    if (!seen.has(value)) {
      seen.add(value);
      out.push(value);
    }
  }
  return out;
}

export function isExactRuleSelector(pattern: string, literal = false): boolean {
  return literal || !pattern.includes('*');
}

/**
 * Case-sensitive full-string match where only '*' is a wildcard (matching across '/').
 * Iterative two-pointer matching avoids regex escaping bugs and catastrophic backtracking.
 */
export function matchesModelPattern(pattern: string, modelId: string): boolean {
  if (!pattern) return false;
  let p = 0;
  let s = 0;
  let star = -1;
  let match = 0;
  while (s < modelId.length) {
    if (p < pattern.length && pattern[p] !== '*' && pattern[p] === modelId[s]) {
      p++;
      s++;
    } else if (p < pattern.length && pattern[p] === '*') {
      star = p++;
      match = s;
    } else if (star !== -1) {
      p = star + 1;
      s = ++match;
    } else {
      return false;
    }
  }
  while (p < pattern.length && pattern[p] === '*') p++;
  return p === pattern.length;
}

export function matchesModelSelector(pattern: string, modelId: string, literal = false): boolean {
  if (!pattern) return false;
  if (literal) return pattern === modelId;
  return matchesModelPattern(pattern, modelId);
}

export function matchedRuleIndicesForModel(rules: readonly { pattern: string; literal?: boolean }[], modelId: string) {
  const indices: number[] = [];
  for (let i = 0; i < rules.length; i++) {
    const pattern = rules[i]?.pattern.trim() ?? '';
    const literal = rules[i]?.literal ?? false;
    if (pattern && matchesModelSelector(pattern, modelId, literal)) indices.push(i);
  }
  return indices;
}

export function disabledModelIds(settings?: ModelSettings): Set<string> {
  const disabled = new Set<string>();
  for (const rule of settings?.modelOverrides ?? []) {
    if (rule.member !== ModelMemberAction.DISABLE) continue;
    const pattern = rule.pattern.trim();
    if (pattern && isExactRuleSelector(pattern, rule.literal)) {
      disabled.add(pattern);
    }
  }
  return disabled;
}

export function disabledModelIdsFromDrafts(rules: readonly ModelOverrideRuleDraft[]): Set<string> {
  const disabled = new Set<string>();
  for (const rule of rules) {
    if (rule.member !== ModelMemberAction.DISABLE) continue;
    const pattern = rule.pattern.trim();
    if (pattern && isExactRuleSelector(pattern, rule.literal)) {
      disabled.add(pattern);
    }
  }
  return disabled;
}

export function provenanceByModelId(
  provenance?: readonly ModelFieldProvenance[],
): Map<string, Readonly<Record<string, ModelFieldSource>>> {
  const map = new Map<string, Readonly<Record<string, ModelFieldSource>>>();
  for (const entry of provenance ?? []) {
    if (entry.modelId) {
      map.set(entry.modelId, entry.fields);
    }
  }
  return map;
}

const POSITIVE_INT_RE = /^[1-9]\d*$/;

function hasControlChar(raw: string): boolean {
  for (const ch of raw) {
    const cp = ch.codePointAt(0);
    if (cp !== undefined && (cp <= 0x1f || (cp >= 0x7f && cp <= 0x9f))) return true;
  }
  return false;
}

export function parsePositiveTokenLimit(raw: string): bigint | undefined {
  const trimmed = raw.trim();
  if (!trimmed || !POSITIVE_INT_RE.test(trimmed)) return undefined;
  try {
    const value = BigInt(trimmed);
    return value > 0n ? value : undefined;
  } catch {
    return undefined;
  }
}

export function parseEffectiveContextPercent(raw: string): number | undefined {
  const trimmed = raw.trim();
  if (!trimmed || !POSITIVE_INT_RE.test(trimmed)) return undefined;
  const value = Number(trimmed);
  if (!Number.isSafeInteger(value) || value < 1 || value > 100) return undefined;
  return value;
}

export function isValidOverrideDisplayName(raw: string): boolean {
  if (hasControlChar(raw)) return false;
  const trimmed = raw.trim();
  if (!trimmed) return false;
  return Array.from(trimmed).length <= MAX_DISPLAY_NAME_RUNES;
}

export function validateExtraModelId(
  raw: string,
  existing: readonly string[],
  m: PortalMessages,
  protocol = 'responses',
  ignoreIndex?: number,
): string | undefined {
  const id = raw.trim();
  if (!id) return m.error_violation_required();
  if (id.includes('*')) return m.chat_provider_extraModelWildcard();
  if (protocol === 'geminiInteractions' && (id.startsWith('models/') || id.includes('/') || /\s/.test(id))) {
    return m.chat_provider_extraModelGemini();
  }
  for (let i = 0; i < existing.length; i++) {
    if (i !== ignoreIndex && existing[i]?.trim() === id) return m.chat_provider_extraModelDuplicate();
  }
  return undefined;
}

function ruleSetsClearField(rule: ModelOverrideRuleDraft, field: ModelOverrideClearField): boolean {
  switch (field) {
    case ModelOverrideClearField.CONTEXT_WINDOW:
      return rule.contextWindow.trim().length > 0;
    case ModelOverrideClearField.INPUT_TOKEN_LIMIT:
      return rule.inputTokenLimit.trim().length > 0;
    case ModelOverrideClearField.MAX_OUTPUT_TOKENS:
      return rule.maxOutputTokens.trim().length > 0;
    case ModelOverrideClearField.EFFECTIVE_CONTEXT_WINDOW_PERCENT:
      return rule.effectiveContextWindowPercent.trim().length > 0;
    case ModelOverrideClearField.AUTO_COMPACTION_TOKEN_LIMIT:
      return rule.autoCompactionTokenLimit.trim().length > 0;
    case ModelOverrideClearField.DISPLAY_NAME:
      return rule.displayName.trim().length > 0;
    case ModelOverrideClearField.SUPPORTS_TOOLS:
      return rule.supportsTools !== 'keep';
    case ModelOverrideClearField.SUPPORTS_REASONING:
      return rule.supportsReasoning !== 'keep';
    case ModelOverrideClearField.SUPPORTS_VISION:
      return rule.supportsVision !== 'keep';
    case ModelOverrideClearField.EFFORT_LEVELS:
      return rule.effortLevelsMode === 'set' || rule.effortLevels.length > 0;
    case ModelOverrideClearField.DEFAULT_EFFORT:
      return rule.effortDefault.trim().length > 0;
    case ModelOverrideClearField.SERVICE_TIERS:
      return rule.serviceTiersMode === 'set' || rule.serviceTiers.some((tier) => tier.trim().length > 0);
    default:
      return false;
  }
}

function assignConflictError(current: RuleValidationErrors, field: ModelOverrideClearField, message: string) {
  switch (field) {
    case ModelOverrideClearField.CONTEXT_WINDOW:
      current.contextWindow ??= message;
      break;
    case ModelOverrideClearField.INPUT_TOKEN_LIMIT:
      current.inputTokenLimit ??= message;
      break;
    case ModelOverrideClearField.MAX_OUTPUT_TOKENS:
      current.maxOutputTokens ??= message;
      break;
    case ModelOverrideClearField.EFFECTIVE_CONTEXT_WINDOW_PERCENT:
      current.effectiveContextWindowPercent ??= message;
      break;
    case ModelOverrideClearField.AUTO_COMPACTION_TOKEN_LIMIT:
      current.autoCompactionTokenLimit ??= message;
      break;
    case ModelOverrideClearField.DISPLAY_NAME:
      current.displayName ??= message;
      break;
    case ModelOverrideClearField.SUPPORTS_TOOLS:
      current.supportsTools ??= message;
      break;
    case ModelOverrideClearField.SUPPORTS_REASONING:
      current.supportsReasoning ??= message;
      break;
    case ModelOverrideClearField.SUPPORTS_VISION:
      current.supportsVision ??= message;
      break;
    case ModelOverrideClearField.EFFORT_LEVELS:
      current.effort ??= message;
      break;
    case ModelOverrideClearField.DEFAULT_EFFORT:
      current.defaultEffort ??= message;
      current.effort ??= message;
      break;
    case ModelOverrideClearField.SERVICE_TIERS:
      current.serviceTiers ??= message;
      break;
    default:
      current.clear ??= message;
      break;
  }
}

export function validateModelSettingsDraft(
  extraModelIds: readonly string[],
  modelOverrides: readonly ModelOverrideRuleDraft[],
  protocol: string,
  m: PortalMessages,
): ModelSettingsValidationErrors {
  const extraErrors: Record<number, string> = {};
  const ruleErrors: Record<number, RuleValidationErrors> = {};
  let extraListError: string | undefined;
  let rulesListError: string | undefined;
  let hasErrors = false;

  if (extraModelIds.length > MAX_EXTRA_MODEL_IDS) {
    extraListError = m.chat_provider_modelSettingsLimit({ max: MAX_EXTRA_MODEL_IDS });
    hasErrors = true;
  }
  if (modelOverrides.length > MAX_MODEL_OVERRIDES) {
    rulesListError = m.chat_provider_modelSettingsLimit({ max: MAX_MODEL_OVERRIDES });
    hasErrors = true;
  }

  for (let i = 0; i < extraModelIds.length; i++) {
    const error = validateExtraModelId(extraModelIds[i] ?? '', extraModelIds, m, protocol, i);
    if (error) {
      extraErrors[i] = error;
      hasErrors = true;
    }
  }

  const allowedLevels = new Set(allowedEffortLevelsForProtocol(protocol));
  const seenPatterns = new Map<string, number>();
  for (let i = 0; i < modelOverrides.length; i++) {
    const rule = modelOverrides[i]!;
    const current: RuleValidationErrors = {};
    const pattern = rule.pattern.trim();
    const selectorKey = `${rule.literal ? 'L' : 'W'}:${pattern}`;
    if (!pattern) {
      current.pattern = m.error_violation_required();
    } else if (seenPatterns.has(selectorKey)) {
      current.pattern = m.chat_provider_rulePatternDuplicate();
    } else {
      seenPatterns.set(selectorKey, i);
    }

    if (rule.member === ModelMemberAction.DISABLE && pattern && !isExactRuleSelector(pattern, rule.literal)) {
      current.member = m.chat_provider_ruleDisableExactOnly();
    }

    const clearFields = normalizeClearFields(rule.clearFields);
    const clearSet = new Set(clearFields);
    for (const clearField of clearFields) {
      if (ruleSetsClearField(rule, clearField)) {
        assignConflictError(current, clearField, m.chat_provider_ruleSetClearConflict());
      }
    }

    const ctxRaw = rule.contextWindow.trim();
    const ctx = ctxRaw ? parsePositiveTokenLimit(ctxRaw) : undefined;
    if (ctxRaw && ctx === undefined) {
      current.contextWindow ??= m.chat_provider_rulePositiveInt();
    }

    const inputRaw = rule.inputTokenLimit.trim();
    const inputLimit = inputRaw ? parsePositiveTokenLimit(inputRaw) : undefined;
    if (inputRaw && inputLimit === undefined) {
      current.inputTokenLimit ??= m.chat_provider_rulePositiveInt();
    } else if (ctx !== undefined && inputLimit !== undefined && inputLimit > ctx) {
      current.inputTokenLimit ??= m.chat_provider_ruleInputExceedsContext();
    }

    const maxOutRaw = rule.maxOutputTokens.trim();
    const maxOut = maxOutRaw ? parsePositiveTokenLimit(maxOutRaw) : undefined;
    if (maxOutRaw && maxOut === undefined) {
      current.maxOutputTokens ??= m.chat_provider_rulePositiveInt();
    } else if (ctx !== undefined && maxOut !== undefined && maxOut > ctx) {
      current.maxOutputTokens ??= m.chat_provider_ruleMaxExceedsContext();
    }

    const pctRaw = rule.effectiveContextWindowPercent.trim();
    const pct = pctRaw ? parseEffectiveContextPercent(pctRaw) : undefined;
    if (pctRaw && pct === undefined) {
      current.effectiveContextWindowPercent ??= m.chat_provider_ruleEffectivePercentRange();
    }

    const autoCompactRaw = rule.autoCompactionTokenLimit.trim();
    const autoCompact = autoCompactRaw ? parsePositiveTokenLimit(autoCompactRaw) : undefined;
    if (autoCompactRaw && autoCompact === undefined) {
      current.autoCompactionTokenLimit ??= m.chat_provider_rulePositiveInt();
    }

    const displayNameRaw = rule.displayName;
    if (displayNameRaw.length > 0 && !isValidOverrideDisplayName(displayNameRaw)) {
      current.displayName ??= m.chat_provider_ruleDisplayNameInvalid();
    }

    const levels = uniqueStrings(rule.effortLevels);
    const defaultLevel = rule.effortDefault.trim();
    const hasEffortLevelsSet = rule.effortLevelsMode === 'set' || levels.length > 0;
    const clearsEffort =
      clearSet.has(ModelOverrideClearField.EFFORT_LEVELS) || clearSet.has(ModelOverrideClearField.DEFAULT_EFFORT);
    const hasEffort = hasEffortLevelsSet || defaultLevel.length > 0;
    if (hasEffort || clearsEffort) {
      if (protocol === 'messages') {
        current.effort ??= m.chat_provider_ruleEffortMessagesHint();
        if (defaultLevel.length > 0 || clearSet.has(ModelOverrideClearField.DEFAULT_EFFORT)) {
          current.defaultEffort ??= m.chat_provider_ruleEffortMessagesHint();
        }
      } else if (
        levels.some((level) => !allowedLevels.has(level)) ||
        (defaultLevel && !allowedLevels.has(defaultLevel))
      ) {
        if (levels.some((level) => !allowedLevels.has(level))) {
          current.effort ??= m.chat_provider_ruleEffortUnsupportedLevel();
        }
        if (defaultLevel && !allowedLevels.has(defaultLevel)) {
          current.defaultEffort ??= m.chat_provider_ruleEffortUnsupportedLevel();
          current.effort ??= m.chat_provider_ruleEffortUnsupportedLevel();
        }
      } else if (hasEffortLevelsSet && defaultLevel && !levels.includes(defaultLevel)) {
        current.defaultEffort ??= m.chat_provider_ruleEffortDefaultInvalid();
        current.effort ??= m.chat_provider_ruleEffortDefaultInvalid();
      }
    }

    const tiers = uniqueStrings(rule.serviceTiers.map((tier) => tier.trim()).filter(Boolean));
    const hasTiersSet = rule.serviceTiersMode === 'set' || tiers.length > 0;
    const clearsTiers = clearSet.has(ModelOverrideClearField.SERVICE_TIERS);
    if ((hasTiersSet || clearsTiers) && protocol !== 'responses') {
      current.serviceTiers ??= m.chat_provider_ruleServiceTiersResponsesOnly();
    } else if (tiers.some((tier) => !KNOWN_SERVICE_TIER_SET.has(tier))) {
      current.serviceTiers ??= m.error_violation_invalid_enum();
    }

    const hasAnySet =
      ctxRaw.length > 0 ||
      inputRaw.length > 0 ||
      maxOutRaw.length > 0 ||
      pctRaw.length > 0 ||
      autoCompactRaw.length > 0 ||
      displayNameRaw.trim().length > 0 ||
      rule.supportsTools !== 'keep' ||
      rule.supportsReasoning !== 'keep' ||
      rule.supportsVision !== 'keep' ||
      hasEffort ||
      hasTiersSet;
    const hasAnyAction = hasAnySet || clearFields.length > 0 || rule.member === ModelMemberAction.DISABLE;
    if (!hasAnyAction) {
      current.rule = m.chat_provider_ruleEmpty();
    }

    if (Object.keys(current).length > 0) {
      ruleErrors[i] = current;
      hasErrors = true;
    }
  }

  return { extraModelIds: extraErrors, extraListError, modelOverrides: ruleErrors, rulesListError, hasErrors };
}

function compactOverrideSet(set: ModelOverrideSetInput): ModelOverrideSetInput | undefined {
  const out: ModelOverrideSetInput = {};
  if (set.contextWindow !== undefined) out.contextWindow = set.contextWindow;
  if (set.inputTokenLimit !== undefined) out.inputTokenLimit = set.inputTokenLimit;
  if (set.maxOutputTokens !== undefined) out.maxOutputTokens = set.maxOutputTokens;
  if (set.effectiveContextWindowPercent !== undefined) {
    out.effectiveContextWindowPercent = set.effectiveContextWindowPercent;
  }
  if (set.autoCompactionTokenLimit !== undefined) out.autoCompactionTokenLimit = set.autoCompactionTokenLimit;
  if (set.displayName !== undefined) out.displayName = set.displayName;
  if (set.supportsTools !== undefined) out.supportsTools = set.supportsTools;
  if (set.supportsReasoning !== undefined) out.supportsReasoning = set.supportsReasoning;
  if (set.supportsVision !== undefined) out.supportsVision = set.supportsVision;
  if (set.effortLevels !== undefined) out.effortLevels = { values: uniqueStrings(set.effortLevels.values) };
  if (set.defaultEffort !== undefined) out.defaultEffort = set.defaultEffort;
  if (set.serviceTiers !== undefined) {
    out.serviceTiers = { values: uniqueStrings(set.serviceTiers.values.map((t) => t.trim()).filter(Boolean)) };
  }
  return Object.keys(out).length > 0 ? out : undefined;
}

function parseDraftBool(value: BoolOverrideValue): boolean | undefined {
  if (value === 'true') return true;
  if (value === 'false') return false;
  return undefined;
}

export function normalizeModelSettings(settings?: ModelSettings): ModelSettingsInput {
  if (!settings) return { extraModelIds: [], modelOverrides: [] };
  return {
    extraModelIds: settings.extraModelIds.map((id) => id.trim()).filter(Boolean),
    modelOverrides: settings.modelOverrides.map((rule) => {
      const src = rule.set;
      const legacyLevels = uniqueStrings(rule.effort?.supportedLevels ?? []);
      const effortLevels =
        src?.effortLevels !== undefined
          ? { values: uniqueStrings(src.effortLevels.values) }
          : legacyLevels.length > 0
            ? { values: legacyLevels }
            : undefined;
      const defaultEffort = (src?.defaultEffort ?? rule.effort?.defaultLevel ?? '').trim() || undefined;
      const legacyTiers = uniqueStrings(rule.serviceTiers.map((tier) => tier.trim()).filter(Boolean));
      const serviceTiers =
        src?.serviceTiers !== undefined
          ? { values: uniqueStrings(src.serviceTiers.values.map((tier) => tier.trim()).filter(Boolean)) }
          : legacyTiers.length > 0
            ? { values: legacyTiers }
            : undefined;
      const set = compactOverrideSet({
        contextWindow: src?.contextWindow ?? rule.contextWindow,
        inputTokenLimit: src?.inputTokenLimit,
        maxOutputTokens: src?.maxOutputTokens ?? rule.maxOutputTokens,
        effectiveContextWindowPercent: src?.effectiveContextWindowPercent,
        autoCompactionTokenLimit: src?.autoCompactionTokenLimit,
        displayName: src?.displayName !== undefined ? src.displayName.trim() : undefined,
        supportsTools: src?.supportsTools,
        supportsReasoning: src?.supportsReasoning,
        supportsVision: src?.supportsVision,
        effortLevels,
        defaultEffort,
        serviceTiers,
      });
      return {
        pattern: rule.pattern.trim(),
        literal: rule.literal,
        set,
        clear: normalizeClearFields(rule.clear),
        member: rule.member,
      };
    }),
  };
}

export function buildModelOverrideRuleInput(rule: ModelOverrideRuleDraft): ModelOverrideRuleInput {
  const clear = normalizeClearFields(rule.clearFields);
  const clearSet = new Set(clear);
  const effortLevels =
    !clearSet.has(ModelOverrideClearField.EFFORT_LEVELS) &&
    (rule.effortLevelsMode === 'set' || rule.effortLevels.length > 0)
      ? { values: uniqueStrings(rule.effortLevels) }
      : undefined;
  const defaultEffort = !clearSet.has(ModelOverrideClearField.DEFAULT_EFFORT)
    ? rule.effortDefault.trim() || undefined
    : undefined;
  const tiers = uniqueStrings(rule.serviceTiers.map((tier) => tier.trim()).filter(Boolean));
  const serviceTiers =
    !clearSet.has(ModelOverrideClearField.SERVICE_TIERS) && (rule.serviceTiersMode === 'set' || tiers.length > 0)
      ? { values: tiers }
      : undefined;
  const trimmedName = rule.displayName.trim();
  const set = compactOverrideSet({
    contextWindow: !clearSet.has(ModelOverrideClearField.CONTEXT_WINDOW)
      ? parsePositiveTokenLimit(rule.contextWindow)
      : undefined,
    inputTokenLimit: !clearSet.has(ModelOverrideClearField.INPUT_TOKEN_LIMIT)
      ? parsePositiveTokenLimit(rule.inputTokenLimit)
      : undefined,
    maxOutputTokens: !clearSet.has(ModelOverrideClearField.MAX_OUTPUT_TOKENS)
      ? parsePositiveTokenLimit(rule.maxOutputTokens)
      : undefined,
    effectiveContextWindowPercent: !clearSet.has(ModelOverrideClearField.EFFECTIVE_CONTEXT_WINDOW_PERCENT)
      ? parseEffectiveContextPercent(rule.effectiveContextWindowPercent)
      : undefined,
    autoCompactionTokenLimit: !clearSet.has(ModelOverrideClearField.AUTO_COMPACTION_TOKEN_LIMIT)
      ? parsePositiveTokenLimit(rule.autoCompactionTokenLimit)
      : undefined,
    displayName: !clearSet.has(ModelOverrideClearField.DISPLAY_NAME) && trimmedName ? trimmedName : undefined,
    supportsTools: !clearSet.has(ModelOverrideClearField.SUPPORTS_TOOLS)
      ? parseDraftBool(rule.supportsTools)
      : undefined,
    supportsReasoning: !clearSet.has(ModelOverrideClearField.SUPPORTS_REASONING)
      ? parseDraftBool(rule.supportsReasoning)
      : undefined,
    supportsVision: !clearSet.has(ModelOverrideClearField.SUPPORTS_VISION)
      ? parseDraftBool(rule.supportsVision)
      : undefined,
    effortLevels,
    defaultEffort,
    serviceTiers,
  });
  return {
    pattern: rule.pattern.trim(),
    literal: rule.literal,
    set,
    clear,
    member: rule.member,
  };
}

export function buildModelSettingsInput(
  extraModelIds: readonly string[],
  modelOverrides: readonly ModelOverrideRuleDraft[],
): ModelSettingsInput {
  return {
    extraModelIds: extraModelIds.map((id) => id.trim()).filter(Boolean),
    modelOverrides: modelOverrides.map(buildModelOverrideRuleInput),
  };
}

function sameStringList(a: readonly string[], b: readonly string[]): boolean {
  if (a.length !== b.length) return false;
  for (let i = 0; i < a.length; i++) {
    if (a[i] !== b[i]) return false;
  }
  return true;
}

function sameNumberList(a: readonly number[], b: readonly number[]): boolean {
  if (a.length !== b.length) return false;
  for (let i = 0; i < a.length; i++) {
    if (a[i] !== b[i]) return false;
  }
  return true;
}

function sameWrappedList(a?: { values: string[] }, b?: { values: string[] }): boolean {
  if (!!a !== !!b) return false;
  if (!a || !b) return true;
  return sameStringList(a.values, b.values);
}

function sameOverrideSet(a?: ModelOverrideSetInput, b?: ModelOverrideSetInput): boolean {
  if (!!a !== !!b) return false;
  if (!a || !b) return true;
  return (
    a.contextWindow === b.contextWindow &&
    a.inputTokenLimit === b.inputTokenLimit &&
    a.maxOutputTokens === b.maxOutputTokens &&
    a.effectiveContextWindowPercent === b.effectiveContextWindowPercent &&
    a.autoCompactionTokenLimit === b.autoCompactionTokenLimit &&
    a.displayName === b.displayName &&
    a.supportsTools === b.supportsTools &&
    a.supportsReasoning === b.supportsReasoning &&
    a.supportsVision === b.supportsVision &&
    sameWrappedList(a.effortLevels, b.effortLevels) &&
    a.defaultEffort === b.defaultEffort &&
    sameWrappedList(a.serviceTiers, b.serviceTiers)
  );
}

export function sameModelSettings(a: ModelSettingsInput, b: ModelSettingsInput): boolean {
  if (!sameStringList(a.extraModelIds, b.extraModelIds)) return false;
  if (a.modelOverrides.length !== b.modelOverrides.length) return false;
  for (let i = 0; i < a.modelOverrides.length; i++) {
    const left = a.modelOverrides[i]!;
    const right = b.modelOverrides[i]!;
    if (left.pattern !== right.pattern) return false;
    if (left.literal !== right.literal) return false;
    if (left.member !== right.member) return false;
    if (!sameNumberList(left.clear, right.clear)) return false;
    if (!sameOverrideSet(left.set, right.set)) return false;
  }
  return true;
}

function ruleSuppliedFields(rule: ModelOverrideRuleDraft): OverrideFieldKey[] {
  const clearSet = new Set(rule.clearFields);
  const fields: OverrideFieldKey[] = [];
  if (rule.contextWindow.trim() || clearSet.has(ModelOverrideClearField.CONTEXT_WINDOW)) fields.push('contextWindow');
  if (rule.inputTokenLimit.trim() || clearSet.has(ModelOverrideClearField.INPUT_TOKEN_LIMIT)) {
    fields.push('inputTokenLimit');
  }
  if (rule.maxOutputTokens.trim() || clearSet.has(ModelOverrideClearField.MAX_OUTPUT_TOKENS)) {
    fields.push('maxOutputTokens');
  }
  if (
    rule.effectiveContextWindowPercent.trim() ||
    clearSet.has(ModelOverrideClearField.EFFECTIVE_CONTEXT_WINDOW_PERCENT)
  ) {
    fields.push('effectiveContextWindowPercent');
  }
  if (rule.autoCompactionTokenLimit.trim() || clearSet.has(ModelOverrideClearField.AUTO_COMPACTION_TOKEN_LIMIT)) {
    fields.push('autoCompactionTokenLimit');
  }
  if (rule.displayName.trim() || clearSet.has(ModelOverrideClearField.DISPLAY_NAME)) fields.push('displayName');
  if (rule.supportsTools !== 'keep' || clearSet.has(ModelOverrideClearField.SUPPORTS_TOOLS)) {
    fields.push('supportsTools');
  }
  if (rule.supportsReasoning !== 'keep' || clearSet.has(ModelOverrideClearField.SUPPORTS_REASONING)) {
    fields.push('supportsReasoning');
  }
  if (rule.supportsVision !== 'keep' || clearSet.has(ModelOverrideClearField.SUPPORTS_VISION)) {
    fields.push('supportsVision');
  }
  if (
    rule.effortLevelsMode === 'set' ||
    rule.effortLevels.length > 0 ||
    clearSet.has(ModelOverrideClearField.EFFORT_LEVELS)
  ) {
    fields.push('effortLevels');
  }
  if (rule.effortDefault.trim() || clearSet.has(ModelOverrideClearField.DEFAULT_EFFORT)) fields.push('defaultEffort');
  if (
    rule.serviceTiersMode === 'set' ||
    rule.serviceTiers.some((tier) => tier.trim()) ||
    clearSet.has(ModelOverrideClearField.SERVICE_TIERS)
  ) {
    fields.push('serviceTiers');
  }
  if (rule.member === ModelMemberAction.DISABLE) fields.push('member');
  return fields;
}

/**
 * Finds which fields on each rule are overridden by a later rule on at least one known model ID.
 */
export function computeRuleOverlaps(
  rules: readonly ModelOverrideRuleDraft[],
  knownModelIds: readonly string[],
): RuleOverlap[] {
  const matches = rules.map((rule) => {
    const pattern = rule.pattern.trim();
    const matched = new Set<string>();
    if (!pattern) return matched;
    for (const id of knownModelIds) {
      if (matchesModelSelector(pattern, id, rule.literal)) matched.add(id);
    }
    return matched;
  });

  return rules.map((rule, index) => {
    const supplied = ruleSuppliedFields(rule);
    const laterSet = new Set<number>();
    const fieldSet = new Set<OverrideFieldKey>();
    if (supplied.length === 0 || matches[index]!.size === 0) {
      return { laterRuleIndices: [], fields: [] };
    }
    for (let later = index + 1; later < rules.length; later++) {
      const laterFields = ruleSuppliedFields(rules[later]!);
      if (laterFields.length === 0) continue;
      let sharesModel = false;
      for (const id of matches[index]!) {
        if (matches[later]!.has(id)) {
          sharesModel = true;
          break;
        }
      }
      if (!sharesModel) continue;
      for (const field of supplied) {
        if (laterFields.includes(field)) {
          laterSet.add(later);
          fieldSet.add(field);
        }
      }
    }
    return {
      laterRuleIndices: Array.from(laterSet).toSorted((a, b) => a - b),
      fields: Array.from(fieldSet),
    };
  });
}

export function formatTokenCount(tokens: bigint): string {
  return tokens.toLocaleString('en-US');
}

export function reorderItem<T>(items: readonly T[], fromIndex: number, toIndex: number): T[] {
  if (fromIndex === toIndex || fromIndex < 0 || toIndex < 0 || fromIndex >= items.length || toIndex >= items.length) {
    return [...items];
  }
  const next = [...items];
  const [moved] = next.splice(fromIndex, 1);
  next.splice(toIndex, 0, moved!);
  return next;
}
