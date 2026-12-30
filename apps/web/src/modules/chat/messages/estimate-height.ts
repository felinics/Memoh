import type { ChatMessage } from '@memohai/core/chat-engine'

export const DEFAULT_MESSAGE_ESTIMATE_PX = 96
export const USER_MESSAGE_MIN_PX = 46

// Base chrome below the user bubble: 8px flex gap - 4px action offset + 32px action row + 10.4px turn gap.
const USER_MESSAGE_BASE_CHROME_PX = 46.4
const USER_AFTER_REPLY_GAP_PX = 10
const USER_MESSAGE_BUBBLE_PAD_PX = 24
const USER_MESSAGE_LINE_PX = 23.68
const USER_DENSE_BASE_CHROME_PX = 40
const USER_DENSE_AFTER_REPLY_GAP_PX = 4
const USER_DENSE_BUBBLE_PAD_PX = 16
const USER_DENSE_LINE_PX = 22.5
const USER_MESSAGE_CHARS_PER_LINE = 46
const USER_IMAGE_ATTACHMENT_PX = 200
const USER_FILE_ATTACHMENT_ROW_PX = 68
const USER_ATTACHMENT_GAP_PX = 8
const ASSISTANT_MESSAGE_MAX_ESTIMATE_PX = 14_000
const ASSISTANT_BASE_CHROME_PX = 48
const ASSISTANT_REASONING_COLLAPSED_PX = 34
const ASSISTANT_TOOL_GROUP_PX = 38
const ASSISTANT_ATTACHMENTS_PX = 76
const ASSISTANT_CALLOUT_BLOCK_PX = 64
const SYSTEM_MESSAGE_ESTIMATE_PX = 48
const DEFAULT_MAX_SCOPES = 12

function estimateUserTextLines(text: string): number {
  if (!text) return 0
  const paragraphs = text.split(/\r?\n/)
  let totalLines = 0
  for (const paragraph of paragraphs) {
    totalLines += Math.max(1, Math.ceil(paragraph.length / USER_MESSAGE_CHARS_PER_LINE))
  }
  return totalLines
}

function estimateUserAttachmentsHeight(
  attachments: readonly { type?: string; mime?: string }[] | undefined,
): number {
  if (!attachments || attachments.length === 0) return 0
  let imageCount = 0
  let fileCount = 0
  for (const att of attachments) {
    if (att.type === 'image' || att.mime?.toLowerCase().startsWith('image/')) {
      imageCount += 1
    } else {
      fileCount += 1
    }
  }
  const fileRows = Math.ceil(fileCount / 2)
  let height = 0
  if (imageCount > 0) {
    height += imageCount * USER_IMAGE_ATTACHMENT_PX + (imageCount - 1) * USER_ATTACHMENT_GAP_PX
  }
  if (fileRows > 0) {
    if (height > 0) height += USER_ATTACHMENT_GAP_PX
    height += fileRows * USER_FILE_ATTACHMENT_ROW_PX + (fileRows - 1) * USER_ATTACHMENT_GAP_PX
  }
  return height
}

function estimateMarkdownHeight(content: string): number {
  if (!content) return 0
  let height = 0
  let inFence = false
  let fenceMarker = ''
  let inMermaid = false
  let pos = 0
  const len = content.length

  while (pos < len) {
    const nextNl = content.indexOf('\n', pos)
    const end = nextNl === -1 ? len : nextNl
    const trimmed = content.slice(pos, end).trim()
    pos = nextNl === -1 ? len : nextNl + 1

    if (inFence) {
      if (trimmed.startsWith(fenceMarker)) {
        inFence = false
        inMermaid = false
        fenceMarker = ''
        continue
      }
      if (!inMermaid) {
        height += 21
      }
      continue
    }

    if (trimmed.startsWith('```') || trimmed.startsWith('~~~')) {
      inFence = true
      fenceMarker = trimmed.startsWith('```') ? '```' : '~~~'
      const lang = trimmed.slice(3).trimStart().toLowerCase()
      if (lang.startsWith('mermaid')) {
        inMermaid = true
        height += 260
      } else {
        inMermaid = false
        height += 40
      }
      continue
    }

    if (trimmed.length === 0) {
      height += 10
      continue
    }

    if (trimmed.startsWith('|')) {
      const isSeparator =
        trimmed.startsWith('|-')
        || trimmed.startsWith('| -')
        || trimmed.startsWith('|:')
        || trimmed.startsWith('| :')
      height += isSeparator ? 16 : 38
      continue
    }

    if (trimmed.startsWith('#')) {
      height += 44
      continue
    }

    const wrappedLines = Math.max(1, Math.ceil(trimmed.length / 76))
    height += wrappedLines * 26 + 6
  }

  return height
}

export interface EstimateMessageHeightOptions {
  readonly afterReply?: boolean
  readonly dense?: boolean
}

