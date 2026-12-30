import { lazyPanel } from './lazy-panel'

export type {
  TerminalConnectionStatus,
  TerminalEmbedProps,
} from './terminal/TerminalEmbed'
export type {
  DesktopConnectionStatus,
  DesktopEmbedProps,
} from './desktop/DesktopEmbed'
export type { BrowserPreviewEmbedProps } from './browser/BrowserPreviewEmbed'
export type {
  FilePreviewEmbedProps,
  FilePreviewKind,
} from './file-preview/FilePreviewEmbed'

export const LazyTerminalEmbed = lazyPanel(() => import('./terminal/TerminalEmbed'))

export const LazyDesktopEmbed = lazyPanel(() => import('./desktop/DesktopEmbed'))

export const LazyBrowserPreviewEmbed = lazyPanel(() => import('./browser/BrowserPreviewEmbed'))

export const LazyFilePreviewEmbed = lazyPanel(() => import('./file-preview/FilePreviewEmbed'))
