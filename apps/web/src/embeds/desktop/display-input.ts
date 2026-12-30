export type DisplayInputPayload = Record<string, unknown>

export interface DisplayKeyInput {
  type: 'key'
  keysym: number
  down: boolean
}

export type DisplayKeyEventLike = Pick<
  KeyboardEvent,
  'key' | 'code' | 'ctrlKey' | 'metaKey' | 'altKey' | 'shiftKey' | 'repeat' | 'preventDefault'
>

export type DisplayLocalKeyEventLike = Pick<
  KeyboardEvent,
  'key' | 'code' | 'keyCode' | 'isComposing'
>

export const MAX_CLIPBOARD_BYTES = 48 * 1024
export const MAX_CLIPBOARD_MESSAGE_BYTES = 64 * 1024
export const FALLBACK_DISPLAY_WIDTH = 1280
export const FALLBACK_DISPLAY_HEIGHT = 960

const LATIN1_MAX_CODE_POINT = 0xff
const UNICODE_KEYSYM_PREFIX = 0x01000000
const IME_PROCESS_KEY_CODE = 229
const COMPOSITION_SETTLE_MS = 50

// X11 modifier and special-key values (X11/keysymdef.h).
export const KEYSYM_SHIFT = 0xffe1
export const KEYSYM_CONTROL = 0xffe3
export const KEYSYM_ALT = 0xffe9
export const KEYSYM_META = 0xffeb

const MODIFIERS = new Set([KEYSYM_SHIFT, KEYSYM_CONTROL, KEYSYM_ALT, KEYSYM_META])

const KEYSYMS: Record<string, number> = {
  Backspace: 0xff08,
  Tab: 0xff09,
  Enter: 0xff0d,
  Escape: 0xff1b,
  Delete: 0xffff,
  Home: 0xff50,
  ArrowLeft: 0xff51,
  ArrowUp: 0xff52,
  ArrowRight: 0xff53,
  ArrowDown: 0xff54,
  PageUp: 0xff55,
  PageDown: 0xff56,
  End: 0xff57,
  Insert: 0xff63,
  Shift: KEYSYM_SHIFT,
  Control: KEYSYM_CONTROL,
  Alt: KEYSYM_ALT,
  Meta: KEYSYM_META,
}

const REPEATING_EDITS = new Set([
  'Backspace',
  'Delete',
  'Home',
  'End',
  'ArrowLeft',
  'ArrowRight',
  'ArrowUp',
  'ArrowDown',
  'PageUp',
  'PageDown',
])

export function isMacPlatform(): boolean {
  if (typeof navigator === 'undefined') return false
  const nav = navigator as Navigator & { userAgentData?: { platform?: string } }
  const platform = nav.userAgentData?.platform || navigator.platform || navigator.userAgent || ''
  return /mac|iphone|ipad|ipod/i.test(platform)
}

export function pointerButtonBit(button: number): number {
  switch (button) {
    case 0:
      return 1
    case 1:
      return 2
    case 2:
      return 4
    default:
      return 0
  }
}

export function resolveVideoPoint(
  video: HTMLVideoElement | null,
  clientX: number,
  clientY: number,
): { x: number; y: number } | null {
  if (!video) return null
  const rect = video.getBoundingClientRect()
  if (rect.width <= 0 || rect.height <= 0) return null
  const sourceWidth = video.videoWidth || FALLBACK_DISPLAY_WIDTH
  const sourceHeight = video.videoHeight || FALLBACK_DISPLAY_HEIGHT
  const scale = Math.min(rect.width / sourceWidth, rect.height / sourceHeight)
  if (scale <= 0) return null
  const width = sourceWidth * scale
  const height = sourceHeight * scale
  const offsetX = (rect.width - width) / 2
  const offsetY = (rect.height - height) / 2
  const x = (clientX - rect.left - offsetX) / scale
  const y = (clientY - rect.top - offsetY) / scale
  if (x < 0 || y < 0 || x > sourceWidth || y > sourceHeight) {
    return null
  }
  return {
    x: Math.max(0, Math.min(sourceWidth - 1, Math.round(x))),
    y: Math.max(0, Math.min(sourceHeight - 1, Math.round(y))),
  }
}

function keysymForKey(key: string): number | undefined {
  const characters = [...key]
  if (characters.length === 1) {
    const code = key.codePointAt(0)!
    return code <= LATIN1_MAX_CODE_POINT ? code : UNICODE_KEYSYM_PREFIX | code
  }
  if (/^F([1-9]|1[0-2])$/.test(key)) return 0xffbe + Number(key.slice(1)) - 1
  return KEYSYMS[key]
}

