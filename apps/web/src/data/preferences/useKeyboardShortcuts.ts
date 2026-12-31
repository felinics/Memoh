import { useSyncExternalStore } from 'react'
import {
  appKeyboardCommands,
  comboFromBinding,
  displayKeyCombo,
  keyCombosEqual,
  type AppKeyboardCommand,
  type KeyboardBinding,
  type KeyboardPlatform,
  type ParsedKeyCombo,
} from '@memohai/core/commands'
import {
  getSharedKeyboardShortcutsController,
  OPEN_SEARCH_COMBO,
  type ConflictResult,
  type KeyboardShortcutsController,
} from '@/infra/keyboard-context'

interface ShortcutsSnapshot {
  readonly version: number
  readonly platform: KeyboardPlatform
  readonly overrides: Readonly<Record<string, string>>
  readonly allBindings: readonly KeyboardBinding[]
  readonly effectiveBindings: readonly KeyboardBinding[]
  readonly ignoredOverrides: Readonly<Partial<Record<AppKeyboardCommand, ConflictResult>>>
  readonly shadowedDefaults: Readonly<Partial<Record<AppKeyboardCommand, AppKeyboardCommand>>>
}

const snapshotCache = new WeakMap<
  KeyboardShortcutsController,
  {
    version: number
    snapshot: ShortcutsSnapshot
    subscribe: (listener: () => void) => () => void
  }
>()

function buildSnapshot(controller: KeyboardShortcutsController, version: number): ShortcutsSnapshot {
  return {
    version,
    platform: controller.platform,
    overrides: controller.getOverrides(),
    allBindings: controller.getAllBindings(),
    effectiveBindings: controller.getEffectiveBindings(),
    ignoredOverrides: controller.getIgnoredOverrides(),
    shadowedDefaults: controller.getShadowedDefaults(),
  }
}

function getSnapshotEntry(controller: KeyboardShortcutsController) {
  let entry = snapshotCache.get(controller)
  if (!entry) {
    const listeners = new Set<() => void>()
    let version = 0
    const created = {
      version: 0,
      snapshot: buildSnapshot(controller, 0),
      subscribe: (listener: () => void) => {
        listeners.add(listener)
        return () => {
          listeners.delete(listener)
        }
      },
    }
    controller.subscribe(() => {
      version += 1
      created.version = version
      created.snapshot = buildSnapshot(controller, version)
      for (const listener of listeners) {
        listener()
      }
    })
    snapshotCache.set(controller, created)
    entry = created
  }
  return entry
}

export function useKeyboardShortcuts(controller?: KeyboardShortcutsController) {
  const activeController = controller ?? getSharedKeyboardShortcutsController()
  const entry = getSnapshotEntry(activeController)

  const snapshot = useSyncExternalStore(
    entry.subscribe,
    () => entry.snapshot,
    () => entry.snapshot,
  )

  // Gallery-only bindings never claim Mod+K in the sidebar.
  // Use the same winning overrides as key dispatch.
  const searchOwner = snapshot.effectiveBindings.find(binding =>
    binding.scope !== 'mediaLightbox' && binding.browser === 'intercept'
    && keyCombosEqual(comboFromBinding(binding), OPEN_SEARCH_COMBO),
  )
  function label(combo: ParsedKeyCombo) {
    return displayKeyCombo(combo, snapshot.platform).join(snapshot.platform === 'mac' ? '' : '+')
  }
  function shortcutHint(command: AppKeyboardCommand) {
    const binding = snapshot.effectiveBindings.find(item => item.command === command)
    return binding ? label(comboFromBinding(binding)) : undefined
  }

  return {
    platform: snapshot.platform,
    searchOwner,
    searchHint: searchOwner ? undefined : label(OPEN_SEARCH_COMBO),
    sidebarHint: shortcutHint(appKeyboardCommands.toggleSidebar),
    settingsHint: shortcutHint(appKeyboardCommands.openSettings),
    overrides: snapshot.overrides,
    hasOverrides: Object.keys(snapshot.overrides).length > 0,
    allBindings: snapshot.allBindings,
    effectiveBindings: snapshot.effectiveBindings,
    ignoredOverrides: snapshot.ignoredOverrides,
    shadowedDefaults: snapshot.shadowedDefaults,
    isOverridden: (command: AppKeyboardCommand) => activeController.isOverridden(command),
    getEffectiveCombo: (command: AppKeyboardCommand): ParsedKeyCombo | null =>
      activeController.getEffectiveCombo(command),
    detectConflict: (command: AppKeyboardCommand, combo: ParsedKeyCombo): ConflictResult =>
      activeController.detectConflict(command, combo),
    detectConflictFromString: (command: AppKeyboardCommand, combo: string): ConflictResult =>
      activeController.detectConflictFromString(command, combo),
    setBinding: (command: AppKeyboardCommand, combo: string): ConflictResult =>
      activeController.setBinding(command, combo),
    resetBinding: (command: AppKeyboardCommand) => {
      activeController.resetBinding(command)
    },
    resetAll: () => {
      activeController.resetAll()
    },
  }
}
