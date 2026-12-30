import type { ToolCallBlock } from '@memohai/core/chat-engine'
import type { Messages } from '@/infra/i18n'
import {
  classifyToolKind,
  countUnifiedDiffLines,
  type CanonicalToolKind,
  type DiffCounts,
} from './normalize'

export type ToolBucket = 'file' | 'exec' | 'search' | 'web' | 'agent' | 'comms' | 'schedule' | 'media' | 'other'

export type ToolLabelResolver = (m: Messages) => string

export interface ToolCallMeta {
  label: ToolLabelResolver
  target: string
  bucket: ToolBucket
  isEdit?: boolean
  hideAction?: boolean
  diffCounts?: DiffCounts
}

export interface ToolGroupSummary {
  totalCount: number
  editCount: number
  buckets: Partial<Record<ToolBucket, number>>
}

export const EXCLUDED_TOOL_GROUP_NAMES: ReadonlySet<string> = new Set([
  'tool_describe',
  'get_generative_ui_guide',
])

const IMAGE_READ_EXT = /\.(?:png|jpe?g|gif|webp|bmp|avif)$/i
const PDF_READ_EXT = /\.pdf$/i
const WEB_FETCH_FORMATS = new Set(['markdown', 'json', 'xml', 'text'])
const GUI_KEY_ACTIONS = new Set(['press', 'key', 'keydown', 'keyup'])
const SCROLL_DIRECTIONS = new Set(['up', 'down', 'left', 'right'])
const KNOWN_TOOL_ACRONYMS = new Set(['mcp', 'api', 'url', 'http', 'https', 'json', 'sql', 'pdf', 'html', 'acp', 'ui', 'id'])

const BROWSER_OBSERVE_LABELS: Record<string, ToolLabelResolver> = {
  snapshot: (m) => m.chat_tools_browserObserve_snapshot(),
  get_content: (m) => m.chat_tools_browserObserve_get_content(),
  screenshot_annotate: (m) => m.chat_tools_browserObserve_screenshot_annotate(),
  screenshot: (m) => m.chat_tools_browserObserve_screenshot(),
  get_html: (m) => m.chat_tools_browserObserve_get_html(),
  evaluate: (m) => m.chat_tools_browserObserve_evaluate(),
  get_url: (m) => m.chat_tools_browserObserve_get_url(),
  get_title: (m) => m.chat_tools_browserObserve_get_title(),
  pdf: (m) => m.chat_tools_browserObserve_pdf(),
  tab_list: (m) => m.chat_tools_browserObserve_tab_list(),
}

const BROWSER_ACTION_LABELS: Record<string, ToolLabelResolver> = {
  navigate: (m) => m.chat_tools_browserAction_navigate(),
  click: (m) => m.chat_tools_browserAction_click(),
  double_click: (m) => m.chat_tools_browserAction_double_click(),
  dblclick: (m) => m.chat_tools_browserAction_double_click(),
  focus: (m) => m.chat_tools_browserAction_focus(),
  type: (m) => m.chat_tools_browserAction_type(),
  keyboard_type: (m) => m.chat_tools_browserAction_type(),
  fill: (m) => m.chat_tools_browserAction_fill(),
  keyboard_inserttext: (m) => m.chat_tools_browserAction_fill(),
  press: (m) => m.chat_tools_browserAction_press(),
  hover: (m) => m.chat_tools_browserAction_hover(),
  select: (m) => m.chat_tools_browserAction_select(),
  check: (m) => m.chat_tools_browserAction_check(),
  uncheck: (m) => m.chat_tools_browserAction_uncheck(),
  scroll: (m) => m.chat_tools_browserAction_scroll(),
  scroll_into_view: (m) => m.chat_tools_browserAction_scroll_into_view(),
  scrollintoview: (m) => m.chat_tools_browserAction_scroll_into_view(),
  scroll_up: (m) => m.chat_tools_browserAction_scroll_up(),
  scroll_down: (m) => m.chat_tools_browserAction_scroll_down(),
  scroll_left: (m) => m.chat_tools_browserAction_scroll_left(),
  scroll_right: (m) => m.chat_tools_browserAction_scroll_right(),
  keydown: (m) => m.chat_tools_browserAction_keydown(),
  keyup: (m) => m.chat_tools_browserAction_keyup(),
  drag: (m) => m.chat_tools_browserAction_drag(),
  upload: (m) => m.chat_tools_browserAction_upload(),
  wait: (m) => m.chat_tools_browserAction_wait(),
  go_back: (m) => m.chat_tools_browserAction_go_back(),
  go_forward: (m) => m.chat_tools_browserAction_go_forward(),
  reload: (m) => m.chat_tools_browserAction_reload(),
  tab_new: (m) => m.chat_tools_browserAction_tab_new(),
  tab_select: (m) => m.chat_tools_browserAction_tab_select(),
  tab_close: (m) => m.chat_tools_browserAction_tab_close(),
}

