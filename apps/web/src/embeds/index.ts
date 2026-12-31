import { lazyPanel } from './lazy-panel'

export type { BrowserPreviewEmbedProps } from './browser/BrowserPreviewEmbed'
export type {
  FilePreviewEmbedProps,
  FilePreviewKind,
} from './file-preview/FilePreviewEmbed'

export const LazyBrowserPreviewEmbed = lazyPanel(() => import('./browser/BrowserPreviewEmbed'))

export const LazyFilePreviewEmbed = lazyPanel(() => import('./file-preview/FilePreviewEmbed'))
