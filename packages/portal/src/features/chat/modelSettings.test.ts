import { expect, it } from 'vitest';
import { getMessages } from '#shared/i18n';
import {
  buildModelSettingsInput,
  computeRuleOverlaps,
  createRuleDraft,
  matchesModelPattern,
  matchedRuleIndicesForModel,
  normalizeModelSettings,
  parsePositiveTokenLimit,
  reorderItem,
  sameModelSettings,
  validateExtraModelId,
  validateModelSettingsDraft,
} from './modelSettings';

const m = getMessages();

it('matches patterns case-sensitively across slashes with * as the only wildcard', () => {
  expect(matchesModelPattern('', 'gpt-5')).toBe(false);
  expect(matchesModelPattern('gpt-5', 'gpt-5')).toBe(true);
  expect(matchesModelPattern('gpt-5', 'GPT-5')).toBe(false);
  expect(matchesModelPattern('google/*', 'google/gemini-2.5-pro')).toBe(true);
  expect(matchesModelPattern('google/*', 'google/models/gemini-2.5-pro')).toBe(true);
  expect(matchesModelPattern('google/*', 'openai/gpt-5')).toBe(false);
  expect(matchesModelPattern('*preview*', 'org/model-preview-v2')).toBe(true);
  expect(matchesModelPattern('a.b', 'axb')).toBe(false);
  expect(matchesModelPattern('a.b', 'a.b')).toBe(true);
  expect(matchesModelPattern('a[0]+?(b)', 'a[0]+?(b)')).toBe(true);
  expect(matchesModelPattern('a*b*c*d', 'a/x/b/y/c/z/d')).toBe(true);
  expect(matchesModelPattern('a*a*a*a*a*a*b', `${'a'.repeat(40)}c`)).toBe(false);
});

it('validates extra model IDs and ordered override rules', () => {
  expect(validateExtraModelId('   ', [], m)).toBe(m.error_violation_required());
  expect(validateExtraModelId('google/*', [], m)).toBe(m.chat_provider_extraModelWildcard());
  expect(validateExtraModelId('gpt-5', ['gpt-5'], m)).toBe(m.chat_provider_extraModelDuplicate());
  expect(validateExtraModelId('GPT-5', ['gpt-5'], m)).toBeUndefined();
  expect(validateExtraModelId('google/gemini-2.5-pro', ['gpt-5'], m)).toBeUndefined();
  expect(validateExtraModelId('models/gemini-2.5-pro', [], m, 'geminiInteractions')).toBe(
    m.chat_provider_extraModelGemini(),
  );
  expect(validateExtraModelId('google/gemini-2.5-pro', [], m, 'geminiInteractions')).toBe(
    m.chat_provider_extraModelGemini(),
  );
  expect(validateExtraModelId('gemini 2.5', [], m, 'geminiInteractions')).toBe(m.chat_provider_extraModelGemini());
  expect(validateExtraModelId('gemini-2.5-pro', [], m, 'geminiInteractions')).toBeUndefined();

  expect(parsePositiveTokenLimit('256000')).toBe(256000n);
  expect(parsePositiveTokenLimit('0')).toBeUndefined();
  expect(parsePositiveTokenLimit('-10')).toBeUndefined();
  expect(parsePositiveTokenLimit('12.5')).toBeUndefined();
  expect(parsePositiveTokenLimit('256k')).toBeUndefined();

  const rules = [
    createRuleDraft({
      pattern: 'gpt-5*',
      contextWindow: '0',
      maxOutputTokens: 'abc',
      effortLevels: ['low', 'high'],
      effortDefault: 'medium',
      serviceTiers: ['priority'],
    }),
    createRuleDraft({
      pattern: 'gpt-5*',
      contextWindow: '256000',
    }),
    createRuleDraft({
      pattern: 'GPT-5*',
      effortDefault: 'high',
    }),
    createRuleDraft({
      pattern: 'empty-rule',
    }),
  ];

  const nonResponses = validateModelSettingsDraft(['bad*'], rules, 'messages', m);
  expect(nonResponses.hasErrors).toBe(true);
  expect(nonResponses.extraModelIds[0]).toBe(m.chat_provider_extraModelWildcard());
  expect(nonResponses.modelOverrides[0]?.contextWindow).toBe(m.chat_provider_rulePositiveInt());
  expect(nonResponses.modelOverrides[0]?.maxOutputTokens).toBe(m.chat_provider_rulePositiveInt());
  expect(nonResponses.modelOverrides[0]?.effort).toBe(m.chat_provider_ruleEffortMessagesHint());
  expect(nonResponses.modelOverrides[0]?.serviceTiers).toBe(m.chat_provider_ruleServiceTiersResponsesOnly());
  expect(nonResponses.modelOverrides[1]?.pattern).toBe(m.chat_provider_rulePatternDuplicate());
  expect(nonResponses.modelOverrides[2]?.effort).toBe(m.chat_provider_ruleEffortMessagesHint());
  expect(nonResponses.modelOverrides[3]?.rule).toBe(m.chat_provider_ruleEmpty());

  const deepSeek = validateModelSettingsDraft(
    ['deepseek-reasoner'],
    [
      createRuleDraft({
        pattern: 'deepseek-*',
        contextWindow: '1000',
        maxOutputTokens: '2000',
        effortLevels: ['none', 'high'],
        effortDefault: 'high',
      }),
    ],
    'deepSeekResponses',
    m,
  );
  expect(deepSeek.modelOverrides[0]?.maxOutputTokens).toBe(m.chat_provider_ruleMaxExceedsContext());
  expect(deepSeek.modelOverrides[0]?.effort).toBe(m.chat_provider_ruleEffortUnsupportedLevel());

  const responses = validateModelSettingsDraft(
    ['ok-model'],
    [
      createRuleDraft({ pattern: 'gpt-5*', effortLevels: ['low', 'high'], effortDefault: 'medium' }),
      createRuleDraft({ pattern: 'o3*', serviceTiers: ['priority'] }),
    ],
    'responses',
    m,
  );
  expect(responses.modelOverrides[0]?.effort).toBe(m.chat_provider_ruleEffortDefaultInvalid());
  expect(responses.modelOverrides[1]).toBeUndefined();
});

