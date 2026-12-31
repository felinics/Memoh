import providerRegistryNames from './provider-registry-names.json'

export interface ProviderPreset {
  readonly id: string
  readonly name: string
  readonly registryName?: string
  readonly clientType: string
  readonly baseUrl: string
  readonly icon?: string
  readonly source: string
  readonly requiresApiKey?: boolean
  readonly requiresBaseUrl?: boolean
  readonly domain?: 'llm' | 'video' | 'speech' | 'transcription'
}

export const PROVIDER_PRESETS: readonly ProviderPreset[] = [
  {
    id: 'opencode-go',
    name: 'OpenCode Go',
    clientType: 'opencode-go',
    baseUrl: 'https://opencode.ai/zen/go/v1',
    source: 'opencode-go.yaml',
  },
  {
    id: 'openai',
    name: 'OpenAI',
    clientType: 'openai-responses',
    baseUrl: 'https://api.openai.com/v1',
    source: 'openai.yaml',
  },
  {
    id: 'anthropic',
    name: 'Anthropic',
    clientType: 'anthropic-messages',
    baseUrl: 'https://api.anthropic.com',
    source: 'anthropic.yaml',
  },
  {
    id: 'openrouter',
    name: 'OpenRouter',
    clientType: 'openai-completions',
    baseUrl: 'https://openrouter.ai/api/v1',
    source: 'openrouter.yaml',
  },
  {
    id: 'zai',
    name: 'Z.AI GLM',
    registryName: providerRegistryNames.zai,
    clientType: 'openai-completions',
    baseUrl: 'https://api.z.ai/api/paas/v4',
    source: 'zai.yaml',
  },
  {
    id: 'zhipu',
    name: 'Zhipu AI',
    registryName: providerRegistryNames.zhipu,
    clientType: 'openai-completions',
    baseUrl: 'https://open.bigmodel.cn/api/paas/v4',
    source: 'zhipu.yaml',
  },
  {
    id: 'together',
    name: 'Together AI',
    clientType: 'openai-completions',
    baseUrl: 'https://api.together.xyz/v1',
    source: 'together.yaml',
  },
  {
    id: 'fireworks',
    name: 'Fireworks AI',
    clientType: 'openai-completions',
    baseUrl: 'https://api.fireworks.ai/inference/v1',
    source: 'fireworks.yaml',
  },
  {
    id: 'perplexity',
    name: 'Perplexity',
    clientType: 'openai-completions',
    baseUrl: 'https://api.perplexity.ai',
    source: 'perplexity.yaml',
  },
  {
    id: 'cerebras',
    name: 'Cerebras',
    clientType: 'openai-completions',
    baseUrl: 'https://api.cerebras.ai/v1',
    source: 'cerebras.yaml',
  },
  {
    id: 'cloudflare',
    name: 'Cloudflare Workers AI',
    clientType: 'openai-completions',
    baseUrl: 'https://api.cloudflare.com/client/v4/accounts/<account_id>/ai/v1',
    source: 'cloudflare.yaml',
  },
  {
    id: 'azure-openai',
    name: 'Azure OpenAI',
    clientType: 'openai-completions',
    baseUrl: 'https://<resource>.openai.azure.com/openai/v1',
    source: 'azure-openai.yaml',
  },
  {
    id: 'google',
    name: 'Google Gemini',
    registryName: 'Google',
    clientType: 'google-generative-ai',
    baseUrl: 'https://generativelanguage.googleapis.com/v1beta',
    source: 'google.yaml',
  },
  {
    id: 'deepseek',
    name: 'DeepSeek',
    clientType: 'openai-completions',
    baseUrl: 'https://api.deepseek.com/v1',
    source: 'deepseek.yaml',
  },
  {
    id: 'moonshot',
    name: 'Moonshot',
    clientType: 'openai-completions',
    baseUrl: 'https://api.moonshot.cn/v1',
    source: 'moonshot.yaml',
  },
  {
    id: 'minimax',
    name: 'MiniMax',
    registryName: 'Minimax',
    clientType: 'openai-completions',
    baseUrl: 'https://api.minimaxi.com/v1',
    source: 'minimax.yaml',
  },
  {
    id: 'xai',
    name: 'xAI Grok',
    registryName: 'xAI (Grok)',
    clientType: 'openai-responses',
    baseUrl: 'https://api.x.ai/v1',
    source: 'xai.yaml',
  },
  {
    id: 'groq',
    name: 'Groq',
    clientType: 'openai-completions',
    baseUrl: 'https://api.groq.com/openai/v1',
    source: 'groq.yaml',
  },
  {
    id: 'mistral',
    name: 'Mistral',
    clientType: 'openai-completions',
    baseUrl: 'https://api.mistral.ai/v1',
    source: 'mistral.yaml',
  },
  {
    id: 'qwen',
    name: 'Aliyun Bailian',
    clientType: 'openai-completions',
    baseUrl: 'https://dashscope.aliyuncs.com/compatible-mode/v1',
    source: 'qwen.yaml',
  },
  {
    id: 'huggingface',
    name: 'HuggingFace',
    clientType: 'openai-completions',
    baseUrl: 'https://router.huggingface.co/v1',
    source: 'huggingface.yaml',
  },
  {
    id: 'ollama',
    name: 'Ollama',
    clientType: 'openai-completions',
    baseUrl: 'http://localhost:11434/v1',
    source: 'ollama.yaml',
    requiresApiKey: false,
  },
  {
    id: 'lmstudio',
    name: 'LM Studio',
    clientType: 'openai-completions',
    baseUrl: 'http://localhost:1234/v1',
    source: 'lmstudio.yaml',
    requiresApiKey: false,
  },
  {
    id: 'newapi',
    name: 'New API',
    clientType: 'openai-completions',
    baseUrl: 'https://api.example.com/v1',
    source: 'newapi.yaml',
  },
  {
    id: 'codex',
    name: 'OpenAI Codex',
    clientType: 'openai-codex',
    baseUrl: 'https://chatgpt.com/backend-api',
    source: 'codex.yaml',
    requiresApiKey: false,
  },
  {
    id: 'github-copilot',
    name: 'GitHub Copilot',
    clientType: 'github-copilot',
    baseUrl: '',
    source: 'github-copilot.yaml',
    requiresApiKey: false,
  },
  {
    id: 'openrouter-video',
    name: 'OpenRouter',
    clientType: 'openrouter-video',
    baseUrl: 'https://openrouter.ai/api',
    icon: 'openrouter',
    source: 'openrouter-video.yaml',
    domain: 'video',
  },
  {
    id: 'modelark-video',
    name: 'ModelArk',
    clientType: 'modelark-video',
    baseUrl: 'https://ark.ap-southeast.bytepluses.com/api/v3',
    icon: 'modelark-color',
    source: 'modelark-video.yaml',
    domain: 'video',
  },
  {
    id: 'volcengine-video',
    name: 'Volcengine',
    clientType: 'volcengine-video',
    baseUrl: 'https://ark.cn-beijing.volces.com/api/v3',
    icon: 'volcengine-color',
    source: 'volcengine-video.yaml',
    domain: 'video',
  },
  {
    id: 'edge-speech',
    name: 'Microsoft Edge',
    registryName: 'Edge',
    clientType: 'edge-speech',
    baseUrl: '',
    icon: 'microsoft',
    source: 'edge.yaml',
    requiresApiKey: false,
    requiresBaseUrl: false,
    domain: 'speech',
  },
  {
    id: 'openai-speech',
    name: 'OpenAI Speech',
    clientType: 'openai-speech',
    baseUrl: 'https://api.openai.com/v1',
    icon: 'openai',
    source: 'openai-speech.yaml',
    domain: 'speech',
  },
  {
    id: 'openrouter-speech',
    name: 'OpenRouter Speech',
    clientType: 'openrouter-speech',
    baseUrl: 'https://openrouter.ai/api/v1',
    icon: 'openrouter',
    source: 'openrouter-speech.yaml',
    domain: 'speech',
  },
  {
    id: 'elevenlabs-speech',
    name: 'ElevenLabs Speech',
    clientType: 'elevenlabs-speech',
    baseUrl: 'https://api.elevenlabs.io',
    icon: 'elevenlabs',
    source: 'elevenlabs-speech.yaml',
    domain: 'speech',
  },
  {
    id: 'deepgram-speech',
    name: 'Deepgram Speech',
    clientType: 'deepgram-speech',
    baseUrl: 'https://api.deepgram.com',
    icon: 'deepgram',
    source: 'deepgram-speech.yaml',
    domain: 'speech',
  },
  {
    id: 'minimax-speech',
    name: 'MiniMax Speech',
    clientType: 'minimax-speech',
    baseUrl: 'https://api.minimax.io',
    icon: 'minimax-color',
    source: 'minimax-speech.yaml',
    domain: 'speech',
  },
  {
    id: 'volcengine-speech',
    name: 'Volcengine Speech',
    clientType: 'volcengine-speech',
    baseUrl: 'https://sami.bytedance.com',
    icon: 'volcengine-color',
    source: 'volcengine-speech.yaml',
    domain: 'speech',
  },
  {
    id: 'alibabacloud-speech',
    name: 'Alibaba Cloud Speech',
    clientType: 'alibabacloud-speech',
    baseUrl: 'wss://dashscope.aliyuncs.com/api-ws/v1/inference/',
    icon: 'bailian-color',
    source: 'alibabacloud-speech.yaml',
    domain: 'speech',
  },
  {
    id: 'microsoft-speech',
    name: 'Microsoft Speech',
    registryName: 'Azure',
    clientType: 'microsoft-speech',
    baseUrl: '',
    icon: 'azure-color',
    source: 'microsoft-speech.yaml',
    requiresBaseUrl: false,
    domain: 'speech',
  },
  {
    id: 'openai-transcription',
    name: 'OpenAI Transcription',
    clientType: 'openai-transcription',
    baseUrl: 'https://api.openai.com/v1',
    icon: 'openai',
    source: 'openai-transcription.yaml',
    domain: 'transcription',
  },
  {
    id: 'openrouter-transcription',
    name: 'OpenRouter Transcription',
    clientType: 'openrouter-transcription',
    baseUrl: 'https://openrouter.ai/api/v1',
    icon: 'openrouter',
    source: 'openrouter-transcription.yaml',
    domain: 'transcription',
  },
  {
    id: 'elevenlabs-transcription',
    name: 'ElevenLabs Transcription',
    clientType: 'elevenlabs-transcription',
    baseUrl: 'https://api.elevenlabs.io',
    icon: 'elevenlabs',
    source: 'elevenlabs-transcription.yaml',
    domain: 'transcription',
  },
  {
    id: 'deepgram-transcription',
    name: 'Deepgram Transcription',
    clientType: 'deepgram-transcription',
    baseUrl: 'https://api.deepgram.com',
    icon: 'deepgram',
    source: 'deepgram-transcription.yaml',
    domain: 'transcription',
  },
  {
    id: 'google-transcription',
    name: 'Google Transcription',
    clientType: 'google-transcription',
    baseUrl: 'https://generativelanguage.googleapis.com/v1beta',
    icon: 'google-color',
    source: 'google-transcription.yaml',
    domain: 'transcription',
  },
]

export function suggestProviderName(
  baseName: string,
  providers: readonly { name?: string }[],
): string {
  const trimmedBase = baseName.trim()
  if (!trimmedBase) return ''

  const existing = new Set(
    providers
      .map((provider) => provider.name?.trim())
      .filter((name): name is string => Boolean(name)),
  )

  if (!existing.has(trimmedBase)) return trimmedBase

  let index = 2
  while (existing.has(`${trimmedBase} ${index}`)) {
    index += 1
  }
  return `${trimmedBase} ${index}`
}
