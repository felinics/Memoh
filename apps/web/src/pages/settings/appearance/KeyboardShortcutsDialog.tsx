import {
  comboFromBinding,
  detectPlatform,
  displayKeyCombo,
  formatKeyCombo,
  isModifierKey,
  keyCombosFromEvent,
  keyboardBindings,
  parseKeyCombo,
  type AppKeyboardCommand,
  type KeyboardBinding,
  type KeyboardPlatform,
  type KeyboardScope,
  type ParsedKeyCombo,
} from '@memohai/core/commands'
import {
  Button,
  Dialog,
  DialogBody,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  IconButton,
  Kbd,
  KbdGroup,
  Select,
  SettingsRow,
  SettingsSection,
  TargetScope,
} from '@memohai/ui'
import { CircleAlert, RotateCcw } from 'lucide-react'
import { useEffect, useState } from 'react'
import { toast } from 'sonner'
import {
  isComposerSendKey,
  useComposerSendKey,
  useKeyboardShortcuts,
  type ComposerSendKey,
} from '@/data'
import { getBrowserHost } from '@/infra/browser-host'
import { OPEN_SEARCH_COMBO, type ConflictKind, type ConflictResult } from '@/infra/keyboard-context'
import { type Messages, getMessages, useMessages } from '@/infra/i18n'
import { getCommandLabel, shortcutTarget } from './shortcut-labels'

function getCommandLabelByCommand(command: AppKeyboardCommand, m: Messages): string {
  const binding = keyboardBindings.find((item) => item.command === command)
  return binding ? getCommandLabel(binding.i18nKey, m) : command
}

function getScopeLabel(scope: KeyboardScope, m: Messages): string {
  switch (scope) {
    case 'global':
      return m.settings_keyboard_scopes_global()
    case 'workspace':
      return m.settings_keyboard_scopes_workspace()
    case 'mediaLightbox':
      return m.settings_keyboard_scopes_mediaLightbox()
  }
}

function getConflictReasonText(kind: ConflictKind, m: Messages): string {
  switch (kind) {
    case 'reserved':
      return m.settings_keyboard_dialog_reservedError()
    case 'editing':
      return m.settings_keyboard_dialog_editingError()
    case 'no-modifier':
      return m.settings_keyboard_dialog_noModifierError()
    case 'typing':
      return m.settings_keyboard_dialog_typingError()
    default:
      return ''
  }
}

function formatComboString(combo: ParsedKeyCombo, platform: KeyboardPlatform): string {
  return displayKeyCombo(combo, platform).join(platform === 'mac' ? '' : '+')
}

interface KeyCaptureDialogProps {
  readonly open: boolean
  readonly onOpenChange: (open: boolean) => void
  readonly command: AppKeyboardCommand | null
  readonly i18nKey: string | null
  readonly platform: KeyboardPlatform
  readonly detectConflict: (command: AppKeyboardCommand, combo: ParsedKeyCombo) => ConflictResult
  readonly onSaveBinding: (command: AppKeyboardCommand, combo: string) => ConflictResult
  readonly onResetBinding: (command: AppKeyboardCommand) => void
}

