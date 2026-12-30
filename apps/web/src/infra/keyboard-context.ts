import {
  appKeyboardCommands,
  comboFromBinding,
  detectPlatform,
  formatKeyCombo,
  keyboardBindings,
  keyCombosEqual,
  parseKeyCombo,
  RESERVED_APP_MENU_COMBOS,
  RESERVED_BROWSER_COMBOS,
  resolveKeyboardBinding,
  TEXT_EDITING_COMBOS,
  toElectronAccelerator,
  type AppKeyboardCommand,
  type KeyboardBinding,
  type KeyboardPlatform,
  type KeyboardScope,
  type ParsedKeyCombo,
} from '@memohai/core/commands'
import type { HostBridge } from '@memohai/core/host'
import { getBrowserHost } from './browser-host'
import { safeLocalGet, safeLocalSet } from './tab-storage'

export const KEYBOARD_SHORTCUTS_STORAGE_KEY = 'keyboard-shortcuts-overrides'
export const OPEN_SEARCH_COMBO: ParsedKeyCombo = { key: 'k', mod: true, alt: false, shift: false }

export const TEXT_INPUT_OWNER = [
  'input',
  'textarea',
  'select',
  '[contenteditable]:not([contenteditable="false"])',
  '[role="textbox"]',
  '[role="combobox"]',
  '[role="listbox"]',
  '[role="menu"]',
  '[role="tree"]',
  '[role="grid"]',
  '[role="slider"]',
  '[role="spinbutton"]',
  '.monaco-editor',
  '.cm-editor',
  '.xterm',
  'canvas[data-novnc]',
  '[data-vnc-canvas]',
].join(', ')

export function isKeyboardElementVisible(element: HTMLElement, root: Document = document): boolean {
  if (element.closest('[aria-hidden="true"]')) return false
  if (root.defaultView?.getComputedStyle(element).visibility === 'hidden') return false
  for (let ancestor: HTMLElement | null = element; ancestor; ancestor = ancestor.parentElement) {
    if (ancestor.hidden || root.defaultView?.getComputedStyle(ancestor).display === 'none') return false
  }
  return true
}

export function focusIsInTextInput(root: Document = document): boolean {
  const active = root.activeElement
  if (!active || typeof (active as Element).closest !== 'function') return false
  return Boolean(active.closest(TEXT_INPUT_OWNER))
}

export function isImeComposingEvent(event: {
  isComposing?: boolean
  keyCode?: number
  key?: string
}): boolean {
  return Boolean(event.isComposing || event.keyCode === 229 || event.key === 'Process')
}

export function isAltGraphEvent(event: {
  getModifierState?: (keyArg: string) => boolean
}): boolean {
  return Boolean(typeof event.getModifierState === 'function' && event.getModifierState('AltGraph'))
}

export function activeKeyboardDialog(root: Document = document): HTMLElement | undefined {
  return [...root.querySelectorAll<HTMLElement>('[role="dialog"], [role="alertdialog"]')]
    .filter(
      (element) =>
        element.dataset.state !== 'closed'
        && !element.hasAttribute('data-closed')
        && !element.hasAttribute('data-ending-style')
        && isKeyboardElementVisible(element, root),
    )
    .at(-1)
}

export function selectActiveKeyboardBindings<T extends { scope: string }>(
  bindings: T[],
  root: Document = document,
): T[] {
  const mediaActive = activeKeyboardDialog(root)?.dataset.keyboardScope === 'mediaLightbox'
  if (!mediaActive) return bindings.filter((binding) => binding.scope !== 'mediaLightbox')
  return [
    ...bindings.filter((binding) => binding.scope === 'mediaLightbox'),
    ...bindings.filter((binding) => binding.scope !== 'mediaLightbox'),
  ]
}

