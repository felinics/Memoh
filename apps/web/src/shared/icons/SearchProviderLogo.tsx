import {
  Bing,
  BingColor,
  Bocha,
  Brave,
  Cloudflare,
  DeepseekColor,
  Duckduckgo,
  Exa,
  ExaColor,
  Google,
  GoogleColor,
  Jina,
  MemohColor,
  Searxng,
  Serper,
  Sogou,
  Tavily,
  TavilyColor,
  Yandex,
} from '@memohai/icon'
import { cn } from '@memohai/ui'
import { Globe } from 'lucide-react'
import type { BrandIconComponent } from './provider-icon-map'

const SEARCH_PROVIDER_ICONS: Readonly<Record<string, BrandIconComponent>> = {
  memoh: MemohColor,
  brave: Brave,
  bing: BingColor,
  'bing-mono': Bing,
  google: GoogleColor,
  'google-mono': Google,
  yandex: Yandex,
  tavily: TavilyColor,
  'tavily-mono': Tavily,
  jina: Jina,
  exa: ExaColor,
  'exa-mono': Exa,
  cloudflare: Cloudflare,
  cloudflare_markdown: Cloudflare,
  bocha: Bocha,
  duckduckgo: Duckduckgo,
  searxng: Searxng,
  sogou: Sogou,
  serper: Serper,
  deepseek: DeepseekColor,
}

export type SearchProviderLogoSize = 'xs' | 'sm' | 'md' | 'lg'

const CONTAINER_SIZE_CLASS: Record<SearchProviderLogoSize, string> = {
  xs: 'size-5',
  sm: 'size-7',
  md: 'size-8',
  lg: 'size-10',
}

const ICON_SIZE_MAP: Record<SearchProviderLogoSize, string> = {
  xs: '0.625em',
  sm: '1em',
  md: '1.25em',
  lg: '1.5em',
}

const FALLBACK_ICON_CLASS: Record<SearchProviderLogoSize, string> = {
  xs: 'size-2.5',
  sm: 'size-3.5',
  md: 'size-4',
  lg: 'size-5',
}

export interface SearchProviderLogoProps {
  readonly provider: string
  readonly size?: SearchProviderLogoSize
  readonly className?: string
}

export function SearchProviderLogo({
  provider,
  size = 'sm',
  className,
}: SearchProviderLogoProps) {
  const IconComponent = SEARCH_PROVIDER_ICONS[provider.trim().toLowerCase()]

  return (
    <span
      aria-hidden="true"
      className={cn(
        'inline-flex shrink-0 items-center justify-center rounded-full bg-avatar-bg text-ink-2',
        CONTAINER_SIZE_CLASS[size],
        className,
      )}
    >
      {IconComponent ? (
        <IconComponent size={ICON_SIZE_MAP[size]} aria-hidden="true" />
      ) : (
        <Globe className={FALLBACK_ICON_CLASS[size]} aria-hidden="true" />
      )}
    </span>
  )
}
