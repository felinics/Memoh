/**
 * Icon manifest: list of SVG filenames (without .svg extension) in the icons/ directory.
 * The generate script reads each file and produces a React 19 TSX component.
 *
 * To add a new icon: place the .svg file in icons/ and add the filename here.
 */

function withVariants(name: string, variants: string[]): string[] {
  return [name, ...variants.map(v => `${name}-${v}`)]
}

// ---------------------------------------------------------------------------
// LLM Providers
// ---------------------------------------------------------------------------

const llmProviders: string[] = [
  ...withVariants('acp', []),
  ...withVariants('memoh', ['color']),
  ...withVariants('openai', []),
  ...withVariants('opencode-go', []),
  ...withVariants('anthropic', []),
  ...withVariants('google', ['color', 'brand-color']),
  ...withVariants('deepseek', ['color']),
  ...withVariants('deepgram', []),
  ...withVariants('elevenlabs', []),
  ...withVariants('groq', []),
  ...withVariants('huggingface', ['color']),
  ...withVariants('lmstudio', []),
  ...withVariants('minimax', ['color']),
  ...withVariants('mistral', ['color']),
  ...withVariants('moonshot', []),
  ...withVariants('ollama', []),
  ...withVariants('openrouter', []),
  ...withVariants('qwen', ['color']),
  ...withVariants('xai', []),
  ...withVariants('claude', ['color']),
  ...withVariants('claude-code', ['color']),
  ...withVariants('codex', ['color']),
  ...withVariants('gemini', ['color']),
  ...withVariants('meta', ['color']),
  ...withVariants('cohere', ['color']),
  ...withVariants('azure', ['color']),
  ...withVariants('cerebras', ['color']),
  ...withVariants('nvidia', ['color']),
  ...withVariants('fireworks', ['color']),
  ...withVariants('perplexity', ['color']),
  ...withVariants('together', ['color']),
  ...withVariants('bedrock', ['color']),
  ...withVariants('vertexai', ['color']),
  ...withVariants('baichuan', ['color']),
  ...withVariants('zhipu', ['color']),
  ...withVariants('yi', ['color']),
  ...withVariants('stepfun', ['color']),
  ...withVariants('kimi', ['color']),
  ...withVariants('doubao', ['color']),
  ...withVariants('spark', ['color']),
  ...withVariants('hunyuan', ['color']),
  ...withVariants('bailian', ['color']),
  ...withVariants('siliconcloud', ['color']),
  ...withVariants('volcengine', ['color']),
  ...withVariants('modelark', ['color']),
  ...withVariants('newapi', ['color']),
  ...withVariants('github-copilot', []),
]

// ---------------------------------------------------------------------------
// Search Providers
// ---------------------------------------------------------------------------

const searchProviders: string[] = [
  ...withVariants('bing', ['color']),
  ...withVariants('yandex', []),
  ...withVariants('tavily', ['color']),
  ...withVariants('jina', []),
  ...withVariants('exa', ['color']),
  ...withVariants('cloudflare', []),
  ...withVariants('microsoft', ['color']),
  'brave',
  'bocha',
  'duckduckgo',
  'searxng',
  'sogou',
  'serper',
]

// ---------------------------------------------------------------------------
// Channel Platforms
// ---------------------------------------------------------------------------

const channelPlatforms: string[] = [
  'qq',
  'discord',
  'slack',
  'feishu',
  'wechat',
  'wechatoa',
  'wecom',
  'matrix',
  'dingtalk',
  'line',
]

// ---------------------------------------------------------------------------
// Payment Providers
// ---------------------------------------------------------------------------

const paymentProviders: string[] = [
  ...withVariants('alipay', ['color']),
  'visa-color',
  'mastercard-color',
  'amex-color',
  'unionpay-color',
  'jcb-color',
  'discover-color',
  'diners-color',
  'apple-pay',
  'google-pay',
]

// ---------------------------------------------------------------------------
// Social Platforms
// ---------------------------------------------------------------------------

const socialPlatforms: string[] = [
  // x: Simple Icons "x" (https://simpleicons.org), CC0-1.0
  'x',
  'misskey',
]

// ---------------------------------------------------------------------------
// Export
// ---------------------------------------------------------------------------

export const manifest: string[] = [
  ...llmProviders,
  ...searchProviders,
  ...channelPlatforms,
  ...paymentProviders,
  ...socialPlatforms,
]
