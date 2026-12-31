import { expect, it } from 'vitest';
import { getMessages } from '#shared/i18n';
import {
  buildModelSettingsInput,
  computeRuleOverlaps,
  createRuleDraft,
  disabledModelIds,
  draftFromModelSpec,
  matchesModelPattern,
  matchesModelSelector,
  matchedRuleIndicesForModel,
  ModelMemberAction,
  ModelOverrideClearField,
  normalizeModelSettings,
  parseEffectiveContextPercent,
  parsePositiveTokenLimit,
  reorderItem,
  ruleToDraft,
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

  expect(matchesModelSelector('vendor/model*', 'vendor/model-v2', false)).toBe(true);
  expect(matchesModelSelector('vendor/model*', 'vendor/model-v2', true)).toBe(false);
  expect(matchesModelSelector('vendor/model*', 'vendor/model*', true)).toBe(true);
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

it('validates literal selectors, A+B+C fields, disable exactness, and set/clear conflicts', () => {
  expect(parseEffectiveContextPercent('1')).toBe(1);
  expect(parseEffectiveContextPercent('100')).toBe(100);
  expect(parseEffectiveContextPercent('0')).toBeUndefined();
  expect(parseEffectiveContextPercent('101')).toBeUndefined();
  expect(parseEffectiveContextPercent('95.5')).toBeUndefined();

  // Same pattern string is allowed once as wildcard and once as literal, but duplicates of the same pair fail.
  const selectorCheck = validateModelSettingsDraft(
    [],
    [
      createRuleDraft({ pattern: 'vendor/model*', literal: false, contextWindow: '128000' }),
      createRuleDraft({ pattern: 'vendor/model*', literal: true, member: ModelMemberAction.DISABLE }),
      createRuleDraft({ pattern: 'vendor/model*', literal: true, displayName: 'Dup' }),
      createRuleDraft({ pattern: 'wildcard/*', literal: false, member: ModelMemberAction.DISABLE }),
    ],
    'responses',
    m,
  );
  expect(selectorCheck.hasErrors).toBe(true);
  expect(selectorCheck.modelOverrides[0]).toBeUndefined();
  expect(selectorCheck.modelOverrides[1]).toBeUndefined();
  expect(selectorCheck.modelOverrides[2]?.pattern).toBe(m.chat_provider_rulePatternDuplicate());
  expect(selectorCheck.modelOverrides[3]?.member).toBe(m.chat_provider_ruleDisableExactOnly());

  // Group A+B+C limits, empty effort wrapper with default, and same-rule set/clear conflicts.
  const detailed = validateModelSettingsDraft(
    [],
    [
      createRuleDraft({
        pattern: 'm1',
        contextWindow: '100000',
        inputTokenLimit: '120000',
        effectiveContextWindowPercent: '105',
        autoCompactionTokenLimit: '0',
        displayName: 'bad\u0007name',
      }),
      createRuleDraft({
        pattern: 'm2',
        contextWindow: '128000',
        supportsTools: 'true',
        effortLevelsMode: 'set',
        effortLevels: [],
        effortDefault: 'high',
        clearFields: [
          ModelOverrideClearField.CONTEXT_WINDOW,
          ModelOverrideClearField.SUPPORTS_TOOLS,
          ModelOverrideClearField.EFFORT_LEVELS,
        ],
      }),
      createRuleDraft({
        pattern: 'm3',
        clearFields: [ModelOverrideClearField.SERVICE_TIERS],
      }),
    ],
    'chatCompletions',
    m,
  );
  expect(detailed.hasErrors).toBe(true);
  expect(detailed.modelOverrides[0]?.inputTokenLimit).toBe(m.chat_provider_ruleInputExceedsContext());
  expect(detailed.modelOverrides[0]?.effectiveContextWindowPercent).toBe(m.chat_provider_ruleEffectivePercentRange());
  expect(detailed.modelOverrides[0]?.autoCompactionTokenLimit).toBe(m.chat_provider_rulePositiveInt());
  expect(detailed.modelOverrides[0]?.displayName).toBe(m.chat_provider_ruleDisplayNameInvalid());
  expect(detailed.modelOverrides[1]?.contextWindow).toBe(m.chat_provider_ruleSetClearConflict());
  expect(detailed.modelOverrides[1]?.supportsTools).toBe(m.chat_provider_ruleSetClearConflict());
  expect(detailed.modelOverrides[1]?.effort).toBe(m.chat_provider_ruleSetClearConflict());
  expect(detailed.modelOverrides[1]?.defaultEffort).toBe(m.chat_provider_ruleEffortDefaultInvalid());
  expect(detailed.modelOverrides[2]?.serviceTiers).toBe(m.chat_provider_ruleServiceTiersResponsesOnly());

  // Pure clear rule and explicit empty effort/serviceTiers wrappers are valid on Responses.
  const validLayered = validateModelSettingsDraft(
    [],
    [
      createRuleDraft({
        pattern: 'o3*',
        clearFields: [ModelOverrideClearField.DISPLAY_NAME, ModelOverrideClearField.AUTO_COMPACTION_TOKEN_LIMIT],
      }),
      createRuleDraft({
        pattern: 'gpt-5',
        effortLevelsMode: 'set',
        effortLevels: [],
        serviceTiersMode: 'set',
        serviceTiers: [],
        supportsVision: 'false',
      }),
    ],
    'responses',
    m,
  );
  expect(validLayered.hasErrors).toBe(false);
});

it('builds, normalizes, reads legacy rules, and compares model settings including layered fields', () => {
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
  const legacyProto = {
    $typeName: 'memoh.llmrequests.v1.ModelSettings' as const,
    extraModelIds: ['alpha', 'beta'],
    modelOverrides: [
      {
        $typeName: 'memoh.llmrequests.v1.ModelOverrideRule' as const,
        pattern: 'google/*',
        literal: false,
        contextWindow: 1000000n,
        maxOutputTokens: 65536n,
        effort: {
          $typeName: 'memoh.llmrequests.v1.ModelEffort' as const,
          supportedLevels: ['low', 'high'],
          defaultLevel: 'high',
        },
        serviceTiers: ['priority'],
        clear: [],
        member: ModelMemberAction.UNSPECIFIED,
      },
    ],
  };
  const normalized = normalizeModelSettings(legacyProto);
  expect(sameModelSettings(first, normalized)).toBe(true);
  expect(
    sameModelSettings(
      buildModelSettingsInput(['alpha', 'beta'], [ruleToDraft(legacyProto.modelOverrides[0]!)]),
      normalized,
    ),
  ).toBe(true);
  expect(sameModelSettings(first, { ...first, extraModelIds: ['beta', 'alpha'] })).toBe(false);
  expect(
    sameModelSettings(first, {
      ...first,
      modelOverrides: [
        {
          ...first.modelOverrides[0]!,
          set: { ...first.modelOverrides[0]!.set, contextWindow: 500000n },
        },
      ],
    }),
  ).toBe(false);

  // Layered fields round-trip cleanly and distinguish omitted vs empty effort_levels wrapper.
  const layeredDraft = createRuleDraft({
    pattern: 'vendor/model*',
    literal: true,
    member: ModelMemberAction.DISABLE,
    inputTokenLimit: '180000',
    effectiveContextWindowPercent: '85',
    autoCompactionTokenLimit: '150000',
    displayName: 'Vendor Model',
    supportsTools: 'true',
    supportsReasoning: 'false',
    supportsVision: 'true',
    effortLevelsMode: 'set',
    effortLevels: [],
    clearFields: [ModelOverrideClearField.MAX_OUTPUT_TOKENS, ModelOverrideClearField.DEFAULT_EFFORT],
  });
  const builtLayered = buildModelSettingsInput([], [layeredDraft]);
  expect(builtLayered.modelOverrides[0]).toEqual({
    pattern: 'vendor/model*',
    literal: true,
    member: ModelMemberAction.DISABLE,
    clear: [ModelOverrideClearField.MAX_OUTPUT_TOKENS, ModelOverrideClearField.DEFAULT_EFFORT],
    set: {
      inputTokenLimit: 180000n,
      effectiveContextWindowPercent: 85,
      autoCompactionTokenLimit: 150000n,
      displayName: 'Vendor Model',
      supportsTools: true,
      supportsReasoning: false,
      supportsVision: true,
      effortLevels: { values: [] },
    },
  });
  expect(
    sameModelSettings(builtLayered, {
      extraModelIds: [],
      modelOverrides: [
        {
          ...builtLayered.modelOverrides[0]!,
          set: { ...builtLayered.modelOverrides[0]!.set, effortLevels: undefined },
        },
      ],
    }),
  ).toBe(false);
  expect(
    disabledModelIds({
      $typeName: 'memoh.llmrequests.v1.ModelSettings',
      extraModelIds: [],
      modelOverrides: [
        {
          $typeName: 'memoh.llmrequests.v1.ModelOverrideRule',
          pattern: 'vendor/model*',
          literal: true,
          serviceTiers: [],
          clear: [],
          member: ModelMemberAction.DISABLE,
        },
      ],
    }),
  ).toEqual(new Set(['vendor/model*']));

  const fromSpec = draftFromModelSpec(
    {
      $typeName: 'memoh.llmrequests.v1.ModelSpec',
      id: 'legacy-manual',
      displayName: 'Legacy Manual',
      contextWindow: 128000n,
      inputTokenLimit: 100000n,
      maxOutputTokens: 16384n,
      effectiveContextWindowPercent: 80,
      autoCompactionTokenLimit: 90000n,
      supportsTools: true,
      supportsVision: false,
      serviceTiers: ['flex'],
    },
    'responses',
  );
  expect(fromSpec.literal).toBe(true);
  expect(fromSpec.inputTokenLimit).toBe('100000');
  expect(fromSpec.effectiveContextWindowPercent).toBe('80');
  expect(fromSpec.supportsVision).toBe('false');
});

it('computes matched rules with literal selectors, overlaps across set/clear, and reordering accurately', () => {
  const rules = [
    createRuleDraft({ pattern: '*', contextWindow: '128000', maxOutputTokens: '16000' }),
    createRuleDraft({ pattern: 'google/*', clearFields: [ModelOverrideClearField.CONTEXT_WINDOW] }),
    createRuleDraft({ pattern: 'openai/*', literal: true, serviceTiers: ['priority'] }),
    createRuleDraft({ pattern: 'openai/*', serviceTiers: ['priority'] }),
  ];
  const models = ['google/gemini-2.5-pro', 'openai/gpt-5', 'openai/*'];
  expect(matchedRuleIndicesForModel(rules, 'google/gemini-2.5-pro')).toEqual([0, 1]);
  expect(matchedRuleIndicesForModel(rules, 'openai/gpt-5')).toEqual([0, 3]);
  expect(matchedRuleIndicesForModel(rules, 'openai/*')).toEqual([0, 2, 3]);
  expect(computeRuleOverlaps(rules, models)).toEqual([
    { laterRuleIndices: [1], fields: ['contextWindow'] },
    { laterRuleIndices: [], fields: [] },
    { laterRuleIndices: [3], fields: ['serviceTiers'] },
    { laterRuleIndices: [], fields: [] },
  ]);
  expect(reorderItem(['a', 'b', 'c'], 2, 0)).toEqual(['c', 'a', 'b']);
  expect(reorderItem(['a', 'b', 'c'], 0, 2)).toEqual(['b', 'c', 'a']);
});
