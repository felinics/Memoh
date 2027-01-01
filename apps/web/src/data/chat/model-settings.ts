import { create, type MessageInitShape } from '@bufbuild/protobuf'
import {
  ModelMemberAction, ModelOverrideClearField, ModelOverrideRuleSchema, ModelOverrideSetSchema, ModelSettingsSchema,
  type ModelOverrideRule, type ModelSettings, type ModelSpec,
} from '@memoh/api-sdk'

const clearFields = {
  contextWindow: ModelOverrideClearField.CONTEXT_WINDOW,
  inputTokenLimit: ModelOverrideClearField.INPUT_TOKEN_LIMIT,
  maxOutputTokens: ModelOverrideClearField.MAX_OUTPUT_TOKENS,
  effectiveContextWindowPercent: ModelOverrideClearField.EFFECTIVE_CONTEXT_WINDOW_PERCENT,
  autoCompactionTokenLimit: ModelOverrideClearField.AUTO_COMPACTION_TOKEN_LIMIT,
  displayName: ModelOverrideClearField.DISPLAY_NAME,
  supportsTools: ModelOverrideClearField.SUPPORTS_TOOLS,
  supportsReasoning: ModelOverrideClearField.SUPPORTS_REASONING,
  supportsVision: ModelOverrideClearField.SUPPORTS_VISION,
  effortLevels: ModelOverrideClearField.EFFORT_LEVELS,
  defaultEffort: ModelOverrideClearField.DEFAULT_EFFORT,
  serviceTiers: ModelOverrideClearField.SERVICE_TIERS,
} as const

type Field = keyof typeof clearFields
const fields = Object.keys(clearFields) as Field[]

export type ModelValues = Pick<MessageInitShape<typeof ModelOverrideSetSchema>, Field>

function currentValues(model: ModelSpec): ModelValues {
  const { effort, serviceTiers } = model
  return {
    contextWindow: model.contextWindow,
    inputTokenLimit: model.inputTokenLimit,
    maxOutputTokens: model.maxOutputTokens,
    effectiveContextWindowPercent: model.effectiveContextWindowPercent,
    autoCompactionTokenLimit: model.autoCompactionTokenLimit,
    displayName: model.displayName || undefined,
    supportsTools: model.supportsTools,
    supportsReasoning: model.supportsReasoning,
    supportsVision: model.supportsVision,
    effortLevels: effort?.supportedLevels.length ? { values: effort.supportedLevels } : undefined,
    defaultEffort: effort?.defaultLevel || undefined,
    serviceTiers: serviceTiers.length ? { values: serviceTiers } : undefined,
  }
}

/** A rule can hold a value in the older top-level form, in `set`, or as a clear. */
function writes(rule: ModelOverrideRule, field: Field) {
  if (rule.set?.[field] !== undefined || rule.clear.includes(clearFields[field])) return true
  switch (field) {
    case 'contextWindow': case 'maxOutputTokens': return rule[field] !== undefined
    case 'effortLevels': return !!rule.effort?.supportedLevels.length
    case 'defaultEffort': return !!rule.effort?.defaultLevel
    case 'serviceTiers': return rule.serviceTiers.length > 0
    default: return false
  }
}

function splitRules(settings: ModelSettings | undefined, id: string) {
  const exact: ModelOverrideRule[] = []
  const rest: ModelOverrideRule[] = []
  for (const rule of settings?.modelOverrides ?? []) {
    const matches = rule.pattern === id && (rule.literal || !id.includes('*'))
    ;(matches ? exact : rest).push(rule)
  }
  return { exact, rest }
}

/**
 * Saves edits as one rule for this model. Later rules win, so it goes last and
 * also carries the values that earlier rules for the same model had set.
 */
export function saveModelSettings(
  settings: ModelSettings | undefined, id: string, previous: ModelSpec | undefined, changes: ModelValues,
) {
  const { exact, rest } = splitRules(settings, id)
  const extraModelIds = [...settings?.extraModelIds ?? []]
  if (!previous && !extraModelIds.includes(id)) extraModelIds.push(id)
  // A model that is added again starts over. Its old rules may still disable it.
  const kept = previous ? fields.filter(field => exact.some(rule => writes(rule, field))) : []
  const values: ModelValues = { ...(previous && currentValues(previous)), ...changes }
  const written = fields.filter(field => field in changes || kept.includes(field))
  const set = Object.fromEntries(written.filter(field => values[field] !== undefined).map(field => [field, values[field]]))
  const rule = create(ModelOverrideRuleSchema, {
    pattern: id, literal: true,
    set: Object.keys(set).length ? set : undefined,
    clear: written.filter(field => values[field] === undefined).map(field => clearFields[field]),
  })
  return create(ModelSettingsSchema, { extraModelIds, modelOverrides: written.length ? [...rest, rule] : rest })
}

/** The provider may still list a deleted model, so a rule keeps it out of later refreshes. */
export function deleteModelSettings(settings: ModelSettings | undefined, id: string) {
  return create(ModelSettingsSchema, {
    extraModelIds: settings?.extraModelIds.filter(extra => extra !== id),
    modelOverrides: [
      ...splitRules(settings, id).rest,
      create(ModelOverrideRuleSchema, { pattern: id, literal: true, member: ModelMemberAction.DISABLE }),
    ],
  })
}