const COMPUTER_ACTION_LABELS: Record<string, ToolLabelResolver> = {
  click: (m) => m.chat_tools_computerAction_click(),
  double_click: (m) => m.chat_tools_computerAction_double_click(),
  dblclick: (m) => m.chat_tools_computerAction_double_click(),
  right_click: (m) => m.chat_tools_computerAction_click_right(),
  click_right: (m) => m.chat_tools_computerAction_click_right(),
  middle_click: (m) => m.chat_tools_computerAction_click_middle(),
  click_middle: (m) => m.chat_tools_computerAction_click_middle(),
  type: (m) => m.chat_tools_computerAction_type(),
  fill: (m) => m.chat_tools_computerAction_fill(),
  key: (m) => m.chat_tools_computerAction_key(),
  press: (m) => m.chat_tools_computerAction_key(),
  scroll: (m) => m.chat_tools_computerAction_scroll(),
  scroll_up: (m) => m.chat_tools_computerAction_scroll_up(),
  scroll_down: (m) => m.chat_tools_computerAction_scroll_down(),
  scroll_left: (m) => m.chat_tools_computerAction_scroll_left(),
  scroll_right: (m) => m.chat_tools_computerAction_scroll_right(),
  drag: (m) => m.chat_tools_computerAction_drag(),
  wait: (m) => m.chat_tools_computerAction_wait(),
  mouse_move: (m) => m.chat_tools_computerAction_mouse_move(),
  move: (m) => m.chat_tools_computerAction_mouse_move(),
  pointer: (m) => m.chat_tools_computerAction_pointer(),
}

const REMOTE_SESSION_LABELS: Record<string, ToolLabelResolver> = {
  create: (m) => m.chat_tools_remoteSession_create(),
  close: (m) => m.chat_tools_remoteSession_close(),
  status: (m) => m.chat_tools_remoteSession_status(),
}

const MCP_MANAGE_LABELS: Record<string, ToolLabelResolver> = {
  list: (m) => m.chat_tools_mcp_manage_list(),
  get: (m) => m.chat_tools_mcp_manage_get(),
  create: (m) => m.chat_tools_mcp_manage_create(),
  update: (m) => m.chat_tools_mcp_manage_update(),
  delete: (m) => m.chat_tools_mcp_manage_delete(),
  probe: (m) => m.chat_tools_mcp_manage_probe(),
  authorize: (m) => m.chat_tools_mcp_manage_authorize(),
}

const APP_MANAGE_LABELS: Record<string, ToolLabelResolver> = {
  install: (m) => m.chat_tools_app_manage_install(),
  update: (m) => m.chat_tools_app_manage_update(),
  resume: (m) => m.chat_tools_app_manage_resume(),
  uninstall: (m) => m.chat_tools_app_manage_uninstall(),
  authorize: (m) => m.chat_tools_app_manage_authorize(),
}

function readInputObject(block: ToolCallBlock): Record<string, unknown> | null {
  const input = block.input
  if (!input || typeof input !== 'object' || Array.isArray(input)) return null
  return input as Record<string, unknown>
}

function readResultObject(block: ToolCallBlock): Record<string, unknown> | null {
  const result = block.result
  if (!result || typeof result !== 'object' || Array.isArray(result)) return null
  const root = result as Record<string, unknown>
  const sc = root.structuredContent
  if (sc && typeof sc === 'object' && !Array.isArray(sc)) {
    return sc as Record<string, unknown>
  }
  return root
}

function readInputString(block: ToolCallBlock, ...keys: string[]): string {
  const rec = readInputObject(block)
  if (!rec) return ''
  for (const key of keys) {
    const val = rec[key]
    if (typeof val === 'string' && val.trim()) return val.trim()
  }
  return ''
}

function readInputBool(block: ToolCallBlock, ...keys: string[]): boolean {
  const rec = readInputObject(block)
  if (!rec) return false
  return keys.some((key) => rec[key] === true)
}

