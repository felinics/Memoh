import { X } from 'lucide-react'
import { IconButton } from '@memohai/ui'
import { parseMemohError, UserFacingError, type useRunSessionCommandMutation } from '@/data'
import { useLocale, useMessages } from '@/infra/i18n'
import { lookupErrorMessage } from '@/shared/i18n/error-messages'
import { commandResult } from '../composer/runtime-commands'

interface Props {
  readonly request: ReturnType<typeof useRunSessionCommandMutation>
}

export function SessionCommandNotice({ request }: Props) {
  const m = useMessages()
  const { locale } = useLocale()
  const { error, data, isPending, variables } = request
  const command = variables?.command
  if (!command || (!isPending && !data && !error)) return null
  const operation = command.kind === 'operation'
  const message = error
    ? error instanceof UserFacingError ? error.message
      : lookupErrorMessage(parseMemohError(error)?.code, undefined, undefined, m)
        ?? (operation ? m.chat_compactUnconfirmed() : m.errors_runtime_control_failed())
    : data ? commandResult(command, data, m, locale)
    : command.running_text || (operation ? m.chat_runtimeStatus_compacting() : m.common_loading())

  return (
    <div className="mb-2 flex min-w-0 items-start gap-2 rounded-2xl border border-card-border bg-surface px-3.5 py-2 text-[13px]">
      <div className="max-h-[28dvh] min-w-0 flex-1 overflow-auto break-words select-text">
        <div className="font-medium text-ink">/{command.name}</div>
        <div role={error ? 'alert' : 'status'} className={error ? 'text-danger' : 'whitespace-pre-wrap text-ink-2'}>
          {message}
        </div>
        {data?.data !== undefined && (
          <details className="mt-1 text-ink-2">
            <summary className="cursor-pointer">{m.runtime_result_details()}</summary>
            <pre className="whitespace-pre-wrap break-all">{JSON.stringify(data.data, null, 2)}</pre>
          </details>
        )}
      </div>
      {!isPending && (
        <IconButton size="xs" quiet tip={false} label={m.chat_slash_dismiss()} onClick={() => request.reset()}>
          <X size={13} aria-hidden="true" />
        </IconButton>
      )}
    </div>
  )
}