export function canDispatchKeyboardCommand(
  command: AppKeyboardCommand,
  route: { name?: unknown; path: string; hash?: string },
  root: Document = document,
  hasWorkspace = true,
): boolean {
  const chatRoute = route.name === 'home' || route.name === 'bot' || route.path === '/' || route.path.startsWith('/@')
  const normalizedHash = (route.hash ?? '').replace(/^#/, '')
  const settingsOverlay =
    normalizedHash === 'settings'
    || normalizedHash.startsWith('settings/')
    || normalizedHash.startsWith('settings?')
  const closesWindow = command === appKeyboardCommands.closeCurrentWorkspaceTab && !hasWorkspace
  if (!chatRoute && !settingsOverlay && !closesWindow) return false

  const dialog = activeKeyboardDialog(root)
  const mediaCommand = keyboardBindings.find((binding) => binding.command === command)?.scope === 'mediaLightbox'
  if (dialog) {
    if (dialog.dataset.keyboardScope === 'settingsOverlay') {
      return command === appKeyboardCommands.openSettings
    }
    return mediaCommand && dialog.dataset.keyboardScope === 'mediaLightbox'
  }
  if (closesWindow || mediaCommand) return true
  if (settingsOverlay) return command === appKeyboardCommands.openSettings
  return chatRoute || command === appKeyboardCommands.openSettings
}

export type ConflictKind =
  | 'none'
  | 'same-scope'
  | 'cross-scope'
  | 'reserved'
  | 'editing'
  | 'invalid'
  | 'no-modifier'
  | 'typing'

export interface ConflictResult {
  kind: ConflictKind
  collidesWith?: AppKeyboardCommand
}

interface AppliedBinding {
  binding: KeyboardBinding
  overridden: boolean
  ignored?: ConflictResult
  shadowedBy?: AppKeyboardCommand
}

function isReservedBrowserCombo(combo: ParsedKeyCombo): boolean {
  return combo.mod && !combo.alt && !combo.shift && RESERVED_BROWSER_COMBOS.has(combo.key.toLowerCase())
}

function canRunTogether(a: KeyboardScope, b: KeyboardScope): boolean {
  return a === b || (a !== 'mediaLightbox' && b !== 'mediaLightbox')
}

function loadStoredOverrides(): Record<string, string> {
  const raw = safeLocalGet(KEYBOARD_SHORTCUTS_STORAGE_KEY)
  if (!raw) return {}
  try {
    const parsed = JSON.parse(raw)
    if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
      const out: Record<string, string> = {}
      for (const [k, v] of Object.entries(parsed as Record<string, unknown>)) {
        if (typeof v === 'string') out[k] = v
      }
      return out
    }
  } catch {
    return {}
  }
  return {}
}

function saveStoredOverrides(overrides: Record<string, string>): void {
  safeLocalSet(KEYBOARD_SHORTCUTS_STORAGE_KEY, JSON.stringify(overrides))
}

export interface KeyboardShortcutsControllerOptions {
  platform?: KeyboardPlatform
  initialOverrides?: Record<string, string>
  persist?: (overrides: Record<string, string>) => void
  host?: Pick<HostBridge, 'shortcuts'>
}

export interface KeyboardShortcutsController {
  readonly platform: KeyboardPlatform
  getOverrides(): Readonly<Record<string, string>>
  getAllBindings(): KeyboardBinding[]
  getEffectiveBindings(): KeyboardBinding[]
  getIgnoredOverrides(): Partial<Record<AppKeyboardCommand, ConflictResult>>
  getShadowedDefaults(): Partial<Record<AppKeyboardCommand, AppKeyboardCommand>>
  getEffectiveCombo(command: AppKeyboardCommand): ParsedKeyCombo | null
  isOverridden(command: AppKeyboardCommand): boolean
  detectConflict(command: AppKeyboardCommand, combo: ParsedKeyCombo): ConflictResult
  detectConflictFromString(command: AppKeyboardCommand, combo: string): ConflictResult
  setBinding(command: AppKeyboardCommand, combo: string): ConflictResult
  resetBinding(command: AppKeyboardCommand): void
  resetAll(): void
  syncMenuAccelerators(): Promise<void>
  subscribe(listener: () => void): () => void
}

const defaultShortcutControllers = new Set<() => void>()

function broadcastDefaultShortcutOverrides(source?: () => void): void {
  for (const sync of defaultShortcutControllers) {
    if (sync !== source) sync()
  }
}