function readInputNumber(block: ToolCallBlock, ...keys: string[]): number | undefined {
  const rec = readInputObject(block)
  if (!rec) return undefined
  for (const key of keys) {
    const val = rec[key]
    if (typeof val === 'number' && Number.isFinite(val)) return val
  }
  return undefined
}

function readSendText(block: ToolCallBlock): string {
  const rec = readInputObject(block)
  if (!rec) return ''
  if (typeof rec.text === 'string' && rec.text.trim()) return rec.text.trim()
  if (rec.message && typeof rec.message === 'object' && !Array.isArray(rec.message)) {
    const structured = (rec.message as Record<string, unknown>).text
    if (typeof structured === 'string' && structured.trim()) return structured.trim()
  }
  if (typeof rec.message === 'string' && rec.message.trim()) return rec.message.trim()
  return ''
}

function readFirstQuestion(block: ToolCallBlock): { text: string; kind: string } {
  const uiFirst = block.userInput?.questions?.[0]
  const rec = readInputObject(block)
  const rawQuestions = Array.isArray(rec?.questions) ? rec.questions : []
  const inputFirst = rawQuestions[0] && typeof rawQuestions[0] === 'object' && !Array.isArray(rawQuestions[0])
    ? (rawQuestions[0] as Record<string, unknown>)
    : null
  const text = (typeof uiFirst?.text === 'string' && uiFirst.text.trim())
    || (typeof inputFirst?.text === 'string' && inputFirst.text.trim())
    || readInputString(block, 'question', 'title')
  const kind = (typeof uiFirst?.kind === 'string' && uiFirst.kind.trim())
    || (typeof inputFirst?.kind === 'string' && inputFirst.kind.trim())
    || ''
  return { text, kind }
}

function extractPatchFilePaths(block: ToolCallBlock): string[] {
  const res = readResultObject(block)
  const fromArray = (value: unknown): string[] => {
    if (!Array.isArray(value)) return []
    const out: string[] = []
    for (const item of value) {
      if (item && typeof item === 'object' && !Array.isArray(item)) {
        const path = (item as Record<string, unknown>).path ?? (item as Record<string, unknown>).file
        if (typeof path === 'string' && path.trim()) out.push(path.trim())
      }
    }
    return out
  }
  const fromChanges = fromArray(res?.changes)
  if (fromChanges.length > 0) return fromChanges
  const fromFiles = fromArray(res?.files)
  if (fromFiles.length > 0) return fromFiles

  const buckets: string[] = []
  for (const key of ['added', 'modified', 'deleted'] as const) {
    const arr = res?.[key]
    if (!Array.isArray(arr)) continue
    for (const item of arr) {
      if (typeof item === 'string' && item.trim()) buckets.push(item.trim())
    }
  }
  if (buckets.length > 0) return buckets

  const patch = readInputString(block, 'patch')
  if (!patch) return []
  const out: string[] = []
  for (const rawLine of patch.split('\n')) {
    const line = rawLine.trim()
    for (const prefix of ['*** Add File: ', '*** Update File: ', '*** Delete File: ']) {
      if (line.startsWith(prefix)) {
        const path = line.slice(prefix.length).trim()
        if (path) out.push(path)
      }
    }
  }
  return out
}

function countPatchInputLines(patch: string): DiffCounts | undefined {
  if (!patch) return undefined
  let added = 0
  let removed = 0
  for (const line of patch.split('\n')) {
    if (line.startsWith('+++') || line.startsWith('---') || line.startsWith('***')) continue
    if (line.startsWith('+')) added += 1
    else if (line.startsWith('-')) removed += 1
  }
  return added > 0 || removed > 0 ? { added, removed } : undefined
}

function shortTarget(fullTarget: string, { isPath = false } = {}): string {
  if (!fullTarget) return ''
  const firstLine = fullTarget.split('\n', 1)[0]?.trim() ?? ''
  if (!firstLine) return ''
  if (firstLine.length <= 56) return firstLine
  if (isPath && !/\s/.test(firstLine) && !/^https?:\/\//i.test(firstLine)) {
    const parts = firstLine.split('/')
    if (parts.length > 2) {
      return `…/${parts.slice(-2).join('/')}`
    }
  }
  return `${firstLine.slice(0, 53)}…`
}

