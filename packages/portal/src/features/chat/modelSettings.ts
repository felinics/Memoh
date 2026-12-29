import type { LlmProvider } from '@memoh/api-sdk';
import type { PortalMessages } from '#shared/i18n';

export type ModelSettings = NonNullable<LlmProvider['modelSettings']>;
export type ModelOverrideRule = ModelSettings['modelOverrides'][number];
export type ModelSpec = LlmProvider['models'][number];
export type ModelEffort = NonNullable<ModelSpec['effort']>;

export interface ModelOverrideRuleInput {
  pattern: string;
  contextWindow?: bigint;
  maxOutputTokens?: bigint;
  effort?: {
    supportedLevels: string[];
    defaultLevel: string;
  };
  serviceTiers: string[];
}

export interface ModelSettingsInput {
  extraModelIds: string[];
  modelOverrides: ModelOverrideRuleInput[];
}

export interface ModelOverrideRuleDraft {
  localId: string;
  pattern: string;
  contextWindow: string;
  maxOutputTokens: string;
  effortLevels: string[];
  effortDefault: string;
  serviceTiers: string[];
}

export interface RuleValidationErrors {
  pattern?: string;
  contextWindow?: string;
  maxOutputTokens?: string;
  effort?: string;
  serviceTiers?: string;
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

export type OverrideFieldKey = 'contextWindow' | 'maxOutputTokens' | 'effort' | 'serviceTiers';

export interface RuleOverlap {
  laterRuleIndices: number[];
  fields: OverrideFieldKey[];
}

let nextLocalRuleId = 1;

export function createRuleDraft(overrides?: Partial<Omit<ModelOverrideRuleDraft, 'localId'>>): ModelOverrideRuleDraft {
  return {
    localId: `rule-${nextLocalRuleId++}`,
    pattern: overrides?.pattern ?? '',
    contextWindow: overrides?.contextWindow ?? '',
    maxOutputTokens: overrides?.maxOutputTokens ?? '',
    effortLevels: overrides?.effortLevels ? [...overrides.effortLevels] : [],
    effortDefault: overrides?.effortDefault ?? '',
    serviceTiers: overrides?.serviceTiers ? [...overrides.serviceTiers] : [],
  };
}

export function ruleToDraft(rule: ModelOverrideRule): ModelOverrideRuleDraft {
  return createRuleDraft({
    pattern: rule.pattern,
    contextWindow: rule.contextWindow !== undefined ? rule.contextWindow.toString() : '',
    maxOutputTokens: rule.maxOutputTokens !== undefined ? rule.maxOutputTokens.toString() : '',
    effortLevels: uniqueStrings(rule.effort?.supportedLevels ?? []),
    effortDefault: rule.effort?.defaultLevel ?? '',
    serviceTiers: uniqueStrings(rule.serviceTiers),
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

export function matchedRuleIndicesForModel(rules: readonly Pick<ModelOverrideRule, 'pattern'>[], modelId: string) {
  const indices: number[] = [];
  for (let i = 0; i < rules.length; i++) {
    const pattern = rules[i]?.pattern.trim() ?? '';
    if (pattern && matchesModelPattern(pattern, modelId)) indices.push(i);
  }
  return indices;
}

const POSITIVE_INT_RE = /^[1-9]\d*$/;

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
    if (!pattern) {
      current.pattern = m.error_violation_required();
    } else if (seenPatterns.has(pattern)) {
      current.pattern = m.chat_provider_rulePatternDuplicate();
    } else {
      seenPatterns.set(pattern, i);
    }

    const ctxRaw = rule.contextWindow.trim();
    const ctx = ctxRaw ? parsePositiveTokenLimit(ctxRaw) : undefined;
    if (ctxRaw && ctx === undefined) {
      current.contextWindow = m.chat_provider_rulePositiveInt();
    }

    const maxOutRaw = rule.maxOutputTokens.trim();
    const maxOut = maxOutRaw ? parsePositiveTokenLimit(maxOutRaw) : undefined;
    if (maxOutRaw && maxOut === undefined) {
      current.maxOutputTokens = m.chat_provider_rulePositiveInt();
    } else if (ctx !== undefined && maxOut !== undefined && maxOut > ctx) {
      current.maxOutputTokens = m.chat_provider_ruleMaxExceedsContext();
    }

    const levels = uniqueStrings(rule.effortLevels);
    const defaultLevel = rule.effortDefault.trim();
    const hasEffort = levels.length > 0 || defaultLevel.length > 0;
    if (hasEffort) {
      if (protocol === 'messages') {
        current.effort = m.chat_provider_ruleEffortMessagesHint();
      } else if (
        levels.some((level) => !allowedLevels.has(level)) ||
        (defaultLevel && !allowedLevels.has(defaultLevel))
      ) {
        current.effort = m.chat_provider_ruleEffortUnsupportedLevel();
      } else if (levels.length > 0 && defaultLevel && !levels.includes(defaultLevel)) {
        current.effort = m.chat_provider_ruleEffortDefaultInvalid();
      }
    }

    const tiers = uniqueStrings(rule.serviceTiers.map((tier) => tier.trim()).filter(Boolean));
    if (tiers.length > 0 && protocol !== 'responses') {
      current.serviceTiers = m.chat_provider_ruleServiceTiersResponsesOnly();
    }

    const hasAnyField = ctxRaw.length > 0 || maxOutRaw.length > 0 || hasEffort || tiers.length > 0;
    if (!hasAnyField) {
      current.rule = m.chat_provider_ruleEmpty();
    }

    if (Object.keys(current).length > 0) {
      ruleErrors[i] = current;
      hasErrors = true;
    }
  }

  return { extraModelIds: extraErrors, extraListError, modelOverrides: ruleErrors, rulesListError, hasErrors };
}

export function normalizeModelSettings(settings?: ModelSettings): ModelSettingsInput {
  if (!settings) return { extraModelIds: [], modelOverrides: [] };
  return {
    extraModelIds: settings.extraModelIds.map((id) => id.trim()).filter(Boolean),
    modelOverrides: settings.modelOverrides.map((rule) => {
      const supportedLevels = uniqueStrings(rule.effort?.supportedLevels ?? []);
      const defaultLevel = rule.effort?.defaultLevel.trim() ?? '';
      return {
        pattern: rule.pattern.trim(),
        contextWindow: rule.contextWindow,
        maxOutputTokens: rule.maxOutputTokens,
        effort: supportedLevels.length > 0 || defaultLevel ? { supportedLevels, defaultLevel } : undefined,
        serviceTiers: uniqueStrings(rule.serviceTiers.map((tier) => tier.trim()).filter(Boolean)),
      };
    }),
  };
}

export function buildModelSettingsInput(
  extraModelIds: readonly string[],
  modelOverrides: readonly ModelOverrideRuleDraft[],
): ModelSettingsInput {
  return {
    extraModelIds: extraModelIds.map((id) => id.trim()).filter(Boolean),
    modelOverrides: modelOverrides.map((rule) => {
      const supportedLevels = uniqueStrings(rule.effortLevels);
      const defaultLevel = rule.effortDefault.trim();
      return {
        pattern: rule.pattern.trim(),
        contextWindow: parsePositiveTokenLimit(rule.contextWindow),
        maxOutputTokens: parsePositiveTokenLimit(rule.maxOutputTokens),
        effort: supportedLevels.length > 0 || defaultLevel ? { supportedLevels, defaultLevel } : undefined,
        serviceTiers: uniqueStrings(rule.serviceTiers.map((tier) => tier.trim()).filter(Boolean)),
      };
    }),
  };
}

function sameStringList(a: readonly string[], b: readonly string[]): boolean {
  if (a.length !== b.length) return false;
  for (let i = 0; i < a.length; i++) {
    if (a[i] !== b[i]) return false;
  }
  return true;
}

export function sameModelSettings(a: ModelSettingsInput, b: ModelSettingsInput): boolean {
  if (!sameStringList(a.extraModelIds, b.extraModelIds)) return false;
  if (a.modelOverrides.length !== b.modelOverrides.length) return false;
  for (let i = 0; i < a.modelOverrides.length; i++) {
    const left = a.modelOverrides[i]!;
    const right = b.modelOverrides[i]!;
    if (left.pattern !== right.pattern) return false;
    if (left.contextWindow !== right.contextWindow) return false;
    if (left.maxOutputTokens !== right.maxOutputTokens) return false;
    if (!sameStringList(left.serviceTiers, right.serviceTiers)) return false;
    if (!!left.effort !== !!right.effort) return false;
    if (left.effort && right.effort) {
      if (left.effort.defaultLevel !== right.effort.defaultLevel) return false;
      if (!sameStringList(left.effort.supportedLevels, right.effort.supportedLevels)) return false;
    }
  }
  return true;
}

function ruleSuppliedFields(rule: ModelOverrideRuleDraft): OverrideFieldKey[] {
  const fields: OverrideFieldKey[] = [];
  if (rule.contextWindow.trim()) fields.push('contextWindow');
  if (rule.maxOutputTokens.trim()) fields.push('maxOutputTokens');
  if (rule.effortLevels.length > 0 || rule.effortDefault.trim()) fields.push('effort');
  if (rule.serviceTiers.some((tier) => tier.trim())) fields.push('serviceTiers');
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
      if (matchesModelPattern(pattern, id)) matched.add(id);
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
