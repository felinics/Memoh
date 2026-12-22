import { useState } from 'react'
import {
  AlertTriangle,
  Check,
  CheckCircle2,
  ChevronRight,
  Copy,
  HelpCircle,
  RefreshCw,
  XCircle,
} from 'lucide-react'
import { toast } from 'sonner'
import {
  GroupedCard,
  Button,
  CalloutBanner,
  Collapse,
  Dialog,
  DialogBody,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
  EmptyState,
  IconButton,
  Skeleton,
  cn,
  useCopyFeedback,
} from '@memohai/ui'
import { useBotChecksQuery } from '@/data'
import { type Messages, useMessages } from '@/infra/i18n'
import { ErrorCorrelation } from '@/shared/errors'
import { formatLocalizedApiError } from '@/shared/feedback/toast-error'
import { lookupErrorMessage } from '@/shared/i18n/error-messages'

interface BotCheckItem {
  readonly id?: string
  readonly type?: string
  readonly title_key?: string
  readonly subtitle?: string
  readonly summary?: string
  readonly detail?: string
  readonly status?: string
  readonly metadata?: Record<string, unknown>
}

export interface BotChecksPanelProps {
  readonly botId: string
  readonly teamId?: string
  readonly open: boolean
  readonly onOpenChange: (open: boolean) => void
}

function resolveCheckTitle(item: BotCheckItem, m: Messages): string {
  const key = (item.title_key ?? '').trim()
  switch (key) {
    case 'bots.checks.titles.botDelete':
    case 'bots.checks.keys.botDelete':
      return m.bots_checks_titles_botDelete()
    case 'bots.checks.titles.channelConnection':
      return m.bots_checks_titles_channelConnection()
    case 'bots.checks.titles.containerDataPath':
    case 'bots.checks.keys.containerDataPath':
      return m.bots_checks_titles_containerDataPath()
    case 'bots.checks.titles.containerInit':
    case 'bots.checks.keys.containerInit':
      return m.bots_checks_titles_containerInit()
    case 'bots.checks.titles.containerRecord':
    case 'bots.checks.keys.containerRecord':
      return m.bots_checks_titles_containerRecord()
    case 'bots.checks.titles.containerTask':
    case 'bots.checks.keys.containerTask':
      return m.bots_checks_titles_containerTask()
    case 'bots.checks.titles.mcpConnection':
      return m.bots_checks_titles_mcpConnection()
    default:
      return (item.type ?? '').trim() || (item.id ?? '').trim() || '-'
  }
}

function resolveCheckDetail(item: BotCheckItem, m: Messages): string {
  const metadata = item.metadata as Record<string, unknown> | undefined
  for (const key of ['setup_error_code', 'delete_error_code'] as const) {
    const code = metadata?.[key]
    if (typeof code === 'string' && code.trim()) {
      const translated = lookupErrorMessage(code.trim(), undefined, undefined, m)
      if (translated) return translated
    }
  }
  return item.detail?.trim() ?? ''
}

function CheckDetailCodeBlock({ detail }: { readonly detail: string }) {
  const m = useMessages()
  const { copied, copy } = useCopyFeedback()

  async function handleCopy() {
    const ok = await copy(detail)
    if (ok) {
      toast.success(m.common_copied())
    } else {
      toast.error(m.common_copyFailed())
    }
  }

  return (
    <div className="group/code relative rounded-xl border border-line bg-rail/60">
      <div className="absolute top-1.5 right-1.5 opacity-0 transition-opacity group-hover/code:opacity-100 focus-within:opacity-100 [@media(hover:none)]:opacity-100">
        <IconButton
          label={copied ? m.common_copied() : m.common_copy()}
          size="xs"
          quiet
          onClick={(event) => {
            event.stopPropagation()
            void handleCopy()
          }}
        >
          {copied ? (
            <Check size={12} strokeWidth={1.75} aria-hidden="true" />
          ) : (
            <Copy size={12} strokeWidth={1.75} aria-hidden="true" />
          )}
        </IconButton>
      </div>
      <pre className="max-h-[240px] overflow-x-auto overflow-y-auto p-3 font-mono text-[11.5px] leading-relaxed whitespace-pre-wrap text-ink select-text">
        <code>{detail}</code>
      </pre>
    </div>
  )
}

function CheckStatusIcon({ status }: { readonly status: BotCheckItem['status'] }) {
  if (status === 'error') {
    return <XCircle size={15} className="shrink-0 text-danger" aria-hidden="true" />
  }
  if (status === 'warn') {
    return <AlertTriangle size={15} className="shrink-0 text-status-warning" aria-hidden="true" />
  }
  if (status === 'ok') {
    return <CheckCircle2 size={15} className="shrink-0 text-ink-3" aria-hidden="true" />
  }
  return <HelpCircle size={15} className="shrink-0 text-ink-3" aria-hidden="true" />
}

