import './auth-native.css'
import { PreviousStepIcon } from '@memohai/icon/ui'
import { Button, Select, cn, useTargetScopePrefix, useUiPageTarget } from '@memohai/ui'
import { Monitor, Moon, Sun } from 'lucide-react'
import type { ReactNode } from 'react'
import { activeEdition } from '@/editions'
import { useMessages } from '@/infra/i18n'
import { LanguageSelect } from '@/shared/i18n/LanguageSelect'
import { useTheme } from '@/shared/theme'

interface OnboardingLayoutProps {
  readonly title?: string
  readonly subtitle?: string
  readonly hero?: ReactNode
  readonly className?: string
  readonly onBack?: () => void
  readonly backLabel?: string
  readonly exitDurationMs?: number
  readonly showPreferences?: boolean
  readonly syncLanguage?: boolean
  readonly children: ReactNode
}

function Preferences({ syncLanguage }: { syncLanguage: boolean }) {
  const m = useMessages()
  const { preference, setPreference } = useTheme()
  const themes = [
    { value: 'system', label: m.v15_userMenu_themeSystem(), icon: <Monitor size={16} aria-hidden /> },
    { value: 'light', label: m.v15_userMenu_themeLight(), icon: <Sun size={16} aria-hidden /> },
    { value: 'dark', label: m.v15_userMenu_themeDark(), icon: <Moon size={16} aria-hidden /> },
  ] as const
  return (
    <div className="ml-auto flex items-center gap-1">
      <LanguageSelect syncWithAccount={syncLanguage} />
      <Select
        label={m.onboarding_appearance_theme()}
        value={preference}
        options={themes}
        display={themes.find((theme) => theme.value === preference)?.icon}
        onValueChange={setPreference}
      />
    </div>
  )
}

export function OnboardingLayout({
  title, subtitle, hero, className, onBack, backLabel, exitDurationMs = 0, showPreferences = true,
  syncLanguage = activeEdition.authProvider.supportsPlatformAccount, children,
}: OnboardingLayoutProps) {
  const pageTarget = useUiPageTarget(useTargetScopePrefix() || undefined)
  const hasToolbar = Boolean(onBack || showPreferences)
  return (
    <main {...pageTarget} className={cn(
      'auth-native-surface flex min-h-[var(--app-viewport-height,100dvh)] flex-col items-center bg-surface pt-[var(--safe-top,0px)] pb-[var(--safe-bottom,0px)] text-ink max-md:bg-page dark:bg-page',
      className,
    )}>
      <div className="flex w-full items-center gap-2 px-3 md:px-5">
        {onBack && (
          <Button
            type="button"
            variant="ghost"
            aria-label={backLabel}
            className="ml-[var(--desktop-traffic-light-inset,0px)] leading-5 max-md:size-11 max-md:p-0 md:pl-4"
            onClick={onBack}
          >
            <PreviousStepIcon size={16} aria-hidden />
            <span className="max-md:hidden">{backLabel}</span>
          </Button>
        )}
        <div className={cn('flex-1', hasToolbar ? 'h-14' : 'h-8')} data-desktop-drag-strip="" />
        {showPreferences && <Preferences syncLanguage={syncLanguage} />}
      </div>
      <section
        className={cn(
          'my-auto w-full max-w-[456px] px-5',
          hasToolbar ? 'pt-5 pb-12 md:pb-20' : 'pt-2 pb-10',
          exitDurationMs > 0 && 'pointer-events-none motion-safe:scale-[0.88] motion-safe:opacity-0 motion-safe:transition-[opacity,scale] motion-safe:ease-out',
        )}
        style={exitDurationMs > 0 ? { transitionDuration: `${exitDurationMs}ms` } : undefined}
      >
        {title && (
          <header className="mb-6 text-center">
            {hero && <div className="mb-4 flex justify-center">{hero}</div>}
            <h1 className="text-[26px] leading-[1.3] font-semibold text-balance wrap-anywhere">{title}</h1>
            {subtitle && <p className="mt-2 text-sm leading-relaxed text-pretty text-ink-2">{subtitle}</p>}
          </header>
        )}
        {children}
      </section>
    </main>
  )
}
