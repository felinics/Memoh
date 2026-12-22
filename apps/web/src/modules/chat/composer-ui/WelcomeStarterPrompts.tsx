import { useEffect, useRef, useState } from 'react'
import { useRouter } from '@tanstack/react-router'
import { RotateCw, X } from 'lucide-react'
import {
  ConfirmDialog,
  Button,
  cn,
  touchFeedback,
} from '@memohai/ui'
import {
  currentWorkspaceSessionKey,
  fetchBot,
  useCurrentTeamId,
  useUserPreferences,
  useWorkspaceSessionKey,
  verifyWorkspaceActor,
} from '@/data'
import { forgetStarterPrompts, useStarterPrompts } from '@/data/chat/starter-prompts.queries'
import { useLocale, useMessages } from '@/infra/i18n'
import { canStartWebChat } from '@/modules/bots/shared/permissions'
import { TargetLinkedText } from '@/shared/targets'

export interface WelcomeStarterPromptsProps {
  readonly botId: string
  readonly teamId?: string
  readonly onSelectPrompt: (prompt: string, verify: (apply: () => void) => void) => void
  readonly className?: string
}

export function WelcomeStarterPrompts(props: WelcomeStarterPromptsProps) {
  const { locale } = useLocale()
  const scope = useWorkspaceSessionKey()
  const { showExamplesEntry, setShowExamplesEntry } = useUserPreferences()
  const { items, refresh } = useStarterPrompts(props.botId, locale, props.teamId, showExamplesEntry)
  if (showExamplesEntry && !items?.length) return null

  return (
    <SuggestionControls
      key={JSON.stringify([scope, props.botId, locale, showExamplesEntry])}
      {...props}
      items={items}
      scope={scope}
      refresh={refresh}
      setEnabled={setShowExamplesEntry}
    />
  )
}

function SuggestionControls({
  botId,
  teamId,
  onSelectPrompt,
  className,
  items,
  scope,
  refresh,
  setEnabled,
}: WelcomeStarterPromptsProps & ReturnType<typeof useStarterPrompts> & {
  readonly scope: string
  readonly setEnabled: (enabled: boolean) => void
}) {
  const m = useMessages()
  const router = useRouter()
  const { teamId: activeTeam } = useCurrentTeamId()
  const team = teamId ?? activeTeam
  const group = useRef<HTMLDivElement>(null)
  const pending = useRef<AbortController | null>(null)
  const [checking, setChecking] = useState(false)
  const [failed, setFailed] = useState(false)
  const [confirming, setConfirming] = useState(false)
  const [refreshFailed, setRefreshFailed] = useState(false)
  useEffect(() => () => pending.current?.abort(), [])

  if (failed) return <p role="alert" className={cn('mt-3 text-sm text-ink-2', className)}>{m.chat_suggestionUnavailable()}</p>
  const label = items ? m.chatExamples_refresh() : m.chat_suggestionsShow()

  function refuse() {
    forgetStarterPrompts()
    setFailed(true)
  }

  function guard() {
    const origin = group.current
    const location = router.state.location
    const current = () => Boolean(origin?.isConnected && origin === group.current
      && currentWorkspaceSessionKey() === scope && router.state.location === location)

    return async (apply: (signal: AbortSignal, isCurrent: () => boolean) => void | Promise<void>) => {
      if (!current() || pending.current) return
      const request = new AbortController()
      pending.current = request
      setChecking(true)
      try {
        const timed = (ms: number) => {
          const timeout = AbortSignal.timeout(ms)
          return typeof AbortSignal.any === 'function' ? AbortSignal.any([request.signal, timeout]) : timeout
        }
        const signal = timed(12_000)
        const [bot] = await Promise.all([
          fetchBot(botId, signal, team),
          verifyWorkspaceActor(scope, team, signal),
        ])
        if (!current()) return
        if (bot?.id !== botId || bot.is_active !== true || bot.status !== 'ready'
          || !Array.isArray(bot.current_user_permissions) || !bot.current_user_permissions.length
          || !canStartWebChat(bot.current_user_permissions)) {
          refuse()
          return
        }
        await apply(timed(60_000), current)
      } catch {
        if (current()) refuse()
      } finally {
        request.abort()
        if (pending.current === request) {
          pending.current = null
          setChecking(false)
        }
      }
    }
  }

  function select(prompt: string) {
    const verify = guard()
    void verify(() => onSelectPrompt(prompt, (apply) => { void verify(apply) }))
  }

  function generate() {
    setConfirming(false)
    setRefreshFailed(false)
    void guard()(async (signal, current) => {
      if (!items) {
        setEnabled(true)
        return
      }
      const updated = await refresh(signal, current)
      if (current()) setRefreshFailed(!updated)
    })
  }

  return (
    <div
      ref={group}
      role="group"
      aria-label={m.chatExamples_tryThese()}
      className={cn(
        'mt-3.5 flex w-full max-w-[740px] flex-wrap items-center justify-center gap-2',
        className,
      )}
    >
      {items?.map((item) => (
        <button
          {...touchFeedback}
          key={`${item.title}:${item.prompt}`}
          type="button"
          disabled={checking}
          onClick={() => select(item.prompt)}
          className="max-w-full truncate rounded-full border border-card-border bg-surface px-3.5 py-1.5 text-[13px] text-ink-2 outline-none transition-colors duration-150 max-md:min-h-(--phone-hit-target) hover:border-card-border-hover hover:bg-hover-layer hover:text-ink focus-visible:ring-2 focus-visible:ring-accent"
        >
          {item.title}
        </button>
      ))}
      <Button
        type="button"
        variant="ghost"
        shape="pill"
        size="sm"
        className={items ? 'size-8 px-0 max-md:size-11' : undefined}
        aria-label={label}
        title={label}
        disabled={checking}
        onClick={() => setConfirming(true)}
      >
        {items ? <RotateCw size={15} aria-hidden="true" /> : label}
      </Button>
      {items && (
        <Button
          type="button"
          variant="ghost"
          size="sm"
          shape="pill"
          className="size-8 px-0 max-md:size-11"
          aria-label={m.chatExamples_dismiss()}
          title={m.chatExamples_dismiss()}
          disabled={checking}
          onClick={() => setEnabled(false)}
        >
          <X size={15} aria-hidden="true" />
        </Button>
      )}
      {refreshFailed && (
        <p role="alert" className="w-full text-center text-sm text-ink-2">
          <TargetLinkedText
            text={m.chat_suggestionsRefreshError()}
            rules={[{ phrase: m.targets_inlinePhrase_usage(), target: 'settings.usage' }]}
          />
        </p>
      )}
      <ConfirmDialog
        open={confirming}
        onOpenChange={setConfirming}
        title={label}
        description={m.chat_suggestionsModelCost()}
        cancelLabel={m.common_cancel()}
        confirmLabel={label}
        variant="primary"
        disabled={checking}
        onConfirm={generate}
      />
    </div>
  )
}
