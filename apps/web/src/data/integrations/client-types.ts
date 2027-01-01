export interface ClientTypeMeta {
  readonly value: string
  readonly label: string
}

export const CLIENT_TYPE_META: Readonly<Record<string, ClientTypeMeta>> = {
  'openai-responses': {
    value: 'openai-responses',
    label: 'OpenAI Responses',
  },
  'openai-completions': {
    value: 'openai-completions',
    label: 'OpenAI Completions',
  },
  'anthropic-messages': {
    value: 'anthropic-messages',
    label: 'Anthropic Messages',
  },
  'google-generative-ai': {
    value: 'google-generative-ai',
    label: 'Google Generative AI',
  },
}

export const LLM_CLIENT_TYPE_LIST = Object.values(CLIENT_TYPE_META)
