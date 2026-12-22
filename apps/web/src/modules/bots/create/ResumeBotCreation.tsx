import { Button } from '@memohai/ui'
import { useMessages } from '@/infra/i18n'
import type { useBotCreation } from './use-bot-creation'

export function ResumeBotCreation({
  creation,
  discardLabel,
  onDiscard,
}: {
  creation: ReturnType<typeof useBotCreation>
  discardLabel?: string
  onDiscard?: () => void
}) {
  const m = useMessages()
  const { recovery, pending, resume, discard, skipModel } = creation
  if (!pending) return null
  const text = {
    settings: m.bots_create_settingsFailedSubtitle(),
    workspace: m.bots_create_failedSubtitle(),
    unavailable: m.bots_create_notAvailable(),
    resume: 'botId' in pending ? m.bots_create_interrupted() : m.bots_create_unconfirmed(),
  }
  return (
    <div className="flex flex-col gap-4 py-2">
      <p className="text-sm text-ink-2" role="status">{text[recovery]}</p>
      <div className="flex flex-wrap items-center justify-end gap-2">
        <Button type="button" variant="ghost" onClick={() => { discard(); onDiscard?.() }}>
          {discardLabel ?? m.bots_create_different()}
        </Button>
        {recovery === 'settings' && (
          <Button type="button" variant="secondary" onClick={() => void skipModel()}>
            {m.bots_create_modelLater()}
          </Button>
        )}
        <Button type="button" variant="primary" onClick={() => void resume()}>
          {recovery === 'workspace' ? m.bots_create_retryWorkspace() : m.bots_create_resumeSetup()}
        </Button>
      </div>
    </div>
  )
}
