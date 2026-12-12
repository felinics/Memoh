import type enUS from './locales/en-US.json';

export type Locale = 'zh-CN' | 'en-US' | 'ja-JP';

export interface LocaleDescriptor {
  readonly code: Locale;
  readonly label: string;
  readonly shortLabel: string;
}

export type PortalMessages = typeof enUS;
