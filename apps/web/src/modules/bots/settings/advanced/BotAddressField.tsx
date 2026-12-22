import { useEffect, useId, useState } from 'react'
import { useRouter } from '@tanstack/react-router'
import { Button, IconButton, Input, cn } from '@memohai/ui'
import { X } from 'lucide-react'
import { toast } from 'sonner'
import {
  apiErrorStatus,
  currentWorkspaceSessionKey,
  parseMemohError,
  useBotNameAvailabilityQuery,
  useUpdateBotMutation,
  useWorkspaceSessionKey,
} from '@/data'
import { useMessages } from '@/infra/i18n'
import {
  buildApiErrorToastOptions,
  formatLocalizedApiError,
  toastApiError,
} from '@/shared/feedback/toast-error'
import {
  buildSessionPath,
  formatBotHandle,
  normalizeLocationHash,
  normalizeLocationSearch,
  parseHandleParam,
} from '@/shared/routing'

function replaceRenamedBotUrl(
  router: ReturnType<typeof useRouter>,
  previousName: string,
  botId: string,
  nextName: string,
): void {
  const { pathname, searchStr, hash, state } = router.state.location
  const match = /^\/@([^/]+)(?:\/([^/]+))?\/?$/.exec(pathname)
  if (!match?.[1]) return

  const routeParam = parseHandleParam(match[1])
  const routeHandleLower = routeParam.handle.toLowerCase()
  const routeCanonicalLower = routeParam.canonicalBotName.toLowerCase()
  const prevFormattedLower = previousName ? formatBotHandle(previousName).toLowerCase() : ''
  const prevRawLower = previousName.toLowerCase()
  const botIdLower = botId.toLowerCase()

  const matchesRenamedBot =
    (prevFormattedLower !== '' && routeHandleLower === prevFormattedLower)
    || (prevRawLower !== '' && routeCanonicalLower === prevRawLower)
    || routeHandleLower === botIdLower
  if (!matchesRenamedBot) return

  let sessionId: string | undefined
  if (match[2]) {
    try {
      sessionId = decodeURIComponent(match[2])
    } catch {
      sessionId = match[2]
    }
  }
  const nextPathname = buildSessionPath(nextName, sessionId)
  if (nextPathname === pathname) return

  const nextUrl = `${nextPathname}${normalizeLocationSearch(searchStr)}${normalizeLocationHash(hash)}`
  router.history.replace(nextUrl, state)
}

interface BotAddressFieldProps {
  readonly botId: string
  readonly teamId?: string
  readonly serverName: string
}

export function BotAddressField({ botId, teamId, serverName }: BotAddressFieldProps) {
  const m = useMessages()
  const router = useRouter()
  const scope = useWorkspaceSessionKey()
  const inputId = useId()
  const hintId = useId()
  const updateBot = useUpdateBotMutation()
  const [draft, setDraft] = useState<string | null>(null)
  const [debouncedName, setDebouncedName] = useState('')
  const name = (draft ?? serverName).trim()
  const changed = name !== serverName

  // Checking availability is safe while typing. Changing the address can break saved links.
  useEffect(() => {
    if (!changed || !name) return
    const timer = setTimeout(() => setDebouncedName(name), 400)
    return () => clearTimeout(timer)
  }, [name, changed])

  const checkingName = changed && name === debouncedName ? name : ''
  const availability = useBotNameAvailabilityQuery(
    { name: checkingName, exclude_bot_id: botId },
    { teamId },
  )
  const failed = Boolean(checkingName) && availability.isError
  const checking = changed && Boolean(name) && (!checkingName || availability.isFetching || availability.isPending)
  const available = Boolean(checkingName && !checking && !failed && availability.data?.available)
  const invalid = changed && !checking && !available

  function getHint() {
    if (!changed) return m.bots_nameHint()
    if (checking) return m.bots_nameStatus_checking()
    if (failed) return m.common_requestFailed()
    if (available) return m.bots_nameChangeHint()
    if (!name || availability.data?.reason === 'invalid') return m.bots_nameStatus_invalid()
    if (availability.data?.reason === 'reserved') return m.bots_nameStatus_reserved()
    return m.bots_nameStatus_taken()
  }

  async function save() {
    if (!available || updateBot.isPending) return
    try {
      const updated = await updateBot.mutateAsync({ botId, teamId, body: { name } })
      if (scope !== currentWorkspaceSessionKey()) return
      replaceRenamedBotUrl(router, serverName, botId, updated?.name || name)
      setDraft(null)
    } catch (error) {
      if (scope !== currentWorkspaceSessionKey()) return
      if (parseMemohError(error)?.code === 'bot.name_taken' || apiErrorStatus(error) === 409) {
        void availability.refetch()
        const localized = formatLocalizedApiError(error, m.bots_nameStatus_taken())
        toast.error(m.bots_nameStatus_taken(), buildApiErrorToastOptions(localized))
      } else {
        toastApiError(error, m.common_saveFailed())
      }
    }
  }

  return (
    <form
      className="w-full min-w-0"
      onSubmit={(event) => {
        event.preventDefault()
        void save()
      }}
    >
      <div className="flex items-center justify-between gap-3">
        <label htmlFor={inputId} className="shrink-0">{m.bots_name()}</label>
        <div className="flex min-w-0 items-center justify-end gap-2">
          <Input
            id={inputId}
            value={draft ?? serverName}
            onValueChange={setDraft}
            onKeyDown={(event) => {
              if (event.key !== 'Escape' || event.nativeEvent.isComposing || draft === null) return
              event.preventDefault()
              event.stopPropagation()
              setDraft(null)
            }}
            autoCapitalize="off"
            autoComplete="off"
            spellCheck={false}
            placeholder={m.bots_namePlaceholder()}
            className="w-56 min-w-0 gap-1"
            aria-describedby={hintId}
            leading={<span aria-hidden="true">@</span>}
            disabled={!serverName || updateBot.isPending}
            invalid={invalid}
            trailing={changed && (
              <IconButton
                size="xs"
                label={m.common_cancel()}
                disabled={updateBot.isPending}
                onClick={() => setDraft(null)}
              >
                <X size={14} aria-hidden />
              </IconButton>
            )}
          />
          {failed ? (
            <Button type="button" size="sm" variant="secondary" onClick={() => void availability.refetch()}>
              {m.common_retry()}
            </Button>
          ) : changed && (
            <Button type="submit" size="sm" loading={updateBot.isPending} disabled={!available}>
              {m.common_save()}
            </Button>
          )}
        </div>
      </div>
      <p
        id={hintId}
        role="status"
        className={cn(
          changed ? 'py-1 text-[12.5px] leading-snug text-ink-2' : 'sr-only',
          invalid && 'text-danger',
        )}
      >
        {getHint()}
      </p>
    </form>
  )
}
