import {
  Input,
  RowLabel,
  Select,
  SegmentedControl,
  SegmentedItem,
  SettingsRow,
  SettingsSection,
  Switch,
  TargetScope,
  useTargetAvailability,
  useUiTarget,
} from '@memohai/ui'
import { useRouterState } from '@tanstack/react-router'
import { ChevronRight, Keyboard, Monitor, Moon, SlidersHorizontal, Sun, X } from 'lucide-react'
import { useState, type KeyboardEvent } from 'react'
import { useMessages } from '@/infra/i18n'
import { isAppearanceAdvancedTarget, parseSettingsHash } from '@/shared/routing'
import { useTargetOrchestrator } from '@/shared/targets'
import { useAppearance } from './useAppearance'
import { AppearanceAdvancedDialog } from './AppearanceAdvancedDialog'
import { KeyboardShortcutsDialog } from './KeyboardShortcutsDialog'

function isImeComposing(event: KeyboardEvent<HTMLInputElement>): boolean {
  return event.nativeEvent.isComposing || event.keyCode === 229 || event.nativeEvent.keyCode === 229
}

function AdvancedRow({ onClick }: { onClick: () => void }) {
  const m = useMessages()
  return (
    <SettingsSection>
      <SettingsRow
        inset="left-11"
        leading={<SlidersHorizontal size={17} strokeWidth={1.75} aria-hidden="true" />}
        target="settings.general.advanced"
        label={m.settings_appearance_advanced()}
        onClick={onClick}
      >
        <ChevronRight size={15} strokeWidth={1.65} className="text-ink-3" aria-hidden="true" />
      </SettingsRow>
    </SettingsSection>
  )
}

function DesktopAppearanceActions() {
  const m = useMessages()
  const targetOrchestrator = useTargetOrchestrator()
  const activeTarget = targetOrchestrator?.activeTarget ?? null
  const locationHash = useRouterState({ select: (state) => state.location.hash })
  const locationSearch = useRouterState({ select: (state) => state.location.searchStr })
  const hashRequestsShortcuts = parseSettingsHash(locationHash, locationSearch)?.section === 'keyboard'
  const targetRequestsShortcuts =
    hashRequestsShortcuts
    || activeTarget === 'settings.general.chat-shortcuts'
    || activeTarget === 'settings.general.send-key'
    || Boolean(activeTarget?.startsWith('settings.general.chat-shortcuts.'))

  const [shortcutsOpen, setShortcutsOpen] = useState(() => targetRequestsShortcuts)
  const [prevShortcutsSignal, setPrevShortcutsSignal] = useState<string>(
    () => `${activeTarget ?? ''}|${hashRequestsShortcuts ? '1' : '0'}`,
  )
  const targetRequestsAdvanced = isAppearanceAdvancedTarget(activeTarget)
  const [advancedOpen, setAdvancedOpen] = useState(targetRequestsAdvanced)

  const shortcutsSignal = `${activeTarget ?? ''}|${hashRequestsShortcuts ? '1' : '0'}`
  if (shortcutsSignal !== prevShortcutsSignal) {
    setPrevShortcutsSignal(shortcutsSignal)
    if (targetRequestsAdvanced) setAdvancedOpen(true)
    if (targetRequestsShortcuts) {
      setShortcutsOpen(true)
    }
  }

  return (
    <>
      <div className="grid grid-cols-2 gap-3">
        <SettingsSection>
          <SettingsRow
            inset="left-11"
            leading={<Keyboard size={17} strokeWidth={1.75} aria-hidden="true" />}
            target="settings.general.keyboard"
            label={m.settings_keyboard_title()}
            onClick={() => setShortcutsOpen(true)}
          >
            <ChevronRight size={15} strokeWidth={1.65} className="text-ink-3" aria-hidden="true" />
          </SettingsRow>
        </SettingsSection>
        <AdvancedRow onClick={() => setAdvancedOpen(true)} />
      </div>
      <KeyboardShortcutsDialog open={shortcutsOpen} onOpenChange={setShortcutsOpen} />
      <AppearanceAdvancedDialog open={advancedOpen} onOpenChange={setAdvancedOpen} />
    </>
  )
}

const THEME_ICONS = { system: Monitor, light: Sun, dark: Moon }