it('builds, normalizes, and compares model settings including bigint fields and order', () => {
  const first = buildModelSettingsInput(
    [' alpha ', 'beta'],
    [
      createRuleDraft({
        pattern: 'google/*',
        contextWindow: '1000000',
        maxOutputTokens: '65536',
        effortLevels: ['low', 'high', 'high'],
        effortDefault: 'high',
        serviceTiers: ['priority', 'priority'],
      }),
    ],
  );
  const normalized = normalizeModelSettings({
    $typeName: 'memoh.llmrequests.v1.ModelSettings',
    extraModelIds: ['alpha', 'beta'],
    modelOverrides: [
      {
        $typeName: 'memoh.llmrequests.v1.ModelOverrideRule',
        pattern: 'google/*',
        contextWindow: 1000000n,
        maxOutputTokens: 65536n,
        effort: {
          $typeName: 'memoh.llmrequests.v1.ModelEffort',
          supportedLevels: ['low', 'high'],
          defaultLevel: 'high',
        },
        serviceTiers: ['priority'],
      },
    ],
  });
  expect(sameModelSettings(first, normalized)).toBe(true);
  expect(sameModelSettings(first, { ...first, extraModelIds: ['beta', 'alpha'] })).toBe(false);
  expect(
    sameModelSettings(first, {
      ...first,
      modelOverrides: [{ ...first.modelOverrides[0]!, contextWindow: 500000n }],
    }),
  ).toBe(false);
});

it('computes matched rules, overlaps, and reordering accurately', () => {
  const rules = [
    createRuleDraft({ pattern: '*', contextWindow: '128000', maxOutputTokens: '16000' }),
    createRuleDraft({ pattern: 'google/*', contextWindow: '1000000' }),
    createRuleDraft({ pattern: 'openai/*', serviceTiers: ['priority'] }),
  ];
  const models = ['google/gemini-2.5-pro', 'openai/gpt-5'];
  expect(matchedRuleIndicesForModel(rules, 'google/gemini-2.5-pro')).toEqual([0, 1]);
  expect(matchedRuleIndicesForModel(rules, 'openai/gpt-5')).toEqual([0, 2]);
  expect(computeRuleOverlaps(rules, models)).toEqual([
    { laterRuleIndices: [1], fields: ['contextWindow'] },
    { laterRuleIndices: [], fields: [] },
    { laterRuleIndices: [], fields: [] },
  ]);
  expect(reorderItem(['a', 'b', 'c'], 2, 0)).toEqual(['c', 'a', 'b']);
  expect(reorderItem(['a', 'b', 'c'], 0, 2)).toEqual(['b', 'c', 'a']);
});
