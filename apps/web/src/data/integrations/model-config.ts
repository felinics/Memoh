export const REASONING_EFFORTS = ['auto', 'minimal', 'low', 'medium', 'high', 'xhigh', 'max'] as const

export interface ReasoningForm {
  enabled: boolean
  efforts: string[]
  off: string
  defaultEffort: string
}

export interface CapabilityForm {
  input: ('text' | 'image')[]
  toolCall: boolean
}

export interface ModelConfig {
  context_window?: number
  max_output_tokens?: number
  modalities: Pick<CapabilityForm, 'input'>
  tool_call: boolean
  reasoning?: {
    efforts: string[]
    off: string
    default?: { effort?: string }
  }
}

export function defaultReasoningForm(): ReasoningForm {
  return { enabled: false, efforts: ['low', 'medium', 'high'], off: '', defaultEffort: '' }
}

export function defaultCapabilityForm(): CapabilityForm {
  return { input: ['text'], toolCall: true }
}

export function capabilityFormFrom(config: ModelConfig): CapabilityForm {
  return { input: [...config.modalities.input], toolCall: config.tool_call }
}

export function reasoningFormFrom(config: ModelConfig): ReasoningForm {
  const r = config.reasoning
  if (!r) return defaultReasoningForm()
  return { enabled: true, efforts: [...r.efforts], off: r.off, defaultEffort: r.default?.effort ?? '' }
}

export function resolveEditedOptionalNumber(
  raw: unknown,
  editFallback: number | undefined,
): number | undefined {
  if (raw === '' || raw === null) return undefined
  if (typeof raw === 'number' && Number.isFinite(raw)) return raw
  if (typeof raw === 'string') {
    const trimmed = raw.trim()
    if (trimmed === '') return undefined
    const parsed = Number(trimmed)
    if (Number.isFinite(parsed)) return parsed
  }
  return editFallback
}

export function buildModelConfig(input: {
  contextWindow?: number
  maxOutputTokens?: number
  capabilities: CapabilityForm
  reasoning: ReasoningForm
}): ModelConfig {
  const { capabilities, reasoning } = input
  const efforts = REASONING_EFFORTS.filter(level => reasoning.efforts.includes(level))
  const { off, defaultEffort } = reasoning
  const hasDefault = efforts.some(level => level === defaultEffort) || (defaultEffort === 'none' && off === 'accepted')
  return {
    context_window: input.contextWindow,
    max_output_tokens: input.maxOutputTokens,
    modalities: { input: capabilities.input.includes('image') ? ['text', 'image'] : ['text'] },
    tool_call: capabilities.toolCall,
    reasoning: reasoning.enabled ? {
      efforts, off, default: hasDefault ? { effort: defaultEffort } : undefined,
    } : undefined,
  }
}
