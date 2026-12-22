import { NextStepIcon } from '@memohai/icon/ui'
import { Button, PALETTE_MAP, cn, prefersReducedMotion, type BotAvatarConfig } from '@memohai/ui'
import { ArrowUp } from 'lucide-react'
import { useLayoutEffect, useRef, useState, type FormEvent, type ReactNode } from 'react'
import { useMessages } from '@/infra/i18n'
import { useMobileBackHandler } from '@/infra/mobile-back-stack'
import { BotAvatarOptions, BotAvatarTools, BotNameInput, BotPortrait, type BotNameProps } from '@/modules/bots/create/BotIdentityFields'
import { useTheme } from '@/shared/theme'

export function FirstBotNameForm({
  name, disabled, onChange, onSubmit,
}: BotNameProps & { onSubmit: (event: FormEvent<HTMLFormElement>) => void }) {
  const m = useMessages()
  return (
    <form onSubmit={onSubmit}>
      <BotNameInput name={name} label={m.onboarding_bot_askName()} disabled={disabled} onChange={onChange}>
        <Button
          type="submit"
          variant="primary"
          className="size-9 p-0"
          aria-label={m.onboarding_next()}
          disabled={disabled || !name.trim()}
        >
          <ArrowUp size={19} strokeWidth={2.5} aria-hidden />
        </Button>
      </BotNameInput>
    </form>
  )
}

interface FirstBotIdentityProps {
  readonly stage: 'name' | 'avatar' | 'sessions' | 'preparing'
  readonly name: string
  readonly avatar: BotAvatarConfig
  readonly onAvatarChange: (patch: Partial<BotAvatarConfig>) => void
  readonly onContinue: () => void
  readonly onBack?: () => void
  readonly children: ReactNode
}

export function FirstBotIdentity({ stage, name, avatar, onAvatarChange, onContinue, onBack, children }: FirstBotIdentityProps) {
  const m = useMessages()
  const { isDark } = useTheme()
  const [editing, setEditing] = useState(false)
  const customizing = stage === 'avatar' && editing
  const view = customizing ? 'customize' : stage
  const title = {
    name: m.onboarding_bot_askName(),
    avatar: m.onboarding_bot_greeting({ name }),
    sessions: m.onboarding_bot_sessionsTitle(),
    customize: name,
    preparing: name,
  }[view]
  const palette = PALETTE_MAP[avatar.color]
  const intro = useRef<HTMLElement>(null)
  const previousTop = useRef<number | null>(null)

  // Keep the portrait mounted as the centered form changes height.
  useLayoutEffect(() => {
    const element = intro.current
    if (!element) return
    const top = element.offsetTop
    const previous = previousTop.current
    previousTop.current = top
    if (previous === null) return
    if (view !== 'preparing') element.focus({ preventScroll: true })
    if (previous === top || prefersReducedMotion()) return
    const motion = element.animate(
      [{ transform: `translateY(${previous - top}px)` }, { transform: 'translateY(0)' }],
      { duration: 400, easing: 'cubic-bezier(0.22, 1, 0.36, 1)' },
    )
    return () => motion.cancel()
  }, [view])

  useMobileBackHandler(() => {
    setEditing(false)
    return true
  }, customizing, 1)

  return (
    <div className="first-bot" data-stage={view}>
      <header ref={intro} tabIndex={-1} className="outline-none">
        <div className="first-bot-portrait relative mx-auto" style={{ color: isDark ? palette.dark.main : palette.light.main }}>
          <BotPortrait avatar={avatar} seedKey="onboarding-bot-preview" interactive={stage !== 'sessions'} />
          {view === 'sessions' ? (
            <div className="first-bot-chats" aria-hidden>
              <svg viewBox="0 0 48 40" fill="currentColor">
                <path d="M3 14Q3 3 15 3h18q12 0 12 11v6q0 11-12 11h-2l2 7-12-7h-6Q3 31 3 20Z" />
                <path d="M14 14h20m-20 7h13" stroke="var(--page)" strokeWidth="3" strokeLinecap="round" />
              </svg>
              <svg viewBox="0 0 48 40" fill="currentColor">
                <path d="M3 17C3 7 11 2 24 2s21 5 21 15-9 16-21 16l-6-1-10 6 2-9q-7-4-7-12Z" />
                <path d="M15 17h.1m8.9 0h.1m8.9 0h.1" stroke="var(--page)" strokeWidth="4.5" strokeLinecap="round" />
              </svg>
            </div>
          ) : (
            <div key={stage} aria-hidden className="first-bot-sparks">
              <span />
              <span />
              <span />
            </div>
          )}
        </div>
        <div key={view} className={cn('first-bot-reveal mb-6 text-center', customizing && 'mb-3 [@media(max-height:735px)]:sr-only')} aria-live="polite">
          <h1
            className={cn('text-[26px] leading-[1.3] font-semibold text-balance wrap-anywhere', customizing && 'text-lg')}
          >
            {title}
          </h1>
          {view === 'sessions' && (
            <p className="mx-auto mt-2 max-w-sm text-sm leading-relaxed text-balance wrap-anywhere text-ink-2">
              {m.onboarding_bot_sessionsHint({ name })}
            </p>
          )}
          {view === 'avatar' && (
            <p className="mt-2 text-sm text-ink-2">{m.onboarding_bot_chooseLook()}</p>
          )}
        </div>
      </header>
      {stage === 'avatar' && (
        <BotAvatarOptions avatar={avatar} onAvatarChange={onAvatarChange} customizing={customizing} />
      )}
      <div key={view} className="first-bot-controls first-bot-reveal">
        {stage === 'avatar' && (
          <BotAvatarTools
            customizing={customizing}
            onAvatarChange={onAvatarChange}
            onCustomize={() => setEditing(true)}
          />
        )}
        <div className="first-bot-action">
          {stage === 'avatar' ? (
            <Button
              type="button"
              variant="primary"
              size="lg"
              className="auth-native-cta h-11 w-full"
              trailingIcon={<NextStepIcon size={16} aria-hidden />}
              onClick={onContinue}
            >
              {m.onboarding_next()}
            </Button>
          ) : children}
        </div>
        {(stage === 'avatar' || stage === 'sessions') && (customizing || onBack) && (
          <Button
            type="button"
            variant="ghost"
            size="sm"
            className="mx-auto mt-2 flex h-9"
            onClick={customizing ? () => setEditing(false) : onBack}
          >
            {m.onboarding_prev()}
          </Button>
        )}
      </div>
    </div>
  )
}