function FontField({ id, font }: {
  id: string
  font: ReturnType<typeof useAppearance>['uiFont']
}) {
  const m = useMessages()
  const [draft, setDraft] = useState<string | null>(null)
  const value = draft ?? font.value

  function commit(input: string) {
    font.commit(input)
    setDraft(null)
  }

  return (
    <Input
      id={id}
      size="sm"
      className="w-full font-mono md:w-56"
      value={value}
      placeholder={font.placeholder}
      aria-label={font.label}
      onChange={(event) => setDraft(event.target.value)}
      onBlur={() => { if (draft !== null) commit(draft) }}
      onKeyDown={(event) => {
        if (event.key === 'Enter' && !isImeComposing(event)) commit(value)
      }}
      // Removing the trailing slot replaces the input and drops focus on the first keystroke.
      trailing={
        <button
          type="button"
          hidden={!value}
          aria-label={m.settings_keyboard_row_reset()}
          title={m.settings_keyboard_row_reset()}
          onMouseDown={(event) => event.preventDefault()}
          onClick={() => commit('')}
          className="grid size-5 place-items-center rounded-full text-ink-3 outline-none hover:bg-hover hover:text-ink focus-visible:bg-hover"
        >
          <X size={12} strokeWidth={1.75} aria-hidden="true" />
        </button>
      }
    />
  )
}

export function AppearanceSettingsPage({ onOpenAdvanced }: { onOpenAdvanced?: () => void }) {
  const m = useMessages()
  const { ref, targetProps } = useUiTarget<HTMLDivElement>('settings.general', { absolute: true })
  const { language, theme, notifications, uiFont, codeFont } = useAppearance()
  const hasDesktopShortcuts = !onOpenAdvanced
  useTargetAvailability('settings.general.keyboard', hasDesktopShortcuts)
  useTargetAvailability('settings.general.send-key', hasDesktopShortcuts)
  useTargetAvailability('settings.general.chat-shortcuts', hasDesktopShortcuts)

  return (
    <div ref={ref} {...targetProps} className="flex flex-col gap-6 md:gap-7">
      <TargetScope prefix="settings.general">
        <SettingsSection title={m.settings_appearance_interface()} target="appearance">
          <SettingsRow target="language">
            <RowLabel text={language.label} />
            <Select {...language} className="max-md:max-w-[180px]" />
          </SettingsRow>
          <SettingsRow
            target="theme"
            className="max-md:flex-col max-md:items-stretch max-md:gap-2.5"
          >
            <RowLabel text={theme.label} />
            <SegmentedControl
              label={theme.label}
              size="lg"
              className="max-md:grid max-md:w-full max-md:grid-cols-3"
            >
              {theme.options.map(({ value, label }) => {
                const Icon = THEME_ICONS[value]
                const fullLabel = value === 'system' ? m.settings_themeSystem() : label
                return (
                  <SegmentedItem
                    key={value}
                    active={theme.value === value}
                    aria-label={fullLabel}
                    onClick={() => theme.onValueChange(value)}
                    className="max-md:h-[38px] max-md:w-full max-md:px-2 max-md:text-[13.5px]"
                  >
                    <Icon size={15} strokeWidth={1.65} aria-hidden="true" />
                    <span className="max-md:hidden">{fullLabel}</span>
                    <span className="md:hidden">{label}</span>
                  </SegmentedItem>
                )
              })}
            </SegmentedControl>
          </SettingsRow>
          <SettingsRow
            target="notifications"
            label={notifications.label}
            description={notifications.description}
            className="max-md:gap-4"
          >
            <Switch
              checked={notifications.checked}
              disabled={notifications.disabled}
              aria-label={notifications.label}
              onCheckedChange={(checked) => { void notifications.onCheckedChange(checked) }}
            />
          </SettingsRow>
        </SettingsSection>
        <SettingsSection title={m.settings_appearance_typography()} target="typography">
          <SettingsRow
            target="ui-font-family"
            label={uiFont.label}
            stack="sm"
            className="max-md:flex-col max-md:items-stretch max-md:gap-2"
          >
            <FontField id="ui-font-family" font={uiFont} />
          </SettingsRow>
          <SettingsRow
            target="code-font-family"
            label={codeFont.label}
            stack="sm"
            className="max-md:flex-col max-md:items-stretch max-md:gap-2"
          >
            <FontField id="code-font-family" font={codeFont} />
          </SettingsRow>
        </SettingsSection>
      </TargetScope>
      {onOpenAdvanced ? <AdvancedRow onClick={onOpenAdvanced} /> : <DesktopAppearanceActions />}
    </div>
  )
}