// Release held input when the display loses focus, reconnects, or handles a paste.
export function createDisplayInput(send: (input: DisplayInputPayload) => void) {
  let suppressPointer = false
  let pointerMask = 0
  let pointer: DisplayInputPayload | null = null
  const keys = new Set<number>()

  function forward(input: DisplayInputPayload) {
    if (input.type === 'key') {
      if (input.down) keys.add(input.keysym as number)
      else keys.delete(input.keysym as number)
    }
    if (input.type === 'pointer') pointer = input
    send(input)
  }

  function release() {
    for (const keysym of keys) send({ type: 'key', keysym, down: false })
    keys.clear()
    if (pointer) send({ ...pointer, button_mask: 0 })
    pointer = null
  }

  function cancel() {
    suppressPointer = pointerMask !== 0
    release()
  }

  function input(value: DisplayInputPayload) {
    if (value.type === 'pointer') pointerMask = value.button_mask as number
    if (value.type === 'pointer' && suppressPointer) {
      if (value.button_mask !== 0) return
      suppressPointer = false
    }
    forward(value)
  }

  return { input, cancel }
}

export function createDisplayKeyboard(options: {
  mac: boolean
  active: () => boolean
  send: (event: DisplayKeyInput) => void
  copy?: () => void
  pasteShortcut: (shift: boolean) => void
}) {
  const held = new Set<number>()
  const heldCodes = new Map<string, number>()
  const physical = new Set<number>()
  let needsReset = true

  function setKey(keysym: number, down: boolean) {
    if (held.has(keysym) === down) return
    if (down) held.add(keysym)
    else held.delete(keysym)
    options.send({ type: 'key', keysym, down })
  }

  function tap(keysym: number) {
    setKey(keysym, false)
    setKey(keysym, true)
    setKey(keysym, false)
  }

  function wordEdit(event: DisplayKeyEventLike) {
    return (
      options.mac
      && event.altKey
      && !event.metaKey
      && !event.ctrlKey
      && ['Backspace', 'Delete'].includes(event.key)
    )
  }

  function syncModifiers(event: DisplayKeyEventLike) {
    if (needsReset) {
      for (const keysym of [...MODIFIERS, KEYSYMS.Backspace!, KEYSYMS.Delete!]) {
        options.send({ type: 'key', keysym, down: false })
      }
      needsReset = false
    }
    const entries = [
      [KEYSYM_SHIFT, event.shiftKey],
      [KEYSYM_CONTROL, event.ctrlKey],
      [KEYSYM_ALT, event.altKey],
      [KEYSYM_META, !options.mac && event.metaKey],
    ] as const
    for (const [key, down] of entries) {
      if (down) physical.add(key)
      else physical.delete(key)
      if (key === KEYSYM_ALT && options.mac && event.key === 'Alt' && down) continue
      setKey(key, key === KEYSYM_ALT && wordEdit(event) ? false : down)
    }
  }

  function releaseCharacters() {
    for (const key of [...held]) {
      if (!MODIFIERS.has(key)) setKey(key, false)
    }
    for (const [code, keysym] of heldCodes) {
      if (!MODIFIERS.has(keysym)) heldCodes.delete(code)
    }
  }

  function command(event: DisplayKeyEventLike, keysym: number) {
    const key = event.key.toLowerCase()
    if (key === 'c' || key === 'x') {
      if (event.repeat) return
      options.copy?.()
    }
    if (event.key === 'Backspace' || event.key === 'Delete') {
      setKey(KEYSYM_SHIFT, true)
      tap(event.key === 'Backspace' ? KEYSYMS.Home! : KEYSYMS.End!)
      setKey(KEYSYM_SHIFT, false)
      tap(keysym)
      setKey(KEYSYM_SHIFT, event.shiftKey)
      return
    }
    if (event.key === 'ArrowLeft' || event.key === 'ArrowRight') {
      tap(event.key === 'ArrowLeft' ? KEYSYMS.Home! : KEYSYMS.End!)
      return
    }
    setKey(KEYSYM_CONTROL, true)
    tap(
      event.key === 'ArrowUp'
        ? KEYSYMS.Home!
        : event.key === 'ArrowDown'
          ? KEYSYMS.End!
          : keysym,
    )
    setKey(KEYSYM_CONTROL, false)
  }

  function keydown(event: DisplayKeyEventLike) {
    if (!options.active() || event.key === 'CapsLock') return
    syncModifiers(event)
    const key = event.key.toLowerCase()
    const pasteModifier = options.mac
      ? event.metaKey && !event.ctrlKey
      : event.ctrlKey && !event.metaKey
    if (pasteModifier && !event.altKey && key === 'v') {
      options.pasteShortcut(event.shiftKey)
      return
    }
    event.preventDefault()
    const keysym = keysymForKey(event.key)
    if (keysym === undefined || MODIFIERS.has(keysym)) {
      if (options.mac && event.key === 'Meta') releaseCharacters()
      return
    }
    if (options.mac && event.metaKey && !event.ctrlKey && !event.altKey) {
      command(event, keysym)
      return
    }
    if (wordEdit(event)) {
      setKey(KEYSYM_CONTROL, true)
      tap(keysym)
      setKey(KEYSYM_CONTROL, false)
      return
    }
    if (REPEATING_EDITS.has(event.key)) {
      tap(keysym)
      return
    }
    if (event.repeat) return
    if (event.ctrlKey && !event.altKey && ['c', 'x'].includes(key) && (!options.mac || event.shiftKey)) {
      options.copy?.()
    }
    setKey(keysym, true)
    if (event.code) heldCodes.set(event.code, keysym)
  }

  function keyup(event: DisplayKeyEventLike) {
    if (!options.active() || event.key === 'CapsLock') return
    syncModifiers(event)
    if (options.mac && event.key === 'Meta') releaseCharacters()
    const keysym = event.code
      ? heldCodes.get(event.code) ?? keysymForKey(event.key)
      : keysymForKey(event.key)
    if (event.code) heldCodes.delete(event.code)
    if (keysym !== undefined) setKey(keysym, false)
  }

  function restoreModifiers() {
    if (!options.active()) return
    for (const keysym of physical) options.send({ type: 'key', keysym, down: true })
  }

  function reset() {
    held.clear()
    heldCodes.clear()
    physical.clear()
    needsReset = true
  }

  function release() {
    for (const key of [...held].reverse()) setKey(key, false)
    heldCodes.clear()
    physical.clear()
    needsReset = true
  }

  function text(value: string) {
    if (!options.active()) return
    release()
    for (const character of value) {
      const code = character.codePointAt(0)!
      const keysym =
        character === '\n'
          ? KEYSYMS.Enter
          : character === '\t'
            ? KEYSYMS.Tab
            : code >= 0x20 && code !== 0x7f
              ? keysymForKey(character)
              : undefined
      if (keysym !== undefined) tap(keysym)
    }
  }

  return { keydown, keyup, restoreModifiers, release, reset, text }
}