function KeyCaptureDialog({
  open,
  onOpenChange,
  command,
  i18nKey,
  platform,
  detectConflict,
  onSaveBinding,
  onResetBinding,
}: KeyCaptureDialogProps) {
  const m = useMessages()
  const isMac = platform === 'mac'
  const [captured, setCaptured] = useState<ParsedKeyCombo | null>(null)
  const [typedCombo, setTypedCombo] = useState<ParsedKeyCombo | null>(null)

  const [prevOpen, setPrevOpen] = useState(open)
  if (open !== prevOpen) {
    setPrevOpen(open)
    if (!open) {
      setCaptured(null)
      setTypedCombo(null)
    }
  }

  useEffect(() => {
    const host = getBrowserHost()
    if (!open) return
    void host.window.setIgnoreMenuShortcuts?.(true)?.catch(() => {
      toast.error(getMessages().settings_keyboard_dialog_menuPauseFailed())
    })
    return () => {
      void host.window.setIgnoreMenuShortcuts?.(false)?.catch(() => {
        toast.error(getMessages().settings_keyboard_dialog_menuRestoreFailed())
      })
    }
  }, [open])

  useEffect(() => {
    if (!open || typeof window === 'undefined') return
    const handleKeyDown = (event: KeyboardEvent) => {
      if (event.key === 'Escape') {
        event.preventDefault()
        event.stopImmediatePropagation()
        onOpenChange(false)
        return
      }
      if (isModifierKey(event.key)) return
      if ((event.key === 'Enter' || event.key === ' ') && event.target instanceof HTMLButtonElement) {
        return
      }
      event.preventDefault()
      event.stopImmediatePropagation()
      const combos = keyCombosFromEvent(event, isMac)
      if (!combos.length) return
      setCaptured(combos[0]!)
      setTypedCombo(combos[1] ?? null)
    }
    window.addEventListener('keydown', handleKeyDown, { capture: true })
    return () => {
      window.removeEventListener('keydown', handleKeyDown, { capture: true })
    }
  }, [open, isMac, onOpenChange])

  let conflict: ConflictResult = { kind: 'none' }
  if (command && captured) {
    const candidates = typedCombo ? [captured, typedCombo] : [captured]
    const results = candidates.map((combo) => detectConflict(command, combo))
    conflict =
      results.find((res) => res.kind !== 'none' && res.kind !== 'cross-scope')
      ?? results.find((res) => res.kind === 'cross-scope')
      ?? { kind: 'none' }
  }

  const tokens = captured ? displayKeyCombo(captured, platform) : []
  const collidedLabel = conflict.collidesWith ? getCommandLabelByCommand(conflict.collidesWith, m) : ''
  const isBlockingConflict = conflict.kind !== 'none' && conflict.kind !== 'cross-scope'

  function handleSave() {
    if (!command || !captured || isBlockingConflict) return
    const result = onSaveBinding(command, formatKeyCombo(captured))
    if (result.kind !== 'none' && result.kind !== 'cross-scope') return
    onOpenChange(false)
  }

  function handleReset() {
    if (!command) return
    onResetBinding(command)
    onOpenChange(false)
  }

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent size="sm" showClose finalFocus>
        <DialogHeader>
          <DialogTitle>{m.settings_keyboard_dialog_title()}</DialogTitle>
          {i18nKey && <DialogDescription>{getCommandLabel(i18nKey, m)}</DialogDescription>}
        </DialogHeader>

        <div className="mt-4 flex min-h-20 items-center justify-center rounded-inset bg-inset px-4 py-3">
          {!captured ? (
            <span className="text-[13px] text-ink-3">
              {m.settings_keyboard_dialog_prompt()}
            </span>
          ) : (
            <KbdGroup>
              {tokens.map((token, idx) => (
                <Kbd key={`${token}-${idx}`} className="h-8 min-w-8 border-0 bg-hover px-1.5 text-[12px]">
                  {token}
                </Kbd>
              ))}
            </KbdGroup>
          )}
        </div>

        <div className="mt-2 min-h-5 text-[12px]">
          {conflict.kind === 'reserved' && (
            <p className="text-danger">{m.settings_keyboard_dialog_reservedError()}</p>
          )}
          {conflict.kind === 'editing' && (
            <p className="text-danger">{m.settings_keyboard_dialog_editingError()}</p>
          )}
          {conflict.kind === 'no-modifier' && (
            <p className="text-danger">{m.settings_keyboard_dialog_noModifierError()}</p>
          )}
          {conflict.kind === 'typing' && (
            <p className="text-danger">{m.settings_keyboard_dialog_typingError()}</p>
          )}
          {conflict.kind === 'same-scope' && (
            <p className="text-danger">
              {m.settings_keyboard_dialog_sameScopeError({ command: collidedLabel })}
            </p>
          )}
          {conflict.kind === 'cross-scope' && (
            <p className="text-status-warning">
              {m.settings_keyboard_dialog_crossScopeWarn({ command: collidedLabel })}
            </p>
          )}
        </div>

        <DialogFooter className="justify-between">
          <Button type="button" variant="ghost" size="sm" onClick={handleReset}>
            {m.settings_keyboard_dialog_resetDefault()}
          </Button>
          <div className="flex items-center gap-2">
            <Button type="button" variant="secondary" size="sm" onClick={() => onOpenChange(false)}>
              {m.common_cancel()}
            </Button>
            <Button
              type="button"
              variant="primary"
              size="sm"
              disabled={!captured || isBlockingConflict}
              onClick={handleSave}
            >
              {m.common_save()}
            </Button>
          </div>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

interface ShortcutRowProps {
  readonly binding: KeyboardBinding
  readonly platform: KeyboardPlatform
  readonly overridden: boolean
  readonly savedOverride: string | undefined
  readonly ignoredOverride: ConflictResult | undefined
  readonly shadowedBy: AppKeyboardCommand | undefined
  readonly onReset: () => void
  readonly onEdit: () => void
}

function ShortcutRow({
  binding,
  platform,
  overridden,
  savedOverride,
  ignoredOverride,
  shadowedBy,
  onReset,
  onEdit,
}: ShortcutRowProps) {
  const m = useMessages()
  const tokens = displayKeyCombo(comboFromBinding(binding), platform)
  const label = getCommandLabel(binding.i18nKey, m)

  let notice = ''
  if (shadowedBy) {
    notice = m.settings_keyboard_row_shadowed({
      combo: formatComboString(comboFromBinding(binding), platform),
      command: getCommandLabelByCommand(shadowedBy, m),
    })
  } else if (ignoredOverride) {
    const saved = savedOverride ?? ''
    const parsed = parseKeyCombo(saved)
    const reason = ignoredOverride.collidesWith
      ? m.settings_keyboard_dialog_sameScopeError({
          command: getCommandLabelByCommand(ignoredOverride.collidesWith, m),
        })
      : getConflictReasonText(ignoredOverride.kind, m)
    notice = [
      m.settings_keyboard_row_ignored({
        combo: parsed ? formatComboString(parsed, platform) : saved,
      }),
      reason,
    ]
      .filter(Boolean)
      .join(' ')
  }

  return (
    <SettingsRow
      target={shortcutTarget(binding.i18nKey)}
      stack="sm"
      align={notice ? 'start' : 'center'}
      label={<span className="block sm:truncate">{label}</span>}
      description={notice && (
        <span className="flex items-start gap-1.5 text-danger">
          <CircleAlert size={13} strokeWidth={1.75} className="mt-0.5 shrink-0" aria-hidden="true" />
          <span>{notice}</span>
        </span>
      )}
    >
      <div className="flex flex-wrap items-center gap-1.5 sm:shrink-0 sm:justify-end">
        <button
          type="button"
          aria-label={`${m.common_edit()} ${label}: ${tokens.join(' ')}`}
          onClick={onEdit}
          className="inline-flex min-h-8 items-center justify-center rounded-full bg-hover px-3 outline-none hover:bg-hover-layer focus-visible:ring-2 focus-visible:ring-accent active:bg-press-layer"
        >
          <KbdGroup>
            {tokens.map((token, idx) => (
              <Kbd key={`${token}-${idx}`} className="border-0 bg-hover text-ink">{token}</Kbd>
            ))}
          </KbdGroup>
        </button>
        {overridden && (
          <IconButton
            label={m.settings_keyboard_row_reset()}
            size="xs"
            onClick={onReset}
          >
            <RotateCcw size={13} strokeWidth={1.65} aria-hidden="true" />
          </IconButton>
        )}
      </div>
    </SettingsRow>
  )
}

export interface KeyboardShortcutsDialogProps {
  readonly open: boolean
  readonly onOpenChange: (open: boolean) => void
}

export function KeyboardShortcutsDialog({
  open,
  onOpenChange,
}: KeyboardShortcutsDialogProps) {
  const m = useMessages()
  const shortcuts = useKeyboardShortcuts()
  const { sendKey, setSendKey } = useComposerSendKey()
  const [captureOpen, setCaptureOpen] = useState(false)
  const [editingCommand, setEditingCommand] = useState<AppKeyboardCommand | null>(null)
  const [editingI18nKey, setEditingI18nKey] = useState<string | null>(null)

  const modKeyLabel = detectPlatform() === 'mac' ? '⌘' : 'Ctrl'
  const sendKeyOptions: { value: ComposerSendKey; label: string }[] = [
    { value: 'enter', label: 'Enter' },
    { value: 'mod-enter', label: `${modKeyLabel}+Enter` },
  ]
  const lineBreakKeyLabel = sendKey === 'mod-enter' ? 'Enter' : 'Shift+Enter'

  const grouped: { scope: KeyboardScope; bindings: KeyboardBinding[] }[] = []
  const byScope: Record<KeyboardScope, KeyboardBinding[]> = {
    global: [],
    workspace: [],
    mediaLightbox: [],
  }
  for (const binding of shortcuts.allBindings) {
    if (binding.hiddenInSettings) continue
    byScope[binding.scope].push(binding)
  }
  const openSearchTokens = displayKeyCombo(OPEN_SEARCH_COMBO, shortcuts.platform)
  for (const scope of ['global', 'workspace', 'mediaLightbox'] as const) {
    if (byScope[scope].length > 0 || scope === 'global') {
      grouped.push({ scope, bindings: byScope[scope] })
    }
  }

  function handleOpenEdit(binding: KeyboardBinding) {
    setEditingCommand(binding.command)
    setEditingI18nKey(binding.i18nKey)
    setCaptureOpen(true)
  }

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent
        size="lg"
        showClose
        className="data-[nested]:max-h-[min(620px,calc(100dvh-5.5rem))]"
      >
        <DialogHeader className="pr-8">
          <div className="flex items-center justify-between gap-3">
            <DialogTitle>{m.settings_keyboard_title()}</DialogTitle>
            {shortcuts.hasOverrides && (
              <Button
                type="button"
                variant="ghost"
                size="xs"
                onClick={() => shortcuts.resetAll()}
              >
                {m.settings_keyboard_resetAll()}
              </Button>
            )}
          </div>
        </DialogHeader>

        <DialogBody className="space-y-5 pb-1">
          <TargetScope prefix="settings.general">
            <SettingsSection title={m.settings_keyboard_chat()} target="chat-shortcuts" cardClassName="inset-ring-0 bg-inset">
              <SettingsRow
                target="send-key"
                stack="sm"
                label={m.settings_keyboard_sendKey()}
                description={m.settings_keyboard_sendKeyDescription({ key: lineBreakKeyLabel })}
              >
                <div className="shrink-0 self-start sm:self-auto">
                  <Select<ComposerSendKey>
                    label={m.settings_keyboard_sendKey()}
                    value={sendKey}
                    options={sendKeyOptions}
                    onValueChange={(next) => {
                      if (isComposerSendKey(next)) {
                        setSendKey(next)
                      }
                    }}
                  />
                </div>
              </SettingsRow>
            </SettingsSection>
          </TargetScope>

          {grouped.map((group) => (
            <SettingsSection key={group.scope} title={getScopeLabel(group.scope, m)} cardClassName="inset-ring-0 bg-inset">
              {group.scope === 'global' && (
                <SettingsRow
                  target="settings.general.chat-shortcuts.open-search"
                  stack="sm"
                  label={<span className="block sm:truncate">{m.settings_keyboard_commands_openSearch_label()}</span>}
                >
                  <div className="flex flex-wrap items-center gap-1.5 sm:shrink-0 sm:justify-end">
                    <KbdGroup>
                      {openSearchTokens.map((token, idx) => (
                        <Kbd key={`${token}-${idx}`}>{token}</Kbd>
                      ))}
                    </KbdGroup>
                  </div>
                </SettingsRow>
              )}
              {group.scope === 'global' && shortcuts.searchOwner && (
                <p role="status" className="px-3 py-2 text-[12px] leading-snug text-ink-3">
                  {m.settings_keyboard_searchPriority({
                    combo: formatComboString(OPEN_SEARCH_COMBO, shortcuts.platform),
                    command: getCommandLabel(shortcuts.searchOwner.i18nKey, m),
                  })}
                </p>
              )}
              {group.bindings.map((binding) => (
                <ShortcutRow
                  key={binding.command}
                  binding={binding}
                  platform={shortcuts.platform}
                  overridden={shortcuts.isOverridden(binding.command)}
                  savedOverride={shortcuts.overrides[binding.command]}
                  ignoredOverride={shortcuts.ignoredOverrides[binding.command]}
                  shadowedBy={shortcuts.shadowedDefaults[binding.command]}
                  onReset={() => shortcuts.resetBinding(binding.command)}
                  onEdit={() => handleOpenEdit(binding)}
                />
              ))}
            </SettingsSection>
          ))}
        </DialogBody>
      </DialogContent>

      <KeyCaptureDialog
        open={captureOpen}
        onOpenChange={setCaptureOpen}
        command={editingCommand}
        i18nKey={editingI18nKey}
        platform={shortcuts.platform}
        detectConflict={shortcuts.detectConflict}
        onSaveBinding={shortcuts.setBinding}
        onResetBinding={shortcuts.resetBinding}
      />
    </Dialog>
  )
}