function formatFallbackToolLabel(rawName: string): string {
  const words = rawName
    .replace(/([a-z0-9])([A-Z])/g, '$1 $2')
    .replace(/[_-]+/g, ' ')
    .trim()
    .split(/\s+/)
    .filter(Boolean)
  if (words.length === 0) return ''
  return words
    .map((word, idx) => {
      const lower = word.toLowerCase()
      if (KNOWN_TOOL_ACRONYMS.has(lower)) return lower.toUpperCase()
      if (idx === 0) return lower[0]!.toUpperCase() + lower.slice(1)
      return lower
    })
    .join(' ')
}

function browserObserveLabel(observe: string): ToolLabelResolver {
  return BROWSER_OBSERVE_LABELS[observe]
    ?? ((m) => (observe ? m.chat_tools_browser_observe({ action: observe }) : m.chat_tabs_browser()))
}

function browserActionLabel(action: string, block: ToolCallBlock): ToolLabelResolver {
  const direction = action === 'scroll' ? readInputString(block, 'direction').toLowerCase() : ''
  const resolved = SCROLL_DIRECTIONS.has(direction) ? `scroll_${direction}` : action
  return BROWSER_ACTION_LABELS[resolved]
    ?? ((m) => (action ? m.chat_tools_browser_action({ action }) : m.chat_tabs_browser()))
}

function computerObserveLabel(observe: string): ToolLabelResolver {
  if (observe === 'snapshot') return (m) => m.chat_tools_computerObserve_snapshot()
  if (observe === 'screenshot') return (m) => m.chat_tools_computerObserve_screenshot()
  return (m) => m.chat_tools_computer_observe({ action: observe }).trim()
}

function computerActionLabel(action: string, block: ToolCallBlock): ToolLabelResolver {
  let resolved = action
  if (action === 'scroll') {
    const direction = readInputString(block, 'direction').toLowerCase()
    if (SCROLL_DIRECTIONS.has(direction)) resolved = `scroll_${direction}`
  } else if (action === 'click') {
    const button = readInputString(block, 'button').toLowerCase()
    if (button === 'right' || button === 'middle') resolved = `click_${button}`
  }
  return COMPUTER_ACTION_LABELS[resolved]
    ?? ((m) => m.chat_tools_computer_action({ action }).trim())
}

function remoteSessionLabel(action: string): ToolLabelResolver {
  return REMOTE_SESSION_LABELS[action]
    ?? ((m) => m.chat_tools_browser_remote_session({ action }).trim())
}

function browserLabelForBlock(block: ToolCallBlock, forceObserve = false): ToolLabelResolver {
  const observe = readInputString(block, 'observe').toLowerCase()
  if (forceObserve || observe) return browserObserveLabel(observe)
  return browserActionLabel(readInputString(block, 'action').toLowerCase(), block)
}

function computerLabelForBlock(block: ToolCallBlock, forceObserve = false): ToolLabelResolver {
  const observe = readInputString(block, 'observe').toLowerCase()
  if (forceObserve || observe) return computerObserveLabel(observe)
  return computerActionLabel(readInputString(block, 'action').toLowerCase(), block)
}

function makeMeta(
  label: ToolLabelResolver,
  rawTarget: string,
  bucket: ToolBucket,
  options?: {
    target?: string
    isPath?: boolean
    isEdit?: boolean
    hideAction?: boolean
    diffCounts?: DiffCounts
  },
): ToolCallMeta {
  return {
    label,
    target: options?.target ?? shortTarget(rawTarget, { isPath: options?.isPath }),
    bucket,
    ...(options?.isEdit ? { isEdit: true } : {}),
    ...(options?.hideAction ? { hideAction: true } : {}),
    ...(options?.diffCounts ? { diffCounts: options.diffCounts } : {}),
  }
}