// Hidden textarea owns local IME preedit; only committed text crosses RFB/DataChannel.
export function createDisplayTextInput(options: {
  active: () => boolean
  release: () => void
  text: (value: string) => void
}) {
  let composing = false
  let lastCommit: string | null = null
  let canceled = false
  let commits: string[] = []
  let settleTimer: ReturnType<typeof setTimeout> | undefined
  const localKeys = new Set<string>()

  function settle() {
    clearTimeout(settleTimer)
    settleTimer = undefined
    canceled = false
    const pending = commits
    commits = []
    if (options.active()) {
      for (const value of pending) options.text(value)
    }
  }

  function queueCommit(value: string) {
    commits.push(value)
    if (settleTimer !== undefined) return
    settleTimer = setTimeout(settle, COMPOSITION_SETTLE_MS)
  }

  function keydown(event: DisplayLocalKeyEventLike) {
    const local =
      composing
      || event.isComposing
      || event.keyCode === IME_PROCESS_KEY_CODE
      || ['Process', 'Dead'].includes(event.key)
    if (!local) {
      settle()
      lastCommit = null
    }
    if (local) localKeys.add(event.code || event.key)
    return local
  }

  function keyup(event: DisplayLocalKeyEventLike) {
    const local = localKeys.delete(event.code || event.key)
    return local || composing || event.isComposing || event.keyCode === IME_PROCESS_KEY_CODE
  }

  function start() {
    composing = options.active()
    lastCommit = null
    if (composing) options.release()
  }

  function end(value: string) {
    const commit = composing && options.active()
    composing = false
    localKeys.clear()
    lastCommit = value
    if (commit && value) queueCommit(value)
  }

  function input(value: string, isComposing: boolean) {
    if (composing || isComposing) return false
    const duplicate = lastCommit === value
    lastCommit = null
    if (!canceled && options.active() && value && !duplicate) {
      queueCommit(value)
    }
    return true
  }

  function cancel() {
    if (composing || commits.length > 0) canceled = true
    composing = false
    commits = []
    clearTimeout(settleTimer)
    settleTimer = canceled ? setTimeout(settle, COMPOSITION_SETTLE_MS) : undefined
    lastCommit = null
    localKeys.clear()
  }

  return { keydown, keyup, start, end, input, cancel }
}

export function encodeClipboardPaste(text: string, shift = false): string | null {
  if (text.includes('\0') || new TextEncoder().encode(text).length > MAX_CLIPBOARD_BYTES) {
    return null
  }
  const message = JSON.stringify({ type: 'clipboard', text, ...(shift ? { shift: true } : {}) })
  return new TextEncoder().encode(message).length <= MAX_CLIPBOARD_MESSAGE_BYTES ? message : null
}

export function decodeClipboardMessage(data: unknown): Record<string, unknown> | null {
  if (
    typeof data !== 'string'
    || new TextEncoder().encode(data).length > MAX_CLIPBOARD_MESSAGE_BYTES
  ) {
    return null
  }
  try {
    const value: unknown = JSON.parse(data)
    if (!value || typeof value !== 'object') return null
    const message = value as Record<string, unknown>
    if (
      message.type === 'clipboard'
      && typeof message.text === 'string'
      && !message.text.includes('\0')
      && new TextEncoder().encode(message.text).length <= MAX_CLIPBOARD_BYTES
    ) {
      return message
    }
    if (message.type === 'clipboard_error' && typeof message.code === 'string') {
      return message
    }
  } catch {
    // Ignore malformed clipboard messages without affecting the video connection.
  }
  return null
}