export function estimateMessageHeight(
  message: ChatMessage,
  options?: EstimateMessageHeightOptions,
): number {
  const afterReply = options?.afterReply ?? false
  const dense = options?.dense ?? false
  if (message.role === 'user') {
    const lines = estimateUserTextLines(message.text)
    const baseChrome = dense ? USER_DENSE_BASE_CHROME_PX : USER_MESSAGE_BASE_CHROME_PX
    const afterReplyPad = afterReply
      ? (dense ? USER_DENSE_AFTER_REPLY_GAP_PX : USER_AFTER_REPLY_GAP_PX)
      : 0
    const bubblePad = dense ? USER_DENSE_BUBBLE_PAD_PX : USER_MESSAGE_BUBBLE_PAD_PX
    const linePx = dense ? USER_DENSE_LINE_PX : USER_MESSAGE_LINE_PX
    const textHeight = lines > 0 ? lines * linePx + bubblePad : 0
    const attachmentsHeight = estimateUserAttachmentsHeight(message.attachments)
    const betweenGap = textHeight > 0 && attachmentsHeight > 0 ? USER_ATTACHMENT_GAP_PX : 0
    return Math.max(
      USER_MESSAGE_MIN_PX,
      Math.round(baseChrome + afterReplyPad + textHeight + attachmentsHeight + betweenGap),
    )
  }
  if (message.role === 'system') {
    return SYSTEM_MESSAGE_ESTIMATE_PX
  }
  let blocksHeight = 0
  let visibleBlocks = 0
  let inToolGroup = false
  for (const block of message.messages) {
    if (block.type === 'tool') {
      if (!inToolGroup) {
        inToolGroup = true
        blocksHeight += ASSISTANT_TOOL_GROUP_PX
        visibleBlocks += 1
      }
      continue
    }
    inToolGroup = false
    if (block.type === 'text') {
      const content = typeof block.content === 'string' ? block.content : ''
      if (content.length > 0) {
        blocksHeight += estimateMarkdownHeight(content)
        visibleBlocks += 1
      }
    } else if (block.type === 'reasoning') {
      blocksHeight += ASSISTANT_REASONING_COLLAPSED_PX
      visibleBlocks += 1
    } else if (block.type === 'attachments') {
      if (Array.isArray(block.attachments) && block.attachments.length > 0) {
        blocksHeight += ASSISTANT_ATTACHMENTS_PX
        visibleBlocks += 1
      }
    } else if (block.type === 'error' || block.type === 'notice' || block.type === 'command') {
      blocksHeight += ASSISTANT_CALLOUT_BLOCK_PX
      visibleBlocks += 1
    }
  }
  const blockGaps = visibleBlocks > 1 ? (visibleBlocks - 1) * 14 : 0
  return Math.min(
    ASSISTANT_MESSAGE_MAX_ESTIMATE_PX,
    Math.max(
      DEFAULT_MESSAGE_ESTIMATE_PX,
      blocksHeight + blockGaps + ASSISTANT_BASE_CHROME_PX,
    ),
  )
}

/**
 * Wraps a TanStack Virtual `measureElement` callback with `0px` protection
 * and a bounded LRU map of scoped height caches so switching back to a recently
 * visited session preserves measured item heights without unbounded memory growth.
 */
export function createSafeVirtualMeasureElement(options: {
  estimateSize?: (index: number) => number
  getItemKey?: (el: Element) => string | number | null
  maxScopes?: number
}) {
  const defaultEstimateSize = options.estimateSize ?? (() => DEFAULT_MESSAGE_ESTIMATE_PX)
  const maxScopes = Math.max(1, options.maxScopes ?? DEFAULT_MAX_SCOPES)
  const scopeCaches = new Map<string, Map<string | number, number>>()

  function getScopeCache(scopeKey: string, touch = true): Map<string | number, number> {
    let cache = scopeCaches.get(scopeKey)
    if (cache) {
      if (touch) {
        scopeCaches.delete(scopeKey)
        scopeCaches.set(scopeKey, cache)
      }
      return cache
    }
    if (scopeCaches.size >= maxScopes) {
      const oldestKey = scopeCaches.keys().next().value
      if (oldestKey !== undefined) {
        scopeCaches.delete(oldestKey)
      }
    }
    cache = new Map()
    scopeCaches.set(scopeKey, cache)
    return cache
  }

  function measureElement(
    el: Element | null | undefined,
    index = 0,
    scopeKey = 'default',
    // Keep estimates tied to the active list without retaining its messages in the shared cache.
    estimateSize = defaultEstimateSize,
  ): number {
    if (!el) return estimateSize(index)
    const key = options.getItemKey?.(el)
      ?? el.getAttribute('data-index')
      ?? index
    const cache = getScopeCache(scopeKey)
    const height = el.getBoundingClientRect().height
    if (height > 0) {
      cache.set(key, height)
      return height
    }
    const cached = cache.get(key)
    if (cached !== undefined && cached > 0) {
      return cached
    }
    return estimateSize(index)
  }

  return {
    measureElement,
    getCachedHeight: (key: string | number, scopeKey = 'default') =>
      scopeCaches.get(scopeKey)?.get(key),
    touchScope: (scopeKey: string) => {
      getScopeCache(scopeKey, true)
    },
    clearCache: (scopeKey?: string) => {
      if (scopeKey !== undefined) {
        scopeCaches.delete(scopeKey)
      } else {
        scopeCaches.clear()
      }
    },
  }
}
