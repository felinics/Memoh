import type { AppKeyboardCommand, KeyboardCommandRegistry } from './keyboard-commands'
import {
  detectPlatform,
  toElectronAccelerator,
  type KeyChord,
  type KeyboardPlatform,
} from './keyboard-bindings'
import { shortcutKeyFromEvent, type KeyboardEventLike } from './keyboard-combo'

export interface KeyboardShortcutEvent extends KeyboardEventLike {
  defaultPrevented?: boolean
  isComposing?: boolean
  keyCode?: number
  repeat?: boolean
  getModifierState?(key: string): boolean
  preventDefault(): void
}

/** Matching-relevant subset of a KeyboardBinding. */
export interface KeyboardShortcutBinding extends KeyChord {
  command: AppKeyboardCommand
  mac?: KeyChord
  win?: KeyChord
  linux?: KeyChord
  repeat?: boolean
}

function normalizeKey(key: string): string {
  return key.length === 1 ? key.toLowerCase() : key
}

function modifierMatches(actual: boolean, expected = false): boolean {
  return actual === expected
}

// `mod` is the platform command key: Command on macOS, Ctrl on Windows/Linux.
// It is not "meta or ctrl". On macOS Ctrl must be absent for a mod binding
// and vice versa, so Cmd+Ctrl+S does not satisfy a Cmd+S binding.
function modMatches(
  event: Omit<KeyboardShortcutEvent, 'preventDefault'>,
  wantsMod: boolean | undefined,
  isMac: boolean,
): boolean {
  if (!wantsMod) return !event.metaKey && !event.ctrlKey
  return isMac
    ? event.metaKey && !event.ctrlKey
    : event.ctrlKey && !event.metaKey
}

function bindingMatchesEvent(
  binding: KeyboardShortcutBinding,
  event: Omit<KeyboardShortcutEvent, 'preventDefault'>,
  platform: KeyboardPlatform,
): boolean {
  const chord = binding[platform] ?? binding
  const key = normalizeKey(chord.key)
  return (normalizeKey(event.key) === key || normalizeKey(shortcutKeyFromEvent(event, platform === 'mac')) === key)
    && modMatches(event, chord.mod, platform === 'mac')
    && modifierMatches(event.altKey, chord.alt)
    && modifierMatches(event.shiftKey, chord.shift)
}

function isShortcutCandidate(
  event: Omit<KeyboardShortcutEvent, 'preventDefault'>,
  platform: KeyboardPlatform,
): boolean {
  if (event.defaultPrevented || event.isComposing || event.keyCode === 229) return false
  return !event.getModifierState?.('AltGraph') || (platform === 'mac' && event.metaKey)
}

/**
 * Match a keydown against the given bindings and dispatch the first hit that a
 * handler actually claims. preventDefault is called when a handler claims the
 * command, or when a held key repeats a binding that does not allow repeat.
 */
export function handleKeyboardShortcut(
  event: KeyboardShortcutEvent,
  registry: Pick<KeyboardCommandRegistry, 'dispatch'>,
  bindings: KeyboardShortcutBinding[],
  platform: KeyboardPlatform = detectPlatform(),
): boolean {
  if (!isShortcutCandidate(event, platform)) return false
  for (const binding of bindings) {
    if (!bindingMatchesEvent(binding, event, platform)) continue
    if (event.repeat && !binding.repeat) {
      event.preventDefault()
      return true
    }
    const handled = registry.dispatch(binding.command)
    if (!handled) continue
    event.preventDefault()
    return true
  }
  return false
}

/**
 * Shared Electron main-process / renderer predicate checking whether a physical
 * key event corresponds to an Electron menu accelerator string.
 */
export function matchesMenuAccelerator(
  input: KeyboardEventLike,
  accelerator: string | undefined,
  platform: KeyboardPlatform,
): boolean {
  if (platform === 'mac' ? input.ctrlKey : input.metaKey) return false
  return [input.key, shortcutKeyFromEvent(input, platform === 'mac')].some(key => toElectronAccelerator({
    key,
    mod: platform === 'mac' ? input.metaKey : input.ctrlKey,
    alt: input.altKey,
    shift: input.shiftKey,
  }) === accelerator)
}