export function createKeyboardShortcutsController(
  options: KeyboardShortcutsControllerOptions = {},
): KeyboardShortcutsController {
  const platform = options.platform ?? detectPlatform()
  const appMenuCombos = RESERVED_APP_MENU_COMBOS[platform]
    .map((combo) => parseKeyCombo(combo))
    .filter((combo): combo is ParsedKeyCombo => combo !== null)
  const textEditingCombos = TEXT_EDITING_COMBOS[platform]
    .map((combo) => parseKeyCombo(combo))
    .filter((combo): combo is ParsedKeyCombo => combo !== null)

  const usesDefaultPersistence = !options.persist && !options.initialOverrides
  let overrides: Record<string, string> = options.initialOverrides
    ? { ...options.initialOverrides }
    : loadStoredOverrides()
  const persist = options.persist ?? saveStoredOverrides
  const getHost = () => options.host ?? getBrowserHost()
  const listeners = new Set<() => void>()

  function notify(): void {
    for (const listener of listeners) {
      listener()
    }
  }

  const syncFromStorage = () => {
    overrides = loadStoredOverrides()
    notify()
  }
  if (usesDefaultPersistence) {
    defaultShortcutControllers.add(syncFromStorage)
  }

  function unsafeCombo(scope: KeyboardScope, combo: ParsedKeyCombo): ConflictKind | null {
    if (isReservedBrowserCombo(combo) || appMenuCombos.some((reserved) => keyCombosEqual(reserved, combo))) {
      return 'reserved'
    }
    if (textEditingCombos.some((editing) => keyCombosEqual(editing, combo))) {
      return 'editing'
    }
    if (platform === 'mac' && combo.alt && !combo.mod && (combo.key.length === 1 || combo.key === 'Dead')) {
      return 'typing'
    }
    if (scope !== 'mediaLightbox' && !combo.mod && !combo.alt) {
      return 'no-modifier'
    }
    return null
  }

  function applyOverride(binding: KeyboardBinding, override: string | undefined): AppliedBinding {
    if (!override) return { binding, overridden: false }
    // Both clients serialize a literal "+" as "Plus". An empty part
    // in a stored chord is damage, not a reason to suppress the default.
    const parsed = override.split('+').every(part => part.trim()) ? parseKeyCombo(override) : null
    if (!parsed) return { binding, overridden: false, ignored: { kind: 'invalid' } }
    if (keyCombosEqual(parsed, comboFromBinding(binding))) return { binding, overridden: true }
    const unsafe = unsafeCombo(binding.scope, parsed)
    if (unsafe) return { binding, overridden: false, ignored: { kind: unsafe } }
    return {
      overridden: true,
      binding: {
        ...binding,
        key: parsed.key,
        mod: parsed.mod || undefined,
        alt: parsed.alt || undefined,
        shift: parsed.shift || undefined,
        browser: 'intercept',
      },
    }
  }

  function computeApplied(): AppliedBinding[] {
    const defaults = keyboardBindings.map((binding) => {
      const resolved = resolveKeyboardBinding(binding, platform)
      // Earlier command catalogs default Settings to Mod+K. Normalize
      // before resolving conflicts so a custom Mod+K cannot hide Mod+,.
      if (binding.command === appKeyboardCommands.openSettings
        && keyCombosEqual(comboFromBinding(resolved), OPEN_SEARCH_COMBO)) {
        return { ...resolved, key: ',' }
      }
      return resolved
    })
    const results = defaults.map((binding) => applyOverride(binding, overrides[binding.command]))
    const collides = (a: KeyboardBinding, b: KeyboardBinding) =>
      a.command !== b.command
      && canRunTogether(a.scope, b.scope)
      && keyCombosEqual(comboFromBinding(a), comboFromBinding(b))

    results.forEach((entry, index) => {
      if (!entry.overridden) return
      const earlier = results.slice(0, index).find((other) => other.overridden && collides(entry.binding, other.binding))
      if (earlier) {
        results[index] = {
          binding: defaults[index]!,
          overridden: false,
          ignored: { kind: 'same-scope', collidesWith: earlier.binding.command },
        }
      }
    })

    for (const entry of results) {
      if (!entry.overridden) {
        entry.shadowedBy = results.find((other) => other.overridden && collides(entry.binding, other.binding))?.binding.command
      }
    }

    return results
  }

  function computeOrdered(): AppliedBinding[] {
    return [...computeApplied()].sort((a, b) => {
      const rank = (entry: AppliedBinding): [number, number, number] => [
        entry.binding.scope === 'mediaLightbox' ? 0 : 1,
        entry.overridden ? 0 : 1,
        entry.binding.scope === 'global' ? 1 : 0,
      ]
      const x = rank(a)
      const y = rank(b)
      return x[0] - y[0] || x[1] - y[1] || x[2] - y[2]
    })
  }

  function getEffectiveBindings(): KeyboardBinding[] {
    return computeOrdered()
      .filter(({ shadowedBy }) => !shadowedBy)
      .map(({ binding }) => binding)
  }

  function detectConflict(command: AppKeyboardCommand, combo: ParsedKeyCombo): ConflictResult {
    const ownBinding = keyboardBindings.find((b) => b.command === command)
    if (!ownBinding) return { kind: 'none' }
    const unsafe = unsafeCombo(ownBinding.scope, combo)
    if (unsafe) return { kind: unsafe }

    let crossScopeMatch: AppKeyboardCommand | undefined
    for (const binding of getEffectiveBindings()) {
      if (binding.command === command) continue
      if (!keyCombosEqual(comboFromBinding(binding), combo)) continue
      if (
        binding.scope === ownBinding.scope
        || (binding.scope !== 'mediaLightbox' && ownBinding.scope !== 'mediaLightbox')
      ) {
        return { kind: 'same-scope', collidesWith: binding.command }
      }
      crossScopeMatch = crossScopeMatch ?? binding.command
    }

    if (crossScopeMatch) return { kind: 'cross-scope', collidesWith: crossScopeMatch }
    return { kind: 'none' }
  }

  async function syncMenuAccelerators(): Promise<void> {
    const accelerators: Record<string, string> = {}
    for (const binding of getEffectiveBindings()) {
      if (binding.desktop === 'menu') {
        accelerators[binding.command] = toElectronAccelerator(binding)
      }
    }
    await getHost().shortcuts.setMenuAccelerators?.(accelerators)
  }

  return {
    platform,
    getOverrides: () => ({ ...overrides }),
    getAllBindings: () => computeApplied().map(({ binding }) => binding),
    getEffectiveBindings,
    getIgnoredOverrides: () =>
      Object.fromEntries(
        computeApplied()
          .filter(({ ignored }) => ignored)
          .map(({ binding, ignored }) => [binding.command, ignored!]),
      ) as Partial<Record<AppKeyboardCommand, ConflictResult>>,
    getShadowedDefaults: () =>
      Object.fromEntries(
        computeApplied()
          .filter(({ shadowedBy }) => shadowedBy)
          .map(({ binding, shadowedBy }) => [binding.command, shadowedBy!]),
      ) as Partial<Record<AppKeyboardCommand, AppKeyboardCommand>>,
    getEffectiveCombo: (command) => {
      const binding = getEffectiveBindings().find((b) => b.command === command)
      return binding ? comboFromBinding(binding) : null
    },
    isOverridden: (command) => Object.prototype.hasOwnProperty.call(overrides, command),
    detectConflict,
    detectConflictFromString: (command, combo) => {
      const parsed = parseKeyCombo(combo)
      if (!parsed) return { kind: 'invalid' }
      return detectConflict(command, parsed)
    },
    setBinding: (command, combo) => {
      const parsed = parseKeyCombo(combo)
      if (!parsed) return { kind: 'invalid' }
      const conflict = detectConflict(command, parsed)
      if (conflict.kind !== 'none' && conflict.kind !== 'cross-scope') return conflict
      overrides = { ...overrides, [command]: formatKeyCombo(parsed) }
      persist(overrides)
      notify()
      if (usesDefaultPersistence) broadcastDefaultShortcutOverrides(syncFromStorage)
      void syncMenuAccelerators()
      return conflict
    },
    resetBinding: (command) => {
      if (!Object.prototype.hasOwnProperty.call(overrides, command)) return
      const next = { ...overrides }
      delete next[command]
      overrides = next
      persist(overrides)
      notify()
      if (usesDefaultPersistence) broadcastDefaultShortcutOverrides(syncFromStorage)
      void syncMenuAccelerators()
    },
    resetAll: () => {
      overrides = {}
      persist(overrides)
      notify()
      if (usesDefaultPersistence) broadcastDefaultShortcutOverrides(syncFromStorage)
      void syncMenuAccelerators()
    },
    syncMenuAccelerators,
    subscribe: (listener) => {
      listeners.add(listener)
      return () => {
        listeners.delete(listener)
      }
    },
  }
}

let sharedKeyboardShortcutsController: KeyboardShortcutsController | null = null

export function getSharedKeyboardShortcutsController(): KeyboardShortcutsController {
  if (!sharedKeyboardShortcutsController) {
    sharedKeyboardShortcutsController = createKeyboardShortcutsController()
  }
  return sharedKeyboardShortcutsController
}