export function BotChecksPanel({
  botId,
  teamId,
  open,
  onOpenChange,
}: BotChecksPanelProps) {
  const m = useMessages()
  const checksQuery = useBotChecksQuery(botId, {
    enabled: open && Boolean(botId),
    teamId,
  })
  const [expandedOverrides, setExpandedOverrides] = useState<Record<string, boolean>>({})
  const [prevOpen, setPrevOpen] = useState(open)

  if (open !== prevOpen) {
    setPrevOpen(open)
    if (open) {
      setExpandedOverrides({})
    }
  }

  const checks: BotCheckItem[] = checksQuery.data?.items ?? []

  function isItemExpanded(item: BotCheckItem, key: string): boolean {
    if (key in expandedOverrides) return Boolean(expandedOverrides[key])
    return item.status !== 'ok'
  }

  function handleToggleItem(item: BotCheckItem, key: string) {
    const current = isItemExpanded(item, key)
    setExpandedOverrides((prev) => ({
      ...prev,
      [key]: !current,
    }))
  }

  function handleToggleAll(expand: boolean) {
    const next: Record<string, boolean> = {}
    checks.forEach((item, index) => {
      const key = item.id || `${item.type ?? 'check'}-${index}`
      next[key] = expand
    })
    setExpandedOverrides(next)
  }

  const errorMessage = checksQuery.isError
    ? formatLocalizedApiError(checksQuery.error, m.bots_checks_loadFailed(), { m }).message
    : ''

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent size="lg" showClose>
        <DialogHeader>
          <DialogTitle>{m.bots_checks_diagnosticTitle()}</DialogTitle>
          <DialogDescription>{m.bots_checks_diagnosticSubtitle()}</DialogDescription>
        </DialogHeader>

        {checks.length > 0 && (
          <div className="mt-3 flex items-center justify-between gap-2">
            <Button
              type="button"
              variant="ghost"
              size="xs"
              loading={checksQuery.isFetching}
              leadingIcon={<RefreshCw size={12} aria-hidden="true" />}
              onClick={() => {
                void checksQuery.refetch()
              }}
            >
              {m.bots_container_actions_refresh()}
            </Button>
            <div className="flex items-center gap-1">
              <Button
                type="button"
                variant="ghost"
                size="xs"
                onClick={() => handleToggleAll(true)}
              >
                {m.bots_checks_expandAll()}
              </Button>
              <Button
                type="button"
                variant="ghost"
                size="xs"
                onClick={() => handleToggleAll(false)}
              >
                {m.bots_checks_collapse()}
              </Button>
            </div>
          </div>
        )}

        <DialogBody divided>
          {checksQuery.isLoading && checks.length === 0 ? (
            <div className="space-y-2">
              {[0, 1, 2, 3, 4].map((index) => (
                <div
                  key={index}
                  className="rounded-xl border border-line bg-surface px-3 py-2.5 opacity-60"
                >
                  <Skeleton className="h-4 w-full rounded-md" />
                </div>
              ))}
            </div>
          ) : checksQuery.isError && checks.length === 0 ? (
            <CalloutBanner
              tone="danger"
              title={m.bots_checks_loadFailed()}
              description={errorMessage}
              details={<ErrorCorrelation error={checksQuery.error} compact />}
              action={
                <Button
                  type="button"
                  variant="secondary"
                  size="sm"
                  onClick={() => {
                    void checksQuery.refetch()
                  }}
                >
                  {m.common_retry()}
                </Button>
              }
            />
          ) : checks.length === 0 ? (
            <EmptyState title={m.bots_checks_empty()} className="py-8" />
          ) : (
            <div className="space-y-2">
              {checks.map((item, index) => {
                const key = item.id || `${item.type ?? 'check'}-${index}`
                const expanded = isItemExpanded(item, key)
                const detail = resolveCheckDetail(item, m)
                return (
                  <GroupedCard
                    key={key}
                    bordered
                    className={cn(
                      'rounded-xl',
                      item.status === 'ok' ? 'opacity-65 hover:opacity-100' : 'opacity-100',
                    )}
                  >
                    <button
                      type="button"
                      aria-expanded={expanded}
                      onClick={() => handleToggleItem(item, key)}
                      className="settings-row-action flex w-full items-center justify-between gap-3 px-3 py-2.5 text-left outline-none"
                    >
                      <div className="flex min-w-0 items-center gap-2.5">
                        <CheckStatusIcon status={item.status} />
                        <div className="min-w-0 space-y-0.5">
                          <p className="truncate text-[13px] leading-tight font-medium text-ink">
                            {resolveCheckTitle(item, m)}
                          </p>
                          {item.subtitle && (
                            <p className="truncate text-[11.5px] leading-tight text-ink-3">
                              {item.subtitle}
                            </p>
                          )}
                        </div>
                      </div>
                      <ChevronRight
                        size={14}
                        className={cn(
                          'shrink-0 text-ink-3 transition-transform duration-150',
                          expanded && 'rotate-90',
                        )}
                        aria-hidden="true"
                      />
                    </button>

                    <Collapse open={expanded}>
                      <div className="space-y-2.5 border-t border-line px-3 py-3">
                        {item.summary && (
                          <p className="text-[12.5px] leading-relaxed text-ink-2">
                            {item.summary}
                          </p>
                        )}
                        {detail && <CheckDetailCodeBlock detail={detail} />}
                      </div>
                    </Collapse>
                  </GroupedCard>
                )
              })}
            </div>
          )}
        </DialogBody>
      </DialogContent>
    </Dialog>
  )
}
