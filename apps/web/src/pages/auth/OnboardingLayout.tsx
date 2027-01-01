import './auth-mobile.css'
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
  readonly children: ReactNode
}

function Preferences() {
  const m = useMessages()
  const { preference, setPreference } = useTheme()
  const themes = [
    { value: 'system', label: m.v15_userMenu_themeSystem(), icon: <Monitor size={16} aria-hidden /> },
    { value: 'light', label: m.v15_userMenu_themeLight(), icon: <Sun size={16} aria-hidden /> },
    { value: 'dark', label: m.v15_userMenu_themeDark(), icon: <Moon size={16} aria-hidden /> },
  ] as const
  return (
    <div className="ml-auto flex items-center gap-1">
      <LanguageSelect syncWithAccount={activeEdition.authProvider.supportsPlatformAccount} />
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
  title, subtitle, hero, className, onBack, backLabel, children,
}: OnboardingLayoutProps) {
  const pageTarget = useUiPageTarget(useTargetScopePrefix() || undefined)
  return (
    <main {...pageTarget} className={cn(
      'auth-mobile-surface flex min-h-[var(--app-viewport-height,100dvh)] flex-col items-center bg-surface pt-[var(--safe-top,0px)] pb-[var(--safe-bottom,0px)] text-ink max-md:bg-page dark:bg-page',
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
        <div className="h-14 flex-1" data-desktop-drag-strip="" />
        <Preferences />
      </div>
      <section
        className="my-auto w-full max-w-[456px] px-5 pt-5 pb-12 md:pb-20"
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