function namedToolMeta(block: ToolCallBlock, name: string): ToolCallMeta | null {
  switch (name) {
    case 'tool_describe': {
      const rec = readInputObject(block)
      const names = Array.isArray(rec?.names)
        ? rec.names.filter((item): item is string => typeof item === 'string' && item.trim().length > 0)
        : []
      const query = readInputString(block, 'query')
      const target = [names.join(', '), query ? `"${query}"` : ''].filter(Boolean).join(', ')
      return makeMeta((m) => m.chat_tools_tool_describe(), target, 'other')
    }
    case 'tool_call': {
      const inner = readInputString(block, 'name', 'tool_name')
      return makeMeta(
        (m) => (inner ? formatFallbackToolLabel(inner) : m.chat_tools_generic()),
        '',
        'other',
        { target: '' },
      )
    }
    case 'get_generative_ui_guide':
      return makeMeta((m) => m.chat_tools_get_generative_ui_guide(), '', 'other')
    case 'use_skill':
      return makeMeta((m) => m.chat_tools_use_skill(), readInputString(block, 'skillName', 'skill_name', 'name'), 'other')
    case 'list_skills':
      return makeMeta((m) => m.chat_tools_list_skills(), '', 'other')
    case 'read': {
      const path = readInputString(block, 'path', 'file_path')
      const lineOffset = readInputNumber(block, 'line_offset', 'lineOffset') ?? 0
      const nLines = readInputNumber(block, 'n_lines', 'nLines') ?? 0
      let label: ToolLabelResolver
      if (IMAGE_READ_EXT.test(path)) {
        label = (m) => m.chat_tools_read_image()
      } else if (PDF_READ_EXT.test(path)) {
        label = (m) => m.chat_tools_read_document()
      } else if (lineOffset > 1 || nLines > 0) {
        const from = lineOffset > 0 ? lineOffset : 1
        label = nLines > 0
          ? (m) => m.chat_tools_read_range({ from, to: from + nLines - 1 })
          : (m) => m.chat_tools_read_from({ from })
      } else {
        label = (m) => m.chat_tools_read()
      }
      return makeMeta(label, path, 'file', { isPath: true })
    }
    case 'list':
      return makeMeta((m) => m.chat_tools_list(), readInputString(block, 'path', 'file_path'), 'file', { isPath: true })
    case 'create_memory':
      return makeMeta((m) => m.chat_tools_create_memory(), readInputString(block, 'topic', 'memory'), 'other')
    case 'update_memory':
      return makeMeta((m) => m.chat_tools_update_memory(), readInputString(block, 'memory', 'id'), 'other')
    case 'delete_memory':
      return makeMeta((m) => m.chat_tools_delete_memory(), readInputString(block, 'id'), 'other')
    case 'list_schedule':
      return makeMeta((m) => m.chat_tools_list_schedule(), '', 'search')
    case 'get_schedule':
      return makeMeta((m) => m.chat_tools_get_schedule(), readInputString(block, 'id', 'name'), 'search')
    case 'create_schedule':
      return makeMeta((m) => m.chat_tools_create_schedule(), readInputString(block, 'name', 'pattern'), 'schedule')
    case 'update_schedule': {
      const rec = readInputObject(block)
      const label: ToolLabelResolver = rec?.enabled === true
        ? (m) => m.chat_tools_update_schedule_enable()
        : rec?.enabled === false
          ? (m) => m.chat_tools_update_schedule_disable()
          : rec?.update_execution === true || rec?.updateExecution === true
            ? (m) => m.chat_tools_update_schedule_execution()
            : (m) => m.chat_tools_update_schedule()
      return makeMeta(label, readInputString(block, 'name', 'id', 'pattern'), 'schedule')
    }
    case 'delete_schedule':
      return makeMeta((m) => m.chat_tools_delete_schedule(), readInputString(block, 'id', 'name'), 'schedule')
    case 'list_execution_locations':
      return makeMeta((m) => m.chat_tools_list_execution_locations(), '', 'other')
    case 'list_background':
      return makeMeta((m) => m.chat_tools_list_background(), '', 'exec')
    case 'get_background_status':
      return makeMeta((m) => m.chat_tools_get_background_status(), readInputString(block, 'task_id', 'taskId'), 'exec')
    case 'kill_background':
      return makeMeta((m) => m.chat_tools_kill_background(), readInputString(block, 'task_id', 'taskId'), 'exec')
    case 'bg_status':
      return makeMeta((m) => m.chat_tools_bg_status(), readInputString(block, 'action') || 'list', 'exec')
    case 'wait': {
      const duration = readInputNumber(block, 'duration')
      const target = duration ? `${duration}s` : ''
      return makeMeta((m) => m.chat_tools_wait(), target, 'other', { target })
    }
    case 'wait_until':
      return makeMeta((m) => m.chat_tools_wait_until(), readInputString(block, 'task_id', 'taskId'), 'other')
    case 'ask_user': {
      const { text, kind } = readFirstQuestion(block)
      const isChoice = kind === 'single_select' || kind === 'multi_select'
      const hideTarget = block.userInput?.status === 'pending'
      return makeMeta(
        isChoice ? (m) => m.chat_tools_ask_user_choice() : (m) => m.chat_tools_ask_user(),
        '',
        'comms',
        { target: hideTarget ? '' : shortTarget(text) },
      )
    }
    case 'send': {
      const rec = readInputObject(block)
      const replyTo = readInputString(block, 'reply_to', 'replyTo')
      const hasAttachments = Array.isArray(rec?.attachments) && rec.attachments.length > 0
      const label: ToolLabelResolver = replyTo
        ? (m) => m.chat_tools_send_reply()
        : hasAttachments
          ? (m) => m.chat_tools_send_attachments()
          : (m) => m.chat_tools_send()
      return makeMeta(label, readInputString(block, 'target') || readSendText(block), 'comms')
    }
    case 'browser_action': {
      const action = readInputString(block, 'action').toLowerCase()
      const keyTarget = GUI_KEY_ACTIONS.has(action) ? readInputString(block, 'key') : ''
      return makeMeta(
        browserLabelForBlock(block),
        keyTarget || readInputString(block, 'url', 'ref', 'selector'),
        'web',
      )
    }
    case 'browser_observe':
      return makeMeta(browserLabelForBlock(block, true), readInputString(block, 'ref', 'selector'), 'web')
    case 'computer_observe':
      return makeMeta(computerLabelForBlock(block, true), '', 'other')
    case 'computer_action': {
      const action = readInputString(block, 'action').toLowerCase()
      const keyTarget = GUI_KEY_ACTIONS.has(action) ? readInputString(block, 'key') : ''
      const x = readInputNumber(block, 'x')
      const y = readInputNumber(block, 'y')
      const coords = x !== undefined && y !== undefined ? `${x}, ${y}` : ''
      return makeMeta(
        computerLabelForBlock(block),
        keyTarget || readInputString(block, 'ref') || coords || readInputString(block, 'text'),
        'other',
      )
    }
    case 'browser_remote_session':
      return makeMeta(
        remoteSessionLabel(readInputString(block, 'action').toLowerCase()),
        readInputString(block, 'session_id', 'cdp_url'),
        'other',
      )
    case 'react': {
      const remove = readInputBool(block, 'remove')
      return makeMeta(
        remove ? (m) => m.chat_tools_react_remove() : (m) => m.chat_tools_react(),
        remove ? readInputString(block, 'message_id') : readInputString(block, 'emoji'),
        'comms',
      )
    }
    case 'speak':
      return makeMeta((m) => m.chat_tools_speak(), readInputString(block, 'text'), 'media')
    case 'notify_user':
      return makeMeta((m) => m.chat_tools_notify_user(), '', 'comms')
    case 'list_sessions': {
      const type = readInputString(block, 'type').toLowerCase()
      const label: ToolLabelResolver = type === 'chat'
        ? (m) => m.chat_tools_list_sessions_chat()
        : type === 'schedule'
          ? (m) => m.chat_tools_list_sessions_schedule()
          : (m) => m.chat_tools_list_sessions()
      return makeMeta(label, readInputString(block, 'platform'), 'search')
    }
    case 'get_messages': {
      const messageId = readInputString(block, 'message_id', 'messageId')
      return makeMeta(
        messageId ? (m) => m.chat_tools_get_messages_one() : (m) => m.chat_tools_get_messages(),
        messageId || readInputString(block, 'session_id', 'sessionId'),
        'search',
      )
    }
    case 'search_messages': {
      const keyword = readInputString(block, 'keyword', 'query')
      const role = readInputString(block, 'role').toLowerCase()
      const label: ToolLabelResolver = role === 'user'
        ? (m) => m.chat_tools_search_messages_user()
        : role === 'assistant'
          ? (m) => m.chat_tools_search_messages_assistant()
          : (m) => m.chat_tools_search_messages()
      return makeMeta(label, keyword, 'search', { target: keyword ? `"${shortTarget(keyword)}"` : '' })
    }
    case 'list_models':
      return makeMeta((m) => m.chat_tools_list_models(), '', 'other')
    case 'list_workdirs':
      return makeMeta((m) => m.chat_tools_list_workdirs(), '', 'file')
    case 'list_acp_agents': {
      const agentId = readInputString(block, 'agent_id', 'agentId')
      return makeMeta(
        agentId ? (m) => m.chat_tools_list_acp_agents_one() : (m) => m.chat_tools_list_acp_agents(),
        agentId,
        'agent',
      )
    }
    case 'mcp_manage': {
      const action = readInputString(block, 'action').toLowerCase()
      const target = action === 'create' ? readInputString(block, 'name') : readInputString(block, 'connection_id')
      return makeMeta(MCP_MANAGE_LABELS[action] ?? ((m) => m.chat_tools_mcp_manage()), target, 'other')
    }
    case 'app_search': {
      const action = readInputString(block, 'action').toLowerCase()
      if (action === 'categories') {
        return makeMeta((m) => m.chat_tools_app_search_categories(), readInputString(block, 'registry'), 'search')
      }
      if (action === 'get') {
        return makeMeta((m) => m.chat_tools_app_search_get(), readInputString(block, 'app_id'), 'search')
      }
      const q = readInputString(block, 'q', 'query')
      const fallback = readInputString(block, 'category', 'registry')
      return makeMeta((m) => m.chat_tools_app_search(), q || fallback, 'search', {
        target: q ? `"${shortTarget(q)}"` : shortTarget(fallback),
      })
    }
    case 'app_manage': {
      const action = readInputString(block, 'action').toLowerCase()
      if (action === 'list') {
        const label: ToolLabelResolver = readInputBool(block, 'check_updates')
          ? (m) => m.chat_tools_app_manage_check_updates()
          : readInputBool(block, 'refresh')
            ? (m) => m.chat_tools_app_manage_refresh()
            : (m) => m.chat_tools_app_manage_list()
        return makeMeta(label, '', 'other')
      }
      const installationId = readInputString(block, 'installation_id')
      const target = action === 'install'
        ? readInputString(block, 'app_id')
        : action === 'authorize'
          ? readInputString(block, 'connector_type') || installationId
          : installationId
      return makeMeta(APP_MANAGE_LABELS[action] ?? ((m) => m.chat_tools_app_manage()), target, 'other')
    }
    case 'generate_video':
      return makeMeta((m) => m.chat_tools_generate_video(), readInputString(block, 'prompt'), 'media')
    case 'transcribe_audio':
      return makeMeta(
        (m) => m.chat_tools_transcribe_audio(),
        readInputString(block, 'path', 'audio_path', 'file_path', 'url', 'audio_url'),
        'media',
        { isPath: true },
      )
    case 'spawn_agent': {
      const task = readInputString(block, 'task')
      const fork = readInputBool(block, 'fork')
      const bg = readInputBool(block, 'run_in_background', 'runInBackground', 'background')
      const label: ToolLabelResolver = fork
        ? (bg ? (m) => m.chat_tools_spawn_agent_fork_background() : (m) => m.chat_tools_spawn_agent_fork())
        : (bg ? (m) => m.chat_tools_spawn_agent_background() : (m) => m.chat_tools_spawn_agent())
      return makeMeta(label, task, 'agent', { target: readInputString(block, 'id', 'agent_id') || shortTarget(task) })
    }
    case 'send_message': {
      const bg = readInputBool(block, 'run_in_background', 'runInBackground', 'background')
      return makeMeta(
        bg ? (m) => m.chat_tools_send_message_background() : (m) => m.chat_tools_send_message(),
        readInputString(block, 'id', 'agent_id', 'target'),
        'agent',
      )
    }
    case 'list_agents':
      return makeMeta((m) => m.chat_tools_list_agents(), '', 'agent')
    case 'permission':
      return makeMeta((m) => m.chat_tools_permission(), readInputString(block, 'title', 'request'), 'other')
    default:
      return null
  }
}

function metaForKind(kind: CanonicalToolKind, block: ToolCallBlock, rawName: string): ToolCallMeta {
  const diffRaw = typeof (block as unknown as Record<string, unknown>).diff === 'string'
    ? ((block as unknown as Record<string, unknown>).diff as string)
    : undefined

  switch (kind) {
    case 'edit':
      return makeMeta((m) => m.chat_tools_edit(), readInputString(block, 'path', 'file_path'), 'file', {
        isPath: true,
        isEdit: true,
        diffCounts: countUnifiedDiffLines(diffRaw),
      })
    case 'write':
      return makeMeta((m) => m.chat_tools_write(), readInputString(block, 'path', 'file_path'), 'file', {
        isPath: true,
        isEdit: true,
        diffCounts: countUnifiedDiffLines(diffRaw),
      })
    case 'apply_patch': {
      const files = extractPatchFilePaths(block)
      const target = files.length === 1
        ? shortTarget(files[0]!, { isPath: true })
        : files.length > 1
          ? `${files.length} files`
          : ''
      return makeMeta((m) => m.chat_tools_apply_patch(), '', 'file', {
        target,
        isEdit: true,
        diffCounts: countUnifiedDiffLines(diffRaw) ?? countPatchInputLines(readInputString(block, 'patch')),
      })
    }
    case 'exec': {
      const cmd = readInputString(block, 'command')
      const description = readInputString(block, 'description')
      const background = readInputBool(block, 'run_in_background', 'runInBackground')
      const res = readResultObject(block)
      const leftRunning = res?.status === 'running_in_background' || res?.left_running === true
      const label: ToolLabelResolver = leftRunning
        ? (m) => m.chat_tools_exec_left_running()
        : background
          ? (m) => m.chat_tools_exec_background()
          : (m) => m.chat_tools_exec()
      return makeMeta(label, description || cmd, 'exec', {
        hideAction: Boolean(description && !leftRunning && !background),
      })
    }
    case 'output':
      return makeMeta((m) => m.chat_tools_read(), readInputString(block, 'path', 'file_path', 'pattern'), 'file', {
        isPath: true,
      })
    case 'memory': {
      const query = readInputString(block, 'query')
      return makeMeta((m) => m.chat_tools_search_memory(), query, 'search', {
        target: query ? `"${shortTarget(query)}"` : '',
      })
    }
    case 'contacts':
      return makeMeta((m) => m.chat_tools_get_contacts(), readInputString(block, 'platform', 'query'), 'comms')
    case 'schedule':
      return makeMeta((m) => m.chat_tools_list_schedule(), readInputString(block, 'name', 'id', 'pattern'), 'schedule')
    case 'web-search': {
      const query = readInputString(block, 'query')
      return makeMeta((m) => m.chat_tools_web_search(), query, 'web', {
        target: query ? `"${shortTarget(query)}"` : '',
      })
    }
    case 'spawn':
      return makeMeta((m) => m.chat_tools_spawn_agent(), readInputString(block, 'agent_id', 'task'), 'agent')
    case 'browser':
      return makeMeta(browserLabelForBlock(block), readInputString(block, 'url', 'selector'), 'web')
    case 'computer': {
      const x = readInputNumber(block, 'x')
      const y = readInputNumber(block, 'y')
      const coords = x !== undefined && y !== undefined ? `${x}, ${y}` : ''
      return makeMeta(computerLabelForBlock(block), readInputString(block, 'key', 'text', 'ref') || coords, 'other')
    }
    case 'remote-session':
      return makeMeta(
        remoteSessionLabel(readInputString(block, 'action').toLowerCase()),
        readInputString(block, 'session_id', 'cdp_url'),
        'other',
      )
    case 'web-fetch': {
      const format = readInputString(block, 'format').toLowerCase()
      const namedFormat = format && format !== 'auto' && WEB_FETCH_FORMATS.has(format)
      const label: ToolLabelResolver = namedFormat
        ? (m) => m.chat_tools_web_fetch_as({ format: format.toUpperCase() })
        : (m) => m.chat_tools_web_fetch()
      return makeMeta(label, readInputString(block, 'url'), 'web')
    }
    case 'send':
      return makeMeta((m) => m.chat_tools_send(), readInputString(block, 'target', 'message'), 'comms')
    case 'image':
      return makeMeta((m) => m.chat_tools_generate_image(), readInputString(block, 'prompt'), 'media')
    default:
      return makeMeta(
        () => formatFallbackToolLabel(rawName),
        readInputString(block, 'skillName', 'skill_name', 'name', 'path', 'file_path', 'url', 'query', 'command', 'id'),
        'other',
      )
  }
}

export function getToolCallMeta(block: ToolCallBlock): ToolCallMeta {
  const rawName = typeof block.toolName === 'string' ? block.toolName : ''
  const normalizedName = rawName.trim().toLowerCase()
  return namedToolMeta(block, normalizedName) ?? metaForKind(classifyToolKind(rawName), block, rawName)
}

export function summarizeToolCalls(blocks: readonly ToolCallBlock[]): ToolGroupSummary {
  const buckets: Partial<Record<ToolBucket, number>> = {}
  let totalCount = 0
  let editCount = 0

  for (const block of blocks) {
    const normalizedName = (typeof block.toolName === 'string' ? block.toolName : '').trim().toLowerCase()
    if (EXCLUDED_TOOL_GROUP_NAMES.has(normalizedName)) continue
    totalCount += 1
    const info = getToolCallMeta(block)
    buckets[info.bucket] = (buckets[info.bucket] ?? 0) + 1
    if (info.isEdit) editCount += 1
  }

  return { totalCount, editCount, buckets }
}
